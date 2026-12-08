package daemon

import (
	"container/heap"
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/logging"
)

// deadlineKind identifies what a scheduled entry wakes up. The scheduler is
// one goroutine + ONE time.Timer armed to the earliest deadline: adding a
// deadline only resets that timer, so the daemon no longer pays one ticker
// goroutine per concern (and one per active remote run).
type deadlineKind uint8

const (
	deadlineSchedule        deadlineKind = iota // one entry per enabled schedule (exact next_run_at)
	deadlineGate                                // earliest gate timeout, with a 1-minute ceiling scan
	deadlineVerify                              // 2-minute verify-integrity sweep
	deadlineDigest                              // 1-minute digest check (send runs in its own goroutine)
	deadlineDeliver                             // 10-minute deliver recovery
	deadlineRunaway                             // 1-minute runaway reaper
	deadlineStaleSchedule                       // 2-minute expired schedule-fire sweep
	deadlineWorktreeCleanup                     // 6h worktree retention sweep (git runs in its own goroutine)
	deadlineWatchdog                            // per-run remote watchdog tick
)

// schedEntry is one armed deadline. id is the per-kind identity (schedule id,
// run id for watchdogs, "" for the singleton periodic jobs).
type schedEntry struct {
	kind deadlineKind
	id   string
	at   time.Time
	seq  uint64 // tie-break: stable ordering for equal deadlines
}

type deadlineHeap []schedEntry

func (h deadlineHeap) Len() int { return len(h) }
func (h deadlineHeap) Less(i, j int) bool {
	if h[i].at.Equal(h[j].at) {
		return h[i].seq < h[j].seq
	}
	return h[i].at.Before(h[j].at)
}
func (h deadlineHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *deadlineHeap) Push(x any)   { *h = append(*h, x.(schedEntry)) }
func (h *deadlineHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	*h = old[:n-1]
	return e
}

// deadlineScheduler is the daemon's single timer. All methods are safe for
// concurrent use; the heap is only touched under mu and waking happens
// through a cap-1 channel (the timer itself is owned by the run goroutine).
type deadlineScheduler struct {
	d      *Daemon
	mu     sync.Mutex
	heap   deadlineHeap
	index  map[string]int // schedKey(kind,id) → heap position
	wake   chan struct{}
	seq    uint64
	closed bool
}

func newDeadlineScheduler(d *Daemon) *deadlineScheduler {
	return &deadlineScheduler{
		d:     d,
		index: make(map[string]int),
		wake:  make(chan struct{}, 1),
	}
}

func schedKey(kind deadlineKind, id string) string {
	return string([]byte{byte(kind)}) + "\x00" + id
}

// set arms (or re-arms) one deadline. A deadline in the past fires on the
// next scheduler turn.
func (s *deadlineScheduler) set(kind deadlineKind, id string, at time.Time) {
	key := schedKey(kind, id)
	s.mu.Lock()
	s.seq++
	if i, ok := s.index[key]; ok {
		s.heap[i].at = at
		s.heap[i].seq = s.seq
		heap.Fix(&s.heap, i)
	} else {
		heap.Push(&s.heap, schedEntry{kind: kind, id: id, at: at, seq: s.seq})
	}
	// container/heap swaps entries behind our back, so the position index
	// must be rebuilt after every mutation. n is tiny (schedules + one gate
	// entry + one per active remote run), and correctness here is what lets
	// remove/removeKind touch a single entry instead of scanning.
	s.reindexLocked()
	s.mu.Unlock()
	s.signal()
}

// reindexLocked rebuilds the key→position map; caller holds s.mu.
func (s *deadlineScheduler) reindexLocked() {
	s.index = make(map[string]int, len(s.heap))
	for i, e := range s.heap {
		s.index[schedKey(e.kind, e.id)] = i
	}
}

// remove disarms one deadline (no-op when absent).
func (s *deadlineScheduler) remove(kind deadlineKind, id string) {
	key := schedKey(kind, id)
	s.mu.Lock()
	i, ok := s.index[key]
	if !ok {
		s.mu.Unlock()
		return
	}
	heap.Remove(&s.heap, i)
	s.reindexLocked()
	s.mu.Unlock()
	s.signal()
}

// removeKind disarms every entry of one kind (used when a full schedule
// refresh re-adds the current rows).
func (s *deadlineScheduler) removeKind(kind deadlineKind) {
	s.mu.Lock()
	kept := s.heap[:0]
	for _, e := range s.heap {
		if e.kind != kind {
			kept = append(kept, e)
		}
	}
	s.heap = kept
	heap.Init(&s.heap)
	s.reindexLocked()
	s.mu.Unlock()
	s.signal()
}

func (s *deadlineScheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// run owns the single timer until ctx is cancelled. It processes every due
// entry before re-arming, and handlers run on this goroutine (they are local
// DB work; the slow I/O handlers — digest send, worktree git — spawn their
// own goroutine).
func (s *deadlineScheduler) run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		if len(s.heap) == 0 {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			}
			continue
		}
		now := time.Now()
		if !s.heap[0].at.After(now) {
			var due []schedEntry
			for len(s.heap) > 0 && !s.heap[0].at.After(now) {
				e := heap.Pop(&s.heap).(schedEntry)
				delete(s.index, schedKey(e.kind, e.id))
				due = append(due, e)
			}
			s.mu.Unlock()
			for _, e := range due {
				s.execute(ctx, e)
			}
			continue
		}
		next := s.heap[0].at
		s.mu.Unlock()

		delay := next.Sub(now)
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

// stop ends the scheduler loop (daemon shutdown; Run's ctx cancellation is
// the normal path).
func (s *deadlineScheduler) stop() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.signal()
}

// execute runs one due entry and re-arms the periodic ones. A panic in one
// handler must not kill the only timer in the daemon.
func (s *deadlineScheduler) execute(ctx context.Context, e schedEntry) {
	defer func() {
		if r := recover(); r != nil {
			logging.Errorf("daemon: deadline scheduler panic (kind=%d id=%s): %v", e.kind, e.id, r)
		}
	}()
	d := s.d
	now := time.Now()
	switch e.kind {
	case deadlineSchedule:
		d.dispatchSchedules(ctx)
		d.refreshScheduleDeadlines(ctx)
	case deadlineGate:
		d.sweepBlueprintGates(ctx)
		d.armGateDeadline(ctx)
	case deadlineVerify:
		d.sweepVerifyingSubGoals(ctx)
		s.set(deadlineVerify, "", now.Add(verifySweepInterval))
	case deadlineDigest:
		d.triggerDigest(ctx)
		s.set(deadlineDigest, "", now.Add(digestTickInterval))
	case deadlineDeliver:
		go func() {
			if n, err := d.recoverPendingDelivers(ctx, deliverRecoveryMinAge); err != nil {
				logging.Errorf("daemon: periodic recover pending delivers: %v", err)
			} else if n > 0 {
				logging.Infof("daemon: re-delivering %d stale goal(s) whose approve never delivered", n)
			}
		}()
		s.set(deadlineDeliver, "", now.Add(deliverRecoveryInterval))
	case deadlineRunaway:
		d.reapRunawayRuns(ctx)
		if d.rsi != nil {
			if n, err := d.rsi.ReconcileStaleAnalysis(ctx); err != nil {
				logging.Errorf("daemon: periodic reconcile stale analysis sessions: %v", err)
			} else if n > 0 {
				logging.Infof("daemon: reconciled %d stale analysis session(s)", n)
			}
		}
		s.set(deadlineRunaway, "", now.Add(runawayScanInterval))
	case deadlineStaleSchedule:
		d.expireStaleScheduledRuns(ctx)
		s.set(deadlineStaleSchedule, "", now.Add(scheduleStaleSweepInterval))
	case deadlineWorktreeCleanup:
		go d.cleanupWorktrees(ctx)
		s.set(deadlineWorktreeCleanup, "", now.Add(worktreeCleanupInterval))
	case deadlineWatchdog:
		d.runWatchdogTick(ctx, e.id)
	}
}

// seedDeadlines arms every periodic concern and rebuilds the schedule/gate
// deadlines from DB truth — the "startup sweep" half of the durable design:
// in-memory timers do not survive a restart, the rows do.
func (d *Daemon) seedDeadlines(ctx context.Context) {
	now := time.Now()
	d.refreshScheduleDeadlines(ctx)
	d.armGateDeadline(ctx)
	d.sched.set(deadlineVerify, "", now.Add(verifySweepInterval))
	d.sched.set(deadlineDigest, "", now.Add(digestTickInterval))
	d.sched.set(deadlineDeliver, "", now.Add(deliverRecoveryInterval))
	d.sched.set(deadlineRunaway, "", now.Add(runawayScanInterval))
	d.sched.set(deadlineStaleSchedule, "", now.Add(scheduleStaleSweepInterval))
	d.sched.set(deadlineWorktreeCleanup, "", now.Add(worktreeCleanupInterval))
}

// refreshScheduleDeadlines replaces the per-schedule entries with the rows'
// current next_run_at. Called at startup, after every fire, and whenever the
// schedule rows change (bus topics), so a created/updated/disabled schedule
// never waits for a coarse scan to be noticed.
func (d *Daemon) refreshScheduleDeadlines(ctx context.Context) {
	rows, err := d.st.DB().QueryContext(ctx,
		`SELECT id, next_run_at FROM schedule WHERE enabled=1 AND next_run_at != ''`)
	if err != nil {
		logging.Errorf("daemon: schedule deadlines: %v", err)
		return
	}
	type due struct {
		id string
		at time.Time
	}
	var list []due
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			continue
		}
		list = append(list, due{id: id, at: at})
	}
	rows.Close()
	d.sched.removeKind(deadlineSchedule)
	now := time.Now()
	for _, s := range list {
		at := s.at
		if at.Before(now) {
			// Already due: retry on the old scan cadence. Arming at `now`
			// would hot-loop when a fire keeps failing to advance next_run_at
			// (e.g. a persistent SQLITE_BUSY in the fire transaction).
			at = now.Add(scheduleTickInterval)
		}
		d.sched.set(deadlineSchedule, s.id, at)
	}
}

// armGateDeadline arms the gate sweep at the earliest declared timeout (and
// never later than the 1-minute ceiling: a gate held by a run that just
// finished has no bus event to re-arm us, so the ceiling is the catch-up).
func (d *Daemon) armGateDeadline(ctx context.Context) {
	ceiling := time.Now().Add(gateSweepInterval)
	at := ceiling
	rows, err := d.st.DB().QueryContext(ctx,
		`SELECT resolved_config FROM blueprint_node WHERE node_type='gate' AND state='running'`)
	if err == nil {
		for rows.Next() {
			var raw string
			if rows.Scan(&raw) != nil {
				continue
			}
			var cfg struct {
				HeldSince    string `json:"held_since"`
				TimeoutAfter string `json:"timeout_after"`
				ParkedAt     string `json:"parked_at"`
			}
			if json.Unmarshal([]byte(raw), &cfg) != nil || cfg.HeldSince == "" || cfg.ParkedAt != "" {
				continue
			}
			if cfg.TimeoutAfter == "" {
				continue // no deadline: the human parks it, nothing to wake for
			}
			held, err := time.Parse(time.RFC3339Nano, cfg.HeldSince)
			if err != nil {
				continue
			}
			timeout, err := time.ParseDuration(cfg.TimeoutAfter)
			if err != nil {
				continue
			}
			if dl := held.Add(timeout); dl.Before(at) {
				at = dl
			}
		}
		rows.Close()
	} else {
		logging.Errorf("daemon: gate deadlines: %v", err)
	}
	now := time.Now()
	if at.Before(now) {
		// Overdue: sweep on the next turn, but keep a floor so a gate the
		// sweep cannot resolve (persistent DB error, unknown timeout.action)
		// retries once a second instead of spinning the only timer.
		at = now.Add(time.Second)
	}
	if at.After(ceiling) {
		at = ceiling
	}
	d.sched.set(deadlineGate, "", at)
}

// onScheduleChanged re-arms the schedule deadlines after a create/update/
// fire: the rows are the truth, the heap is a cache of their clocks. It runs
// on a fresh short-lived context — the publishing request's context may be
// cancelled the moment its response is written, and a cancelled re-arm must
// not leave a stale deadline in the heap.
func (d *Daemon) onScheduleChanged(_ context.Context, _ events.Event) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.refreshScheduleDeadlines(ctx)
}
