package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

const (
	// ghWaitCacheTTL is how long one gh_pr/gh_run answer from ptm-link is reused, so each
	// ptm_next does not send a command per wait.
	ghWaitCacheTTL = time.Minute
	// ghUnavailableTTL is how long a machine that said it has no gh is skipped.
	ghUnavailableTTL = 10 * time.Minute
	// ghWaitLinkTimeoutSec bounds the wait.gh command on ptm-link.
	ghWaitLinkTimeoutSec = 20
)

// ghWaitCache remembers recent wait.gh answers per user and target, and the machines
// whose ptm-link cannot run gh.
type ghWaitCache struct {
	mu      sync.Mutex
	answers map[ghWaitKey]ghWaitAnswer
	noGH    map[linkMachine]time.Time
}

type ghWaitKey struct {
	user   int64
	kind   model.WaitKind
	target string
}

type ghWaitAnswer struct {
	out []byte
	err error
	at  time.Time
}

// linkedMachines returns the machines with an open ptm-link stream of user, sorted.
func (a *App) linkedMachines(user int64) []string {
	a.linksMu.Lock()
	defer a.linksMu.Unlock()
	var out []string
	for mk, n := range a.linkMachines {
		if mk.user == user && n > 0 {
			out = append(out, mk.machine)
		}
	}
	slices.Sort(out)
	return out
}

// waitChecker returns the wait checker for user's stores on this hosted server: date waits
// here, gh_pr/gh_run waits through a connected ptm-link with gh (PTM-455). With no ptm-link
// connected nobody can check it, which the task then says (PTM-903).
func (a *App) waitChecker(user int64) store.WaitChecker {
	return linkWaitChecker{app: a, user: user}
}

type linkWaitChecker struct {
	app  *App
	user int64
}

func (c linkWaitChecker) CheckWait(ctx context.Context, kind model.WaitKind, target string) (store.WaitOutcome, string, error) {
	if kind != model.WaitGHPR && kind != model.WaitGHRun {
		return store.DateOnlyWaitChecker{}.CheckWait(ctx, kind, target)
	}
	if len(c.app.linkedMachines(c.user)) == 0 {
		return store.WaitPending, "", fmt.Errorf("no ptm-link is connected to check it%w", store.ErrWaitNobodyToAsk)
	}
	// LocalWaitChecker interprets gh's answer; only running gh moves to ptm-link, which
	// rebuilds the same read-only command from kind and target itself.
	return store.LocalWaitChecker{RunGH: func(ctx context.Context, _ ...string) ([]byte, error) {
		return c.app.linkGH(ctx, c.user, kind, target)
	}}.CheckWait(ctx, kind, target)
}

// linkGH runs one gh_pr/gh_run check on a connected ptm-link of user's that has gh, reusing
// an answer from the last minute.
func (a *App) linkGH(ctx context.Context, user int64, kind model.WaitKind, target string) ([]byte, error) {
	key := ghWaitKey{user: user, kind: kind, target: target}
	now := time.Now()
	a.ghWaits.mu.Lock()
	if ans, ok := a.ghWaits.answers[key]; ok && now.Sub(ans.at) < ghWaitCacheTTL {
		a.ghWaits.mu.Unlock()
		return ans.out, ans.err
	}
	a.ghWaits.mu.Unlock()

	out, err, cache := a.askLinksForGH(ctx, user, kind, target)
	if cache {
		a.ghWaits.mu.Lock()
		if a.ghWaits.answers == nil {
			a.ghWaits.answers = map[ghWaitKey]ghWaitAnswer{}
		}
		for k, v := range a.ghWaits.answers { // drop stale entries so the map stays small
			if now.Sub(v.at) >= ghWaitCacheTTL {
				delete(a.ghWaits.answers, k)
			}
		}
		a.ghWaits.answers[key] = ghWaitAnswer{out: out, err: err, at: time.Now()}
		a.ghWaits.mu.Unlock()
	}
	return out, err
}

// askLinksForGH tries user's connected machines in order until one runs gh. cache reports
// whether the answer is worth reusing (not when no machine had gh, so a new one is tried at once).
func (a *App) askLinksForGH(ctx context.Context, user int64, kind model.WaitKind, target string) (out []byte, err error, cache bool) {
	payload, _ := json.Marshal(model.WaitGHPayload{Kind: kind, Target: target})
	errNoGH := fmt.Errorf("no connected ptm-link has gh%w", store.ErrWaitNobodyToAsk)
	for _, machine := range a.linkedMachines(user) {
		if a.machineLacksGH(user, machine) {
			continue
		}
		res, runErr := a.RunLinkCommand(ctx, user, machine, model.LinkCommand{
			Kind: model.LinkCmdWaitGH, Payload: payload, TimeoutSec: ghWaitLinkTimeoutSec,
		})
		if runErr != nil { // timed out or failed: reused for a minute so a slow link costs one wait a minute
			return nil, runErr, true
		}
		if !res.OK {
			if res.ErrorCode == model.ErrCodeGHUnavailable || res.ErrorCode == "UNSUPPORTED_COMMAND" {
				a.markNoGH(user, machine) // no gh there, or a ptm-link too old for wait.gh
				continue
			}
			return nil, fmt.Errorf("%s on %s: %s", model.LinkCmdWaitGH, machine, strings.TrimSpace(res.Error)), true
		}
		var r model.WaitGHResult
		if err := json.Unmarshal(res.Result, &r); err != nil {
			return nil, fmt.Errorf("%s on %s: %w", model.LinkCmdWaitGH, machine, err), true
		}
		return []byte(r.Output), nil, true
	}
	return nil, errNoGH, false
}

func (a *App) machineLacksGH(user int64, machine string) bool {
	a.ghWaits.mu.Lock()
	defer a.ghWaits.mu.Unlock()
	at, ok := a.ghWaits.noGH[linkMachine{user, machine}]
	return ok && time.Since(at) < ghUnavailableTTL
}

func (a *App) markNoGH(user int64, machine string) {
	a.ghWaits.mu.Lock()
	defer a.ghWaits.mu.Unlock()
	if a.ghWaits.noGH == nil {
		a.ghWaits.noGH = map[linkMachine]time.Time{}
	}
	a.ghWaits.noGH[linkMachine{user, machine}] = time.Now()
}
