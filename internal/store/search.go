package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"ptm/internal/model"
)

// SearchOptions configures SearchWithOptions.
type SearchOptions struct {
	ProjectKey  string
	AllProjects bool
	Query       string
	Mode        string // word (default), prefix, substring
	// MaxResults caps the matches loaded (default 1000).
	MaxResults int
	// Filter narrows the matches; its scope and IncludeRolledUp do not apply.
	Filter ListTasksFilter
}

// Search performs word-mode search (see SearchWithOptions) capped at 100 results.
func (s *Store) Search(ctx context.Context, projectKey string, allProjects bool, query string) ([]model.Task, error) {
	return s.SearchWithOptions(ctx, SearchOptions{ProjectKey: projectKey, AllProjects: allProjects, Query: query, MaxResults: 100})
}

// SearchWithOptions finds tasks by key, full text (title weighted highest), file refs and tags.
// Results are ordered: exact key, text matches by relevance, then file-ref/tag/key matches.
func (s *Store) SearchWithOptions(ctx context.Context, opts SearchOptions) ([]model.Task, error) {
	// A NUL byte would end the FTS5 expression early and fail as an SQL error.
	q := strings.TrimSpace(strings.ReplaceAll(opts.Query, "\x00", " "))
	if q == "" {
		return []model.Task{}, nil
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = SearchWord
	}
	if mode != SearchWord && mode != SearchPrefix && mode != SearchSubstring {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid search mode %q", opts.Mode), "Valid modes: word, prefix, substring.")
	}
	maxResults := opts.MaxResults
	if maxResults <= 0 {
		maxResults = 1000
	}
	projectKey, allProjects := opts.ProjectKey, opts.AllProjects

	var out []model.Task
	err := s.withReadTx(ctx, func(tx *Tx) error {
		projFilter := " AND" + ownedBy
		projArgs := []any{tx.userID}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			projFilter += " AND t.project_id = ?"
			projArgs = append(projArgs, p.ID)
		} else {
			projFilter += " AND p.archived = 0"
		}
		filter := opts.Filter
		filter.ProjectKey = projectKey
		conds, condArgs, err := filter.conditionsTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, c := range conds {
			projFilter += " AND " + c
		}
		projArgs = append(projArgs, condArgs...)

		seen := make(map[int64]bool)
		appendNew := func(tasks []model.Task) {
			for _, t := range tasks {
				if !seen[t.ID] {
					seen[t.ID] = true
					out = append(out, t)
				}
			}
		}

		// 1. Exact task key match first (bare numbers resolve within the active project).
		keyQuery := strings.ToUpper(q)
		if n, err := strconv.ParseInt(q, 10, 64); err == nil && n > 0 && !allProjects {
			if p, err := resolveProjectTx(ctx, tx, projectKey); err == nil {
				keyQuery = fmt.Sprintf("%s-%d", p.Key, n)
			}
		}
		keyArgs := append([]any{keyQuery}, projArgs...)
		keyMatches, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE UPPER(t.key) = ?`+projFilter, keyArgs...)
		if err != nil {
			return err
		}
		appendNew(keyMatches)

		likePat := "%" + escapeLike(q) + "%"

		// 2. Text: FTS5 whole-word (or prefix) match, title weighted highest. Substring mode
		// uses LIKE over the same columns instead, since FTS cannot match inside words.
		if mode == SearchSubstring {
			likeArgs := append([]any{likePat, likePat, likePat, likePat, likePat}, projArgs...)
			likeMatches, err := queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				WHERE (
					t.title LIKE ? ESCAPE '\'
					OR t.description LIKE ? ESCAPE '\'
					OR t.acceptance_criteria LIKE ? ESCAPE '\'
					OR t.resolution LIKE ? ESCAPE '\'
					OR t.needs_update_reason LIKE ? ESCAPE '\'
				)`+projFilter+`
				ORDER BY (t.title LIKE ? ESCAPE '\') DESC, t.updated_at DESC
				LIMIT ?
			`, append(likeArgs, likePat, maxResults)...)
			if err != nil {
				return err
			}
			appendNew(likeMatches)
		} else if ftsExpr := buildSafeFTSQuery(q, mode == SearchPrefix); ftsExpr != "" {
			ftsArgs := append([]any{ftsExpr}, projArgs...)
			ftsMatches, err := queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				JOIN tasks_fts ON tasks_fts.rowid = t.id
				WHERE tasks_fts MATCH ?`+projFilter+`
				ORDER BY bm25(tasks_fts, 10.0, 2.0, 1.0, 1.0, 1.0) ASC
				LIMIT ?
			`, append(ftsArgs, maxResults)...)
			if err != nil {
				// Don't silently fall back to partial results if the FTS index is broken.
				return fmt.Errorf("full-text search: %w", err)
			}
			appendNew(ftsMatches)
		}

		// 3. Keys, file refs and tags: prefilter with LIKE, then apply the mode's matching rule.
		metaArgs := append([]any{likePat, likePat, likePat}, projArgs...)
		candidates, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE (
				t.key LIKE ? ESCAPE '\'
				OR t.file_refs LIKE ? ESCAPE '\'
				OR EXISTS (
					SELECT 1 FROM task_tags tt
					JOIN tags tg ON tg.id = tt.tag_id
					WHERE tt.task_id = t.id AND tg.name LIKE ? ESCAPE '\'
				)
			)`+projFilter+`
			ORDER BY t.updated_at DESC
		`, metaArgs...)
		if err != nil {
			return err
		}
		if err := loadTagsForTasksTx(ctx, tx, candidates); err != nil {
			return err
		}
		var metaMatches []model.Task
		for _, t := range candidates {
			if seen[t.ID] {
				continue
			}
			if metaMatch(t, q, mode) {
				metaMatches = append(metaMatches, t)
			}
		}
		appendNew(metaMatches)

		if len(out) > maxResults {
			out = out[:maxResults]
		}

		if err := loadTagsForTasksTx(ctx, tx, out); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, out); err != nil {
			return err
		}
		out = filter.keep(out)
		return nil
	})
	if out == nil {
		out = []model.Task{}
	}
	return out, err
}

// metaMatch applies the search mode to a task's key, file refs and tags.
func metaMatch(t model.Task, q, mode string) bool {
	lq := strings.ToLower(q)
	punct := strings.IndexFunc(lq, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) >= 0
	switch mode {
	case SearchSubstring:
		if strings.Contains(strings.ToLower(t.Key), lq) {
			return true
		}
		for _, f := range t.FileRefs {
			if strings.Contains(strings.ToLower(f), lq) {
				return true
			}
		}
		for _, tag := range t.Tags {
			if strings.Contains(strings.ToLower(tag), lq) {
				return true
			}
		}
		return false
	}
	prefix := mode == SearchPrefix
	eq := func(word string) bool {
		word = strings.ToLower(word)
		if prefix {
			return strings.HasPrefix(word, lq)
		}
		return word == lq
	}
	if prefix && strings.HasPrefix(strings.ToLower(t.Key), lq) {
		return true
	}
	for _, f := range t.FileRefs {
		lf := strings.ToLower(f)
		if punct && strings.Contains(lf, lq) {
			return true // path-like query: substring of the path
		}
		if i := strings.Index(lf, ":"); i > 0 {
			lf = lf[:i] // drop ":symbol" / ":line"
		}
		for _, seg := range strings.Split(lf, "/") {
			stem := seg
			if dot := strings.LastIndex(seg, "."); dot > 0 {
				stem = seg[:dot]
			}
			if eq(seg) || eq(stem) {
				return true
			}
		}
	}
	for _, tag := range t.Tags {
		lt := strings.ToLower(tag)
		if punct && strings.Contains(lt, lq) {
			return true
		}
		if eq(lt) {
			return true
		}
		for _, w := range strings.FieldsFunc(lt, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			if eq(w) {
				return true
			}
		}
	}
	return false
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func buildSafeFTSQuery(q string, prefix bool) string {
	fields := strings.Fields(q)
	if len(fields) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		clean := strings.ReplaceAll(f, `"`, `""`)
		if clean != "" {
			tok := `"` + clean + `"`
			if prefix {
				tok += "*"
			}
			quoted = append(quoted, tok)
		}
	}
	return strings.Join(quoted, " AND ")
}
