// Package feedback stores what agents (and people) report about ptm itself: friction,
// missing capabilities, confusing docs or errors. It is kept in its own SQLite database,
// apart from the projects and tasks in the main ptm database, because it is about improving
// ptm rather than about any project. Users, projects and tasks are referenced by value.
package feedback

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"ptm/internal/db"
	"ptm/internal/model"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrations is the feedback database's own schema.
var Migrations = db.MigrationSet{FS: migrationsFS, Dir: "migrations"}

// Categories of feedback, most specific first.
var Categories = []string{"ergonomics", "efficiency", "missing_capability", "docs", "error_message", "bug", "praise", "other"}

// Severities say how much the problem cost the reporter.
var Severities = []string{"low", "medium", "high"}

// Statuses of a feedback entry as it is triaged. "open" is accepted as a list filter for
// new, acknowledged and planned.
var Statuses = []string{"new", "acknowledged", "planned", "done", "wont_fix", "duplicate"}

var openStatuses = []string{"new", "acknowledged", "planned"}

// Size limits. Feedback should be short and concrete; the caps also keep a misbehaving
// client from filling the database.
const (
	MaxSummary    = 200  // runes
	MaxText       = 4000 // runes, for details, suggestion and example
	MaxContext    = 8192 // bytes of JSON
	MaxShortField = 100  // runes, for tool, names, project key
	MaxListLimit  = 200
	defaultLimit  = 50
)

// Entry is one stored piece of feedback.
type Entry struct {
	ID            int64           `json:"id"`
	UserID        int64           `json:"user_id"`
	UserHandle    string          `json:"user_handle,omitempty"`
	AuthorRole    string          `json:"author_role"`
	AuthorName    string          `json:"author_name,omitempty"`
	ClientName    string          `json:"client_name,omitempty"`
	ClientVersion string          `json:"client_version,omitempty"`
	ProjectKey    string          `json:"project_key,omitempty"`
	Category      string          `json:"category"`
	Tool          string          `json:"tool,omitempty"`
	Severity      string          `json:"severity"`
	Summary       string          `json:"summary"`
	Details       string          `json:"details,omitempty"`
	Suggestion    string          `json:"suggestion,omitempty"`
	Example       string          `json:"example,omitempty"`
	Context       json.RawMessage `json:"context,omitempty"`
	Status        string          `json:"status"`
	Count         int             `json:"count"`
	TaskRef       string          `json:"task_ref,omitempty"`
	DuplicateOf   *int64          `json:"duplicate_of,omitempty"`
	TriageNote    string          `json:"triage_note,omitempty"`
	CreatedAt     string          `json:"created_at"`
	UpdatedAt     string          `json:"updated_at"`
}

// Input is a new piece of feedback. UserID, Category and Summary are required.
type Input struct {
	UserID        int64
	UserHandle    string
	AuthorRole    string
	AuthorName    string
	ClientName    string
	ClientVersion string
	ProjectKey    string
	Category      string
	Tool          string
	Severity      string
	Summary       string
	Details       string
	Suggestion    string
	Example       string
	Context       json.RawMessage
}

// Viewer is who is reading or triaging: admins see everyone's feedback, other users only
// their own.
type Viewer struct {
	UserID int64
	Admin  bool
}

// Filter narrows List. Empty fields match everything.
type Filter struct {
	Status   string // a status, or "open"
	Category string
	Tool     string
	UserID   int64 // admins only: one user's feedback
	Since    string
	Limit    int
}

// Update triages an entry. Nil fields are left unchanged.
type Update struct {
	Status      *string
	TriageNote  *string
	TaskRef     *string
	DuplicateOf *int64
}

// Opener returns the feedback store, opening it on first use.
type Opener func() (*Store, error)

// Store reads and writes the feedback database.
type Store struct {
	db *sql.DB
}

// Open opens (creating and migrating if needed) the feedback database at path.
func Open(path string, opts db.Options) (*Store, error) {
	conn, err := db.OpenSet(path, opts, Migrations)
	if err != nil {
		return nil, fmt.Errorf("open feedback db: %w", err)
	}
	return &Store{db: conn}, nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB returns the underlying handle (tests and maintenance).
func (s *Store) DB() *sql.DB { return s.db }

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func validation(msg, hint string) error {
	return model.NewAppError(model.ErrCodeValidation, msg, hint)
}

func oneOf(field, v string, allowed []string) error {
	if slices.Contains(allowed, v) {
		return nil
	}
	return validation(fmt.Sprintf("invalid %s %q", field, v), fmt.Sprintf("Valid %s values: %s.", field, strings.Join(allowed, ", ")))
}

func maxRunes(field, v string, n int) error {
	if utf8.RuneCountInString(v) > n {
		return validation(fmt.Sprintf("%s is too long (%d characters; max %d)", field, utf8.RuneCountInString(v), n),
			"Keep feedback short and concrete; put the essentials first.")
	}
	return nil
}

// normalize trims and validates an Input, filling defaults.
func normalize(in *Input) error {
	trim := func(p *string) { *p = strings.TrimSpace(*p) }
	for _, p := range []*string{&in.UserHandle, &in.AuthorRole, &in.AuthorName, &in.ClientName, &in.ClientVersion,
		&in.ProjectKey, &in.Category, &in.Tool, &in.Severity, &in.Summary, &in.Details, &in.Suggestion, &in.Example} {
		trim(p)
	}
	in.Category = strings.ToLower(in.Category)
	in.Severity = strings.ToLower(in.Severity)
	in.AuthorRole = strings.ToLower(in.AuthorRole)
	if in.UserID <= 0 {
		return fmt.Errorf("feedback: invalid user id %d", in.UserID)
	}
	if in.AuthorRole == "" {
		in.AuthorRole = string(model.OwnerAgent)
	}
	if err := oneOf("author_role", in.AuthorRole, []string{string(model.OwnerAgent), string(model.OwnerUser)}); err != nil {
		return err
	}
	if in.Category == "" {
		return validation("category is required", "Valid category values: "+strings.Join(Categories, ", ")+".")
	}
	if err := oneOf("category", in.Category, Categories); err != nil {
		return err
	}
	if in.Severity == "" {
		in.Severity = "medium"
	}
	if err := oneOf("severity", in.Severity, Severities); err != nil {
		return err
	}
	if in.Summary == "" {
		return validation("summary is required", "One sentence: what got in your way, or what you needed.")
	}
	checks := []struct {
		field, v string
		n        int
	}{
		{"summary", in.Summary, MaxSummary},
		{"details", in.Details, MaxText},
		{"suggestion", in.Suggestion, MaxText},
		{"example", in.Example, MaxText},
		{"tool", in.Tool, MaxShortField},
		{"project", in.ProjectKey, MaxShortField},
		{"author_name", in.AuthorName, MaxShortField},
		{"client_name", in.ClientName, MaxShortField},
		{"client_version", in.ClientVersion, MaxShortField},
	}
	for _, c := range checks {
		if err := maxRunes(c.field, c.v, c.n); err != nil {
			return err
		}
	}
	if len(in.Context) == 0 {
		in.Context = json.RawMessage(`{}`)
	}
	if len(in.Context) > MaxContext {
		return validation(fmt.Sprintf("context is too large (%d bytes; max %d)", len(in.Context), MaxContext), "")
	}
	var obj map[string]any
	if err := json.Unmarshal(in.Context, &obj); err != nil {
		return validation("context must be a JSON object", "")
	}
	return nil
}

// DedupWindow is how long an identical open report (same user, tool, category and summary)
// is folded into the earlier one instead of stored again.
const DedupWindow = 24 * time.Hour

// Add stores new feedback and returns it. An identical open report from the same user within
// DedupWindow bumps the earlier entry's count instead; duplicate is then true.
func (s *Store) Add(ctx context.Context, in Input) (entry Entry, duplicate bool, err error) {
	if err := normalize(&in); err != nil {
		return Entry{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Entry{}, false, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	ts := now()
	cutoff := time.Now().UTC().Add(-DedupWindow).Format(time.RFC3339Nano)
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM feedback
		WHERE user_id = ? AND tool = ? AND category = ? AND LOWER(summary) = LOWER(?)
		  AND status IN ('new','acknowledged','planned') AND created_at >= ?
		ORDER BY id DESC LIMIT 1`, in.UserID, in.Tool, in.Category, in.Summary, cutoff).Scan(&id)
	switch {
	case err == nil:
		if _, err = tx.ExecContext(ctx, `UPDATE feedback SET count = count + 1, updated_at = ? WHERE id = ?`, ts, id); err != nil {
			return Entry{}, false, fmt.Errorf("bump feedback: %w", err)
		}
		duplicate = true
	case errors.Is(err, sql.ErrNoRows):
		id, err = insertTx(ctx, tx, in, ts)
		if err != nil {
			return Entry{}, false, err
		}
	default:
		return Entry{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return Entry{}, false, err
	}
	entry, err = s.get(ctx, id)
	return entry, duplicate, err
}

// CountSince returns how many entries the user created at or after since (rate limiting).
func (s *Store) CountSince(ctx context.Context, userID int64, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback WHERE user_id = ? AND created_at >= ?`,
		userID, since.UTC().Format(time.RFC3339Nano)).Scan(&n)
	return n, err
}

func insertTx(ctx context.Context, tx *sql.Tx, in Input, ts string) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO feedback
		(user_id, user_handle, author_role, author_name, client_name, client_version, project_key,
		 category, tool, severity, summary, details, suggestion, example, context, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.UserID, in.UserHandle, in.AuthorRole, in.AuthorName, in.ClientName, in.ClientVersion, in.ProjectKey,
		in.Category, in.Tool, in.Severity, in.Summary, in.Details, in.Suggestion, in.Example, string(in.Context), ts, ts)
	if err != nil {
		return 0, fmt.Errorf("insert feedback: %w", err)
	}
	return res.LastInsertId()
}

const cols = `id, user_id, user_handle, author_role, author_name, client_name, client_version, project_key,
	category, tool, severity, summary, details, suggestion, example, context, status, count, task_ref,
	duplicate_of, triage_note, created_at, updated_at`

func scan(sc interface{ Scan(...any) error }) (Entry, error) {
	var e Entry
	var ctxJSON string
	var dup sql.NullInt64
	if err := sc.Scan(&e.ID, &e.UserID, &e.UserHandle, &e.AuthorRole, &e.AuthorName, &e.ClientName, &e.ClientVersion,
		&e.ProjectKey, &e.Category, &e.Tool, &e.Severity, &e.Summary, &e.Details, &e.Suggestion, &e.Example, &ctxJSON,
		&e.Status, &e.Count, &e.TaskRef, &dup, &e.TriageNote, &e.CreatedAt, &e.UpdatedAt); err != nil {
		return Entry{}, err
	}
	if ctxJSON != "" && ctxJSON != "{}" {
		e.Context = json.RawMessage(ctxJSON)
	}
	if dup.Valid {
		v := dup.Int64
		e.DuplicateOf = &v
	}
	return e, nil
}

func (s *Store) get(ctx context.Context, id int64) (Entry, error) {
	e, err := scan(s.db.QueryRowContext(ctx, `SELECT `+cols+` FROM feedback WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, notFound(id)
	}
	return e, err
}

func notFound(id int64) error {
	return model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("feedback %d not found", id), "List feedback with `ptm feedback list`.")
}

// Get returns one entry the viewer may see.
func (s *Store) Get(ctx context.Context, v Viewer, id int64) (Entry, error) {
	e, err := s.get(ctx, id)
	if err != nil {
		return Entry{}, err
	}
	if !v.Admin && e.UserID != v.UserID {
		// Do not reveal that someone else's entry exists.
		return Entry{}, notFound(id)
	}
	return e, nil
}

// List returns the entries the viewer may see, newest first.
func (s *Store) List(ctx context.Context, v Viewer, f Filter) ([]Entry, error) {
	var where []string
	var args []any
	if !v.Admin {
		where = append(where, "user_id = ?")
		args = append(args, v.UserID)
	} else if f.UserID > 0 {
		where = append(where, "user_id = ?")
		args = append(args, f.UserID)
	}
	if st := strings.ToLower(strings.TrimSpace(f.Status)); st != "" {
		if st == "open" {
			where = append(where, "status IN ('new','acknowledged','planned')")
		} else {
			if err := oneOf("status", st, append(slices.Clone(Statuses), "open")); err != nil {
				return nil, err
			}
			where = append(where, "status = ?")
			args = append(args, st)
		}
	}
	if c := strings.ToLower(strings.TrimSpace(f.Category)); c != "" {
		if err := oneOf("category", c, Categories); err != nil {
			return nil, err
		}
		where = append(where, "category = ?")
		args = append(args, c)
	}
	if t := strings.TrimSpace(f.Tool); t != "" {
		where = append(where, "tool = ?")
		args = append(args, t)
	}
	if since := strings.TrimSpace(f.Since); since != "" {
		where = append(where, "created_at >= ?")
		args = append(args, since)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	q := `SELECT ` + cols + ` FROM feedback`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		e, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Triage updates an entry's status, note, linked task or duplicate target. The submitter
// and admins may triage an entry.
func (s *Store) Triage(ctx context.Context, v Viewer, id int64, u Update) (Entry, error) {
	e, err := s.Get(ctx, v, id)
	if err != nil {
		return Entry{}, err
	}
	sets := []string{}
	args := []any{}
	if u.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*u.Status))
		if err := oneOf("status", st, Statuses); err != nil {
			return Entry{}, err
		}
		if st == "duplicate" && u.DuplicateOf == nil && e.DuplicateOf == nil {
			return Entry{}, validation("status duplicate needs the id of the entry it duplicates", "Pass --duplicate-of <id>.")
		}
		sets = append(sets, "status = ?")
		args = append(args, st)
	}
	if u.DuplicateOf != nil {
		target := *u.DuplicateOf
		if target == id {
			return Entry{}, validation("feedback cannot duplicate itself", "")
		}
		if _, err := s.Get(ctx, v, target); err != nil {
			return Entry{}, err
		}
		sets = append(sets, "duplicate_of = ?")
		args = append(args, target)
		if u.Status == nil {
			sets = append(sets, "status = 'duplicate'")
		}
	}
	if u.TriageNote != nil {
		note := strings.TrimSpace(*u.TriageNote)
		if err := maxRunes("note", note, MaxText); err != nil {
			return Entry{}, err
		}
		sets = append(sets, "triage_note = ?")
		args = append(args, note)
	}
	if u.TaskRef != nil {
		ref := strings.ToUpper(strings.TrimSpace(*u.TaskRef))
		if err := maxRunes("task", ref, MaxShortField); err != nil {
			return Entry{}, err
		}
		sets = append(sets, "task_ref = ?")
		args = append(args, ref)
	}
	if len(sets) == 0 {
		return Entry{}, validation("nothing to update", "Pass a status, note, task or duplicate-of.")
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, now(), id)
	if _, err := s.db.ExecContext(ctx, `UPDATE feedback SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...); err != nil {
		return Entry{}, fmt.Errorf("update feedback: %w", err)
	}
	return s.get(ctx, id)
}

// IsOpen reports whether a status still needs attention.
func IsOpen(status string) bool { return slices.Contains(openStatuses, status) }
