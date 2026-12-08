package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/Sinkear/workloop/internal/store"
)

// RunArtifact is one frozen deliverable snapshot. Content is returned only by
// Get; List intentionally omits it so the goal page can stay metadata-only.
type RunArtifact struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	RunID     string `json:"run_id"`
	GoalID    string `json:"goal_id"`
	SubGoalID string `json:"sub_goal_id"`
	NodeKey   string `json:"node_key"`
	Attempt   int    `json:"attempt"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Encoding  string `json:"encoding,omitempty"`
	Content   string `json:"-"`
	CreatedAt string `json:"created_at"`
}

// ArtifactInput is one uploaded artifact from the execution machine.
type ArtifactInput struct {
	Name      string
	Path      string
	MediaType string
	Required  bool
	Size      int64
	SHA256    string
	Encoding  string
	Content   string
}

// MissingArtifactsError reports a completed run that failed its node output
// contract. The daemon turns this into a failed run (missing evidence is not
// a green completion).
type MissingArtifactsError struct {
	Missing []string
}

func (e *MissingArtifactsError) Error() string {
	return "missing required artifacts: " + strings.Join(e.Missing, ", ")
}

// ArtifactService stores immutable node-output snapshots.
type ArtifactService struct {
	st *store.Store
}

// Transport-side bounds: the machine caps raw artifacts (1 MiB each, 8 MiB per
// run), but the daemon must not trust that. Base64 inflates by ~33%, so the
// encoded-content caps are slightly higher.
const (
	maxArtifactContentBytes = 2 << 20
	maxArtifactBatchBytes   = 12 << 20
)

func NewArtifactService(st *store.Store) *ArtifactService {
	return &ArtifactService{st: st}
}

// SaveRunArtifacts validates the uploaded outputs against the compiled node's
// contract and freezes one snapshot per (run, name). A run whose sub-goal has
// no blueprint node (owner/consult/review/verify) is a no-op. Required
// artifacts missing from the upload fail the whole save — the caller must
// flip the run to failed.
func (s *ArtifactService) SaveRunArtifacts(ctx context.Context, runID string, inputs []ArtifactInput) error {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return NewFieldRequiredError("run id")
	}
	totalContent := 0
	for _, in := range inputs {
		if len(in.Content) > maxArtifactContentBytes {
			return NewValidationError(fmt.Sprintf("artifact %q content exceeds %d bytes", in.Name, maxArtifactContentBytes))
		}
		totalContent += len(in.Content)
	}
	if totalContent > maxArtifactBatchBytes {
		return NewValidationError(fmt.Sprintf("artifact upload exceeds the %d-byte per-run cap", maxArtifactBatchBytes))
	}
	var goalID, subGoalID, role, projectID string
	var attempt int
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT r.goal_id, r.sub_goal_id, r.attempt, r.role, COALESCE(g.project_id,'')
		 FROM run r JOIN goal g ON g.id = r.goal_id WHERE r.id=?`, runID).
		Scan(&goalID, &subGoalID, &attempt, &role, &projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load artifact run: %w", err)
	}
	if strings.TrimSpace(subGoalID) == "" || role != "subgoal" {
		return nil // goal-level / read-only runs have no compiled artifact contract
	}
	var nodeKey, resolved string
	err = s.st.DB().QueryRowContext(ctx,
		`SELECT node_key, COALESCE(resolved_config,'') FROM blueprint_node WHERE sub_goal_id=?`, subGoalID).
		Scan(&nodeKey, &resolved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // plain (non-blueprint) sub-goal
	}
	if err != nil {
		return fmt.Errorf("load artifact node: %w", err)
	}
	specs, perr := ParseResolvedArtifacts(resolved)
	if perr != nil {
		return NewValidationError("frozen artifact contract is malformed: " + perr.Error())
	}
	if len(specs) == 0 {
		return nil
	}

	byName := map[string]ArtifactInput{}
	for _, in := range inputs {
		if _, ok := byName[in.Name]; ok {
			return NewValidationError(fmt.Sprintf("duplicate artifact %q in run %s", in.Name, runID))
		}
		byName[in.Name] = in
	}
	var missing []string
	kept := make([]ArtifactInput, 0, len(specs))
	for _, spec := range specs {
		in, ok := byName[spec.Name]
		if !ok {
			if spec.Required {
				missing = append(missing, spec.Path)
			}
			continue
		}
		if strings.TrimSpace(in.Path) != spec.Path {
			return NewValidationError(fmt.Sprintf("artifact %q path %q does not match the declared %q", spec.Name, in.Path, spec.Path))
		}
		data, encoding, err := decodeArtifactContent(in)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			if spec.Required {
				missing = append(missing, spec.Path+" (empty)")
			}
			continue
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		if in.SHA256 != "" && !strings.EqualFold(in.SHA256, digest) {
			return NewValidationError(fmt.Sprintf("artifact %q sha256 mismatch: uploaded %s, recomputed %s", spec.Name, in.SHA256, digest))
		}
		media := strings.TrimSpace(in.MediaType)
		if media == "" {
			media = spec.MediaType
		}
		kept = append(kept, ArtifactInput{
			Name: spec.Name, Path: spec.Path, MediaType: media,
			Size: int64(len(data)), SHA256: digest, Encoding: encoding, Content: in.Content,
		})
	}
	if len(missing) > 0 {
		return &MissingArtifactsError{Missing: missing}
	}

	tx, err := s.st.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("save artifacts: %w", err)
	}
	defer tx.Rollback()
	ts := now()
	for _, in := range kept {
		// A snapshot is immutable: a retry may re-upload the SAME content, but
		// it may never replace a frozen digest with different bytes.
		var existingSHA string
		qerr := tx.QueryRowContext(ctx,
			`SELECT sha256 FROM run_artifact WHERE run_id=? AND name=?`, runID, in.Name).Scan(&existingSHA)
		if qerr == nil {
			if strings.EqualFold(existingSHA, in.SHA256) {
				continue
			}
			return NewConflictError(fmt.Sprintf("artifact %q for run %s is already frozen with a different digest", in.Name, runID))
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("check artifact %s: %w", in.Name, qerr)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO run_artifact
			   (id,project_id,run_id,goal_id,sub_goal_id,node_key,attempt,name,path,media_type,size,sha256,encoding,content,created_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			newID(), projectID, runID, goalID, subGoalID, nodeKey, attempt, in.Name, in.Path,
			in.MediaType, in.Size, in.SHA256, in.Encoding, in.Content, ts); err != nil {
			return fmt.Errorf("insert artifact %s: %w", in.Name, err)
		}
	}
	return tx.Commit()
}

// decodeArtifactContent returns the raw bytes and the final encoding. The
// machine sends text as utf8 and binaries as base64; anything else is
// rejected so a malformed payload cannot corrupt the snapshot.
func decodeArtifactContent(in ArtifactInput) ([]byte, string, error) {
	switch strings.ToLower(strings.TrimSpace(in.Encoding)) {
	case "", "utf8", "text":
		if !isValidUTF8([]byte(in.Content)) {
			return nil, "", NewValidationError(fmt.Sprintf("artifact %q claims utf8 but the content is not valid UTF-8", in.Name))
		}
		return []byte(in.Content), "utf8", nil
	case "base64":
		data, err := base64.StdEncoding.DecodeString(in.Content)
		if err != nil {
			return nil, "", NewValidationError(fmt.Sprintf("artifact %q has invalid base64: %v", in.Name, err))
		}
		return data, "base64", nil
	default:
		return nil, "", NewValidationError(fmt.Sprintf("artifact %q has an unsupported encoding %q", in.Name, in.Encoding))
	}
}

func isValidUTF8(data []byte) bool {
	for _, b := range data {
		if b == 0 {
			return false
		}
	}
	return strings.ToValidUTF8(string(data), "\uFFFD") == string(data)
}

const artifactSelect = `SELECT id,project_id,run_id,goal_id,sub_goal_id,node_key,attempt,name,path,media_type,size,sha256,encoding,created_at FROM run_artifact`

func scanArtifact(row interface{ Scan(...any) error }) (*RunArtifact, error) {
	var a RunArtifact
	if err := row.Scan(&a.ID, &a.ProjectID, &a.RunID, &a.GoalID, &a.SubGoalID, &a.NodeKey, &a.Attempt,
		&a.Name, &a.Path, &a.MediaType, &a.Size, &a.SHA256, &a.Encoding, &a.CreatedAt); err != nil {
		return nil, err
	}
	return &a, nil
}

// ListByGoal returns a goal's artifact metadata grouped by node order, no
// content. This backs the task page's deliverable list.
func (s *ArtifactService) ListByGoal(ctx context.Context, goalID string) ([]RunArtifact, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		artifactSelect+` WHERE goal_id=? ORDER BY node_key, attempt, created_at, name LIMIT 500`, goalID)
	if err != nil {
		return nil, fmt.Errorf("list artifacts: %w", err)
	}
	defer rows.Close()
	out := []RunArtifact{}
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// ListByRun is the run-detail view.
func (s *ArtifactService) ListByRun(ctx context.Context, runID string) ([]RunArtifact, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		artifactSelect+` WHERE run_id=? ORDER BY name`, runID)
	if err != nil {
		return nil, fmt.Errorf("list run artifacts: %w", err)
	}
	defer rows.Close()
	out := []RunArtifact{}
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// ListByProject is the project-level catalog: every goal's frozen outputs,
// optionally narrowed to one goal. The project page groups by goal.
func (s *ArtifactService) ListByProject(ctx context.Context, projectID, goalID string) ([]RunArtifact, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, NewFieldRequiredError("project id")
	}
	query := artifactSelect + ` WHERE project_id=?`
	args := []any{projectID}
	if g := strings.TrimSpace(goalID); g != "" {
		query += ` AND goal_id=?`
		args = append(args, g)
	}
	query += ` ORDER BY goal_id, node_key, attempt, created_at, name LIMIT 500`
	rows, err := s.st.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list project artifacts: %w", err)
	}
	defer rows.Close()
	out := []RunArtifact{}
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// Get loads one artifact including its frozen content.
func (s *ArtifactService) Get(ctx context.Context, id string) (*RunArtifact, error) {
	a, err := scanArtifact(s.st.DB().QueryRowContext(ctx,
		artifactSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load artifact: %w", err)
	}
	var content string
	if err := s.st.DB().QueryRowContext(ctx,
		`SELECT content FROM run_artifact WHERE id=?`, id).Scan(&content); err != nil {
		return nil, fmt.Errorf("load artifact content: %w", err)
	}
	a.Content = content
	return a, nil
}

// Decode returns the raw bytes of an artifact, honoring its encoding.
func (a *RunArtifact) Decode() ([]byte, error) {
	if strings.EqualFold(a.Encoding, "base64") {
		data, err := base64.StdEncoding.DecodeString(a.Content)
		if err != nil {
			return nil, fmt.Errorf("decode artifact %s: %w", a.ID, err)
		}
		return data, nil
	}
	return []byte(a.Content), nil
}
