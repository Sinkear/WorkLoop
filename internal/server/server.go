// Package server is the HTTP + WebSocket boundary. Routes task/agent/runtime
// CRUD and streams session events to the frontend over WS.
package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Sinkear/workloop/internal/authscope"
	"github.com/Sinkear/workloop/internal/daemon"
	"github.com/Sinkear/workloop/internal/events"
	"github.com/Sinkear/workloop/internal/issue"
	"github.com/Sinkear/workloop/internal/link"
	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/notify"
	"github.com/Sinkear/workloop/internal/paths"
	"github.com/Sinkear/workloop/internal/server/handler"
	"github.com/Sinkear/workloop/internal/server/ws"
	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"

	"github.com/gorilla/websocket"
)

type Server struct {
	st            *store.Store
	bus           *events.Bus
	d             *daemon.Daemon
	hub           *ws.Hub
	goalSvc       *service.GoalService
	runSvc        *service.RunService
	commentSvc    *service.CommentService
	squadSvc      *service.SquadService
	schedSvc      *service.ScheduleService
	domainSvc     *service.DomainService
	imConn        *notify.Connector
	teamImportSvc *service.TeamImportService
	skillSvc      *service.SkillService
	intakeSvc     *notify.IntakeService
	// templates/templateApply: the GitCode YAML template library (optional —
	// nil = the endpoints report "not configured").
	templates     *service.TemplateService
	templateApply *service.TemplateApplyService
	// rsi: training sessions / trace analysis (optional — nil disables it).
	rsiSvc *service.RSIService
	// blueprintSvc: the spec-graph service (Phase A, docs/BLUEPRINT-PROPOSAL.md
	// — optional in tests, nil = blueprint endpoints report "not configured").
	blueprintSvc *service.BlueprintService
	// evalSvc: Phase E evaluation sets (optional; nil = endpoints 503).
	evalSvc *service.EvalService
	// judgeCfg: resolved judge identity (optional; nil or unconfigured = the
	// execution endpoints answer 409 naming the judge).
	judgeCfg *service.JudgeConfig
	// proposerCfg: resolved asking identity (optional).
	proposerCfg *service.ProposerConfig
	// trainingCfg: resolved probe config (optional; nil = GET /eval/training
	// reports "not loaded").
	trainingCfg *service.TrainingConfig
	// hookSvc: the lifecycle-hooks registry + executor (optional in tests).
	hookSvc *service.HookService
}

func New(st *store.Store, bus *events.Bus, d *daemon.Daemon, goalSvc *service.GoalService, runSvc *service.RunService, commentSvc *service.CommentService, squadSvc *service.SquadService, schedSvc *service.ScheduleService, domainSvc *service.DomainService, imConn *notify.Connector, teamImportSvc *service.TeamImportService, skillSvc *service.SkillService, intakeSvc *notify.IntakeService) *Server {
	return &Server{st: st, bus: bus, d: d, hub: ws.NewHub(bus), goalSvc: goalSvc, runSvc: runSvc, commentSvc: commentSvc, squadSvc: squadSvc, schedSvc: schedSvc, domainSvc: domainSvc, imConn: imConn, teamImportSvc: teamImportSvc, skillSvc: skillSvc, intakeSvc: intakeSvc}
}

// SetTemplates wires the template library + apply service (kept out of New's
// already-long parameter list — the setter matches the daemon wiring style).
// SetRSI wires the training-session / trace-analysis service (kept out of
// New's parameter list, like SetTemplates).
func (s *Server) SetRSI(rsi *service.RSIService) { s.rsiSvc = rsi }

// SetEval wires the evaluation-set service + probe config (Phase E). Setter
// style keeps New's parameter list stable; nil service = eval endpoints 503.
func (s *Server) SetEval(eval *service.EvalService, cfg *service.TrainingConfig, judge *service.JudgeConfig, proposer *service.ProposerConfig) {
	s.evalSvc = eval
	s.trainingCfg = cfg
	s.judgeCfg = judge
	s.proposerCfg = proposer
}

// SetBlueprint wires the spec-graph service (Phase A) — setter style like
// SetRSI: New's parameter list stays stable; nil = blueprint endpoints 503.
func (s *Server) SetBlueprint(bp *service.BlueprintService) { s.blueprintSvc = bp }

func (s *Server) SetTemplates(templates *service.TemplateService, templateApply *service.TemplateApplyService) {
	s.templates = templates
	s.templateApply = templateApply
}

// SetHooks wires the lifecycle-hooks service (setter style like SetTemplates:
// New's parameter list stays stable; nil = hook endpoints 500 + no firing).
func (s *Server) SetHooks(hookSvc *service.HookService) {
	s.hookSvc = hookSvc
}

// ListenAndServe mounts routes and serves until ctx is cancelled.
// heartbeatLog throttles the "heartbeat could not be recorded" warning (the
// machine beats every 5s; the DB error persists, the warning must not):
// first failure in a streak is logged immediately, later ones at most once a
// minute, and recovery is reported with the streak's length. Package-level
// because every machine link in this process shares one log.
var (
	heartbeatLogMu   sync.Mutex
	heartbeatFailing = map[string]heartbeatStreak{}
)

type heartbeatStreak struct {
	since  time.Time
	fails  int
	lastAt time.Time
}

const heartbeatLogInterval = time.Minute

func noteHeartbeatFailure(machineID string, err error) {
	now := time.Now()
	heartbeatLogMu.Lock()
	st, ok := heartbeatFailing[machineID]
	if !ok {
		st.since = now
	}
	st.fails++
	log := st.fails == 1 || now.Sub(st.lastAt) >= heartbeatLogInterval
	if log {
		st.lastAt = now
	}
	heartbeatFailing[machineID] = st
	heartbeatLogMu.Unlock()
	if !log {
		return
	}
	logging.Warnf("connect: heartbeat from machine %s could not be recorded (%d failure(s) since %s): %v — no last_seen update; the 90s stale sweep will flip it offline",
		machineID, st.fails, now.Sub(st.since).Round(time.Second), err)
}

func noteHeartbeatRecorded(machineID string) {
	now := time.Now()
	heartbeatLogMu.Lock()
	st, ok := heartbeatFailing[machineID]
	if ok {
		delete(heartbeatFailing, machineID)
	}
	heartbeatLogMu.Unlock()
	if ok && st.fails > 1 {
		logging.Infof("connect: heartbeat recording recovered for machine %s after %d failure(s) over %s",
			machineID, st.fails, now.Sub(st.since).Round(time.Second))
	}
}

func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	// Remote skill sync needs the issue providers' pull-request surface.
	// service.PullProvider is a local structural interface with exactly
	// CreatePull/CheckPushPermission, so issue.Provider satisfies it.
	if s.skillSvc != nil {
		s.skillSvc.SetPullProviderFactory(func(name, token string) (service.PullProvider, error) {
			p, err := issue.NewProvider(name, token)
			if err != nil {
				return nil, err
			}
			return p, nil
		})
	}
	settingsSvc := service.NewSettingsService(s.st)
	machineSvc := service.NewMachineService(s.st)
	// webhookSecret resolves one delivery's signing secret: the repo's own
	// webhook_secret (when the repo is tracked by a domain on this platform)
	// wins over the platform-wide setting. repo comes from the UNVERIFIED
	// webhook body — it is used only to CHOOSE a secret, and a forged repo
	// simply makes the signature check fail, so it cannot bypass verification.
	webhookSecret := func(provider string) func(ctx context.Context, repo string) (string, error) {
		return func(ctx context.Context, repo string) (string, error) {
			if repo != "" {
				var secret string
				err := s.st.DB().QueryRowContext(ctx,
					`SELECT webhook_secret FROM domain WHERE issue_repo=? AND issue_provider=?`, repo, provider).Scan(&secret)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return "", err
				}
				if secret != "" {
					return secret, nil
				}
			}
			return settingsSvc.Get(ctx, "platform.webhook_secret")
		}
	}
	h := &handler.Handlers{
		Store:        s.st,
		Runtime:      service.NewRuntimeService(s.st),
		Agent:        service.NewAgentService(s.st, s.bus),
		Goal:         s.goalSvc,
		Run:          s.runSvc,
		Comment:      s.commentSvc,
		Squad:        s.squadSvc,
		Schedule:     s.schedSvc,
		Domain:       s.domainSvc,
		Settings:     settingsSvc,
		IM:           s.imConn,
		Daemon:       s.d,
		Machines:     machineSvc,
		Skills:       s.skillSvc,
		AgentPin:     service.NewAgentPinService(s.st, s.bus),
		TeamImport:   s.teamImportSvc,
		Intake:       s.intakeSvc,
		Connection:   service.NewConnectionService(s.st, s.bus),
		ProjectSquad: service.NewProjectSquadService(s.st),
		RSI:          s.rsiSvc,
		Eval:         s.evalSvc,
		Judge:        s.judgeCfg,
		Proposer:     s.proposerCfg,
		EvalExec:     evalRuntime(s),
		Blueprint:    s.blueprintSvc,
		Hooks:        s.hookSvc,
		ChatHistory:  service.NewChatHistoryService(s.st),
		ChatTurns:    service.NewChatTurnService(s.st),
		Workspace:    service.NewWorkspaceService(s.st),
		Artifacts:    service.NewArtifactService(s.st),
		Assets:       service.NewAssetService(s.st),
		// M4-B: the real-time issue triggers (github + gitcode) share the
		// poller's create path (source_ref idempotency makes webhook + poll
		// racing safe). A repo's own webhook_secret wins over the
		// platform-wide app_settings secret (platform.webhook_secret);
		// both empty = webhook disabled, polling still covers it.
		IssueWebhooks: map[string]*issue.WebhookHandler{
			"github":  issue.NewWebhookHandler("github", s.st, s.d.Poller(), webhookSecret("github")),
			"gitcode": issue.NewWebhookHandler("gitcode", s.st, s.d.Poller(), webhookSecret("gitcode")),
		},
	}

	// seedStewardIfCLI scans probed CLIs for a StewardSeedCLIName entry and seeds
	// the steward agent on its runtime. Shared by register and probe_update.
	// After the steward lands, the built-in digest schedule is seeded too —
	// the daemon startup seed skips when no runtime exists yet, and machine
	// registration is the retry.
	seedStewardIfCLI := func(ctx context.Context, machineName string, clis []link.ProbeCLI) {
		for _, c := range clis {
			if c.Name == service.StewardSeedCLIName {
				if err := h.Agent.SeedStewardForRuntime(ctx, service.StewardSeedCLIName+"@"+machineName); err != nil {
					logging.Warnf("connect: seed steward for %s: %v", service.StewardSeedCLIName, err)
				}
				if err := service.SeedDigestSchedule(ctx, s.st,
					service.NewAgentService(s.st, s.bus),
					service.NewDomainService(s.st, s.bus),
					service.NewScheduleService(s.st, s.bus)); err != nil {
					logging.Warnf("connect: seed digest schedule for %s: %v", machineName, err)
				}
				return
			}
		}
	}

	// Templates: the GitCode YAML template library + its apply path (wired
	// here where the shared services already exist). nil-safe handlers —
	// templates stay unavailable when the wiring is skipped.
	if s.templates != nil {
		h.Templates = s.templates
		h.TemplateApply = s.templateApply
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("verbose") != "" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status": "ok",
				"home":   paths.Home(),
				"db":     paths.DB(),
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	// 一行命令接入：/bootstrap.sh 输出一段可直接 `curl … | sh` 的脚本，
	// 脚本自己取同目录的 workloop CLI（/download/workloop）→ 后台常驻
	// `connect`。这样新机器不用先装 CLI，也不用记 daemon 地址和口令。
	// 只在本机/内网场景默认开（非 loopback 监听时由 authMiddleware 统一把关）。
	bootstrapServer := func(r *http.Request) string {
		if v := r.URL.Query().Get("server"); v != "" {
			return v
		}
		// A wildcard listen address names no reachable host: the machine
		// running the script would connect to its OWN loopback. Fall back to
		// the address the client actually used (Host header), and only then
		// to loopback. A concrete listen address always wins — behind a
		// reverse proxy the Host header is the proxy, not the daemon.
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return "http://" + addr
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		switch host {
		case "", "0.0.0.0", "::":
			if h := r.Host; h != "" {
				return scheme + "://" + h
			}
			host = "127.0.0.1"
		}
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	mux.HandleFunc("GET /bootstrap.sh", func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if v, err := service.NewSettingsService(s.st).Get(r.Context(), "platform.worker_token"); err == nil {
			token = v
		}
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, service.BootstrapScript(bootstrapServer(r), token))
	})
	mux.HandleFunc("GET /download/workloop", func(w http.ResponseWriter, r *http.Request) {
		path, err := service.LocalCLIBinary()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="workloop"`)
		http.ServeFile(w, r, path)
	})

	// Logs API: the Web logs panel's history (time/level filtered) and the
	// runtime level knob (persisted — the daemon restores it at startup).
	mux.HandleFunc("GET /logs", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var after, before *time.Time
		if v := q.Get("after"); v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				after = &t
			}
		}
		if v := q.Get("before"); v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				before = &t
			}
		}
		limit := 500
		if v := q.Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
			}
		}
		minLevel := logging.ParseLevel(q.Get("level"))
		lines, err := logging.ReadLogs(logging.DefaultPath(), after, before, limit, minLevel)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"level": logging.GetLevel().String(), "lines": lines})
	})
	mux.HandleFunc("GET /logs/level", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"level": logging.GetLevel().String()})
	})
	mux.HandleFunc("PUT /logs/level", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Level string `json:"level"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lv := logging.ParseLevel(body.Level)
		if lv.String() != body.Level {
			http.Error(w, "level must be debug, info, warn, or error", http.StatusBadRequest)
			return
		}
		logging.SetLevel(lv)
		if err := settingsSvc.Set(context.Background(), "logging.level", lv.String()); err != nil {
			logging.Errorf("server: persist log level: %v", err)
		}
		logging.Infof("logging: level set to %s (Web)", lv)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"level": lv.String()})
	})
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		ws.ServeWS(s.hub, w, r)
	})
	// The workloop CLI's link (CLI 分支 Phase 1): a JSON-RPC 2.0 over
	// WebSocket connection carrying machine registration, heartbeats, and
	// probe reports (run dispatch/config push land in later phases).
	// /connect auth is handled by authMiddleware on non-loopback (the machine
	// connect CLI passes ?token=worker_token). On loopback authMiddleware is
	// not installed — no check needed.
	connectUpgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true }, // single-user local
	}
	mux.HandleFunc("GET /connect", func(w http.ResponseWriter, r *http.Request) {
		// /connect auth is handled by authMiddleware on non-loopback (the
		// machine connect CLI passes ?token=worker_token, connect.go:431).
		// On loopback authMiddleware is not installed — no check needed.
		// No internal check here (was redundant + fail-open).
		conn, err := connectUpgrader.Upgrade(w, r, nil)
		if err != nil {
			logging.Infof("connect: upgrade: %v", err)
			return
		}
		// Handlers-first init: construct the peer UNSERVED, register every
		// handler, then StartReadLoop — with the reader live from the start
		// a machine's first register frame could race handler registration
		// and be answered "method not found" (live flake under load).
		peer := link.NewPeerUnserved(conn)
		// Link-level diagnostics (connection died, write timeout, handler
		// panic, unknown method, dropped notification errors) were computed
		// inside the peer and thrown away. Route them into the daemon log:
		// on a machine link this is the ONLY record of WHY the link died.
		peer.SetLogger(logging.Infof)
		// The peer binds to its machine on register; on link death the
		// daemon drops it (dispatches then fail-fast with "machine offline").
		// The registered id is written by the register handler and read by
		// the report handlers (both run on link goroutines) — atomic, never
		// a plain variable. Unregister passes the PEER too: a stale dying
		// connection must not evict the machine's live replacement.
		var registeredMachineID atomic.Value // string
		machineID := func() string {
			v, _ := registeredMachineID.Load().(string)
			return v
		}
		defer func() {
			if id := machineID(); id != "" {
				// Before this the eviction was silent: the machine simply
				// stopped being reachable with nothing in the log tying the
				// two together.
				logging.Infof("connect: machine %s link handler exiting — evicting its peer", id)
				s.d.UnregisterMachinePeer(id, peer)
			}
		}()
		peer.Handle(link.MethodMachineRegister, func(ctx context.Context, params json.RawMessage) (any, *link.RPCError) {
			var p link.RegisterParams
			if err := json.Unmarshal(params, &p); err != nil || p.MachineID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "machine_id is required"}
			}
			if err := machineSvc.Register(ctx, service.Machine{ID: p.MachineID, Name: p.Name, Hostname: p.Hostname, Version: p.Version}, service.MarshalProbedCLIs(p.CLIs)); err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			// Phase 2: each probed CLI becomes an executable runtime row
			// owned by this machine — runs on it dispatch over the link.
			// The reconcile also marks CLIs gone from the probe absent.
			if err := machineSvc.ReconcileProbeRuntimes(ctx, p.MachineID, p.Name, p.CLIs); err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			seedStewardIfCLI(ctx, p.Name, p.CLIs)
			// Bind the live peer: dispatched runs for this machine's
			// runtimes flow over THIS link.
			s.d.RegisterMachinePeer(p.MachineID, peer)
			registeredMachineID.Store(p.MachineID)
			// Full skills sync (Phase 4): offline edits land on reconnect.
			go s.d.PushMachineSkills(context.Background(), p.MachineID)
			if p.Version != "" && p.Version != daemon.DaemonVersion {
				logging.Infof("connect: machine %s CLI version %s differs from daemon %s — protocol drift possible", p.MachineID, p.Version, daemon.DaemonVersion)
			}
			logging.Infof("connect: machine %q (%s) registered, %d agent CLI(s) probed", p.Name, p.Hostname, len(p.CLIs))
			return link.RegisterResult{OK: true, ServerVersion: daemon.DaemonVersion}, nil
		})
		peer.Handle(link.MethodChatFrame, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			var p link.ChatFrameParams
			_ = json.Unmarshal(raw, &p)
			s.d.MachineChatFrame(p)
			return nil, nil // notification — no reply
		})
		peer.Handle(link.MethodChatClosed, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			var p link.ChatClosedParams
			_ = json.Unmarshal(raw, &p)
			s.d.MachineChatClosed(p)
			return nil, nil // notification — no reply
		})
		peer.Handle(link.MethodRunPoll, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id := machineID()
			if id == "" {
				return nil, &link.RPCError{Code: link.CodeForbidden, Message: "register first"}
			}
			// The machine's identity is the CONNECTION's registered id —
			// a self-reported machine_id in the params must not steal
			// another machine's dispatch. ctx carries the connection's
			// lifetime: a dropped link cancels the hold (no leaked waiters).
			return s.d.DequeueMachineDispatchWait(ctx, id), nil
		})
		peer.Handle(link.MethodRunClaimed, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			var p link.RunClaimedParams
			if err := json.Unmarshal(raw, &p); err != nil || p.RunID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "run_id is required"}
			}
			id := machineID()
			if id == "" {
				return nil, &link.RPCError{Code: link.CodeForbidden, Message: "register first"}
			}
			return nil, s.d.IngestRunClaimed(ctx, id, p)
		})
		peer.Handle(link.MethodRunEventBatch, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			var p link.RunEventBatchParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "invalid event batch"}
			}
			id := machineID()
			if id == "" {
				return nil, &link.RPCError{Code: link.CodeForbidden, Message: "register first"}
			}
			return nil, s.d.IngestRunEvents(ctx, id, p)
		})
		peer.Handle(link.MethodRunFinished, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			var p link.RunFinishedParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "invalid finish report"}
			}
			id := machineID()
			if id == "" {
				return nil, &link.RPCError{Code: link.CodeForbidden, Message: "register first"}
			}
			return nil, s.d.IngestRunFinished(ctx, id, p)
		})
		peer.Handle(link.MethodMachineHeartbeat, func(ctx context.Context, params json.RawMessage) (any, *link.RPCError) {
			var p link.HeartbeatParams
			if err := json.Unmarshal(params, &p); err != nil || p.MachineID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "machine_id is required"}
			}
			if err := machineSvc.Heartbeat(ctx, p.MachineID); err != nil {
				// machine.heartbeat is a NOTIFICATION: the error reply has no
				// waiter and is discarded by the peer, so an unrecorded
				// heartbeat used to be invisible on BOTH ends right up to the
				// moment the stale sweep flipped the machine offline.
				// Throttled: heartbeats arrive every 5s, and an append-only log
				// must not gain ~720 identical lines/hour per machine.
				noteHeartbeatFailure(p.MachineID, err)
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			noteHeartbeatRecorded(p.MachineID)
			return nil, nil // notification — no reply
		})
		peer.Handle(link.MethodMachineOffline, func(ctx context.Context, params json.RawMessage) (any, *link.RPCError) {
			var p link.HeartbeatParams // reuse: {machine_id} same shape as heartbeat
			if err := json.Unmarshal(params, &p); err != nil || p.MachineID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "machine_id is required"}
			}
			// The notification arrives just before the CLI closes the
			// WebSocket — the peer's ctx (passed in as ctx) is cancelled
			// the instant the read loop sees the close frame, racing the
			// DB write. Use a detached context so MarkOffline completes
			// even as the connection tears down.
			flipped, err := machineSvc.MarkOffline(context.Background(), p.MachineID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			if flipped {
				s.bus.Publish(context.Background(), events.Event{Topic: "machine:offline", Payload: map[string]string{"machine_id": p.MachineID}})
			}
			logging.Infof("connect: machine %s marked offline (graceful shutdown)", p.MachineID)
			return nil, nil // notification — no reply
		})
		peer.Handle(link.MethodMachineProbeUpdate, func(ctx context.Context, params json.RawMessage) (any, *link.RPCError) {
			var p link.ProbeUpdateParams
			if err := json.Unmarshal(params, &p); err != nil || p.MachineID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "machine_id is required"}
			}
			if err := machineSvc.UpdateProbe(ctx, p.MachineID, service.MarshalProbedCLIs(p.CLIs)); err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			var machineName string
			if err := s.st.DB().QueryRowContext(ctx, `SELECT name FROM machine WHERE id=?`, p.MachineID).Scan(&machineName); err == nil {
				seedStewardIfCLI(ctx, machineName, p.CLIs)
			}
			logging.Infof("connect: machine %s probe update: %d agent CLI(s)", p.MachineID, len(p.CLIs))
			return link.RegisterResult{OK: true}, nil
		})
		// Every handler is registered — start consuming frames now.
		peer.StartReadLoop()
		// The close reason is the single most valuable fact when the machine
		// dies unexpectedly, and it was being discarded here.
		if err := peer.Wait(); err != nil {
			if id := machineID(); id != "" {
				logging.Warnf("connect: machine %s link closed: %v", id, err)
			} else {
				logging.Warnf("connect: unregistered machine link closed: %v", err)
			}
		}
	})
	// Chat keepalive: the ACP relay has no inherent traffic during an agent's
	// turn (all chats are pure pass-through — 决策7-5). A reverse proxy's
	// idle timeout (nginx 300s default)
	// drops the silently idle WebSocket, surfacing as 1006 abnormal closure on
	// both ends. The ping/pong pair mirrors /ws's ws/client.go: a 30s server
	// ping refreshes the proxy's idle timer; the browser's native WebSocket
	// auto-replies pong, which refreshes our read deadline. WriteControl is
	// gorilla-safe to call concurrently with the pump goroutine's WriteMessage
	// (doc.go: "The Close and WriteControl methods can be called concurrently
	// with all other methods").
	const (
		chatWriteWait  = 10 * time.Second
		chatPongWait   = 90 * time.Second
		chatPingPeriod = 30 * time.Second // well under the 300s infra timeout
	)

	// The agent chat (Phase 6): a WebSocket upgrade for web ACP clients —
	// the daemon opens a machine-side chat channel and relays ACP frames
	// UNPARSED in both directions. The agent id comes from the PATH; the
	// frames carry no platform metadata.
	mux.HandleFunc("GET /agents/{id}/acp", func(w http.ResponseWriter, r *http.Request) {
		agentID := r.PathValue("id")
		conn, err := connectUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		// A hijacked conn is NOT closed by net/http when the handler returns:
		// every exit path must close it or the browser is left with a
		// half-open socket (no close frame, no FIN — it just spins forever).
		defer conn.Close()
		// Keepalive: set up BEFORE OpenChatForAgent — the CLI spawn can take
		// seconds, and an idle socket during spawn is the same timeout risk.
		_ = conn.SetReadDeadline(time.Now().Add(chatPongWait))
		conn.SetPongHandler(func(string) error {
			_ = conn.SetReadDeadline(time.Now().Add(chatPongWait))
			return nil
		})
		pingDone := make(chan struct{})
		go func() {
			ticker := time.NewTicker(chatPingPeriod)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(chatWriteWait)); err != nil {
						return
					}
				case <-pingDone:
					return
				}
			}
		}()
		defer close(pingDone)
		chatID, err := s.d.OpenChatForAgent(r.Context(), agentID, r.URL.Query().Get("conversation_id"))
		if err != nil {
			// The machine is offline or the agent is unknown — the ACP
			// handshake never started (no pending JSON-RPC request to reject).
			// Still send a REAL close frame: conn.Close() alone is just a TCP
			// FIN, so the browser reports 1005/1006 with no reason and the UI
			// cannot tell "machine offline" from "proxy dropped us".
			logging.Infof("chat: agent %s: %v", agentID, err)
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseInternalServerErr, chatCloseReason("chat open failed: ", err)),
				time.Now().Add(chatWriteWait))
			return
		}
		// gorilla permits ONE concurrent writer: the sink pump and this
		// handler's read loop both write messages (frames vs. the JSON-RPC
		// error reply), so every WriteMessage goes through one mutex.
		// (WriteControl — ping and close frames — is safe concurrently by
		// the library's contract and stays outside it.)
		var chatWriteMu sync.Mutex
		entry := s.d.BindChatSink(chatID,
			func(b []byte) error {
				chatWriteMu.Lock()
				defer chatWriteMu.Unlock()
				return conn.WriteMessage(websocket.TextMessage, b)
			},
			func(reason string) {
				// The machine side ended the chat (CLI exited) or the machine
				// link dropped. Send a real 1011 close frame with a reason the
				// browser UI can show — conn.Close() alone is a bare TCP FIN,
				// which surfaces as an unexplained 1005/1006.
				if reason == "" {
					reason = "machine closed the chat (CLI exited or machine offline)"
				}
				_ = conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseInternalServerErr, chatCloseReason("", fmt.Errorf("%s", reason))),
					time.Now().Add(chatWriteWait))
				_ = conn.Close()
			})
		if entry == nil {
			// The machine closed the chat between registration and sink
			// binding; the entry was already consumed. Do not enter the read
			// loop without a sink — that leaves the browser socket open with
			// every frame answered "unknown chat".
			logging.Infof("chat: %s closed before the web sink was bound", chatID)
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "chat closed before the web socket was bound"),
				time.Now().Add(chatWriteWait))
			return
		}
		defer s.d.CloseChat(chatID, entry)
		// Web → machine: one ACP frame per text message.
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				// The error names who killed the socket: a close frame
				// (1000/1001) = the browser closed deliberately (panel
				// unmounted); EOF / connection reset = the wire dropped it
				// (the Next dev proxy sits in between); a protocol error =
				// the browser rejected a frame. One line decides the fix.
				logging.Infof("chat: %s web read: %v", chatID, err)
				return
			}
			if err := s.d.ChatWrite(chatID, msg); err != nil {
				// The machine link is dead (e.g. machine disconnected mid-chat).
				// Reply with a standard JSON-RPC error to the web's pending
				// request so its promise rejects with the real cause instead of
				// hanging until the socket closes. Parse the id from the frame
				// the web sent — it is a JSON-RPC request (session/prompt, etc.).
				if id := extractJSONRPCID(msg); id != nil {
					errMsg, _ := json.Marshal(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"error":   map[string]any{"code": -32000, "message": err.Error()},
					})
					chatWriteMu.Lock()
					_ = conn.WriteMessage(websocket.TextMessage, errMsg)
					chatWriteMu.Unlock()
				}
				logging.Infof("chat: %s web→machine: %v", chatID, err)
				// Also send a close frame with the real cause: the JSON-RPC
				// error only settles the pending request, and a handler
				// return without a close frame would leave the browser
				// socket half-open (no FIN, no close) if the write raced a
				// dropped link.
				_ = conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseInternalServerErr, chatCloseReason("chat write failed: ", err)),
					time.Now().Add(chatWriteWait))
				return
			}
		}
	})

	// The agent rpc (CLI 分支 Phase 2): one-shot JSON-RPC over WS — the
	// agent's collaboration commands dial this per invocation, carrying the
	// per-run token in params. The token is the ONLY identity: it resolves
	// to the run's (goal, agent, role), and self-reported ids are ignored.
	mux.HandleFunc("GET /rpc", func(w http.ResponseWriter, r *http.Request) {
		conn, err := connectUpgrader.Upgrade(w, r, nil)
		if err != nil {
			logging.Infof("rpc: upgrade: %v", err)
			return
		}
		// Handlers-first init (see /connect): an agent's one-shot rpc dials
		// and calls immediately, so an already-running reader could dispatch
		// the first frame before its handler exists.
		peer := link.NewPeerUnserved(conn)
		peer.SetLogger(logging.Infof) // see /connect: link deaths were previously invisible
		agentSvc := service.NewAgentService(s.st, s.bus)

		resolve := func(raw json.RawMessage) (*service.RunIdentity, *link.RPCError) {
			var t link.RPCToken
			_ = json.Unmarshal(raw, &t)
			id, err := s.runSvc.ResolveRunToken(r.Context(), t.Token)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeAuthDenied, Message: err.Error()}
			}
			return id, nil
		}

		peer.Handle(link.MethodGoalComment, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			var p link.GoalCommentParams
			if err := json.Unmarshal(raw, &p); err != nil || strings.TrimSpace(p.Text) == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "text is required"}
			}
			c, err := s.commentSvc.Create(ctx, service.Comment{
				GoalID: id.GoalID, AuthorType: "agent", AuthorID: id.AgentID,
				Content: p.Text, ParentID: p.ParentID, RunID: id.RunID,
				AskHuman: p.AskHuman,
			})
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return map[string]any{"id": c.ID}, nil
		})

		peer.Handle(link.MethodGoalComments, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			var p link.GoalCommentsParams
			_ = json.Unmarshal(raw, &p)
			if p.Limit <= 0 {
				p.Limit = 50
			}
			out, err := s.commentSvc.ListAfter(ctx, id.GoalID, p.After, p.Limit)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return out, nil
		})

		// goal.assign — the agent handoff path. The HTTP /goals/{id}/assign
		// surface carries no agent identity (single-user, the human's action),
		// so an agent's `goal assign` via HTTP arrived with actor="" → defaulted
		// to "human" → the service-layer owner check (决策 5-6) was skipped and
		// ANY agent could grab ANY goal. Over /rpc the run token resolves the
		// actor, and Assign enforces "only the current owner can hand off".
		peer.Handle(link.MethodGoalAssign, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			var p link.GoalAssignParams
			if err := json.Unmarshal(raw, &p); err != nil || p.AssigneeType == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "assignee_type is required"}
			}
			if p.AssigneeType != "human" && p.AssigneeID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "assignee_id is required for agent/squad"}
			}
			out, err := s.goalSvc.Assign(ctx, id.GoalID, p.AssigneeType, p.AssigneeID, p.HandoffNote, "agent", id.AgentID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return out, nil
		})

		// goal.authorize (F1/F3): the owner run parks the goal at a
		// human-authorization gate with a human-readable statement of what
		// approval means ("继续执行下一步"). The run token identifies the
		// owner run — a non-owner agent cannot park someone else's goal.
		peer.Handle(link.MethodGoalAuthorize, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			var p link.GoalAuthorizeParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "invalid params"}
			}
			out, err := s.goalSvc.RequestAuthorization(ctx, id.GoalID, id.AgentID, id.RunID, p.Statement)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return out, nil
		})

		peer.Handle(link.MethodGoalList, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			all, err := s.goalSvc.List(ctx)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return all, nil
		})

		peer.Handle(link.MethodAgentList, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			all, err := agentSvc.List(ctx)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return all, nil
		})

		peer.Handle(link.MethodSquadList, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			all, err := s.squadSvc.List(ctx)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return all, nil
		})

		peer.Handle(link.MethodSubGoalList, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			all, err := s.goalSvc.ListSubGoals(ctx, id.GoalID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return all, nil
		})

		peer.Handle(link.MethodSubGoalCreate, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			var p link.SubGoalCreateParams
			if err := json.Unmarshal(raw, &p); err != nil || p.Title == "" || p.AssigneeID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "title and assignee_id are required"}
			}
			sg, err := s.goalSvc.CreateSubGoal(ctx, id.GoalID, p.Title, p.Description, p.AssigneeID, p.VerifierID, p.DependsOn, "agent", id.AgentID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return sg, nil
		})

		peer.Handle(link.MethodSubGoalCancel, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			var p link.SubGoalCancelParams
			if err := json.Unmarshal(raw, &p); err != nil || p.SubGoalID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "sub_goal_id is required"}
			}
			sg, err := s.goalSvc.CancelSubGoal(ctx, p.SubGoalID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return sg, nil
		})

		peer.Handle(link.MethodSubGoalRetry, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			var p link.SubGoalRetryParams
			if err := json.Unmarshal(raw, &p); err != nil || p.SubGoalID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "sub_goal_id is required"}
			}
			sg, err := s.goalSvc.RetrySubGoal(ctx, p.SubGoalID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return sg, nil
		})

		peer.Handle(link.MethodSubGoalVerify, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			var p link.SubGoalVerifyParams
			if err := json.Unmarshal(raw, &p); err != nil || p.SubGoalID == "" || (p.Verdict != "passed" && p.Verdict != "rejected") {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "sub_goal_id and verdict (passed|rejected) are required"}
			}
			// VerifySubGoal enforces that the CALLING run is the verifier run.
			if err := s.goalSvc.VerifySubGoal(ctx, id.RunID, p.Verdict, p.Summary, p.Evidence); err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return map[string]any{"ok": true}, nil
		})

		peer.Handle(link.MethodSubGoalGet, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			var p link.SubGoalGetParams
			if err := json.Unmarshal(raw, &p); err != nil || p.SubGoalID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "sub_goal_id is required"}
			}
			sg, err := s.goalSvc.GetSubGoal(ctx, p.SubGoalID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return sg, nil
		})

		peer.Handle(link.MethodSubGoalVerifications, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			var p link.SubGoalVerificationsParams
			if err := json.Unmarshal(raw, &p); err != nil || p.SubGoalID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "sub_goal_id is required"}
			}
			out, err := s.goalSvc.ListVerificationResults(ctx, p.SubGoalID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return out, nil
		})

		peer.Handle(link.MethodChangeList, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			out, err := s.goalSvc.ListChangeDetails(ctx, id.GoalID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return out, nil
		})

		// env_change.record — the scratch 环境变更 ledger: identity (goal,
		// run, operator) comes from the run token; the request carries only
		// the mutation itself (versions, snapshot ref, manifest hash, result).
		peer.Handle(link.MethodEnvChangeRecord, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			var p link.EnvChangeRecordParams
			if err := json.Unmarshal(raw, &p); err != nil ||
				strings.TrimSpace(p.EnvID) == "" || strings.TrimSpace(p.Status) == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "env_id and status are required"}
			}
			operator := strings.TrimSpace(p.Operator)
			if operator == "" {
				operator = id.AgentID
			}
			out, err := s.goalSvc.RecordEnvChange(ctx, service.EnvChangeInput{
				GoalID:         id.GoalID,
				RunID:          id.RunID,
				NodeKey:        p.NodeKey,
				EnvID:          p.EnvID,
				BeforeVersion:  p.BeforeVersion,
				AfterVersion:   p.AfterVersion,
				SnapshotRef:    p.SnapshotRef,
				ManifestSHA256: p.ManifestSHA256,
				Status:         p.Status,
				Operator:       operator,
				StartedAt:      p.StartedAt,
				FinishedAt:     p.FinishedAt,
				Error:          p.Error,
			})
			if err != nil {
				return nil, envChangeRPCError(err)
			}
			return out, nil
		})

		peer.Handle(link.MethodEnvChangeList, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			out, err := s.goalSvc.ListEnvChanges(ctx, id.GoalID)
			if err != nil {
				return nil, envChangeRPCError(err)
			}
			return out, nil
		})

		peer.Handle(link.MethodChangeIntegrateBegin, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			var p link.ChangeIntegrateBeginParams
			if err := json.Unmarshal(raw, &p); err != nil || p.ChangeID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "change_id is required"}
			}
			ch, err := s.goalSvc.GetChange(ctx, p.ChangeID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			if ch.GoalID != id.GoalID {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "the change does not belong to this goal"}
			}
			if ch.Status == "integrated" {
				return link.ChangeIntegrateResult{OK: true, Status: "integrated", Note: "already integrated"}, nil
			}
			if ch.Status == "conflict" {
				return link.ChangeIntegrateResult{OK: false, Status: "conflict", Note: "the assignee is reworking this change — wait for the new Revision before integrating"}, nil
			}
			if err := s.goalSvc.MarkChangeIntegrating(ctx, ch.ID); err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return link.ChangeIntegrateResult{OK: true, Status: "integrating", HeadRef: ch.HeadRef}, nil
		})

		peer.Handle(link.MethodChangeIntegrateFinish, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			var p link.ChangeIntegrateFinishParams
			if err := json.Unmarshal(raw, &p); err != nil || p.ChangeID == "" {
				return nil, &link.RPCError{Code: link.CodeInvalidParams, Message: "change_id is required"}
			}
			if err := s.goalSvc.MarkChangeIntegrated(ctx, p.ChangeID, p.OK); err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			if p.OK {
				return link.ChangeIntegrateResult{OK: true, Status: "integrated"}, nil
			}
			return link.ChangeIntegrateResult{OK: false, Status: "conflict", Note: "change marked conflicted — the sub-goal assignee has been woken to rework", Output: p.Output}, nil
		})

		peer.Handle(link.MethodGoalWait, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			id, rpcErr := resolve(raw)
			if rpcErr != nil {
				return nil, rpcErr
			}
			states, err := s.goalSvc.WaitChildren(ctx, id.GoalID)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			return states, nil
		})

		peer.Handle(link.MethodGoalStats, func(ctx context.Context, raw json.RawMessage) (any, *link.RPCError) {
			if _, rpcErr := resolve(raw); rpcErr != nil {
				return nil, rpcErr
			}
			all, err := s.goalSvc.List(ctx)
			if err != nil {
				return nil, &link.RPCError{Code: link.CodeInternal, Message: err.Error()}
			}
			counts := map[string]int{}
			for _, g := range all {
				counts[g.Status]++
			}
			return map[string]any{"goal_total": len(all), "goal_by_status": counts}, nil
		})

		peer.StartReadLoop() // every handler registered — consume frames now
		if err := peer.Wait(); err != nil {
			logging.Infof("ws: agent link closed: %v", err)
		}
	})

	// Stale sweep: machines that stopped heartbeating flip offline.
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				ids, err := machineSvc.MarkStale(ctx, time.Now().Add(-90*time.Second))
				if err != nil {
					logging.Infof("connect: machine stale sweep: %v", err)
				} else {
					for _, id := range ids {
						// An aggregate count alone ("1 machine(s) offline")
						// never said WHICH machine or how long it had been
						// silent — both are needed to reconstruct an incident.
						var name, hostname, lastSeen string
						if qerr := s.st.DB().QueryRowContext(ctx,
							`SELECT COALESCE(name,''), COALESCE(hostname,''), COALESCE(last_seen_at,'') FROM machine WHERE id=?`, id).
							Scan(&name, &hostname, &lastSeen); qerr != nil {
							logging.Warnf("connect: machine %s went offline (stale >90s; name lookup failed: %v)", id, qerr)
						} else {
							silent := "unknown"
							if ts, perr := time.Parse(time.RFC3339, lastSeen); perr == nil {
								silent = time.Since(ts).Round(time.Second).String()
							} else if ts, perr := time.Parse("2006-01-02 15:04:05", lastSeen); perr == nil {
								silent = time.Since(ts).Round(time.Second).String()
							}
							logging.Warnf("connect: machine %q (%s, %s) went OFFLINE — last heartbeat %s ago (stale >90s sweep); runs dispatched to it will now fail or stall", name, id, hostname, silent)
						}
						s.bus.Publish(ctx, events.Event{Topic: "machine:offline", Payload: map[string]string{"machine_id": id}})
					}
				}
			}
		}
	}()
	// Human-initiated run stop (决策 4-12): terminates the running run (no
	// attempt consumed, no auto-retry), goal state untouched — recovery is
	// the human's call.
	mux.HandleFunc("POST /goals/{goalID}/runs/{runID}/stop", func(w http.ResponseWriter, r *http.Request) {
		if err := s.d.StopRun(r.PathValue("goalID"), r.PathValue("runID")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// Continue a paused goal (run stopped by the human, goal still active):
	// enqueue a fresh owner run with a pause-resume wake note so the owner
	// picks up its worktree state. No-op for review/terminal/human goals.
	mux.HandleFunc("POST /goals/{goalID}/continue", func(w http.ResponseWriter, r *http.Request) {
		run, err := s.d.ContinueGoal(r.PathValue("goalID"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if run == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(run)
	})
	// The domain git check tests UNSAVED form values (create/edit dialogs),
	// so it carries the config in the body rather than a domain id.
	mux.HandleFunc("POST /domains/test", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			GitURL         string `json:"git_url"`
			DefaultBranch  string `json:"default_branch"`
			GitCredentials string `json:"git_credentials"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.d.TestDomainGit(r.Context(), body.GitURL, body.DefaultBranch, body.GitCredentials))
	})
	h.Mount(mux)

	go s.hub.Run(ctx)

	// Security gate: a non-loopback listen address (0.0.0.0, :47813, a LAN
	// IP) exposes the platform to the network. The single-user no-auth default
	// is ONLY safe on loopback — any other address REQUIRES a worker_token
	// (app_settings platform.worker_token) and every request is gated on it.
	// The token is checked as a query param (?token=…) or Authorization
	// header (Bearer …). The frontend (web/) assumes same-origin deployment
	// (Next.js rewrite / reverse proxy to the daemon) and does NOT pass a
	// token — non-loopback direct browser access requires a proxy that
	// injects the token, or a future frontend change to pass it.
	handler := corsMiddleware(mux)
	if isLoopbackAddr(addr) {
		// No auth on loopback by design; this adds the missing CSRF guard for
		// state-changing browser requests.
		handler = csrfMiddleware(settingsSvc, handler)
	} else {
		want, err := settingsSvc.Get(ctx, "platform.worker_token")
		if err != nil || strings.TrimSpace(want) == "" {
			return fmt.Errorf("refusing to listen on %s without platform.worker_token: a non-loopback address requires authentication (set the token in app_settings or bind to 127.0.0.1)", addr)
		}
		logging.Infof("server: non-loopback listen %s — auth required (worker_token)", addr)
		handler = authMiddleware(settingsSvc, handler)
	}

	srv := &http.Server{Addr: addr, Handler: handler}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()

	logging.Infof("server: listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// extractJSONRPCID parses the "id" field from a JSON-RPC 2.0 request frame.
// Used when ChatWrite fails (machine dead) to reply with a standard error
// response matching the web's pending request id. Returns nil if the frame
// has no id (a notification — no response expected, nothing to reject).
func extractJSONRPCID(frame []byte) json.RawMessage {
	var probe struct {
		ID json.RawMessage `json:"id,omitempty"`
	}
	if err := json.Unmarshal(frame, &probe); err != nil {
		return nil
	}
	if len(probe.ID) == 0 || string(probe.ID) == "null" {
		return nil
	}
	return probe.ID
}

// chatCloseReason builds a WebSocket close reason from a chat failure.
// RFC 6455 caps the reason payload at 123 bytes (the browser exposes it
// verbatim in CloseEvent.reason), so oversize messages are trimmed without
// splitting a UTF-8 sequence.
func chatCloseReason(prefix string, err error) string {
	const limit = 123
	s := prefix + err.Error()
	if len(s) <= limit {
		return s
	}
	for len(s) > limit || !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// corsMiddleware allows the Next.js dev server to call the API and WS
// endpoint cross-origin. Single-user local use; no credentialed requests, so
// the allow-list is just the two loopback spellings of the web port (47814)
// plus 3000, which older bookmarks/scripts still point at.
// The Web UI normally talks to Next, which proxies /backend/* same-origin, so
// CORS is only needed when a browser hits the daemon directly (dev server on a
// non-default port, custom WEB_PORT, a reverse proxy preview). Allow any
// loopback origin rather than pinning ports: the daemon binds 127.0.0.1 by
// default and refuses to start on a public interface without auth, so
// reflecting a localhost Origin adds no exposure beyond the local machine.
func localDevOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); localDevOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// csrfMiddleware rejects state-changing requests whose browser Origin is a
// different site. The loopback-only default has no auth token, so without this
// a hostile page could submit a simple cross-origin POST to 127.0.0.1 (the
// response is unreadable to the attacker, but the side effect still happens —
// e.g. spawning a model probe via /runtimes/{id}/models/refresh). Non-loopback
// listens are token-gated and do not install this middleware.
//
// Three cases pass: no Origin at all (curl, the connect CLI), a loopback
// origin (local dev server), and an origin that sameOriginRequest recognizes —
// which now also covers a TLS-terminating reverse proxy in front of the daemon
// (Caddy in front of 127.0.0.1:17450, the DevSpace workspace gateway, …) via
// X-Forwarded-Proto/Host. Origins that are none of those must be listed on the
// allowlist (platform.allowed_origins, or WORKLOOP_ALLOWED_ORIGINS at
// deployment time) — see newCSRFAllowlist. Rejections are logged at warn level:
// the failure is otherwise invisible in the daemon log and only surfaces as a
// broken button in the UI.
func csrfMiddleware(settings *service.SettingsService, next http.Handler) http.Handler {
	allow := newCSRFAllowlist(settings)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin == "" || localDevOrigin(origin) || sameOriginRequest(origin, r) || allow.allows(r.Context(), origin) {
			next.ServeHTTP(w, r)
			return
		}
		scheme, host := effectiveOrigin(r)
		logging.Warnf("server: csrf rejected %s %s: origin %q is neither %s://%s nor allowlisted (platform.allowed_origins / WORKLOOP_ALLOWED_ORIGINS)",
			r.Method, r.URL.Path, origin, scheme, host)
		http.Error(w, "cross-origin request rejected (add this origin to WORKLOOP_ALLOWED_ORIGINS or the platform.allowed_origins setting)", http.StatusForbidden)
	})
}

// sameOriginRequest reports whether origin (scheme://host[:port]) targets the
// scheme and host the request arrived on. effectiveOrigin resolves the latter
// through X-Forwarded-Proto/Host for loopback peers, so a reverse-proxied UI
// still counts as same-origin even though the daemon itself only speaks http.
func sameOriginRequest(origin string, r *http.Request) bool {
	oscheme, ohost, oport, ok := splitOrigin(origin)
	if !ok {
		return false
	}
	scheme, host := effectiveOrigin(r)
	rscheme, rhost, rport, ok := splitOrigin(scheme + "://" + host)
	if !ok {
		return false
	}
	// splitOrigin normalizes :443/:80 and lowercases, so
	// "https://a.example" and "https://a.example:443" compare equal.
	return oscheme == rscheme && ohost == rhost && oport == rport
}

// isLoopbackAddr reports whether the listen address binds to a loopback
// interface only (127.0.0.1, localhost, ::1). A bare ":port" (all
// interfaces), "0.0.0.0:port", or a LAN IP all return false — those expose
// the platform to the network and require authentication.
func isLoopbackAddr(addr string) bool {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	if host == "" {
		return false // ":port" → all interfaces
	}
	host = strings.ToLower(strings.TrimSpace(host))
	switch host {
	case "localhost", "127.0.0.1", "::1", "0:0:0:0:0:0:0:1":
		return true
	}
	// 127.x.x.x range
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// authMiddleware gates browser/HTTP requests on a shared secret
// (worker_token, read from app_settings on EVERY request — so rotation
// takes effect immediately). The token is accepted as a query parameter
// (?token=…) or an Authorization header (Bearer …). fail-closed: DB error
// or empty token → reject (not fall open).
//
// /rpc is EXEMPT: it is the agent/link channel with its own application-layer
// auth (per-run token in JSON-RPC params via ResolveRunToken). The executor
// env injects WORKLOOP_SERVER_URL but not worker_token — agent CLI's rpcCall
// dials /rpc with no HTTP-layer token. /connect is NOT exempt: the machine
// connect CLI passes ?token=worker_token explicitly (connect.go:431).
func authMiddleware(settingsSvc *service.SettingsService, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Agent RPC channel: auth at the application layer, not here.
		if r.URL.Path == "/rpc" {
			next.ServeHTTP(w, r)
			return
		}
		// CORS preflight: browsers send OPTIONS without token (preflight
		// cannot carry custom headers/query). Let corsMiddleware handle it.
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		want, err := settingsSvc.Get(r.Context(), "platform.worker_token")
		if err != nil {
			// DB故障时 fail-closed：拒绝请求，不降级为无认证。
			http.Error(w, "auth unavailable", http.StatusServiceUnavailable)
			return
		}
		if want == "" {
			// Token was removed at runtime — fail-closed (the startup guard
			// refused to listen without a token on non-loopback; clearing it
			// at runtime must not open the door).
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		got := r.URL.Query().Get("token")
		if got == "" {
			if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
				got = strings.TrimPrefix(h, "Bearer ")
			}
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		// Chat tokens are signed with the worker token but limited to the
		// platform surface the `workloop` CLI exposes. This lets remote chat
		// agents query/operate the control plane without handing them the
		// full worker credential.
		if claims, err := authscope.Verify(want, got, time.Now()); err == nil {
			if authscope.Allows(claims.Scope, claims.AgentID, r.Method, r.URL.Path) {
				next.ServeHTTP(w, r.WithContext(authscope.WithClaims(r.Context(), claims)))
				return
			}
			http.Error(w, "forbidden: chat token is not allowed to access this route", http.StatusForbidden)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// envChangeRPCError maps a service validation error to the RPC invalid-params
// code so an agent sees "your input is wrong" instead of "the server broke".
// Everything else stays internal (the caller cannot act on it).
func envChangeRPCError(err error) *link.RPCError {
	code := link.CodeInternal
	if errors.Is(err, service.ErrValidation) {
		code = link.CodeInvalidParams
	}
	return &link.RPCError{Code: code, Message: err.Error()}
}

// evalRuntime assembles the executor/judge pair the eval execution endpoints
// need. Today only the executor has a real implementation (live probes via the
// goal pipeline); the judge has no provider wired yet, so execution endpoints
// answer 409 with the missing half named rather than running a round whose
// qualitative points would silently be "unknown".
func evalRuntime(s *Server) *service.EvalRuntime {
	if s.evalSvc == nil {
		return nil
	}
	var ex service.CaseExecutor
	if s.trainingCfg != nil && s.goalSvc != nil {
		ex = service.NewTrainingExecutor(s.goalSvc, s.st, *s.trainingCfg)
	}
	var judge service.CaseJudge
	if s.judgeCfg != nil && s.goalSvc != nil {
		judge = service.NewAgentJudge(s.goalSvc, s.st, *s.judgeCfg)
	}
	var proposer *service.AgentProposer
	if s.proposerCfg != nil && s.goalSvc != nil {
		proposer = service.NewAgentProposer(s.goalSvc, s.st, *s.proposerCfg)
	}
	if ex == nil && judge == nil && proposer == nil {
		return nil
	}
	return &service.EvalRuntime{Executor: ex, Judge: judge, Proposer: proposer}
}
