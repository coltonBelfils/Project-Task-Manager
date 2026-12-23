package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"ptm/internal/model"
)

// LocalUserID is the built-in `local` user created by migration 005. It is the identity of the
// local CLI, stdio MCP server and web UI, and owns every project created before multi-user support.
const LocalUserID int64 = 1

// Store encapsulates all SQLite-backed persistence and graph logic for ptm, scoped to one
// principal: every project and task it resolves, lists or creates belongs to that user. There
// is no unscoped Store; account administration lives in Accounts.
type Store struct {
	db          *sql.DB
	userID      int64
	waitChecker WaitChecker
	// waitDeadline bounds one EvaluateWaits; waitRecheck is how long a check is not repeated.
	waitDeadline, waitRecheck time.Duration
	// writes counts the committed write transactions of every Store on db (WriteVersion).
	writes *atomic.Int64
	// afterWaitDone, when set, is told of each task a cleared wait completed (PTM-534).
	afterWaitDone func(project, task string)
}

// NewLocal returns a Store acting as the built-in local user.
func NewLocal(db *sql.DB) *Store {
	return ForUser(db, LocalUserID)
}

// ForUser returns a Store acting as (and scoped to) the given user.
func ForUser(db *sql.DB, userID int64) *Store {
	if userID <= 0 {
		panic(fmt.Sprintf("store.ForUser: invalid user id %d", userID))
	}
	return &Store{db: db, userID: userID, writes: writesOf(db), waitChecker: LocalWaitChecker{},
		waitDeadline: 8 * time.Second, waitRecheck: time.Minute}
}

// dbWrites holds the write counter of each open database handle. Stores are made per request,
// so the counter belongs to the handle they share. An entry goes when its handle does.
var dbWrites sync.Map // weak.Pointer[sql.DB] -> *atomic.Int64

func writesOf(db *sql.DB) *atomic.Int64 {
	key := weak.Make(db)
	if n, ok := dbWrites.Load(key); ok {
		return n.(*atomic.Int64)
	}
	n, loaded := dbWrites.LoadOrStore(key, new(atomic.Int64))
	if !loaded && db != nil {
		runtime.AddCleanup(db, func(key weak.Pointer[sql.DB]) { dbWrites.Delete(key) }, key)
	}
	return n.(*atomic.Int64)
}

// WriteVersion moves each time a store transaction that could write is committed through this
// process's database handle, whichever user's Store made it. DataVersion is its counterpart
// for other connections: SQLite's data_version never moves for a connection's own commits. A
// cache of what the store returned is current while neither has moved. Writes made straight on
// the handle (Accounts, database administration) are not counted.
func (s *Store) WriteVersion() int64 {
	return s.writes.Load()
}

// UserID returns the principal this Store acts as.
func (s *Store) UserID() int64 {
	return s.userID
}

// Tx is a store transaction bound to the principal. Every resolver, listing and write inside
// the store package receives a *Tx, so ownership scoping and attribution travel with the
// transaction and cannot be skipped by a caller.
type Tx struct {
	*sql.Tx
	userID int64
	// ruleFlagged collects the tasks flagged by completion rules in this transaction.
	ruleFlagged []string
	// graph caches loadGraphTx until the next write.
	graph *graphSnapshot
}

// ExecContext runs a write, which makes the cached task graph out of date.
func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	tx.graph = nil
	return tx.Tx.ExecContext(ctx, query, args...)
}

// jsonList encodes values for "IN (SELECT value FROM json_each(?))", which takes a list of any
// length as one parameter instead of hitting SQLite's variable limit.
func jsonList[T any](values []T) string {
	if len(values) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(values) // ids and keys always encode
	return string(b)
}

func idList(ids []int64) string { return jsonList(ids) }

// UserID returns the principal the transaction acts as.
func (tx *Tx) UserID() int64 {
	return tx.userID
}

// DB returns the underlying *sql.DB handle.
func (s *Store) DB() *sql.DB {
	return s.db
}

// DataVersion returns SQLite's PRAGMA data_version, which increments whenever
// another connection commits changes to the database.
func (s *Store) DataVersion(ctx context.Context) (int64, error) {
	var v int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA data_version;`).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func normalizeActor(role model.OwnerRole, name string) (string, string) {
	r := string(role)
	if r != string(model.OwnerUser) && r != string(model.OwnerAgent) {
		r = string(model.OwnerAgent)
	}
	return r, strings.TrimSpace(name)
}

// withTx runs fn in a write transaction. The DSN sets _txlock=immediate, so the write lock
// is taken at BEGIN and concurrent writers in other processes wait out busy_timeout instead
// of failing with SQLITE_BUSY when a deferred read lock cannot be upgraded.
func (s *Store) withTx(ctx context.Context, fn func(*Tx) error) error {
	return s.runTx(ctx, nil, fn)
}

// withReadTx runs fn in a deferred (read) transaction for a consistent snapshot without
// taking the write lock.
func (s *Store) withReadTx(ctx context.Context, fn func(*Tx) error) error {
	return s.runTx(ctx, &sql.TxOptions{ReadOnly: true}, fn)
}

// sharedTxKey carries an outer write transaction in a context so that store calls made
// with that context join it instead of opening their own (see RunInTx).
type sharedTxKey struct{}

func (s *Store) runTx(ctx context.Context, opts *sql.TxOptions, fn func(*Tx) error) error {
	if tx, ok := ctx.Value(sharedTxKey{}).(*Tx); ok && tx != nil {
		// Join the caller's transaction; it owns commit and rollback.
		if tx.userID != s.userID {
			return fmt.Errorf("store: cannot join a transaction of user %d as user %d", tx.userID, s.userID)
		}
		return fn(tx)
	}
	sqlTx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	tx := &Tx{Tx: sqlTx, userID: s.userID}
	rec := effectsRecorderFrom(ctx)
	var before effectsSnapshot
	if rec != nil && opts == nil {
		if before, err = snapshotForEffectsTx(ctx, tx); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	var after effectsSnapshot
	if rec != nil && opts == nil {
		if after, err = snapshotForEffectsTx(ctx, tx); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if opts == nil {
		s.writes.Add(1)
	}
	if rec != nil && opts == nil {
		rec.add(diffEffects(before, after))
	}
	return nil
}

// RunInTx runs fn inside a single write transaction. Store methods called with the context
// passed to fn join that transaction, so a sequence of ordinary store calls (each with its own
// guardrails) commits or rolls back as one unit.
func (s *Store) RunInTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return s.withTx(ctx, func(tx *Tx) error {
		return fn(context.WithValue(ctx, sharedTxKey{}, tx))
	})
}

type rowScanner interface {
	Scan(dest ...any) error
}

func resolveProjectTx(ctx context.Context, tx *Tx, keyOrSlug string) (model.Project, error) {
	q := strings.TrimSpace(keyOrSlug)
	if q == "" {
		return model.Project{}, model.NewAppError(
			model.ErrCodeValidation,
			"project identifier is required",
			"Pass -p <KEY> or run inside a directory linked to a project.",
		)
	}
	var p model.Project
	var rootPath sql.NullString
	var archived int
	err := tx.QueryRowContext(ctx, `
		SELECT id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at
		FROM projects
		WHERE owner_id = ? AND (UPPER(key) = UPPER(?) OR LOWER(slug) = LOWER(?))
		ORDER BY (UPPER(key) = UPPER(?)) DESC
		LIMIT 1
	`, tx.userID, q, q, q).Scan(
		&p.ID, &p.Key, &p.Slug, &p.Name, &p.Description, &rootPath,
		&p.NextTaskNum, &archived, &p.CreatedAt, &p.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Project{}, model.NewAppError(
			model.ErrCodeNotFound,
			fmt.Sprintf("project %q not found", keyOrSlug),
			"Run `ptm project list` to see available projects or `ptm project create` to register one.",
		)
	}
	if err != nil {
		return model.Project{}, err
	}
	p.RootPath = rootPath.String
	p.Archived = archived != 0
	return p, nil
}

// ensureWritableProject refuses writes to an archived project (PTM-75). Only the project's
// own metadata (UpdateProject, including unarchiving) can change while it is archived.
func ensureWritableProject(p model.Project) error {
	if !p.Archived {
		return nil
	}
	return model.NewAppError(
		model.ErrCodeProjectArchived,
		fmt.Sprintf("project %s is archived and read-only", p.Key),
		fmt.Sprintf("Unarchive it first: `ptm project archive %s --unarchive` (MCP: ptm_project {action: \"update\", project: %q, archived: false}).", p.Key, p.Key),
	)
}

// resolveWritableProjectTx resolves a project that is about to be written to.
func resolveWritableProjectTx(ctx context.Context, tx *Tx, keyOrSlug string) (model.Project, error) {
	p, err := resolveProjectTx(ctx, tx, keyOrSlug)
	if err != nil {
		return model.Project{}, err
	}
	return p, ensureWritableProject(p)
}

// resolveWritableTaskTx resolves a task that is about to be written to (or that a new
// dependency would point at), refusing tasks in archived projects.
func resolveWritableTaskTx(ctx context.Context, tx *Tx, projectKey, ref string) (model.Task, error) {
	t, err := resolveTaskTx(ctx, tx, projectKey, ref)
	if err != nil {
		return model.Task{}, err
	}
	return t, ensureWritableProjectIDTx(ctx, tx, t.ProjectID)
}

// ensureWritableProjectIDTx is ensureWritableProject for a project known only by id.
func ensureWritableProjectIDTx(ctx context.Context, tx *Tx, projectID int64) error {
	var key string
	var archived int
	if err := tx.QueryRowContext(ctx, `SELECT key, archived FROM projects WHERE id = ?`, projectID).Scan(&key, &archived); err != nil {
		return err
	}
	return ensureWritableProject(model.Project{Key: key, Archived: archived != 0})
}

// ResolveTaskRef resolves either a full key ("LOW-42") or bare task number ("42" when projectKey is set)
// to its database task ID and canonical key.
func (s *Store) ResolveTaskRef(ctx context.Context, projectKey, ref string) (int64, string, error) {
	var id int64
	var key string
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		id = t.ID
		key = t.Key
		return nil
	})
	return id, key, err
}

func resolveTaskTx(ctx context.Context, tx *Tx, projectKey, ref string) (model.Task, error) {
	raw := strings.TrimSpace(ref)
	if raw == "" {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, "task reference is required", "Provide a task key such as LOW-12.")
	}

	canonicalKey := strings.ToUpper(raw)
	if num, err := strconv.ParseInt(raw, 10, 64); err == nil && num > 0 {
		if strings.TrimSpace(projectKey) == "" {
			return model.Task{}, model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("bare task number %q requires an active project", raw),
				"Use the full task key (e.g. LOW-42) or pass -p <PROJECT>.",
			)
		}
		proj, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return model.Task{}, err
		}
		canonicalKey = fmt.Sprintf("%s-%d", proj.Key, num)
	}

	t, err := scanTaskByQuery(ctx, tx, `
		SELECT `+taskSelectCols+taskFromJoins+`
		WHERE p.owner_id = ? AND UPPER(t.key) = UPPER(?)
		LIMIT 1
	`, tx.userID, canonicalKey)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Task{}, model.NewAppError(
			model.ErrCodeNotFound,
			fmt.Sprintf("task %q not found", ref),
			"Run `ptm list` or `ptm search` to find valid task keys.",
		)
	}
	if err != nil {
		return model.Task{}, err
	}
	return t, nil
}

const taskSelectCols = `
	t.id, t.project_id, p.key, t.task_num, t.key, t.parent_id, COALESCE(par.key, ''),
	t.title, t.description, t.acceptance_criteria, t.kind, t.status, t.owner_role, t.priority, t.difficulty,
	t.file_refs, t.verify_cmds, t.file_scope_policy, t.resolution, t.blocked_reason, t.review_after, t.wait_kind, t.wait_target, t.wait_then,
	t.needs_update, COALESCE(t.needs_update_source, ''), t.needs_update_origin_id,
	COALESCE(orig.key, ''), t.needs_update_reason, COALESCE(t.needs_update_at, ''),
	t.rolled_up_into_id, COALESCE(roll.key, ''),
	t.sort_order, t.version, t.created_at, t.updated_at, COALESCE(t.completed_at, ''),
	CASE WHEN t.status = 'in_progress' THEN COALESCE(ca.name, NULLIF(tc.holder, ''), '') ELSE '' END,
	CASE WHEN t.status = 'in_progress' THEN COALESCE(ca.last_active_at, NULLIF(tc.claimed_at, ''), '') ELSE '' END,
	ca.id IS NOT NULL
`

// ownedBy is the SQL predicate restricting projects (alias p) to the transaction's principal;
// append tx.UserID() to the query arguments. Queries that start from an already-resolved
// project id are scoped by that resolution and do not need it.
const ownedBy = ` p.owner_id = ? `

const taskFromJoins = `
	FROM tasks t
	JOIN projects p ON p.id = t.project_id
	LEFT JOIN tasks par ON par.id = t.parent_id
	LEFT JOIN tasks orig ON orig.id = t.needs_update_origin_id
	LEFT JOIN tasks roll ON roll.id = t.rolled_up_into_id
	LEFT JOIN task_claims tc ON tc.task_id = t.id
	LEFT JOIN agents ca ON ca.id = tc.agent_id AND ca.left_at IS NULL
`

func scanTask(sc rowScanner) (model.Task, error) {
	var t model.Task
	var parentID, originID, rolledUpIntoID sql.NullInt64
	var fileRefsJSON, verifyCmdsJSON string
	var needsUpdate int
	var staleSrc string
	var kindStr, statusStr, ownerStr, diffStr, fileScopeStr, waitKindStr string
	var prio int

	err := sc.Scan(
		&t.ID, &t.ProjectID, &t.ProjectKey, &t.TaskNum, &t.Key, &parentID, &t.ParentKey,
		&t.Title, &t.Description, &t.AcceptanceCriteria, &kindStr, &statusStr, &ownerStr, &prio, &diffStr,
		&fileRefsJSON, &verifyCmdsJSON, &fileScopeStr, &t.Resolution, &t.BlockedReason, &t.ReviewAfter, &waitKindStr, &t.WaitTarget, &t.WaitThen,
		&needsUpdate, &staleSrc, &originID,
		&t.NeedsUpdateOriginKey, &t.NeedsUpdateReason, &t.NeedsUpdateAt,
		&rolledUpIntoID, &t.RolledUpIntoKey,
		&t.SortOrder, &t.Version, &t.CreatedAt, &t.UpdatedAt, &t.CompletedAt,
		&t.ClaimedBy, &t.ClaimedLastActive, &t.ClaimLive,
	)
	if err != nil {
		return model.Task{}, err
	}
	if parentID.Valid {
		v := parentID.Int64
		t.ParentID = &v
	}
	if originID.Valid {
		v := originID.Int64
		t.NeedsUpdateOriginID = &v
	}
	if rolledUpIntoID.Valid {
		v := rolledUpIntoID.Int64
		t.RolledUpIntoID = &v
	}
	t.Kind = model.Kind(kindStr)
	t.Status = model.Status(statusStr)
	t.OwnerRole = model.OwnerRole(ownerStr)
	t.Priority = model.Priority(prio)
	t.Difficulty = model.Difficulty(diffStr)
	t.FileScopePolicy = model.FileScopePolicy(fileScopeStr)
	t.WaitKind = model.WaitKind(waitKindStr)
	t.NeedsUpdate = needsUpdate != 0
	t.NeedsUpdateSource = model.StaleSource(staleSrc)
	if fileRefsJSON != "" {
		if err := json.Unmarshal([]byte(fileRefsJSON), &t.FileRefs); err != nil {
			return model.Task{}, fmt.Errorf("store: decode file_refs for task %s: %w", t.Key, err)
		}
	}
	if t.FileRefs == nil {
		t.FileRefs = []string{}
	}
	if verifyCmdsJSON != "" {
		if err := json.Unmarshal([]byte(verifyCmdsJSON), &t.VerifyCmds); err != nil {
			return model.Task{}, fmt.Errorf("store: decode verify_cmds for task %s: %w", t.Key, err)
		}
	}
	if len(t.VerifyCmds) == 0 {
		t.VerifyCmds = nil
	}
	return t, nil
}

func scanTaskByQuery(ctx context.Context, tx *Tx, query string, args ...any) (model.Task, error) {
	row := tx.QueryRowContext(ctx, query, args...)
	return scanTask(row)
}

func queryTasksTx(ctx context.Context, tx *Tx, query string, args ...any) ([]model.Task, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func loadTagsForTasksTx(ctx context.Context, tx *Tx, tasks []model.Task) error {
	if len(tasks) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(tasks))
	idxMap := make(map[int64][]int, len(tasks))
	for i, t := range tasks {
		if tasks[i].Tags == nil {
			tasks[i].Tags = []string{}
		}
		ids = append(ids, t.ID)
		idxMap[t.ID] = append(idxMap[t.ID], i)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT tt.task_id, tg.name
		FROM task_tags tt
		JOIN tags tg ON tg.id = tt.tag_id
		WHERE tt.task_id IN (SELECT value FROM json_each(?))
		ORDER BY tg.name ASC
	`, idList(ids))
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var taskID int64
		var tagName string
		if err := rows.Scan(&taskID, &tagName); err != nil {
			return err
		}
		for _, idx := range idxMap[taskID] {
			tasks[idx].Tags = append(tasks[idx].Tags, tagName)
		}
	}
	return rows.Err()
}

func setTaskTagsTx(ctx context.Context, tx *Tx, projectID, taskID int64, rawTags []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_tags WHERE task_id = ?`, taskID); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(rawTags))
	for _, raw := range rawTags {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}

		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO tags(project_id, name) VALUES (?, ?)
		`, projectID, name); err != nil {
			return err
		}
		var tagID int64
		if err := tx.QueryRowContext(ctx, `
			SELECT id FROM tags WHERE project_id = ? AND name = ?
		`, projectID, name).Scan(&tagID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO task_tags(task_id, tag_id) VALUES (?, ?)
		`, taskID, tagID); err != nil {
			return err
		}
	}
	return nil
}

func logActivityTx(ctx context.Context, tx *Tx, projectID int64, taskID *int64, actorRole, actorName, action string, payload any) error {
	payloadJSON := "{}"
	if payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			payloadJSON = string(b)
		}
	}
	var tid any
	if taskID != nil {
		tid = *taskID
	}
	// An agent acting under its team name is the actor, not the connection's generic name
	// (feedback #16: every agent on the Pi logged as "local").
	if name := AgentFrom(ctx); name != "" && actorRole == string(model.OwnerAgent) {
		actorName = name
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO activity_log(project_id, task_id, user_id, actor_role, actor_name, action, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, projectID, tid, tx.userID, actorRole, actorName, action, payloadJSON, nowUTC())
	return err
}

func marshalFileRefs(refs []string) string {
	return marshalStringList(refs)
}

func marshalVerifyCmds(cmds []string) string {
	return marshalStringList(cmds)
}

func marshalStringList(items []string) string {
	clean := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		clean = append(clean, trimmed)
	}
	b, _ := json.Marshal(clean)
	return string(b)
}
