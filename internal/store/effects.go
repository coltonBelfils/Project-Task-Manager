package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"ptm/internal/model"
)

// Side-effect reporting.
//
// Many writes change tasks other than the one named: completing the last child auto-completes
// its parent, adding a child to a done parent reopens it, finishing a dependency unblocks its
// dependents, moving a task under a blocked parent blocks it. Rather than threading every such
// change through each store method, a caller that wants a report attaches a recorder to the
// context (WithEffects). Every write transaction run with that context then snapshots task
// states before and after and records the difference.

type effectsRecorderKey struct{}

type skipFileRefCheckKey struct{}

// WithSkipFileRefCheck disables server-side filesystem checking of file_refs (for remote
// callers whose workspace lives on another computer).
func WithSkipFileRefCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipFileRefCheckKey{}, true)
}

func skipFileRefCheck(ctx context.Context) bool {
	v, _ := ctx.Value(skipFileRefCheckKey{}).(bool)
	return v
}

func isLocalDir(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// EffectsRecorder accumulates side effects across the write transactions run with its context.
type EffectsRecorder struct {
	mu   sync.Mutex
	list []model.WriteEffects
}

// WithEffects returns a context that records write side effects into the returned recorder.
func WithEffects(ctx context.Context) (context.Context, *EffectsRecorder) {
	rec := &EffectsRecorder{}
	return context.WithValue(ctx, effectsRecorderKey{}, rec), rec
}

func effectsRecorderFrom(ctx context.Context) *EffectsRecorder {
	rec, _ := ctx.Value(effectsRecorderKey{}).(*EffectsRecorder)
	return rec
}

func (r *EffectsRecorder) add(e model.WriteEffects) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, e)
}

// Effects merges everything recorded so far, leaving out the given keys (normally the tasks the
// caller acted on directly, whose own change is the point of the call, not a side effect).
func (r *EffectsRecorder) Effects(exclude ...string) model.WriteEffects {
	r.mu.Lock()
	defer r.mu.Unlock()
	skip := make(map[string]bool, len(exclude))
	for _, k := range exclude {
		skip[k] = true
	}
	var out model.WriteEffects
	addKeys := func(dst *[]string, src []string) {
		for _, k := range src {
			if !skip[k] && !containsString(*dst, k) {
				*dst = append(*dst, k)
			}
		}
	}
	addRefs := func(dst *[]model.EffectRef, src []model.EffectRef) {
		for _, ref := range src {
			if skip[ref.Key] {
				continue
			}
			dup := false
			for _, have := range *dst {
				if have.Key == ref.Key {
					dup = true
					break
				}
			}
			if !dup {
				*dst = append(*dst, ref)
			}
		}
	}
	for _, e := range r.list {
		addKeys(&out.AutoCompleted, e.AutoCompleted)
		addKeys(&out.Reopened, e.Reopened)
		addKeys(&out.Cancelled, e.Cancelled)
		addKeys(&out.FlaggedStale, e.FlaggedStale)
		addRefs(&out.NewlyUnblocked, e.NewlyUnblocked)
		addRefs(&out.NewlyBlocked, e.NewlyBlocked)
	}
	// A task unblocked by one step of a batch and blocked again by a later one (or the reverse)
	// has no net change worth reporting.
	out.NewlyUnblocked, out.NewlyBlocked = cancelOut(out.NewlyUnblocked, out.NewlyBlocked)
	return out
}

func cancelOut(a, b []model.EffectRef) ([]model.EffectRef, []model.EffectRef) {
	inA := map[string]bool{}
	for _, r := range a {
		inA[r.Key] = true
	}
	inB := map[string]bool{}
	for _, r := range b {
		inB[r.Key] = true
	}
	filter := func(refs []model.EffectRef, other map[string]bool) []model.EffectRef {
		var out []model.EffectRef
		for _, r := range refs {
			if !other[r.Key] {
				out = append(out, r)
			}
		}
		return out
	}
	return filter(a, inB), filter(b, inA)
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

type effectsTaskState struct {
	key         string
	title       string
	status      model.Status
	needsUpdate bool
	isLeaf      bool
	waiting     bool // blocked by an unfinished dependency or an external block on itself or an ancestor
	sortKey     int64
}

type effectsSnapshot map[int64]effectsTaskState

func snapshotForEffectsTx(ctx context.Context, tx *Tx) (effectsSnapshot, error) {
	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	byID, childrenOf, depsOf := g.byID, g.childrenOf, g.depsOf
	selfWaiting := func(id int64) bool {
		if byID[id].status == model.StatusBlocked {
			return true
		}
		for _, d := range depsOf[id] {
			if dep, ok := byID[d]; ok && dep.status != model.StatusDone {
				return true
			}
		}
		return false
	}
	memo := make(map[int64]bool, len(byID))
	var chainWaiting func(id int64, depth int) bool
	chainWaiting = func(id int64, depth int) bool {
		if v, ok := memo[id]; ok {
			return v
		}
		lt, ok := byID[id]
		if !ok || depth > 1000 {
			return false
		}
		w := selfWaiting(id)
		if !w && lt.parentID != nil {
			w = chainWaiting(*lt.parentID, depth+1)
		}
		memo[id] = w
		return w
	}
	snap := make(effectsSnapshot, len(byID))
	for id, lt := range byID {
		open := 0
		for _, c := range childrenOf[id] {
			if byID[c].status != model.StatusCancelled {
				open++
			}
		}
		snap[id] = effectsTaskState{
			key:         lt.key,
			title:       lt.title,
			status:      lt.status,
			needsUpdate: lt.needsUpdate,
			isLeaf:      open == 0,
			waiting:     chainWaiting(id, 0),
			sortKey:     id,
		}
	}
	return snap, nil
}

func diffEffects(before, after effectsSnapshot) model.WriteEffects {
	var e model.WriteEffects
	ids := make([]int64, 0, len(after))
	for id := range after {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		a := after[id]
		b, existed := before[id]
		if !existed {
			continue // newly created tasks are reported by the caller, not as side effects
		}
		switch {
		case b.status != model.StatusDone && a.status == model.StatusDone:
			e.AutoCompleted = append(e.AutoCompleted, a.key)
		case b.status == model.StatusDone && !a.status.IsTerminal():
			e.Reopened = append(e.Reopened, a.key)
		case !b.status.IsTerminal() && a.status == model.StatusCancelled:
			e.Cancelled = append(e.Cancelled, a.key)
		}
		if !b.needsUpdate && a.needsUpdate {
			e.FlaggedStale = append(e.FlaggedStale, a.key)
		}
		if a.status.IsTerminal() || !a.isLeaf {
			continue
		}
		bOpen := !b.status.IsTerminal()
		switch {
		case b.waiting && !a.waiting && bOpen:
			e.NewlyUnblocked = append(e.NewlyUnblocked, model.EffectRef{Key: a.key, Title: a.title})
		case !b.waiting && a.waiting && bOpen:
			e.NewlyBlocked = append(e.NewlyBlocked, model.EffectRef{Key: a.key, Title: a.title})
		case b.waiting && !a.waiting && !bOpen:
			// Reopened into a ready state: already reported as reopened.
		}
	}
	return e
}

// missingFileRefs returns the file refs that look like paths but do not exist under root.
// Refs may carry a ":symbol" or ":line" suffix, which is ignored. Globs, URLs and refs that do
// not look like paths are skipped. An empty or non-local root disables the check.
func missingFileRefs(root string, refs []string) []string {
	if !isLocalDir(root) {
		return nil
	}
	var missing []string
	for _, ref := range refs {
		p := strings.TrimSpace(ref)
		if p == "" || strings.Contains(p, "://") || strings.ContainsAny(p, "*?[") {
			continue
		}
		if i := strings.Index(p, ":"); i > 0 {
			p = p[:i]
		}
		if i := strings.Index(p, "#"); i > 0 {
			p = p[:i]
		}
		if !strings.ContainsAny(p, "/.") {
			continue // a bare symbol name, not a path
		}
		full := p
		if !filepath.IsAbs(full) {
			full = filepath.Join(root, p)
		}
		if _, err := os.Stat(full); err != nil && errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, ref)
		}
	}
	return missing
}
