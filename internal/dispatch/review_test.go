package dispatch_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// PTM-428: a reviewer model reviews a change whose task has no verify_cmds before the user does.

// dispatchAt dispatches key pinned to band.
func (e *env) dispatchAt(key string, band int) model.DispatchRun {
	e.t.Helper()
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: key, Target: dispatch.Target{Band: band}})
	if err != nil {
		e.t.Fatalf("dispatch %s at band %d: %v", key, band, err)
	}
	if r.Band != band {
		e.t.Fatalf("dispatched at band %d, want %d", r.Band, band)
	}
	return r
}

// reviewerOf is the newest reviewer run of worker run w, or fails.
func (e *env) reviewerOf(w model.DispatchRun) model.DispatchRun {
	e.t.Helper()
	rs := e.runs(w.TaskKey)
	for i := len(rs) - 1; i >= 0; i-- {
		if r := rs[i]; r.Purpose == model.PurposeReview && r.ParentRunID != nil && *r.ParentRunID == w.ID {
			return r
		}
	}
	e.t.Fatalf("run %d has no reviewer: %+v", w.ID, rs)
	return model.DispatchRun{}
}

func (e *env) reviewers(key string) []model.DispatchRun {
	var out []model.DispatchRun
	for _, r := range e.runs(key) {
		if r.Purpose == model.PurposeReview {
			out = append(out, r)
		}
	}
	return out
}

// verdict is a reviewer's final message ending in its JSON verdict.
func verdict(v, reasons, changes string) string {
	raw, _ := json.Marshal(map[string]string{"verdict": v, "reasons": reasons, "changes": changes})
	return "The worker's turn ended without ptm_finish; ptm verified the worktree.\n\nIts final message:\nI read the diff.\n" + string(raw)
}

// reviewDefers has w's reviewer defer to the user and returns w.
func (e *env) reviewDefers(w model.DispatchRun) model.DispatchRun {
	e.t.Helper()
	e.finished(e.reviewerOf(w), model.WorkerReport{Summary: verdict("defer", "a wording call", "")})
	return e.run(w.ID)
}

// disableBands turns off every enabled model profile in bands lo..hi.
func (e *env) disableBands(lo, hi int) {
	e.t.Helper()
	ps, err := e.o.Store.Profiles(e.ctx, "DSP")
	if err != nil {
		e.t.Fatal(err)
	}
	for _, p := range ps {
		if p.Enabled && p.Band >= lo && p.Band <= hi {
			if err := e.st.DeleteModelProfile(e.ctx, p.ID); err != nil {
				e.t.Fatal(err)
			}
		}
	}
}

func (e *env) reviewDecision(w model.DispatchRun) model.Task {
	e.t.Helper()
	if w.State != model.RunVerifying || w.Phase != model.PhaseAwaitingReview || w.ReviewTaskKey == "" {
		e.t.Fatalf("run %d does not wait for the user's review: %+v", w.ID, w)
	}
	return e.taskState(w.ReviewTaskKey)
}

func (e *env) noUserReview(key string) {
	e.t.Helper()
	for _, u := range e.userTasks() {
		if strings.HasPrefix(u.Title, "Review run ") {
			e.t.Fatalf("the user was asked to review before the reviewer: %s", u.Title)
		}
	}
}

// (1) A band-3 worker's change goes to a band-5 reviewer of another company, not the user.
func TestUnverifiedRunIsReviewedTwoBandsUp(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded the intro."})
	if w.State != model.RunVerifying || w.Phase != model.PhaseReviewing || w.ReviewTaskKey != "" {
		t.Fatalf("worker after finish: %+v", w)
	}
	e.noUserReview(tk.Key)
	rv := e.reviewerOf(w)
	if rv.Role != model.RoleConsult || rv.Move != model.MoveConsult || rv.Band != 5 || rv.State != model.RunRunning || rv.Machine != w.Machine {
		t.Fatalf("reviewer: %+v", rv)
	}
	if dispatch.ModelCompany(rv.Model) == dispatch.ModelCompany(w.Model) {
		t.Fatalf("reviewer %s is from the worker's company (%s)", rv.Model, w.Model)
	}
	if !strings.Contains(w.StatusNote, "reviewer run") {
		t.Fatalf("worker note: %q", w.StatusNote)
	}
	var prompt string
	for _, l := range e.link.launched {
		if l.RunID == rv.ID {
			prompt = l.Prompt
			if l.StartPoint != w.TaskBranch {
				t.Fatalf("reviewer worktree starts from %q, want the worker's branch %q", l.StartPoint, w.TaskBranch)
			}
		}
	}
	for _, want := range []string{"read-only reviewer", "git diff main..." + w.TaskBranch, "Reworded the intro.", `"verdict"`, packetHead(tk.Key)} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("reviewer prompt lacks %q:\n%s", want, prompt)
		}
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusInProgress || got.ClaimedBy != w.AgentName {
		t.Fatalf("task while reviewed: %s by %s", got.Status, got.ClaimedBy)
	}
	// Tick leaves a worker alone while its reviewer runs.
	e.tick()
	if w = e.run(w.ID); w.Phase != model.PhaseReviewing {
		t.Fatalf("worker after tick: %+v", w)
	}
}

// (2) With nothing at band 5 the reviewer goes up a band; with nothing up to 9, the user reviews.
func TestReviewerGoesUpABandThenFallsBackToTheUser(t *testing.T) {
	t.Run("next band", func(t *testing.T) {
		e := newEnv(t)
		e.disableBands(5, 5)
		tk := e.unverifiedTask("Reword the README")
		w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
		if rv := e.reviewerOf(w); rv.Band != 6 {
			t.Fatalf("reviewer band %d, want 6", rv.Band)
		}
	})
	t.Run("none up to 9", func(t *testing.T) {
		e := newEnv(t)
		e.disableBands(5, 9)
		tk := e.unverifiedTask("Reword the README")
		w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
		if len(e.reviewers(tk.Key)) != 0 {
			t.Fatalf("a reviewer started: %+v", e.reviewers(tk.Key))
		}
		if d := e.reviewDecision(w); !strings.Contains(d.Description, "no reviewer model was available from band 5 to 9") {
			t.Fatalf("review decision: %s", d.Description)
		}
	})
	t.Run("offset capped at 9", func(t *testing.T) {
		e := newEnv(t)
		e.settings(model.DispatchSettingsPatch{ReviewBandOffset: ptr(8)})
		tk := e.unverifiedTask("Reword the README")
		w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
		// 3 + 8 is capped at 9, whose only model needs launch approval: the user reviews.
		if d := e.reviewDecision(w); !strings.Contains(d.Description, "from band 9 to 9") || !strings.Contains(d.Description, "band 9: only models that need launch approval") {
			t.Fatalf("review decision: %s", d.Description)
		}
	})
}

// A reviewer candidate that would need launch approval is skipped rather than asking twice.
func TestReviewerNeverWaitsForLaunchApproval(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(1)}) // every model needs approval
	tk := e.unverifiedTask("Reword the README")
	w := e.dispatchAt(tk.Key, 3)
	if w.State == model.RunAwaitingApproval { // the worker itself needs approval now
		if _, err := e.st.CompleteTask(e.ctx, "DSP", w.ApprovalTaskKey, "ok", true, false, false, model.OwnerUser, "user"); err != nil {
			t.Fatal(err)
		}
		e.tick()
		w = e.run(w.ID)
	}
	w = e.finished(w, model.WorkerReport{Summary: "Reworded."})
	if len(e.reviewers(tk.Key)) != 0 {
		t.Fatalf("a reviewer started or waits for approval: %+v", e.reviewers(tk.Key))
	}
	if d := e.reviewDecision(w); !strings.Contains(d.Description, "need launch approval") {
		t.Fatalf("review decision: %s", d.Description)
	}
}

// (3) The reviewer's approval merges the change; the resolution names the reviewer.
func TestReviewerApprovalMerges(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded the intro."})
	rv := e.reviewerOf(w)
	e.finished(rv, model.WorkerReport{Summary: verdict("approve", "reads well and meets the criteria", "")})
	if w = e.run(w.ID); w.State != model.RunSucceeded {
		t.Fatalf("worker after approval: %+v", w)
	}
	if rv = e.run(rv.ID); rv.State != model.RunSucceeded || !strings.Contains(rv.StatusNote, "approve") {
		t.Fatalf("reviewer after approval: %+v", rv)
	}
	got := e.taskState(tk.Key)
	if got.Status != model.StatusDone || !strings.Contains(got.Resolution, "merged f00d into main") ||
		!strings.Contains(got.Resolution, "Reviewed and approved by reviewer run") || !strings.Contains(got.Resolution, rv.Model) ||
		!strings.Contains(got.Resolution, "reads well") {
		t.Fatalf("task after approval: %s %q", got.Status, got.Resolution)
	}
	e.noUserReview(tk.Key)
}

// (4) Requested changes go back to the worker as a verify failure, and its next finish is
// reviewed again.
func TestReviewerRequestedChangesGoBackToTheWorker(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
	first := e.reviewerOf(w)
	e.finished(first, model.WorkerReport{Summary: verdict("request_changes", "the intro drops the install step", "1. Put the install step back.")})
	if w = e.run(w.ID); w.State != model.RunRunning || w.VerifyAttempts != 1 || w.ErrorCode != "" {
		t.Fatalf("worker after requested changes: %+v", w)
	}
	var sent string
	for _, d := range e.link.delivered {
		if strings.HasPrefix(d, w.ThreadID+": ") {
			sent = d
		}
	}
	if !strings.Contains(sent, "asked for changes") || !strings.Contains(sent, "Put the install step back.") || !strings.Contains(sent, "attempt 1 of 3") {
		t.Fatalf("delivered to the worker: %q", sent)
	}
	w = e.finished(w, model.WorkerReport{Summary: "Put the install step back."})
	second := e.reviewerOf(w)
	if second.ID == first.ID || w.Phase != model.PhaseReviewing {
		t.Fatalf("not reviewed again: worker %+v reviewer %+v", w, second)
	}
	e.finished(second, model.WorkerReport{Summary: verdict("approve", "fixed", "")})
	if w = e.run(w.ID); w.State != model.RunSucceeded {
		t.Fatalf("worker after second review: %+v", w)
	}
}

// Requested changes count against max_verify_retries: past them, escalation takes over.
func TestReviewerRequestedChangesExhaustVerifyRetries(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{MaxVerifyRetries: ptr(0)})
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
	e.finished(e.reviewerOf(w), model.WorkerReport{Summary: verdict("request_changes", "wrong", "1. Redo it.")})
	if w = e.run(w.ID); w.State != model.RunEscalating && w.State != model.RunFailed {
		t.Fatalf("worker after exhausting retries: %+v", w)
	}
}

// (5) A deferral, no verdict, or a failed, rate-limited or cancelled reviewer ends in the
// PTM-420 user review, with the reviewer's notes.
// ends are the ways a reviewer can stop without a verdict, and what its notes then say.
var reviewerEnds = []struct {
	name string
	end  func(e *env, rv model.DispatchRun)
	want string
}{
	{"no verdict", func(e *env, rv model.DispatchRun) {
		e.finished(rv, model.WorkerReport{Summary: "Looks fine to me, I think."})
	}, "gave no verdict"},
	{"unknown verdict", func(e *env, rv model.DispatchRun) {
		e.finished(rv, model.WorkerReport{Summary: verdict("lgtm", "", "")})
	}, "gave no verdict"},
	{"reviewer escalates", func(e *env, rv model.DispatchRun) {
		e.finished(rv, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "cannot read the diff"})
	}, "cannot read the diff"},
	{"reviewer rate limited", func(e *env, rv model.DispatchRun) {
		if _, err := e.o.RateLimited(e.ctx, rv.ID, "429 too many requests", ""); err != nil {
			e.t.Fatal(err)
		}
	}, "rate limited"},
	{"reviewer vanished", func(e *env, rv model.DispatchRun) {
		if _, err := e.o.Store.UpdateRun(e.ctx, rv.ID, model.DispatchRunPatch{State: ptr(model.RunFailed)}); err != nil {
			e.t.Fatal(err)
		}
		e.tick()
	}, "ended without a verdict"},
}

// launchedPrompt is the prompt run id was launched with.
func (e *env) launchedPrompt(id int64) string {
	e.t.Helper()
	e.link.mu.Lock()
	defer e.link.mu.Unlock()
	for _, p := range e.link.launched {
		if p.RunID == id {
			return p.Prompt
		}
	}
	e.t.Fatalf("run %d was never launched", id)
	return ""
}

func (e *env) noMerge() {
	e.t.Helper()
	for _, k := range e.link.kinds() {
		if k == model.LinkCmdGitMerge {
			e.t.Fatal("merged without approval")
		}
	}
}

// approveAsUser resolves the review decision as the user and checks that it merges w.
func (e *env) approveAsUser(w model.DispatchRun, d model.Task) {
	e.t.Helper()
	if _, err := e.st.CompleteTask(e.ctx, "DSP", d.Key, "fine", true, false, false, model.OwnerUser, "user"); err != nil {
		e.t.Fatal(err)
	}
	e.tick()
	if w = e.run(w.ID); w.State != model.RunSucceeded {
		e.t.Fatalf("after the user's approval: %+v", w)
	}
}

// A reviewer whose launch fails hands the change on before launchReviewer returns: the worker's
// note names the reviewer that runs, not the worker itself.
func TestWorkerNoteNamesTheReviewerAfterAFailedLaunch(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	w := e.dispatchAt(tk.Key, 3)
	ps, err := e.o.Store.Profiles(e.ctx, "DSP")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Band == 5 {
			e.link.launchErr[p.ModelSlug] = "the checkout is broken"
		}
	}
	for _, p := range ps {
		if p.Band > 5 && e.link.launchErr[p.ModelSlug] != "" {
			if err := e.st.DeleteModelProfile(e.ctx, p.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	w = e.finished(w, model.WorkerReport{Summary: "Reworded."})
	rv := e.reviewerOf(w)
	if len(e.reviewers(tk.Key)) < 2 || model.RunStateTerminal(rv.State) {
		t.Fatalf("no second reviewer runs: %+v", e.reviewers(tk.Key))
	}
	if want := fmt.Sprintf("reviewer run %d ", rv.ID); !strings.Contains(w.StatusNote, want) {
		t.Fatalf("worker %d's note lacks %q: %q", w.ID, want, w.StatusNote)
	}
}

// PTM-521: a reviewer that ends without a verdict hands the change to a reviewer one band
// higher, whose brief carries what the first found, before the user ever sees it; that
// reviewer's approval merges.
func TestReviewerWithoutVerdictGoesToAHigherReviewer(t *testing.T) {
	for _, c := range reviewerEnds {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			tk := e.unverifiedTask("Reword the README")
			w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
			rv := e.reviewerOf(w)
			c.end(e, rv)
			e.noUserReview(tk.Key)
			rv2 := e.reviewerOf(w)
			if rv2.ID == rv.ID || rv2.Band <= rv.Band || model.RunStateTerminal(rv2.State) {
				t.Fatalf("no higher reviewer after %+v: %+v", rv, rv2)
			}
			if rv = e.run(rv.ID); !model.RunStateTerminal(rv.State) {
				t.Fatalf("first reviewer still active: %+v", rv)
			}
			if w = e.run(w.ID); w.State != model.RunVerifying || w.Phase != model.PhaseReviewing {
				t.Fatalf("worker while the higher reviewer runs: %+v", w)
			}
			if p := e.launchedPrompt(rv2.ID); !strings.Contains(p, "Earlier reviewers of this change gave no verdict") || !strings.Contains(p, c.want) {
				t.Fatalf("the higher reviewer's brief lacks the first reviewer's notes (%q):\n%s", c.want, p)
			}
			e.noMerge()
			e.finished(rv2, model.WorkerReport{Summary: verdict("approve", "meets the criteria", "")})
			if w = e.run(w.ID); w.State != model.RunSucceeded {
				t.Fatalf("worker after the higher reviewer's approval: %+v", w)
			}
			e.noUserReview(tk.Key)
		})
	}
}

// A deferral, or a reviewer the user cancelled, still goes straight to the user (the user's
// choice, 2026-12-13); so does a no-verdict reviewer with nobody above it.
func TestReviewerDeferralOrCancelGoesToTheUser(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(e *env)
		end     func(e *env, rv model.DispatchRun)
		want    string
	}{
		{"defer", nil, func(e *env, rv model.DispatchRun) {
			e.finished(rv, model.WorkerReport{Summary: verdict("defer", "the tone is a product call", "maybe shorter")})
		}, "deferred to you: the tone is a product call"},
		{"reviewer cancelled", nil, func(e *env, rv model.DispatchRun) {
			if _, err := e.o.Cancel(e.ctx, rv.ID, "not this one"); err != nil {
				e.t.Fatal(err)
			}
		}, "not this one"},
		{"no higher reviewer", func(e *env) { e.disableBands(6, 9) }, func(e *env, rv model.DispatchRun) {
			e.finished(rv, model.WorkerReport{Summary: "Looks fine to me, I think."})
		}, "no reviewer model was available from band 6 to 9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			if c.prepare != nil {
				c.prepare(e)
			}
			tk := e.unverifiedTask("Reword the README")
			w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
			rv := e.reviewerOf(w)
			c.end(e, rv)
			if n := len(e.reviewers(tk.Key)); n != 1 {
				t.Fatalf("%d reviewers, want only the first", n)
			}
			d := e.reviewDecision(e.run(w.ID))
			if !strings.Contains(d.Description, "Automated review: ") || !strings.Contains(d.Description, c.want) {
				t.Fatalf("review decision lacks %q:\n%s", c.want, d.Description)
			}
			if rv = e.run(rv.ID); !model.RunStateTerminal(rv.State) {
				t.Fatalf("reviewer still active: %+v", rv)
			}
			e.noMerge()
			e.approveAsUser(w, d)
		})
	}
}

// At most MaxReviewersPerRound reviewers try one finish; then the user reviews it with every
// reviewer's notes.
func TestReviewersWithoutVerdictsStopAtTheRoundLimit(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 1), model.WorkerReport{Summary: "Reworded."})
	var notes []string
	for i := 1; i <= dispatch.MaxReviewersPerRound; i++ {
		rv := e.reviewerOf(w)
		if n := len(e.reviewers(tk.Key)); n != i {
			t.Fatalf("reviewer %d: %d reviewers so far", i, n)
		}
		note := fmt.Sprintf("unsure, take %d", i)
		notes = append(notes, note)
		e.finished(rv, model.WorkerReport{Summary: note})
	}
	d := e.reviewDecision(e.run(w.ID))
	for _, n := range notes {
		if !strings.Contains(d.Description, n) {
			t.Fatalf("the user's review lacks %q:\n%s", n, d.Description)
		}
	}
	if !strings.Contains(d.Description, fmt.Sprintf("ptm stopped after %d reviewers gave no verdict", dispatch.MaxReviewersPerRound)) {
		t.Fatalf("the user's review does not say why it stopped:\n%s", d.Description)
	}
	e.noMerge()
	e.approveAsUser(w, d)
}

// A review decision an agent completes (the user handed it to agents) merges nothing and
// says why on the run; the user taking it back as theirs then merges it.
func TestAgentCompletedReviewDecisionDoesNotMerge(t *testing.T) {
	e := newEnv(t)
	e.disableBands(5, 9)
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
	d := e.reviewDecision(w)
	// As the user did with PTM-517 from the web inspector: owner agent, kind task.
	agent, kind := model.OwnerAgent, model.Kind("task")
	if _, err := e.st.UpdateTask(e.ctx, "DSP", d.Key, store.UpdateTaskInput{OwnerRole: &agent, Kind: &kind, ActorRole: model.OwnerUser, ActorName: "user"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CompleteTask(e.ctx, "DSP", d.Key, "looks fine", false, false, false, model.OwnerAgent, "maple"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.noMerge()
	if w = e.run(w.ID); w.State != model.RunVerifying || w.Phase != model.PhaseAwaitingReview ||
		!strings.Contains(w.StatusNote, d.Key+" was completed with owner agent, not by the user") {
		t.Fatalf("worker after an agent closed its review: %+v", w)
	}
	user := model.OwnerUser
	if _, err := e.st.UpdateTask(e.ctx, "DSP", d.Key, store.UpdateTaskInput{OwnerRole: &user, ActorRole: model.OwnerUser, ActorName: "user"}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if w = e.run(w.ID); w.State != model.RunSucceeded {
		t.Fatalf("after the user took the review back: %+v", w)
	}
}

// Cancelling the worker while it is reviewed withdraws the reviewer.
func TestCancellingAReviewedRunWithdrawsTheReviewer(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
	rv := e.reviewerOf(w)
	if _, err := e.o.Cancel(e.ctx, w.ID, "not now"); err != nil {
		t.Fatal(err)
	}
	if rv = e.run(rv.ID); rv.State != model.RunCancelled {
		t.Fatalf("reviewer after the worker's cancel: %+v", rv)
	}
	var stopped bool
	for _, c := range e.link.cancelled {
		stopped = stopped || c == rv.ThreadID
	}
	if !stopped {
		t.Fatalf("reviewer thread not stopped: %v", e.link.cancelled)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusTodo {
		t.Fatalf("task after cancel: %s", got.Status)
	}
	// A late verdict changes nothing.
	e.finished(rv, model.WorkerReport{Summary: verdict("approve", "ok", "")})
	if w = e.run(w.ID); w.State != model.RunCancelled {
		t.Fatalf("worker after a late verdict: %+v", w)
	}
	e.noUserReview(tk.Key)
}

// (6) A task with verify_cmds merges with no review.
func TestVerifiedTaskMergesWithoutReview(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Do the thing", model.DifficultyMedium)
	w := e.finished(e.dispatch(tk.Key), model.WorkerReport{Summary: "Did it."})
	if w.State != model.RunSucceeded || len(e.reviewers(tk.Key)) != 0 {
		t.Fatalf("verified run: %+v, reviewers %+v", w, e.reviewers(tk.Key))
	}
}

// (7) review_band_offset defaults to 2, accepts 0..8 and refuses anything else; 0 reviews at
// the worker's own band.
func TestReviewBandOffsetSetting(t *testing.T) {
	e := newEnv(t)
	ds, err := e.st.GetDispatchSettings(e.ctx, "DSP")
	if err != nil || ds.ReviewBandOffset != model.DefaultReviewBandOffset {
		t.Fatalf("default: %d %v", ds.ReviewBandOffset, err)
	}
	for _, bad := range []int{-1, 9} {
		if _, err := e.st.UpdateDispatchSettings(e.ctx, "DSP", model.DispatchSettingsPatch{ReviewBandOffset: ptr(bad)}); err == nil {
			t.Fatalf("offset %d accepted", bad)
		}
	}
	e.settings(model.DispatchSettingsPatch{ReviewBandOffset: ptr(0)})
	if ds, _ = e.st.GetDispatchSettings(e.ctx, "DSP"); ds.ReviewBandOffset != 0 {
		t.Fatalf("offset after setting 0: %d", ds.ReviewBandOffset)
	}
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
	if rv := e.reviewerOf(w); rv.Band != 3 {
		t.Fatalf("reviewer band %d with offset 0, want 3", rv.Band)
	}
}

func TestParseVerdict(t *testing.T) {
	cases := []struct {
		in   string
		want dispatch.Verdict
		ok   bool
	}{
		{`ok {"verdict": "Approve", "reasons": "fine"}`, dispatch.Verdict{Verdict: "approve", Reasons: "fine"}, true},
		{"```json\n{\"verdict\":\"request_changes\",\"reasons\":[\"a\",\"b\"],\"changes\":\"1. x\"}\n```", dispatch.Verdict{Verdict: "request_changes", Reasons: "- a\n- b", Changes: "1. x"}, true},
		{`{"verdict": "defer"} trailing {"note": 1}`, dispatch.Verdict{Verdict: "defer"}, true},
		{`{"verdict": "maybe"}`, dispatch.Verdict{}, false},
		{`no json here`, dispatch.Verdict{}, false},
		{`{"diagnosis": "x", "plan": "y"}`, dispatch.Verdict{}, false},
		// PTM-519: prose verdicts, when the report has no verdict object.
		{"Looks right. Verdict: approve.", dispatch.Verdict{Verdict: "approve", Reasons: "Looks right. Verdict: approve."}, true},
		{"Checked.\n**Verdict:** request changes\n", dispatch.Verdict{Verdict: "request_changes", Changes: "Checked.\n**Verdict:** request changes"}, true},
		{"Verdict: defer\nTaste call.", dispatch.Verdict{Verdict: "defer", Reasons: "Verdict: defer\nTaste call."}, true},
		{"Verdict: approve would be premature; the tests are missing.", dispatch.Verdict{}, false},
		{"I would not approve this.", dispatch.Verdict{}, false},
		{"Verdict: maybe", dispatch.Verdict{}, false},
	}
	for _, c := range cases {
		got, ok := dispatch.ParseVerdict(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseVerdict(%q) = %+v, %v; want %+v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// Requested changes end a round: the worker's next finish gets MaxReviewersPerRound reviewers
// of its own, and their briefs do not carry the earlier round's notes.
func TestReviewRoundsStartAfterRequestedChanges(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	w := e.finished(e.dispatchAt(tk.Key, 1), model.WorkerReport{Summary: "Reworded."})
	e.finished(e.reviewerOf(w), model.WorkerReport{Summary: verdict("request_changes", "round one notes", "1. Put the install step back.")})
	w = e.finished(e.run(w.ID), model.WorkerReport{Summary: "Put the install step back."})
	for i := 1; i < dispatch.MaxReviewersPerRound; i++ {
		e.finished(e.reviewerOf(w), model.WorkerReport{Summary: fmt.Sprintf("unsure, take %d", i)})
	}
	last := e.reviewerOf(w)
	if model.RunStateTerminal(last.State) || len(e.reviewers(tk.Key)) != 1+dispatch.MaxReviewersPerRound {
		t.Fatalf("round two did not get %d reviewers: %+v", dispatch.MaxReviewersPerRound, e.reviewers(tk.Key))
	}
	e.noUserReview(tk.Key)
	if p := e.launchedPrompt(last.ID); strings.Contains(p, "round one notes") || !strings.Contains(p, "unsure, take 1") {
		t.Fatalf("round two's brief:\n%s", p)
	}
}

func TestReviewAndWorkerPromptsReceiveAudienceNotes(t *testing.T) {
	e := newEnv(t)
	if err := e.st.EnsureBuiltinNotes(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.o.Dossier = e.st.GetContext
	tk := e.unverifiedTask("Refine error handling")
	w := e.dispatchAt(tk.Key, 1)
	wp := e.launchedPrompt(w.ID)
	if !strings.Contains(wp, "Worker Craft Standard") {
		t.Errorf("worker prompt missing Worker Craft Standard:\n%s", wp)
	}
	if strings.Contains(wp, "Review Craft Rubric") || strings.Contains(wp, "Engineering Craft & Ownership") {
		t.Errorf("worker prompt leaked non-worker craft note:\n%s", wp)
	}
	e.finished(w, model.WorkerReport{Summary: "Refined."})
	rv := e.reviewerOf(w)
	rp := e.launchedPrompt(rv.ID)
	for _, want := range []string{"Review Craft Rubric", "follows any Review Craft rubric above"} {
		if !strings.Contains(rp, want) {
			t.Errorf("reviewer prompt missing %q:\n%s", want, rp)
		}
	}
	if strings.Contains(rp, "Worker Craft Standard") || strings.Contains(rp, "Engineering Craft & Ownership") {
		t.Errorf("reviewer prompt leaked non-review craft note:\n%s", rp)
	}
}
