package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
)

// Capability escalation (PTM-318 and its 2026-12-10 amendment, spec §5.6). When a worker run
// fails, the work so far is checkpointed on the same branch and worktree, and then:
//  1. triage without a model: an environment or flaky failure retries on the same band once;
//     an unclear spec or a task that is too large goes to the user;
//  2. consult: one bounded, read-only run at consult_band, preferring another model company,
//     returns a diagnosis, a plan, a recommended band, and whether to move laterally;
//  3. retry once on the original band with that plan (another company's model if the failure
//     looked model-specific);
//  4. if that fails, one move (max_escalations): jump to the recommended band, or go lateral to
//     another company's model in the same band or one away;
//  5. still failing: ask the user.
// Each step is a new run whose parent_run_id is the run it follows, and whose move says which
// step it is.

// Advice is a consult's answer, the JSON object at the end of its report.
type Advice struct {
	Diagnosis     string `json:"diagnosis"`
	Plan          string `json:"plan"`
	Band          int    `json:"band"`
	Lateral       bool   `json:"lateral"`
	ModelSpecific bool   `json:"model_specific"`
}

// ParseAdvice finds the last JSON object in a consult's report that looks like Advice.
func ParseAdvice(report string) (Advice, bool) {
	var a Advice
	_, ok := lastObject(report, func(raw []byte, m map[string]json.RawMessage) bool {
		_, hasPlan := m["plan"]
		_, hasBand := m["band"]
		_, hasDiag := m["diagnosis"]
		a = Advice{}
		return (hasPlan || hasBand || hasDiag) && json.Unmarshal(raw, &a) == nil
	})
	if !ok {
		return Advice{}, false
	}
	return a, true
}

// Triage verdicts.
const (
	TriageFlaky      = "flaky"      // environment or flaky: retry on the same band
	TriageUnclear    = "unclear"    // the spec is unclear: ask the user
	TriageTooLarge   = "too_large"  // the task should be split: ask the user
	TriageCapability = "capability" // the model could not do it: consult
)

var (
	flakySigns = []string{"connection refused", "connection reset", "econnreset", "network is unreachable", "no space left on device",
		"could not resolve host", "temporary failure in name resolution", "i/o timeout", "tls handshake timeout",
		"context deadline exceeded", "signal: killed", "text file busy", "resource temporarily unavailable"}
	unclearSigns  = []string{"unclear", "ambiguous", "underspecified", "under-specified", "not specified", "need clarification", "needs clarification", "conflicting requirements", "which option"}
	tooLargeSigns = []string{"too large", "too big", "should be split", "split this", "split the task", "multiple tasks", "several tasks"}
)

func containsAny(s string, signs []string) bool {
	for _, k := range signs {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// Triage classifies a failure without a model.
func Triage(f Failure) string {
	text := strings.ToLower(f.Reason + "\n" + f.Evidence)
	if f.Trigger == TriggerWorker {
		said := strings.ToLower(f.Reason)
		if strings.Contains(said, model.WorkerEscalatedError) {
			said = text // an API worker's own words are the evidence, under a fixed reason
		}
		switch {
		case containsAny(said, tooLargeSigns):
			return TriageTooLarge
		case containsAny(said, unclearSigns):
			return TriageUnclear
		}
	}
	if f.Trigger != TriggerScope && containsAny(text, flakySigns) {
		return TriageFlaky
	}
	return TriageCapability
}

// fail handles a run that cannot finish as it is.
func (o *Orchestrator) fail(ctx context.Context, run model.DispatchRun, f Failure) (model.DispatchRun, error) {
	if run.Role == model.RoleConsult {
		return o.consultFailed(ctx, run, f)
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	if f.Trigger != TriggerLaunch {
		run, _ = o.saveWork(ctx, run, t, "WIP before escalating")
	}
	switch f.Trigger {
	case TriggerLaunch, TriggerMerge, TriggerLost: // infrastructure, not the model's capability
		return o.giveUp(ctx, run, f, o.history(ctx, t))
	}
	summary := fmt.Sprintf("Failed (%s): %s", f.Trigger, f.Reason)
	if f.Evidence != "" {
		summary += "\n\nEvidence:\n" + f.Evidence
	}
	run, err = o.transition(ctx, run, Transition{To: stepEscalating, Set: model.DispatchRunPatch{Summary: &summary, StatusNote: ptr(f.Trigger + ": " + f.Reason)}})
	if err != nil {
		return run, err
	}
	settings, err := o.Store.Settings(ctx, run.ProjectKey)
	if err != nil {
		return run, err
	}
	stage := o.stage(ctx, run)
	moving := stage == model.MovePlanRetry || stage == model.MoveJump || stage == model.MoveLateral
	triage := Triage(f)
	if moving || triage != TriageFlaky || stage == model.MoveTriageRetry {
		// Everything but a flaky failure's one same-band retry says the model fell short: its
		// attempt counts as a failure for band calibration (PTM-440).
		if err := o.Store.MarkEscalated(ctx, run.ID, f.Trigger+": "+f.Reason); err != nil {
			return run, err
		}
	}
	if moving {
		return o.move(ctx, run, t, f, settings)
	}
	switch triage {
	case TriageFlaky:
		if stage != model.MoveTriageRetry {
			return o.retry(ctx, run, t, model.MoveTriageRetry, false, "")
		}
	case TriageUnclear:
		f.Reason = "the worker found the task unclear: " + f.Reason
		return o.giveUp(ctx, run, f, o.history(ctx, t))
	case TriageTooLarge:
		f.Reason = "the worker found the task too large and suggests splitting it: " + f.Reason
		return o.giveUp(ctx, run, f, o.history(ctx, t))
	}
	return o.consult(ctx, run, t, settings, f)
}

// stage is the escalation step a run belongs to: a failover or resumed run continues the
// step of the run it took over from.
func (o *Orchestrator) stage(ctx context.Context, run model.DispatchRun) string {
	for i := 0; i < 20 && (run.Move == model.MoveFailover || run.Move == model.MoveResume) && run.FailoverFromRunID != nil; i++ {
		prev, err := o.Store.Run(ctx, *run.FailoverFromRunID)
		if err != nil {
			break
		}
		run = prev
	}
	return run.Move
}

// finishFailed ends a failed worker run that escalation continues past, and returns it as it
// now is. It fails (moved) when something else moved the run first: the caller stops there
// rather than continue past a run it no longer owns.
func (o *Orchestrator) finishFailed(ctx context.Context, run model.DispatchRun, why string) (model.DispatchRun, error) {
	return o.transition(ctx, run, Transition{To: stepFailed, Set: withNote(why)})
}

// retry starts the failed run's successor on its band and machine: the same model unless
// avoidCompany is set, in which case another company's model when one is available.
func (o *Orchestrator) retry(ctx context.Context, failed model.DispatchRun, t model.Task, move string, avoidCompany bool, holder string) (model.DispatchRun, error) {
	profiles, err := o.Store.Profiles(ctx, t.ProjectKey)
	if err != nil {
		return failed, err
	}
	var plan Plan
	if avoidCompany {
		plan, err = o.route(ctx, t, routeOpts{band: failed.Band, machine: failed.Machine, exclude: CompanyExclusions(profiles, ModelCompany(failed.Model))})
		if err != nil {
			return failed, err
		}
	}
	if !avoidCompany || plan.Deferred {
		if plan, err = o.route(ctx, t, routeOpts{band: failed.Band, machine: failed.Machine}); err != nil {
			return failed, err
		}
	}
	if plan.Deferred {
		return o.giveUp(ctx, failed, Failure{Trigger: TriggerVerify, Reason: "no candidate to retry on: " + plan.DeferReason}, o.history(ctx, t))
	}
	c := plan.Candidates[0]
	if !avoidCompany {
		for _, cand := range plan.Candidates {
			if cand.Profile.Provider == failed.Provider && cand.Profile.ModelSlug == failed.Model && cand.Profile.Effort == failed.Effort {
				c = cand
				break
			}
		}
	}
	return o.successor(ctx, failed, t, plan, c, move, holder)
}

// successor ends failed and starts the next worker run on the same branch and worktree.
func (o *Orchestrator) successor(ctx context.Context, failed model.DispatchRun, t model.Task, plan Plan, c Candidate, move, holder string) (model.DispatchRun, error) {
	if holder == "" {
		holder = o.holder(ctx, t, failed)
	}
	failed, err := o.finishFailed(ctx, failed, "followed by a "+move+" run")
	if err != nil {
		return failed, err
	}
	next, err := o.start(ctx, t, plan, c, startOpts{prev: &failed, role: model.RoleWorker, move: move, releaseAgent: holder})
	if err != nil {
		return o.giveUp(ctx, failed, Failure{Trigger: TriggerLaunch, Reason: "could not start the " + move + " run: " + err.Error()}, o.history(ctx, t))
	}
	return next, nil
}

// holder is the dispatch agent holding the task: the current claimant when it is the agent of
// one of the task's worker runs, else run's. An agent that took the task over outside dispatch
// is never named: it keeps the task, and the next run's claim fails.
func (o *Orchestrator) holder(ctx context.Context, t model.Task, run model.DispatchRun) string {
	if cur, err := o.Store.Task(ctx, t.ProjectKey, t.Key); err == nil && cur.Status == model.StatusInProgress && cur.ClaimedBy != "" {
		if runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false); err == nil {
			for _, r := range runs {
				if r.Role == model.RoleWorker && strings.EqualFold(r.AgentName, cur.ClaimedBy) {
					return cur.ClaimedBy
				}
			}
		}
	}
	return run.AgentName
}

// consult starts the read-only diagnosis run at consult_band, preferring another company. It
// skips models that already broke on this task, and after MaxConsultTries consults for the
// failed run it makes the move without advice. It does nothing once the failed run no longer
// waits for its escalation (the user cancelled it, say).
func (o *Orchestrator) consult(ctx context.Context, failed model.DispatchRun, t model.Task, settings model.DispatchSettings, f Failure) (model.DispatchRun, error) {
	failed, err := o.Store.Run(ctx, failed.ID)
	if err != nil || failed.State != model.RunEscalating {
		return failed, err
	}
	runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
	if err != nil {
		return failed, err
	}
	runs = sinceDispatched(runs)
	tries := 0
	for _, r := range runs {
		if r.Role == model.RoleConsult && !isReview(r) && r.ParentRunID != nil && *r.ParentRunID == failed.ID {
			tries++
		}
	}
	if tries >= MaxConsultTries {
		return o.move(ctx, failed, t, f, settings)
	}
	broken := brokenModels(runs)
	band := settings.ConsultBand
	if !model.ValidBand(band, false) {
		band = model.DefaultConsultBand
	}
	profiles, err := o.Store.Profiles(ctx, t.ProjectKey)
	if err != nil {
		return failed, err
	}
	plan, err := o.route(ctx, t, routeOpts{band: band, machine: failed.Machine,
		exclude: append(CompanyExclusions(profiles, ModelCompany(failed.Model)), broken...)})
	if err != nil {
		return failed, err
	}
	if plan.Deferred {
		if plan, err = o.route(ctx, t, routeOpts{band: band, machine: failed.Machine, exclude: broken}); err != nil {
			return failed, err
		}
	}
	if plan.Deferred { // no consult possible: make the move without its advice
		return o.move(ctx, failed, t, f, settings)
	}
	consult, err := o.start(ctx, t, plan, plan.Candidates[0], startOpts{prev: &failed, role: model.RoleConsult, move: model.MoveConsult})
	if err != nil {
		return o.move(ctx, failed, t, f, settings)
	}
	_ = o.note(ctx, failed, fmt.Sprintf("%s; consulting in run %d", f.Trigger, consult.ID))
	return consult, nil
}

// consultFinished takes a consult's advice and retries the failed run's band with its plan.
func (o *Orchestrator) consultFinished(ctx context.Context, consult model.DispatchRun, rep model.WorkerReport) (model.DispatchRun, error) {
	if isReview(consult) {
		return o.reviewFinished(ctx, consult, rep)
	}
	advice, ok := ParseAdvice(rep.Summary)
	if !ok {
		advice = Advice{Diagnosis: "the consult gave no structured advice", Plan: strings.TrimSpace(rep.Summary)}
	}
	raw, _ := json.Marshal(advice)
	consult, err := o.transition(ctx, consult, Transition{To: stepSucceeded, Set: model.DispatchRunPatch{Summary: ptr(string(raw)),
		StatusNote: ptr(fmt.Sprintf("advice: band %d, lateral %v, model-specific %v", advice.Band, advice.Lateral, advice.ModelSpecific))}})
	if err != nil {
		return consult, err
	}
	o.leaveConsult(ctx, consult)
	if consult.ParentRunID == nil {
		return consult, nil
	}
	failed, err := o.Store.Run(ctx, *consult.ParentRunID)
	if err != nil || failed.State != model.RunEscalating {
		return consult, err // the failed worker moved on (cancelled, say): the advice is moot
	}
	t, err := o.Store.Task(ctx, failed.ProjectKey, failed.TaskKey)
	if err != nil {
		return consult, err
	}
	return o.retry(ctx, failed, t, model.MovePlanRetry, advice.ModelSpecific, "")
}

// leaveConsult takes a finished consult's agent off the team (it never held the task).
func (o *Orchestrator) leaveConsult(ctx context.Context, consult model.DispatchRun) {
	_ = o.Store.Release(ctx, consult.ProjectKey, "", consult.AgentName, "")
}

// consultFailed continues escalation without the consult's advice.
func (o *Orchestrator) consultFailed(ctx context.Context, consult model.DispatchRun, f Failure) (model.DispatchRun, error) {
	if isReview(consult) {
		consult, err := o.finishFailed(ctx, consult, "review failed: "+f.Reason)
		if err != nil {
			return consult, err
		}
		return o.reviewEnded(ctx, consult, "failed ("+f.Trigger+"): "+f.Reason, true)
	}
	consult, err := o.finishFailed(ctx, consult, "consult failed: "+f.Reason)
	if err != nil {
		return consult, err
	}
	return o.withoutAdvice(ctx, consult, f)
}

// withoutAdvice makes the failed run's escalation move after its consult ended without advice.
func (o *Orchestrator) withoutAdvice(ctx context.Context, consult model.DispatchRun, f Failure) (model.DispatchRun, error) {
	if isReview(consult) {
		return o.reviewEnded(ctx, consult, "stopped without a verdict: "+f.Reason, false) // the user cancelled it
	}
	o.leaveConsult(ctx, consult)
	if consult.ParentRunID == nil {
		return consult, nil
	}
	failed, err := o.Store.Run(ctx, *consult.ParentRunID)
	if err != nil || failed.State != model.RunEscalating {
		return consult, err
	}
	t, err := o.Store.Task(ctx, failed.ProjectKey, failed.TaskKey)
	if err != nil {
		return consult, err
	}
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return consult, err
	}
	return o.move(ctx, failed, t, f, settings)
}

// resumeEscalation takes the next step of a run that stayed escalating for StuckAfter while no
// consult of it was going (the server stopped between two steps, or a step failed): the retry
// its last consult advised, the move when that consult gave no advice, else what fail would do.
func (o *Orchestrator) resumeEscalation(ctx context.Context, failed model.DispatchRun) error {
	if !o.stuck(failed) {
		return nil
	}
	t, err := o.Store.Task(ctx, failed.ProjectKey, failed.TaskKey)
	if err != nil {
		return err
	}
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return err
	}
	runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
	if err != nil {
		return err
	}
	f := Failure{Trigger: TriggerVerify, Reason: orDefault(failed.StatusNote, "the escalation was interrupted")}
	for _, r := range runs { // newest first
		if r.Role != model.RoleConsult || isReview(r) || r.ParentRunID == nil || *r.ParentRunID != failed.ID {
			continue
		}
		switch {
		case !model.RunStateTerminal(r.State) || !o.stuck(r):
			return nil // still going, or whoever ended it is taking the next step
		case r.State == model.RunSucceeded:
			var a Advice
			_ = json.Unmarshal([]byte(r.Summary), &a)
			_, err = o.retry(ctx, failed, t, model.MovePlanRetry, a.ModelSpecific, "")
			return err
		}
		_, err = o.move(ctx, failed, t, f, settings)
		return err
	}
	if s := o.stage(ctx, failed); s == model.MovePlanRetry || s == model.MoveJump || s == model.MoveLateral {
		_, err = o.move(ctx, failed, t, f, settings)
		return err
	}
	_, err = o.consult(ctx, failed, t, settings, f)
	return err
}

// stuck reports whether nothing has changed run for StuckAfter.
func (o *Orchestrator) stuck(run model.DispatchRun) bool {
	at, err := time.Parse(time.RFC3339Nano, run.UpdatedAt)
	return err == nil && o.now().Sub(at) >= StuckAfter
}

// move makes the one escalation move: lateral if the consult said so, else a jump to the
// recommended band. With no moves left, the user decides.
func (o *Orchestrator) move(ctx context.Context, failed model.DispatchRun, t model.Task, f Failure, settings model.DispatchSettings) (model.DispatchRun, error) {
	runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
	if err != nil {
		return failed, err
	}
	runs = sinceDispatched(runs)
	moves := 0
	for _, r := range runs {
		if model.IsEscalationMove(r.Move) {
			moves++
		}
	}
	if moves >= settings.MaxEscalations {
		f.Reason = fmt.Sprintf("%s (escalation moves used: %d of %d)", f.Reason, moves, settings.MaxEscalations)
		return o.giveUp(ctx, failed, f, o.history(ctx, t))
	}
	advice, _ := latestAdvice(runs)
	if advice.Lateral || failed.Band >= model.BandMax {
		if run, ok, err := o.lateral(ctx, failed, t); ok || err != nil {
			return run, err
		}
	}
	band := advice.Band
	if band <= failed.Band {
		band = failed.Band + 1
	}
	if band > model.BandMax {
		band = model.BandMax
	}
	if band > failed.Band {
		plan, err := o.route(ctx, t, routeOpts{band: band, machine: failed.Machine})
		if err != nil {
			return failed, err
		}
		if !plan.Deferred {
			return o.successor(ctx, failed, t, plan, plan.Candidates[0], model.MoveJump, "")
		}
	}
	if !advice.Lateral {
		if run, ok, err := o.lateral(ctx, failed, t); ok || err != nil {
			return run, err
		}
	}
	f.Reason += "; no candidate left to move to"
	return o.giveUp(ctx, failed, f, o.history(ctx, t))
}

// lateral moves to another company's model in the same band or one away, else to the best
// remaining candidate in the band other than the failed one.
func (o *Orchestrator) lateral(ctx context.Context, failed model.DispatchRun, t model.Task) (model.DispatchRun, bool, error) {
	profiles, err := o.Store.Profiles(ctx, t.ProjectKey)
	if err != nil {
		return failed, false, err
	}
	other := CompanyExclusions(profiles, ModelCompany(failed.Model))
	for _, b := range LateralBands(failed.Band) {
		plan, err := o.route(ctx, t, routeOpts{band: b, machine: failed.Machine, exclude: other})
		if err != nil {
			return failed, false, err
		}
		if !plan.Deferred {
			run, err := o.successor(ctx, failed, t, plan, plan.Candidates[0], model.MoveLateral, "")
			return run, true, err
		}
	}
	plan, err := o.route(ctx, t, routeOpts{band: failed.Band, machine: failed.Machine,
		exclude: []Exclusion{{Provider: failed.Provider, Model: failed.Model, Effort: failed.Effort}}})
	if err != nil {
		return failed, false, err
	}
	if plan.Deferred {
		return failed, false, nil
	}
	run, err := o.successor(ctx, failed, t, plan, plan.Candidates[0], model.MoveLateral, "")
	return run, true, err
}

// sinceDispatched is the part of a task's runs (newest first) that belongs to its latest attempt:
// back to the run that a dispatch or the user's retry started, which follows no other run.
func sinceDispatched(runs []model.DispatchRun) []model.DispatchRun {
	for i, r := range runs {
		if r.ParentRunID == nil && r.FailoverFromRunID == nil {
			return runs[:i+1]
		}
	}
	return runs
}

// latestAdvice is the newest consult advice among a task's runs (newest first).
func latestAdvice(runs []model.DispatchRun) (Advice, bool) {
	for _, r := range runs {
		if r.Role == model.RoleConsult && r.State == model.RunSucceeded && !isReview(r) {
			var a Advice
			if json.Unmarshal([]byte(r.Summary), &a) == nil {
				return a, true
			}
		}
	}
	return Advice{}, false
}

// history lists what was tried on a task, oldest first.
func (o *Orchestrator) history(ctx context.Context, t model.Task) string {
	runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		what := orDefault(r.Move, "first attempt")
		if isReview(r) {
			what = "review"
		} else if r.Role == model.RoleConsult {
			what = "consult"
		}
		fmt.Fprintf(&b, "- run %d, %s: %s/%s %s, band %d → %s", r.ID, what, orDefault(r.Provider, "script"), orDefault(r.Model, "-"), r.Effort, r.Band, r.State)
		if r.StatusNote != "" {
			b.WriteString(" (" + r.StatusNote + ")")
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// brief is what a run must know about the runs before it, appended to the worker packet.
func (o *Orchestrator) brief(ctx context.Context, run model.DispatchRun, t model.Task) (string, error) {
	if run.Move == model.MoveNone {
		return "", nil
	}
	var prev model.DispatchRun
	for _, id := range []*int64{run.ParentRunID, run.FailoverFromRunID} {
		if id != nil {
			p, err := o.Store.Run(ctx, *id)
			if err != nil {
				return "", err
			}
			prev = p
			break
		}
	}
	failure := strings.TrimSpace(prev.Summary)
	if len(failure) > 3000 {
		failure = failure[:3000] + "\n…[truncated]"
	}
	var b strings.Builder
	switch run.Move {
	case model.MoveConsult:
		if isReview(run) {
			return reviewBrief(run, prev, o.earlierReviews(ctx, prev, run.ID)), nil
		}
		fmt.Fprintf(&b, "## You are a read-only consult\nAn attempt at %s by %s/%s (%s effort, band %d) failed. Diagnose why and plan the fix. "+
			"Read the code in this worktree, but do not edit files, commit or run anything that changes state.\n\n%s\n\n"+
			"%s End your report with one JSON object, and nothing after it:\n"+
			"{\"diagnosis\": \"...\", \"plan\": \"numbered steps for the next attempt\", \"band\": <1-9: the capability band you would retry the task at>, "+
			"\"lateral\": <true if another company's model at a similar band should try instead>, "+
			"\"model_specific\": <true if the failure looks specific to that model: the same wrong approach repeated, a loop, a refusal>}\n",
			t.Key, prev.Provider, prev.Model, orDefault(prev.Effort, "default"), prev.Band, failure, consultStop(run.Adapter))
	case model.MoveTriageRetry:
		fmt.Fprintf(&b, "## Retry\nThe previous attempt (run %d) failed in a way that looked environmental or flaky. Its work is committed on this branch; check it and finish the task.\n\n%s\n", prev.ID, failure)
	case model.MovePlanRetry, model.MoveJump, model.MoveLateral:
		w := prev // the last failed worker run; a plan retry follows the consult
		if prev.Role == model.RoleConsult && prev.ParentRunID != nil {
			if p, err := o.Store.Run(ctx, *prev.ParentRunID); err == nil {
				w = p
			}
		}
		last := strings.TrimSpace(w.Summary)
		if len(last) > 3000 {
			last = last[:3000] + "\n…[truncated]"
		}
		fmt.Fprintf(&b, "## Earlier attempts failed\nYou continue on the same branch; the earlier work is committed here. Check it, keep what is right, and finish the task.\n\nLast failure (run %d, %s/%s band %d):\n%s\n",
			w.ID, w.Provider, w.Model, w.Band, last)
		runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
		if err != nil {
			return "", err
		}
		if a, ok := latestAdvice(sinceDispatched(runs)); ok {
			fmt.Fprintf(&b, "\nA consult's diagnosis: %s\n\nPlan:\n%s\n", a.Diagnosis, a.Plan)
		}
	case model.MoveFailover, model.MoveResume:
		return o.handoff(ctx, run, prev), nil
	}
	return strings.TrimSpace(b.String()), nil
}

// Failure triggers (spec §5.6 capability escalation).
const (
	TriggerWorker = "worker_escalated"
	TriggerVerify = "verify_exhausted"
	TriggerScope  = "scope_rejected"
	TriggerLaunch = "launch_failed"
	TriggerMerge  = "merge_failed"
	TriggerLost   = "run_lost"
	TriggerScript = "script_failed"
	TriggerReview = "review_rejected"
)

// Failure is why a run could not finish.
type Failure struct {
	Trigger  string
	Reason   string
	Evidence string
}

// giveUp stops automated work on the task: the run fails, the task goes back to todo, and the
// user decides what happens next.
func (o *Orchestrator) giveUp(ctx context.Context, run model.DispatchRun, f Failure, history string) (model.DispatchRun, error) {
	summary := fmt.Sprintf("%s: %s", f.Trigger, f.Reason)
	run, err := o.transition(ctx, run, Transition{To: stepFailed, Set: model.DispatchRunPatch{ErrorCode: ptr(strings.ToUpper(f.Trigger)), StatusNote: &summary}})
	if err != nil {
		return run, err
	}
	if t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey); err == nil {
		holder := o.holder(ctx, t, run)
		_ = o.Store.Release(ctx, run.ProjectKey, run.TaskKey, holder, "dispatch stopped: "+f.Trigger)
		if run.AgentName != holder {
			_ = o.Store.Release(ctx, run.ProjectKey, "", run.AgentName, "")
		}
	}
	ctxText := fmt.Sprintf("Automated work on %s stopped. Run %d (%s/%s %s, band %d on %s) ended with %s.\n\nReason: %s",
		run.TaskKey, run.ID, run.Provider, run.Model, run.Effort, run.Band, run.Machine, f.Trigger, f.Reason)
	if f.Evidence != "" {
		ev := f.Evidence
		if len(ev) > 2000 {
			ev = ev[:2000] + "\n…[truncated]"
		}
		ctxText += "\n\nEvidence:\n" + ev
	}
	if history != "" {
		ctxText += "\n\nWhat was tried:\n" + history
	}
	if run.WorktreePath != "" {
		ctxText += fmt.Sprintf("\n\nWork so far is committed on branch %s (%s).", run.TaskBranch, run.WorktreePath)
	}
	if run.RequestedByAgent != "" && run.Role != model.RoleConsult {
		msg := fmt.Sprintf("Dispatch run %d (%s, %s/%s band %d) failed (%s): %s",
			run.ID, run.TaskKey, orDefault(run.Provider, "-"), orDefault(run.Model, "-"), run.Band, f.Trigger, f.Reason)
		if f.Evidence != "" {
			msg += "\n\nEvidence:\n" + clip(f.Evidence, 1000)
		}
		if run.TaskBranch != "" {
			msg += "\nBranch: " + run.TaskBranch
		}
		msg += "\nThe task is back to todo; you can inspect, retry with another model, or handle it yourself."
		if notified, _ := o.Store.NotifyAgent(ctx, run.ProjectKey, run.RequestedByAgent, run.TaskKey, msg, true); notified {
			_ = o.Store.Comment(ctx, run.ProjectKey, run.TaskKey, ctxText)
			return run, nil
		}
	}
	key, err := o.Store.Ask(ctx, run.ProjectKey, Question{
		Title:   fmt.Sprintf("Dispatch of %s failed: how should it continue?", run.TaskKey),
		Context: ctxText,
		Options: []string{"Refine or split the task, then dispatch it again", "Dispatch it at a stronger band", "Take it over by hand", "Drop it"},
		Blocks:  []string{run.TaskKey},
	})
	if err != nil {
		return run, err
	}
	return o.transition(ctx, run, Transition{Set: model.DispatchRunPatch{GiveUpTaskKey: &key}})
}
