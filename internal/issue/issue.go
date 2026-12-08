// Package issue is the GitHub issue adapter (M4-B): the external-entry half
// of the loop. Open issues in a domain's configured repo become goals
// (poller); the agent replies to issues through the platform (CreateComment,
// driven by workloop-cli); a delivered goal closes its issue (closer).
//
// The adapter is a pure platform action: the agent never touches the GitHub
// token or the API — it produces structured side effects via workloop-cli,
// the platform executes them (triangle separation).
package issue

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Sinkear/workloop/internal/logging"
	"github.com/Sinkear/workloop/internal/service"
	"github.com/Sinkear/workloop/internal/store"
)

// Issue is one GitHub issue (API shape, minimal).
type Issue struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	// PullRequest is non-nil for PRs — the issues API returns them too and
	// they must be skipped (a PR is not a work request).
	PullRequest any `json:"pull_request"`
}

// Pull is one pull request (API shape, minimal). The head/target-branch
// context lets a PR goal's run fetch the source branch and review the actual
// diff — the platform never downloads the diff itself.
type Pull struct {
	Number       int    `json:"number"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	HTMLURL      string `json:"html_url"`
	Author       string `json:"author"`
	SourceBranch string `json:"source_branch"`
	TargetBranch string `json:"target_branch"`
	HeadSHA      string `json:"head_sha"`
}

// Comment is one issue comment (API shape, minimal).
type Comment struct {
	ID   int    `json:"id"`
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	CreatedAt time.Time `json:"created_at"`
}

// Client talks to the GitHub REST API with a repo-scoped token (the domain's
// git_credentials). The HTTP client and base URL are injectable for tests.
type Client struct {
	token   string
	http    *http.Client
	baseURL string
}

func NewClient(token string) *Client {
	return &Client{token: token, http: &http.Client{Timeout: 30 * time.Second}, baseURL: "https://api.github.com"}
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("github %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// ListOpenIssues returns the repo's open issues (PRs excluded).
func (c *Client) ListOpenIssues(ctx context.Context, repo string) ([]Issue, error) {
	var issues []Issue
	err := c.do(ctx, http.MethodGet, "/repos/"+repo+"/issues?state=open&per_page=100", nil, &issues)
	if err != nil {
		return nil, err
	}
	out := []Issue{}
	for _, i := range issues {
		if i.PullRequest == nil {
			out = append(out, i)
		}
	}
	return out, nil
}

// ListComments returns the issue's comments (newest last).
func (c *Client) ListComments(ctx context.Context, repo string, number int) ([]Comment, error) {
	var out []Comment
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=100", repo, number), nil, &out)
	return out, err
}

// CreateComment posts a comment on the issue.
func (c *Client) CreateComment(ctx context.Context, repo string, number int, body string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", repo, number),
		map[string]string{"body": body}, nil)
}

// CloseIssue closes the issue.
func (c *Client) CloseIssue(ctx context.Context, repo string, number int) error {
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/issues/%d", repo, number),
		map[string]string{"state": "closed"}, nil)
}

// CommitURL is the GitHub commit link.
func (c *Client) CommitURL(repo, sha string) string {
	return "https://github.com/" + repo + "/commit/" + sha
}

// ── Pull-request surface (PR pull) ──

// gitHubPull is the GitHub PR wire shape (minimal): number is an int, head
// carries the source branch + SHA, base the target branch.
type gitHubPull struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	User    struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// ListOpenPulls returns the repo's open pull requests. GitHub keeps PRs in
// their own /pulls collection (they ALSO appear in the issues list — which
// ListOpenIssues filters out — so the two never double-track one object).
func (c *Client) ListOpenPulls(ctx context.Context, repo string) ([]Pull, error) {
	var raw []gitHubPull
	if err := c.do(ctx, http.MethodGet, "/repos/"+repo+"/pulls?state=open&per_page=100", nil, &raw); err != nil {
		return nil, err
	}
	out := []Pull{}
	for _, pr := range raw {
		out = append(out, Pull{
			Number: pr.Number, Title: pr.Title, Body: pr.Body, HTMLURL: pr.HTMLURL,
			Author: pr.User.Login, SourceBranch: pr.Head.Ref, TargetBranch: pr.Base.Ref,
			HeadSHA: pr.Head.SHA,
		})
	}
	return out, nil
}

// ListPullComments returns the PR's comments. GitHub serves PR dialogue
// through the SAME issues-comments endpoint (a PR is an issue with a diff
// attached) — forward to the issue method.
func (c *Client) ListPullComments(ctx context.Context, repo string, number int) ([]Comment, error) {
	return c.ListComments(ctx, repo, number)
}

// CreatePullComment posts a comment on the PR (the issues-comments endpoint).
func (c *Client) CreatePullComment(ctx context.Context, repo string, number int, body string) error {
	return c.CreateComment(ctx, repo, number, body)
}

// CreatePull opens a pull request against the repo (the skill sync PR
// submission path). GitHub returns 201 with html_url + number.
func (c *Client) CreatePull(ctx context.Context, repo, title, head, base, body string) (string, int, error) {
	payload := map[string]any{"title": title, "head": head, "base": base, "body": body}
	var out struct {
		HTMLURL string `json:"html_url"`
		Number  int    `json:"number"`
	}
	if err := c.do(ctx, http.MethodPost, "/repos/"+repo+"/pulls", payload, &out); err != nil {
		return "", 0, err
	}
	return out.HTMLURL, out.Number, nil
}

// CheckPushPermission reports the token identity (GET /user) and whether it
// can push to the repo — permissions.push or permissions.admin. The identity
// is returned even when the repo lookup fails, so a 403 can name the user.
func (c *Client) CheckPushPermission(ctx context.Context, repo string) (string, bool, error) {
	var user struct {
		Login string `json:"login"`
	}
	if err := c.do(ctx, http.MethodGet, "/user", nil, &user); err != nil {
		return "", false, err
	}
	var r struct {
		Permissions struct {
			Push  bool `json:"push"`
			Admin bool `json:"admin"`
		} `json:"permissions"`
	}
	if err := c.do(ctx, http.MethodGet, "/repos/"+repo, nil, &r); err != nil {
		return user.Login, false, err
	}
	return user.Login, r.Permissions.Push || r.Permissions.Admin, nil
}

// ── Poller: open issues → goals ──

// Poller turns a domain's open issues into goals (one goal per issue,
// idempotent via the unique source_ref). The poll is the trigger of the M4-B
// loop — no public webhook needed on a single-user machine.
type Poller struct {
	st      *store.Store
	goalSvc *service.GoalService
	runSvc  *service.RunService
	// newProvider is injectable for tests.
	newProvider func(provider, token string) (Provider, error)
}

func NewPoller(st *store.Store, goalSvc *service.GoalService, runSvc *service.RunService) *Poller {
	return &Poller{st: st, goalSvc: goalSvc, runSvc: runSvc, newProvider: NewProvider}
}

// trackedDomain is one polling candidate row (Poll's domain query): the
// issue handler and the PR handler ride the same repo/provider — only the
// assignee differs (” = that side doesn't poll).
type trackedDomain struct {
	id, provider, repo, assignee, assigneeType, token, pullAssignee, pullAssigneeType string
}

// Poll scans every tracking domain once. Returns how many goals were created.
func (p *Poller) Poll(ctx context.Context) (int, error) {
	rows, err := p.st.DB().QueryContext(ctx,
		`SELECT id, issue_provider, issue_repo, issue_assignee, issue_assignee_type, git_credentials, COALESCE(pull_assignee,''), COALESCE(pull_assignee_type,'') FROM domain
		 WHERE issue_repo != '' AND git_credentials != '' AND (issue_assignee != '' OR COALESCE(pull_assignee,'') != '')
		   AND NOT EXISTS (SELECT 1 FROM connection c WHERE c.project_id = domain.id)`)
	if err != nil {
		return 0, err
	}
	var doms []trackedDomain
	for rows.Next() {
		var d trackedDomain
		if err := rows.Scan(&d.id, &d.provider, &d.repo, &d.assignee, &d.assigneeType, &d.token, &d.pullAssignee, &d.pullAssigneeType); err != nil {
			rows.Close()
			return 0, err
		}
		if d.assigneeType == "" {
			d.assigneeType = "agent"
		}
		if d.pullAssigneeType == "" {
			d.pullAssigneeType = "agent"
		}
		doms = append(doms, d)
	}
	rows.Close()

	created := 0
	for _, d := range doms {
		n, err := p.pollDomain(ctx, d)
		created += n
		if err != nil {
			return created, err
		}
	}
	// Connections poll independently of the domain's legacy assignees: each
	// connection carries its own squad + event subscription (contract §4).
	// Goals are deduped per (source_ref, connection_id), so two connections
	// watching the same repo each own one goal per issue/PR.
	conns, err := p.trackedConnections(ctx)
	if err != nil {
		return created, err
	}
	for _, c := range conns {
		n, err := p.pollConnection(ctx, c)
		created += n
		if err != nil {
			return created, err
		}
	}
	return created, nil
}

func (p *Poller) pollDomain(ctx context.Context, d trackedDomain) (int, error) {
	created := 0
	if d.assignee != "" {
		n, err := p.pollDomainIssues(ctx, d)
		created += n
		if err != nil {
			return created, err
		}
	}
	if d.pullAssignee != "" {
		n, err := p.pollDomainPulls(ctx, d)
		created += n
		if err != nil {
			return created, err
		}
	}
	return created, nil
}

// pollDomainIssues turns the domain's open issues into goals.
func (p *Poller) pollDomainIssues(ctx context.Context, d trackedDomain) (int, error) {
	client, err := p.newProvider(d.provider, d.token)
	if err != nil {
		return 0, fmt.Errorf("domain %s: %w", d.id, err)
	}
	issues, err := client.ListOpenIssues(ctx, d.repo)
	if err != nil {
		return 0, fmt.Errorf("domain %s: %w", d.id, err)
	}
	created := 0
	for _, iss := range issues {
		ok, err := p.CreateGoalForIssue(ctx, d.id, d.assignee, d.assigneeType, d.provider, d.repo, "", iss)
		if err != nil {
			return created, err
		}
		if ok {
			created++
		}
	}
	return created, nil
}

// pollDomainPulls turns the domain's open pull requests into goals (M4-B PR
// pull) — the pull-request analogue of pollDomainIssues, gated by the
// domain's PR assignee (pull_assignee, ” = the repo's PRs are not tracked).
func (p *Poller) pollDomainPulls(ctx context.Context, d trackedDomain) (int, error) {
	client, err := p.newProvider(d.provider, d.token)
	if err != nil {
		return 0, fmt.Errorf("domain %s: %w", d.id, err)
	}
	pulls, err := client.ListOpenPulls(ctx, d.repo)
	if err != nil {
		return 0, fmt.Errorf("domain %s: %w", d.id, err)
	}
	created := 0
	for _, pr := range pulls {
		ok, err := p.CreateGoalForPull(ctx, d.id, d.pullAssignee, d.pullAssigneeType, d.provider, d.repo, "", pr)
		if err != nil {
			return created, err
		}
		if ok {
			created++
		}
	}
	return created, nil
}

// trackedConnection is one polling candidate from the connection table: the
// token comes from its domain (connections never duplicate credentials), and
// the assignee is always the connection's squad.
type trackedConnection struct {
	id, projectID, squadID, provider, repo, events, secret, token string
}

// trackedConnections loads every connection whose domain has a platform token.
func (p *Poller) trackedConnections(ctx context.Context) ([]trackedConnection, error) {
	rows, err := p.st.DB().QueryContext(ctx,
		`SELECT c.id, c.project_id, c.squad_id, c.provider, c.repo, c.events, c.secret, d.git_credentials
		   FROM connection c JOIN domain d ON d.id = c.project_id
		  WHERE d.git_credentials != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []trackedConnection
	for rows.Next() {
		var c trackedConnection
		if err := rows.Scan(&c.id, &c.projectID, &c.squadID, &c.provider, &c.repo, &c.events, &c.secret, &c.token); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// pollConnection polls the repos of one connection, honouring its events
// subscription (issues / pull_request) and routing goals to its squad.
func (p *Poller) pollConnection(ctx context.Context, c trackedConnection) (int, error) {
	wantIssues := connectionHasEvent(c.events, "issues")
	wantPulls := connectionHasEvent(c.events, "pull_request")
	if !wantIssues && !wantPulls {
		return 0, nil
	}
	client, err := p.newProvider(c.provider, c.token)
	if err != nil {
		return 0, fmt.Errorf("connection %s: %w", c.id, err)
	}
	created := 0
	if wantIssues {
		issues, err := client.ListOpenIssues(ctx, c.repo)
		if err != nil {
			return created, fmt.Errorf("connection %s: %w", c.id, err)
		}
		for _, iss := range issues {
			ok, err := p.CreateGoalForIssue(ctx, c.projectID, c.squadID, "squad", c.provider, c.repo, c.id, iss)
			if err != nil {
				return created, err
			}
			if ok {
				created++
			}
		}
	}
	if wantPulls {
		pulls, err := client.ListOpenPulls(ctx, c.repo)
		if err != nil {
			return created, fmt.Errorf("connection %s: %w", c.id, err)
		}
		for _, pr := range pulls {
			ok, err := p.CreateGoalForPull(ctx, c.projectID, c.squadID, "squad", c.provider, c.repo, c.id, pr)
			if err != nil {
				return created, err
			}
			if ok {
				created++
			}
		}
	}
	return created, nil
}

// connectionHasEvent checks a comma-separated events column.
func connectionHasEvent(events, want string) bool {
	for _, e := range strings.Split(events, ",") {
		if strings.TrimSpace(e) == want {
			return true
		}
	}
	return false
}

// CreateGoalForIssue turns one issue into a goal (idempotent per connection:
// the unique key is (source_ref, connection_id); "" = legacy binding).
// Shared by the poller AND the webhook handler — both triggers
// converge on the same create path, so webhook + poll racing can never
// double-create. Returns whether a goal was created.
func (p *Poller) CreateGoalForIssue(ctx context.Context, projectID, assigneeID, assigneeType, provider, repo, connectionID string, iss Issue) (bool, error) {
	ref := SourceRef(provider, repo, iss.Number)
	var exists int
	if err := p.st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM goal WHERE source_ref=? AND connection_id=?`, ref, connectionID).Scan(&exists); err != nil {
		return false, err
	}
	if exists > 0 {
		return false, nil // already tracked
	}
	// The goal's description carries the issue context; the run prompt
	// additionally injects the live comments (daemon side).
	title := iss.Title
	if title == "" {
		title = fmt.Sprintf("Issue #%d", iss.Number)
	}
	desc := fmt.Sprintf("来自 %s issue #%d：%s\n%s", providerLabel(provider), iss.Number, iss.Title, truncate(iss.Body, 1500))
	_, err := p.goalSvc.Create(ctx, service.Goal{
		Title:         title,
		Description:   desc,
		ProjectID:      projectID,
		AssigneeType:  assigneeType, // agent | squad (domain 配置决定谁处理 issue)
		AssigneeID:    assigneeID,
		Status:        "active",
		CreatedByType: "system",
		CreatedByID:   "issue-poll",
		SourceRef:     ref,
		ConnectionID:  connectionID,
	})
	if err != nil {
		// A unique-(source_ref, connection_id) violation means the webhook and the poll raced
		// and the other side won — that IS the idempotent outcome, not an
		// error (the caller must not surface it as a failed delivery).
		if strings.Contains(err.Error(), "UNIQUE") {
			return false, nil
		}
		return false, fmt.Errorf("create goal for %s: %w", ref, err)
	}
	// P0-2 (决策 6-15②): the active goal's first run is born in Create's
	// transaction — no separate enqueue.
	return true, nil
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// CreateGoalForPull turns one pull request into a goal (M4-B PR pull) — the
// pull-request analogue of CreateGoalForIssue, idempotent per connection on
// (source_ref, connection_id). The PR ref carries a "!" suffix (kind=pull): issue and PR
// numbers are separate sequences on GitCode, so a bare "#" would collide.
// The goal's description carries the PR context INCLUDING the source/target
// branches — the run's prompt section points the agent at them (fetch the
// source branch in the worktree to review the diff).
func (p *Poller) CreateGoalForPull(ctx context.Context, projectID, assigneeID, assigneeType, provider, repo, connectionID string, pr Pull) (bool, error) {
	ref := PullSourceRef(provider, repo, pr.Number)
	var exists int
	if err := p.st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM goal WHERE source_ref=? AND connection_id=?`, ref, connectionID).Scan(&exists); err != nil {
		return false, err
	}
	if exists > 0 {
		return false, nil // already tracked
	}
	title := pullGoalTitle(pr)
	desc := pullGoalDescription(provider, pr)
	_, err := p.goalSvc.Create(ctx, service.Goal{
		Title:         title,
		Description:   desc,
		ProjectID:      projectID,
		AssigneeType:  assigneeType, // agent | squad (域配置决定谁处理 PR)
		AssigneeID:    assigneeID,
		Status:        "active",
		CreatedByType: "system",
		CreatedByID:   "pr-poll",
		SourceRef:     ref,
		ConnectionID:  connectionID,
	})
	if err != nil {
		// A unique-source_ref violation is the idempotent outcome (another
		// poll won the race) — not an error, same as CreateGoalForIssue.
		if strings.Contains(err.Error(), "UNIQUE") {
			return false, nil
		}
		return false, fmt.Errorf("create goal for %s: %w", ref, err)
	}
	return true, nil
}

// pullGoalTitle is the goal title for a PR — the PR's own title, or a
// numbered fallback when the payload carries none.
func pullGoalTitle(pr Pull) string {
	if pr.Title != "" {
		return pr.Title
	}
	return fmt.Sprintf("PR !%d", pr.Number)
}

// pullGoalDescription builds the goal description for a PR — the projection of
// the PR's current state (title/body + branches + head SHA). Shared by the
// create and the update path so an update's fresh description is byte-identical
// to what a create would write: the equality IS the duplicate-delivery check,
// and the head-SHA line is what makes a synchronize push (new head, same body)
// a real change rather than a silent no-op.
func pullGoalDescription(provider string, pr Pull) string {
	desc := fmt.Sprintf("来自 %s PR !%d：%s\n%s", providerLabel(provider), pr.Number, pr.Title, truncate(pr.Body, 1500))
	if pr.SourceBranch != "" || pr.TargetBranch != "" {
		desc += fmt.Sprintf("\n\n分支：%s → %s", pr.SourceBranch, pr.TargetBranch)
	}
	if pr.HeadSHA != "" {
		desc += fmt.Sprintf("\n\n最新提交：%s", shortSHA(pr.HeadSHA))
	}
	return desc
}

// shortSHA is the human-clickable short form of a commit SHA (8 hex chars),
// guarded against short input.
func shortSHA(sha string) string {
	if len(sha) < 8 {
		return sha
	}
	return sha[:8]
}

// descBodyPart is the description minus its title line and head-SHA suffix —
// the body + branch part only, so the update detection can tell a title edit
// (the desc's first line carries the title) from a body/branch edit.
func descBodyPart(desc string) string {
	if i := strings.Index(desc, "\n"); i >= 0 {
		desc = desc[i+1:]
	}
	return stripHeadLine(desc)
}

// pullGoalUpdateComment is the goal-feed comment a PR update appends — the
// audit trail of what changed and the trigger the owner wake carries.
func pullGoalUpdateComment(pr Pull, titleChanged, headChanged, bodyChanged bool) string {
	var changes []string
	if headChanged {
		changes = append(changes, "新提交 "+shortSHA(pr.HeadSHA))
	}
	if bodyChanged {
		changes = append(changes, "描述有修改")
	}
	if titleChanged {
		changes = append(changes, "标题有修改")
	}
	return fmt.Sprintf("PR !%d 已更新（%s）——请重新拉取最新状态后继续。", pr.Number, strings.Join(changes, "，"))
}

// descHeadLine extracts the 最新提交 line's SHA from a goal description (”
// when the description predates the head-SHA line or carries none).
func descHeadLine(desc string) string {
	const marker = "\n\n最新提交："
	if i := strings.LastIndex(desc, marker); i >= 0 {
		return desc[i+len(marker):]
	}
	return ""
}

// stripHeadLine removes the 最新提交 suffix from a goal description, so the
// update detection can tell a push (head line changed) from a description
// edit (head line unchanged) without re-deriving the old payload.
func stripHeadLine(desc string) string {
	if i := strings.LastIndex(desc, "\n\n最新提交："); i >= 0 {
		return desc[:i]
	}
	return desc
}

// webhookCommentID is a fresh feed-comment id (16 random bytes hex — the same
// shape the CommentService's newID writes; the poller holds no CommentService,
// and a system comment needs no mention-dispatch, so the insert is direct SQL).
func webhookCommentID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// UpdateGoalForPull refreshes the goal tracking an UPDATED pull request (the
// webhook's synchronize/edited deliveries): the same PR pushed new commits or
// edited its description. The goal is the PR's persistent tracker — one goal
// per PR (source_ref unique) — so an update NEVER creates a second goal. The
// refresh rewrites the goal's title/description (the projection of the PR's
// current state: body + branches + head SHA) and appends a system comment to
// the goal feed (the audit trail + the update signal the owner wake carries).
// A duplicate delivery (same head AND body — the fresh description is
// byte-identical to the stored one) is a no-op. A goal that does not exist
// yet falls back to CreateGoalForPull (a missed `opened` delivery self-heals
// here). Returns whether the goal was refreshed.
func (p *Poller) UpdateGoalForPull(ctx context.Context, projectID, assigneeID, assigneeType, provider, repo, connectionID string, pr Pull) (bool, error) {
	ref := PullSourceRef(provider, repo, pr.Number)
	var goalID string
	err := p.st.DB().QueryRowContext(ctx,
		`SELECT id FROM goal WHERE source_ref=? AND connection_id=?`, ref, connectionID).Scan(&goalID)
	if errors.Is(err, sql.ErrNoRows) {
		// The goal does not exist (the `opened` webhook was missed): create it
		// with the FRESH state — the update self-heals into a create.
		return p.CreateGoalForPull(ctx, projectID, assigneeID, assigneeType, provider, repo, connectionID, pr)
	}
	if err != nil {
		return false, err
	}
	title := pullGoalTitle(pr)
	fresh := pullGoalDescription(provider, pr)
	// M3: the dedupe+update is check-then-act — serialize it with the same
	// per-goal lock Relaunch takes, so two concurrent deliveries of the same
	// PR (platform retry) cannot both pass the dedupe and double-insert the
	// feed comment. The lock is released BEFORE the wake: wakeGoalOwner's
	// Relaunch takes the same lock (sync.Mutex is not reentrant).
	updated, commentID, status, err := func() (bool, string, string, error) {
		unlock := p.goalSvc.LockGoal(goalID)
		defer unlock()
		// Re-read under the lock: the state may have moved between the first
		// read and the lock (the reconcile, another delivery).
		var existingTitle, existingDesc, status string
		if err := p.st.DB().QueryRowContext(ctx,
			`SELECT title, description, status FROM goal WHERE id=?`, goalID).
			Scan(&existingTitle, &existingDesc, &status); err != nil {
			return false, "", "", err
		}
		if title == existingTitle && fresh == existingDesc {
			return false, "", status, nil // duplicate delivery (same head AND body) — nothing to do
		}
		// What changed, for the feed comment: a moved head SHA is a push, a
		// changed body part is a description/branch edit, a changed title line
		// is a title edit.
		titleChanged := title != existingTitle
		headChanged := pr.HeadSHA != "" && shortSHA(pr.HeadSHA) != descHeadLine(existingDesc)
		bodyChanged := descBodyPart(existingDesc) != descBodyPart(fresh)
		if _, err := p.st.DB().ExecContext(ctx,
			`UPDATE goal SET title=?, description=? WHERE id=?`, title, fresh, goalID); err != nil {
			return false, "", "", fmt.Errorf("refresh goal for %s: %w", ref, err)
		}
		// Append the update to the goal feed (audit trail + the wake trigger).
		// System author: no human-reply routing applies to it.
		commentID, cErr := p.insertSystemComment(ctx, goalID, pullGoalUpdateComment(pr, titleChanged, headChanged, bodyChanged))
		if cErr != nil {
			// The feed row is the audit trail; the goal is already fresh. Log
			// only — never fail the delivery on a feed write.
			logging.Infof("pr-update: feed comment for %s: %v", ref, cErr)
		}
		return true, commentID, status, nil
	}()
	if err != nil {
		return false, err
	}
	if !updated {
		return false, nil
	}
	// Wake the goal's owner (agent assignee or squad leader) so the RUNNING
	// team learns the PR changed — the leader holds the context and decides
	// how to re-route (one message per push, into the leader session). Terminal
	// goals are NOT woken or reopened: a re-run after a push is the human's
	// decision.
	p.wakeGoalOwner(ctx, goalID, assigneeID, assigneeType, commentID, status, ref)
	return true, nil
}

// insertSystemComment appends a platform system comment to the goal feed
// (author_type='system'): the update audit trail + the trigger the owner wake
// carries. Direct SQL — the poller holds no CommentService, and a system
// comment must never trigger the mention dispatch a CommentService.Create
// would run.
func (p *Poller) insertSystemComment(ctx context.Context, goalID, content string) (string, error) {
	id := webhookCommentID()
	var parentID any // NULL — the update is a top-level feed entry, not a reply
	_, err := p.st.DB().ExecContext(ctx,
		`INSERT INTO comment (id, goal_id, author_type, author_id, parent_id, content, created_at, run_id, ask_human)
		 VALUES (?, ?, 'system', 'pr-webhook', ?, ?, ?, '', 0)`,
		id, goalID, parentID, content, time.Now().UTC().Format(time.RFC3339Nano))
	return id, err
}

// wakeGoalOwner re-launches the goal's work on a PR update — in EVERY state
// (the PR-update requirement: a fresh push always re-launches the work, no
// state exempt). active → wake the assignee (agent) or squad leader with the
// update comment as the trigger (the same owner-resume routing a human reply
// uses, coalesced on the pending pair); every other state (backlog, review,
// done, failed, cancelled) → Relaunch: back to active with a fresh owner run
// in one transaction. Best-effort: the update is already recorded; a failed
// wake must not fail the delivery. Human-assigned goals get no run (no agent
// to auto-run) — the update is still recorded.
func (p *Poller) wakeGoalOwner(ctx context.Context, goalID, assigneeID, assigneeType, commentID, status, ref string) {
	if p.runSvc == nil || commentID == "" {
		return
	}
	if status != "active" {
		// Relaunch: the goal is re-runnable from any non-active state — the
		// fresh push supersedes whatever the goal reached (a parked review,
		// a done/cancelled terminal, a backlog item). The pr-webhook update
		// comment is already the reason and the run's trigger.
		if p.goalSvc != nil {
			if _, err := p.goalSvc.Relaunch(ctx, goalID, "", commentID, "system"); err != nil {
				logging.Infof("pr-update: relaunch %s from %s: %v", ref, status, err)
			} else {
				logging.Infof("pr-update: relaunched goal=%s from %s (%s)", goalID, status, ref)
			}
		}
		return
	}
	ownerAgentID := ""
	switch assigneeType {
	case "agent":
		ownerAgentID = assigneeID
	case "squad":
		_ = p.st.DB().QueryRowContext(ctx,
			`SELECT leader_id FROM squad WHERE id=?`, assigneeID).Scan(&ownerAgentID)
	}
	if ownerAgentID == "" {
		return
	}
	if _, err := p.runSvc.EnqueueForMentionRole(ctx, goalID, ownerAgentID, commentID, "owner"); err != nil {
		logging.Infof("pr-update: owner wake for %s: %v", ref, err)
	} else {
		logging.Infof("pr-update: owner wake goal=%s agent=%s (%s)", goalID, ownerAgentID, ref)
	}
}

// providerLabel maps a provider id to its human-facing platform name, so the
// goal's description names the real source ("GitHub" | "GitCode") instead of
// always saying GitHub.
func providerLabel(provider string) string {
	switch provider {
	case "gitcode":
		return "GitCode"
	case "", "github":
		return "GitHub"
	default:
		return provider
	}
}

// ── Closer: delivered goal → close its issue ──

// Closer closes the issue behind a goal once the goal is delivered (merged
// into the domain's default branch). Subscribes to goal:delivered.
type Closer struct {
	st *store.Store
	// newProvider is injectable for tests.
	newProvider func(provider, token string) (Provider, error)
}

func NewCloser(st *store.Store) *Closer {
	return &Closer{st: st, newProvider: NewProvider}
}

// issueTarget is a resolved source-ref goal's outbound identity: the
// provider client (holds the bot token) + the issue/PR coordinates. resolve
// returns ok=false when the goal has no source_ref or the domain/token is
// missing — the caller silently no-ops, same as OnDelivered always has.
type issueTarget struct {
	client   Provider
	provider string        // "github" | "gitcode" — log/diagnostic only
	kind     SourceRefKind // issue | pull — routes the writeback endpoint
	repo     string
	number   int
}

// resolveIssueTarget loads the goal's source_ref + the domain's bot token and
// builds the provider client. Shared by every source-ref writeback path
// (delivered close, failed/cancelled notice) so they all route through one
// lookup.
func (c *Closer) resolveIssueTarget(ctx context.Context, goalID string) (issueTarget, bool) {
	var ref, token string
	err := c.st.DB().QueryRowContext(ctx,
		`SELECT g.source_ref, d.git_credentials FROM goal g JOIN domain d ON d.id=g.project_id WHERE g.id=?`, goalID).
		Scan(&ref, &token)
	if err != nil || ref == "" {
		return issueTarget{}, false // no domain or not source-ref-tracked
	}
	provider, repo, number, kind, ok := ParseSourceRef(ref)
	if !ok {
		return issueTarget{}, false
	}
	client, err := c.newProvider(provider, token)
	if err != nil {
		return issueTarget{}, false
	}
	return issueTarget{client: client, provider: provider, kind: kind, repo: repo, number: number}, true
}

// postComment routes the writeback comment to the right API surface: a PR's
// dialogue lives on a dedicated endpoint (GitHub: the issues-comments
// endpoint; GitCode: /pulls/:n/comments) — the issues endpoint does not
// cover PR comments on every provider.
func (t issueTarget) postComment(ctx context.Context, body string) error {
	if t.kind == RefPull {
		return t.client.CreatePullComment(ctx, t.repo, t.number, body)
	}
	return t.client.CreateComment(ctx, t.repo, t.number, body)
}

// OnDelivered is the bus handler for goal:delivered. commits ("<full sha>
// <title>", structured from the deliver — never parsed from the note text)
// become clickable fix links, the way an open-source maintainer closes an
// issue. Pull-request goals are NOT closed on delivery: a PR is a pending
// code change, not a work request — its merge/close is the human's decision;
// the delivery comment (fix evidence) lands on the PR instead.
func (c *Closer) OnDelivered(ctx context.Context, goalID, note string, commits []string) {
	t, ok := c.resolveIssueTarget(ctx, goalID)
	if !ok {
		return
	}
	if t.kind != RefPull {
		if err := t.client.CloseIssue(ctx, t.repo, t.number); err != nil {
			// Closing is best-effort: the work IS delivered; the issue closing can
			// be retried by hand. Log only — never fail the deliver.
			fmt.Printf("issue: close %s:%s#%d: %v\n", t.provider, t.repo, t.number, err)
			return
		}
	}
	comment := fmt.Sprintf("✅ 已由 workloop 修复并合入（goal %s）。", short(goalID))
	if trimmed := strings.TrimSpace(note); trimmed != "" {
		comment += "\n\n" + trimmed
	}
	for _, line := range commits {
		if len(line) >= 40 && isHexSHA(line[:40]) {
			sha := line[:40]
			title, _, _ := strings.Cut(strings.TrimSpace(line[40:]), "\n")
			comment += fmt.Sprintf("\n- [%s %s](%s)", sha[:8], title, t.client.CommitURL(t.repo, sha))
		}
	}
	_ = t.postComment(ctx, comment)
}

// OnTerminal is the bus handler for goal:finished status=failed where the
// failing run actually ran an agent session (agent_ran=true). Unlike
// OnDelivered it does NOT close the issue — the work was not delivered, so
// the issue stays open for the human. It posts the run's terminal summary
// as the issue comment so the author sees what went wrong. The summary is
// the platform-generated error/stderr from the failed run's result_summary
// (决策 4-4: a failed run's agent had no chance to comment, so the platform
// supplies the failure reason — not the agent's own words). The comment
// carries NO goal id / platform branding. An empty summary is silently
// dropped (the caller already gated on agent_ran, but a run that started
// yet produced no error text still has nothing worth saying).
func (c *Closer) OnTerminal(ctx context.Context, goalID, summary string) {
	text := strings.TrimSpace(summary)
	if text == "" {
		return
	}
	t, ok := c.resolveIssueTarget(ctx, goalID)
	if !ok {
		return
	}
	if err := t.postComment(ctx, text); err != nil {
		fmt.Printf("issue: terminal comment %s:%s#%d: %v\n", t.provider, t.repo, t.number, err)
	}
}

// OnAgentQuestion is the bus handler for comment:agent_question: an agent
// posted an --ask comment on the goal's feed, asking the human a question.
// For an issue-sourced goal the question is mirrored onto the issue so the
// author sees it where they live (the git host), not only inside workloop.
// The question is relayed verbatim — it is the agent's own words, the same as
// a developer commenting "I need X to proceed" on an issue. No platform
// branding, no goal id; the bot account's display name is the identity.
// Non-issue goals no-op (resolveIssueTarget returns false).
func (c *Closer) OnAgentQuestion(ctx context.Context, goalID, question string) {
	q := strings.TrimSpace(question)
	if q == "" {
		return
	}
	t, ok := c.resolveIssueTarget(ctx, goalID)
	if !ok {
		return
	}
	if err := t.postComment(ctx, q); err != nil {
		fmt.Printf("issue: agent question %s:%s#%d: %v\n", t.provider, t.repo, t.number, err)
	}
}

// isHexSHA reports whether s looks like a full git sha.
func isHexSHA(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// verifyWebhook checks the platform's signature header:
//
//	github:  X-Hub-Signature-256: sha256=<hex HMAC-SHA256(secret, body)>
//	gitcode: X-GitCode-Signature-256: sha256=<hex>  (signature-key mode)
//	         X-GitCode-Token: <password>            (password mode)
func verifyWebhook(provider, secret string, body []byte, signature, tokenHeader string) bool {
	if provider == "gitcode" {
		if tokenHeader != "" {
			return hmac.Equal([]byte(tokenHeader), []byte(secret))
		}
		return verifySignature(secret, body, signature)
	}
	return verifySignature(secret, body, signature)
}

// ── Webhook: real-time trigger (M4-B) ──

// WebhookHandler receives a hosting platform's `issues` webhook events
// (opened/reopened) and creates goals immediately — the real-time trigger,
// complementing the poller (the safety net for missed deliveries). One
// handler per provider (github / gitcode): the signature header and payload
// shape differ per platform. Comment events are ignored — the run-start
// comment fetch already covers the dialogue channel.
type WebhookHandler struct {
	provider string
	st       *store.Store
	poller   *Poller
	// secretFor resolves the webhook secret for one delivery's repo
	// ('' = webhook disabled). The repo is parsed leniently from the
	// UNVERIFIED body and is used ONLY to select which secret to verify
	// against: substituting a different repo selects a different secret, so
	// the signature check then fails — it cannot be used to bypass
	// verification, only to choose (wrongly) what to verify with.
	secretFor func(ctx context.Context, repo string) (string, error)
}

func NewWebhookHandler(provider string, st *store.Store, poller *Poller, secretFor func(ctx context.Context, repo string) (string, error)) *WebhookHandler {
	return &WebhookHandler{provider: provider, st: st, poller: poller, secretFor: secretFor}
}

// webhookEvent is the GitHub `issues` / `pull_request` event payload
// (minimal shape). PullRequest is non-nil for PR events.
type webhookEvent struct {
	Action      string              `json:"action"`
	Issue       Issue               `json:"issue"`
	PullRequest *pullRequestPayload `json:"pull_request"`
	Repository  struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// pullRequestPayload is the PR object inside a `pull_request` webhook event
// (GitHub) or the GitCode merge_request conversion. Head.SHA is the PR's head
// commit AFTER the update — the update-detection signal (a synchronize push
// moves it; an edited description does not). Head.Ref/Base.Ref are the
// source/target branches (GitHub carries them; the GitCode conversion leaves
// them empty).
type pullRequestPayload struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// Handle processes one webhook delivery. Returns a user-facing error (nil
// error = 200). Every delivery — success, untracked repo, bad signature, no
// secret — is recorded in webhook_delivery; the log is best-effort and never
// changes the HTTP response.
func (h *WebhookHandler) Handle(ctx context.Context, body []byte, signature, tokenHeader string) error {
	// The repo is parsed leniently from the UNVERIFIED body and used only to
	// pick which secret to verify with (see the secretFor comment above).
	repo := webhookRepoFromBody(body)
	// Resolve the tracked domain EARLY: the failure branches below (bad
	// signature, unparsable payload, missing secret) must carry the domain id
	// too, otherwise a repo's own delivery panel would show "no failures ever"
	// while the host keeps retrying a rejected delivery. "" = untracked repo.
	projectID := h.projectIDFor(ctx, repo)
	secret, err := h.secretFor(ctx, repo)
	if err != nil {
		h.recordDelivery(ctx, repo, projectID, "", "", "", false, "webhook secret lookup: "+err.Error())
		return fmt.Errorf("webhook secret lookup: %w", err)
	}
	if secret == "" {
		h.recordDelivery(ctx, repo, projectID, "", "", "", false, "webhook not configured (no secret)")
		return fmt.Errorf("webhook not configured (no secret)")
	}
	// GitHub: X-Hub-Signature-256. GitCode: X-GitCode-Signature-256 (same
	// HMAC-SHA256) or X-GitCode-Token (plain password mode).
	if !verifyWebhook(h.provider, secret, body, signature, tokenHeader) {
		h.recordDelivery(ctx, repo, projectID, "", "", "", false, "bad signature")
		return fmt.Errorf("bad signature")
	}
	ev, event, err := parseWebhookPayload(body)
	if err != nil {
		h.recordDelivery(ctx, repo, projectID, "", "", "", false, err.Error())
		return err
	}
	dispatchedID, err := h.dispatch(ctx, ev)
	if dispatchedID != "" {
		projectID = dispatchedID
	}
	if err != nil {
		h.recordDelivery(ctx, repo, projectID, "", event, ev.Action, false, err.Error())
		return err
	}
	// A delivery we deliberately do not act on (untracked repo, no handler,
	// ignored action) is NOT an error for the platform — record it as ok.
	h.recordDelivery(ctx, repo, projectID, "", event, ev.Action, true, "")
	return nil
}

// ConnectionRoute is the routing context for one per-connection delivery: the
// connection owns the secret, repo, subscription and squad assignee, so this
// path never consults the domain's legacy assignee columns.
type ConnectionRoute struct {
	ConnectionID string
	ProjectID     string
	AssigneeID   string
	AssigneeType string
	Repo         string
	Secret       string
	Events       []string
}

// HandleConnection processes one delivery for a specific connection
// (POST /webhooks/{provider}/{connectionID}). It mirrors Handle — every
// outcome is recorded in webhook_delivery, now attributed to the connection —
// but verifies with the connection's OWN secret and routes to its squad.
func (h *WebhookHandler) HandleConnection(ctx context.Context, body []byte, signature, tokenHeader string, route ConnectionRoute) error {
	repo := route.Repo
	if route.Secret == "" {
		text := "webhook not configured (no secret for connection " + route.ConnectionID + ")"
		h.recordDelivery(ctx, repo, route.ProjectID, route.ConnectionID, "", "", false, text)
		return fmt.Errorf("webhook not configured (no secret)")
	}
	if !verifyWebhook(h.provider, route.Secret, body, signature, tokenHeader) {
		h.recordDelivery(ctx, repo, route.ProjectID, route.ConnectionID, "", "", false, "bad signature")
		return fmt.Errorf("bad signature")
	}
	ev, event, err := parseWebhookPayload(body)
	if err != nil {
		h.recordDelivery(ctx, repo, route.ProjectID, route.ConnectionID, "", "", false, err.Error())
		return err
	}
	// The payload must belong to THIS connection's repo. A valid signature
	// only proves the sender knows the secret: the host hook (or a shared
	// secret) could point at the wrong connection, so reject a repo mismatch
	// instead of creating goals in the wrong squad.
	if !strings.EqualFold(ev.Repository.FullName, route.Repo) {
		err := fmt.Errorf("webhook repo %q does not match connection repo %q", ev.Repository.FullName, route.Repo)
		h.recordDelivery(ctx, repo, route.ProjectID, route.ConnectionID, event, ev.Action, false, err.Error())
		return err
	}
	// Subscription filter: only event types this connection opted into.
	if !connectionSubscribes(route.Events, event) {
		h.recordDelivery(ctx, repo, route.ProjectID, route.ConnectionID, event, ev.Action, true, "")
		return nil
	}
	if err := h.dispatchConnection(ctx, ev, route); err != nil {
		h.recordDelivery(ctx, repo, route.ProjectID, route.ConnectionID, event, ev.Action, false, err.Error())
		return err
	}
	h.recordDelivery(ctx, repo, route.ProjectID, route.ConnectionID, event, ev.Action, true, "")
	return nil
}

// dispatchConnection is dispatch for one connection: same event/action
// gating, but the assignee is the route's squad (never a domain lookup).
func (h *WebhookHandler) dispatchConnection(ctx context.Context, ev *webhookEvent, route ConnectionRoute) error {
	assigneeType := route.AssigneeType
	if assigneeType == "" {
		assigneeType = "squad"
	}
	if ev.PullRequest != nil && ev.PullRequest.Number > 0 {
		pr := Pull{
			Number:       ev.PullRequest.Number,
			Title:        ev.PullRequest.Title,
			Body:         ev.PullRequest.Body,
			HTMLURL:      ev.PullRequest.HTMLURL,
			SourceBranch: ev.PullRequest.Head.Ref,
			TargetBranch: ev.PullRequest.Base.Ref,
			HeadSHA:      ev.PullRequest.Head.SHA,
		}
		switch ev.Action {
		case "opened", "reopened":
			if _, err := h.poller.CreateGoalForPull(ctx, route.ProjectID, route.AssigneeID, assigneeType, h.provider, route.Repo, route.ConnectionID, pr); err != nil {
				return err
			}
		case "synchronize", "edited":
			if _, err := h.poller.UpdateGoalForPull(ctx, route.ProjectID, route.AssigneeID, assigneeType, h.provider, route.Repo, route.ConnectionID, pr); err != nil {
				return err
			}
		}
		return nil
	}
	if ev.Action != "opened" && ev.Action != "reopened" {
		return nil // only issue creation triggers goals
	}
	if ev.Issue.Number == 0 {
		return nil
	}
	_, err := h.poller.CreateGoalForIssue(ctx, route.ProjectID, route.AssigneeID, assigneeType, h.provider, route.Repo, route.ConnectionID, ev.Issue)
	return err
}

// repoHasConnection reports whether any connection owns this repo+provider.
// Legacy deliveries stay recorded but stop creating goals when true.
func (h *WebhookHandler) repoHasConnection(ctx context.Context, repo string) bool {
	if repo == "" {
		return false
	}
	var n int
	if err := h.st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM connection WHERE repo=? AND provider=?`, repo, h.provider).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// connectionSubscribes reports whether event is in the connection's list.
func connectionSubscribes(events []string, event string) bool {
	if event == "" {
		return false
	}
	for _, e := range events {
		if e == event {
			return true
		}
	}
	return false
}

// parseWebhookPayload decodes a verified body into the shared event shape and
// computes the delivery event name (pull_request / issues / ""). It carries the
// GitCode merge_request fallback so both the legacy and the per-connection
// handlers parse identically.
func parseWebhookPayload(body []byte) (*webhookEvent, string, error) {
	var ev webhookEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, "", fmt.Errorf("parse webhook payload: %w", err)
	}
	// GitCode merge_request webhooks use a completely different payload
	// format from GitHub. If the standard parse yielded nothing, try the
	// GitCode shape (event_type/object_kind = merge_request, iid,
	// project.path_with_namespace) and convert it into the standard shapes.
	if ev.Action == "" && ev.Issue.Number == 0 && ev.PullRequest == nil {
		var gc gitCodeWebhookEvent
		if err := json.Unmarshal(body, &gc); err == nil &&
			(gc.EventType == "merge_request" || gc.ObjectKind == "merge_request") && gc.MergeRequest.IID > 0 {
			// Map GitCode's MR action to the standard vocabulary: open→opened,
			// reopen→reopened, update→synchronize (the update signal); close and
			// merge pass through and are filtered below — the human's decisions.
			action := gc.MergeRequest.Action
			switch action {
			case "open":
				action = "opened"
			case "reopen", "reopened":
				action = "reopened"
			case "update":
				action = "synchronize"
			}
			ev.Action = action
			repo := gc.Project.PathWithNamespace
			if repo == "" {
				repo = gc.Repository.FullName
			}
			ev.Repository.FullName = repo
			ev.PullRequest = &pullRequestPayload{
				Number:  gc.MergeRequest.IID,
				Title:   gc.MergeRequest.Title,
				Body:    gc.MergeRequest.Description,
				HTMLURL: gc.MergeRequest.URL,
			}
			ev.PullRequest.Head.SHA = gc.MergeRequest.LastCommit.ID
		}
	}
	// Event name for the delivery log: PR-shaped payload → pull_request,
	// issue-shaped → issues, anything else keeps the raw action only.
	event := ""
	switch {
	case ev.PullRequest != nil && ev.PullRequest.Number > 0:
		event = "pull_request"
	case ev.Issue.Number > 0:
		event = "issues"
	}
	return &ev, event, nil
}

// dispatch routes one verified + parsed payload. It returns the matched
// domain id (” when the repo is untracked or the event is a no-op) so the
// delivery log can say which domain a delivery was routed to; the routing
// itself is unchanged from the pre-log implementation.
func (h *WebhookHandler) dispatch(ctx context.Context, ev *webhookEvent) (string, error) {
	// Legacy isolation (contract §4): once any connection owns this repo, the
	// old domain-level endpoint must not create goals too. The delivery is
	// still recorded by the caller; only the routing is a no-op.
	if h.repoHasConnection(ctx, ev.Repository.FullName) {
		return "", nil
	}
	if ev.PullRequest != nil && ev.PullRequest.Number > 0 {
		// PR event — the shared Pull shape (branches + head SHA drive the
		// goal's description and the update detection).
		pr := Pull{
			Number:       ev.PullRequest.Number,
			Title:        ev.PullRequest.Title,
			Body:         ev.PullRequest.Body,
			HTMLURL:      ev.PullRequest.HTMLURL,
			SourceBranch: ev.PullRequest.Head.Ref,
			TargetBranch: ev.PullRequest.Base.Ref,
			HeadSHA:      ev.PullRequest.Head.SHA,
		}
		if ev.Repository.FullName == "" {
			return "", nil
		}
		return h.handlePullDelivery(ctx, ev.Action, ev.Repository.FullName, pr)
	}
	if ev.Action != "opened" && ev.Action != "reopened" {
		return "", nil // only issue creation triggers goals
	}
	if ev.Repository.FullName == "" || ev.Issue.Number == 0 {
		return "", nil
	}
	// Route to the domain tracking this repo (provider must match the
	// endpoint — a github delivery on the gitcode endpoint is not ours).
	var projectID, assignee, assigneeType string
	err := h.st.DB().QueryRowContext(ctx,
		`SELECT id, issue_assignee, issue_assignee_type FROM domain WHERE issue_repo=? AND issue_provider=?`, ev.Repository.FullName, h.provider).
		Scan(&projectID, &assignee, &assigneeType)
	if err != nil {
		return "", nil // repo not tracked — nothing to do (not an error)
	}
	if assignee == "" {
		return projectID, nil
	}
	if assigneeType == "" {
		assigneeType = "agent"
	}
	if _, err := h.poller.CreateGoalForIssue(ctx, projectID, assignee, assigneeType, h.provider, ev.Repository.FullName, "", ev.Issue); err != nil {
		return projectID, err
	}
	return projectID, nil
}

// webhookRepoFromBody leniently extracts "owner/repo" from an UNVERIFIED body
// (GitHub repository.full_name, or GitCode project.path_with_namespace) to
// select the webhook secret. Unparseable bodies yield "" — the platform
// secret is tried then. The result is never used for anything else.
func webhookRepoFromBody(body []byte) string {
	var gh webhookEvent
	if err := json.Unmarshal(body, &gh); err == nil && gh.Repository.FullName != "" {
		return gh.Repository.FullName
	}
	var gc gitCodeWebhookEvent
	if err := json.Unmarshal(body, &gc); err == nil {
		if gc.Project.PathWithNamespace != "" {
			return gc.Project.PathWithNamespace
		}
		if gc.Repository.FullName != "" {
			return gc.Repository.FullName
		}
	}
	return ""
}

// webhookDeliveryRetention caps webhook_delivery (a debugging / ground-truth
// surface, not an audit trail).
const webhookDeliveryRetention = 500

// recordDelivery inserts one inbound-delivery row, best-effort: a write
// failure is logged and NEVER changes the webhook's HTTP response — the
// host's delivery result reflects event handling, not the log. The request
// context is detached (context.WithoutCancel) so a client disconnect cannot
// drop the record. Old rows are trimmed after the insert.
// projectIDFor resolves the tracked domain for one (repo, provider) pair —
// used to attribute deliveries that fail BEFORE dispatch (bad signature,
// unparsable body, missing secret) to the repo's own panel. ” = untracked.
func (h *WebhookHandler) projectIDFor(ctx context.Context, repo string) string {
	if repo == "" {
		return ""
	}
	var id string
	if err := h.st.DB().QueryRowContext(ctx,
		`SELECT id FROM domain WHERE issue_repo=? AND issue_provider=?`, repo, h.provider).Scan(&id); err != nil {
		return ""
	}
	return id
}

func (h *WebhookHandler) recordDelivery(ctx context.Context, repo, projectID, connectionID, event, action string, ok bool, errText string) {
	wctx := context.WithoutCancel(ctx)
	okInt := 0
	if ok {
		okInt = 1
	}
	if _, err := h.st.DB().ExecContext(wctx,
		`INSERT INTO webhook_delivery (id,provider,repo,project_id,connection_id,event,action,ok,error,received_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		webhookNewID(), h.provider, repo, projectID, connectionID, event, action, okInt, errText, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		logging.Warnf("webhook: record delivery (%s %s %s): %v", h.provider, repo, event, err)
		return
	}
	if _, err := h.st.DB().ExecContext(wctx,
		`DELETE FROM webhook_delivery WHERE id NOT IN (SELECT id FROM webhook_delivery ORDER BY received_at DESC LIMIT ?)`,
		webhookDeliveryRetention); err != nil {
		logging.Warnf("webhook: trim delivery log: %v", err)
	}
}

// webhookNewID returns a 16-byte hex id for a delivery row.
func webhookNewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// gitCodeWebhookEvent is GitCode's proprietary merge_request webhook payload —
// a completely different shape from GitHub's pull_request event (verified
// against live GitCode deliveries): event_type/object_kind = "merge_request",
// the MR under merge_request (iid, action, title, description, last_commit),
// the repo under project.path_with_namespace.
type gitCodeWebhookEvent struct {
	EventType    string `json:"event_type"`
	ObjectKind   string `json:"object_kind"`
	MergeRequest struct {
		Action      string `json:"action"`
		IID         int    `json:"iid"`
		Title       string `json:"title"`
		Description string `json:"description"`
		URL         string `json:"url"`
		LastCommit  struct {
			ID string `json:"id"`
		} `json:"last_commit"`
	} `json:"merge_request"`
	Project struct {
		PathWithNamespace string `json:"path_with_namespace"`
	} `json:"project"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// handlePullDelivery routes one PR webhook delivery: opened/reopened create
// the goal (idempotent — the poller's safety net converges on the same
// source_ref); synchronize/edited refresh the EXISTING goal (the same PR
// pushed new commits or edited its description — never a second goal).
// close/merge and everything else is the human's decision, not ours.
// The domain's PR 拉取处理方 column (pull_assignee) decides whether this
// domain takes PRs at all.
func (h *WebhookHandler) handlePullDelivery(ctx context.Context, action, repo string, pr Pull) (string, error) {
	// Legacy isolation (contract §4): a repo with a connection routes through
	// its per-connection endpoint, never through the domain-level fallback.
	if h.repoHasConnection(ctx, repo) {
		return "", nil
	}
	var projectID, assignee, assigneeType string
	err := h.st.DB().QueryRowContext(ctx,
		`SELECT id, COALESCE(pull_assignee,''), COALESCE(pull_assignee_type,'') FROM domain WHERE issue_repo=? AND issue_provider=?`, repo, h.provider).
		Scan(&projectID, &assignee, &assigneeType)
	if err != nil {
		return "", nil // repo not tracked — nothing to do (not an error)
	}
	if assignee == "" {
		return projectID, nil // no PR handler configured — the domain takes issues only
	}
	if assigneeType == "" {
		assigneeType = "agent"
	}
	switch action {
	case "opened", "reopened":
		if _, err := h.poller.CreateGoalForPull(ctx, projectID, assignee, assigneeType, h.provider, repo, "", pr); err != nil {
			return projectID, err
		}
	case "synchronize", "edited":
		if _, err := h.poller.UpdateGoalForPull(ctx, projectID, assignee, assigneeType, h.provider, repo, "", pr); err != nil {
			return projectID, err
		}
	}
	return projectID, nil
}

// verifySignature checks X-Hub-Signature-256 ("sha256=<hex HMAC-SHA256>").
func verifySignature(secret string, body []byte, signature string) bool {
	got := "sha256=" + hmacSHA256Hex(secret, body)
	return hmac.Equal([]byte(got), []byte(signature))
}

func hmacSHA256Hex(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
