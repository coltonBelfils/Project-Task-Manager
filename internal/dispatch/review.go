package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"ptm/internal/model"
)

// Automated review (PTM-428). A worker run whose task has no verify_cmds passed only the file
// scope check: nothing ran the change. Before the user is asked to review it (PTM-420), a
// read-only reviewer run looks at `git diff parent...branch` against the task's description and
// acceptance criteria. The reviewer is a consult (role consult, move consult) with purpose
// review, whose parent run is the worker. It runs at the worker's band + review_band_offset
// (capped at 9), going up a band at a time when nothing is available, and prefers another model
// company. It never asks for launch approval: a candidate that would need it is skipped, since
// the user's own review is the fallback and asking twice would gain nothing.
//
// While it runs, the worker stays verifying, in PhaseReviewing. Its verdict:
//   - approve: the worker's change merges through the normal path; the resolution names the reviewer;
//   - request_changes: the changes go back to the worker as a verify failure does (counting
//     against max_verify_retries), and its next finish is reviewed again;
//   - no verdict, or a reviewer that failed, escalated, was rate-limited or vanished: another
//     reviewer one band above it reviews the change (PTM-521: review decisions go to a
//     higher-level model before the user), with the earlier reviewers' notes in its brief, up to
//     MaxReviewersPerRound reviewers for one finish of the worker;
//   - defer, a reviewer the user cancelled, no reviewer left up to band 9, or the round's
//     reviewers used up: the PTM-420 user review, with every reviewer's notes.

// Review verdicts.
const (
	VerdictApprove        = "approve"
	VerdictRequestChanges = "request_changes"
	VerdictDefer          = "defer"
)

// Verdict is a reviewer's answer, the JSON object at the end of its report.
type Verdict struct {
	Verdict string   `json:"verdict"`
	Reasons flexText `json:"reasons"`
	Changes flexText `json:"changes"`
}

// flexText accepts a JSON string, or a list of them (one per line), or any other JSON as text:
// models do not always keep to "a string".
type flexText string

func (f *flexText) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	var s string
	if json.Unmarshal(b, &s) == nil {
		*f = flexText(strings.TrimSpace(s))
		return nil
	}
	var list []any
	if json.Unmarshal(b, &list) == nil {
		var lines []string
		for _, v := range list {
			if s, ok := v.(string); ok {
				lines = append(lines, "- "+strings.TrimSpace(s))
			} else {
				raw, _ := json.Marshal(v)
				lines = append(lines, "- "+string(raw))
			}
		}
		*f = flexText(strings.Join(lines, "\n"))
		return nil
	}
	if string(b) == "null" {
		*f = ""
		return nil
	}
	*f = flexText(b)
	return nil
}

// proseVerdict is a reviewer's verdict written as a line of text, "Verdict: approve." (PTM-519).
// The verdict word must end the line, so "Verdict: approve would be premature" is not one.
var proseVerdict = regexp.MustCompile(`(?im)^[\s>*_#-]*verdict[\s*_]*[:=][\s*_]*(approve|request[_ ]changes|defer)[\s*_]*[.!]?[\s*_]*$|` +
	`(?i)\bverdict[\s*_]*[:=][\s*_]*(approve|request[_ ]changes|defer)[\s*_]*[.!]?[\s*_]*\z`)

// ParseVerdict finds the last JSON object in a reviewer's report with a known verdict. Failing
// that, it reads the last "Verdict: approve|request_changes|defer" line, or such a verdict
// ending the report, since models given a single report string write it as prose (PTM-519).
func ParseVerdict(report string) (Verdict, bool) {
	raw, ok := lastObject(report, func(_ []byte, m map[string]json.RawMessage) bool { _, has := m["verdict"]; return has })
	if !ok {
		return parseProseVerdict(report)
	}
	var v Verdict
	if json.Unmarshal(raw, &v) != nil {
		return Verdict{}, false
	}
	v.Verdict = strings.ToLower(strings.TrimSpace(v.Verdict))
	switch v.Verdict {
	case VerdictApprove, VerdictRequestChanges, VerdictDefer:
		return v, true
	}
	return Verdict{}, false
}

// parseProseVerdict reads the last prose verdict in report; reasons are the report itself.
func parseProseVerdict(report string) (Verdict, bool) {
	ms := proseVerdict.FindAllStringSubmatch(report, -1)
	if len(ms) == 0 {
		return Verdict{}, false
	}
	m := ms[len(ms)-1]
	word := strings.ToLower(m[1] + m[2])
	v := Verdict{Verdict: strings.ReplaceAll(word, " ", "_")}
	if v.Verdict == VerdictRequestChanges {
		v.Changes = flexText(strings.TrimSpace(report))
	} else {
		v.Reasons = flexText(clip(strings.TrimSpace(report), 1000))
	}
	return v, true
}

// lastObject finds the last JSON object in text that want accepts.
func lastObject(text string, want func(raw []byte, m map[string]json.RawMessage) bool) ([]byte, bool) {
	for i := strings.LastIndexByte(text, '{'); i >= 0; i = strings.LastIndexByte(text[:i], '{') {
		for j := strings.LastIndexByte(text, '}'); j > i; j = strings.LastIndexByte(text[:j], '}') {
			raw := []byte(text[i : j+1])
			var m map[string]json.RawMessage
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			if want(raw, m) {
				return raw, true
			}
			break
		}
		if i == 0 {
			break
		}
	}
	return nil, false
}

// isReview reports whether run is a reviewer run.
func isReview(run model.DispatchRun) bool {
	return run.Role == model.RoleConsult && run.Purpose == model.PurposeReview
}

// reviewStartBand is the band a worker's reviewer starts at: its band + the offset, capped at 9.
func reviewStartBand(workerBand int, settings model.DispatchSettings) int {
	off := settings.ReviewBandOffset
	if off < 0 || off > model.MaxReviewBandOffset {
		off = model.DefaultReviewBandOffset
	}
	b := workerBand + off
	if b < model.BandMin {
		b = model.BandMin
	}
	if b > model.BandMax {
		b = model.BandMax
	}
	return b
}

// errReviewGated: the reviewer candidate would need the user's go-ahead to launch.
var errReviewGated = errors.New("the reviewer would need the user's approval to launch")

// reviewer picks the reviewer of worker's change: from the start band (or from, when higher:
// the band above a reviewer that gave no verdict) up to 9, the first band
// with a candidate that needs no launch approval, preferring another model company. It returns
// why there is none when ok is false.
func (o *Orchestrator) reviewer(ctx context.Context, worker model.DispatchRun, t model.Task, settings model.DispatchSettings, from int) (plan Plan, c Candidate, why string, ok bool, err error) {
	profiles, err := o.Store.Profiles(ctx, t.ProjectKey)
	if err != nil {
		return Plan{}, Candidate{}, "", false, err
	}
	other := CompanyExclusions(profiles, ModelCompany(worker.Model))
	start := max(reviewStartBand(worker.Band, settings), from)
	if start > model.BandMax {
		return Plan{}, Candidate{}, fmt.Sprintf("no reviewer band is left above band %d", model.BandMax), false, nil
	}
	var notes []string
	for b := start; b <= model.BandMax; b++ {
		gated := false
		for _, ex := range [][]Exclusion{other, nil} {
			if ex != nil && len(ex) == 0 {
				continue
			}
			plan, err := o.route(ctx, t, routeOpts{band: b, machine: worker.Machine, exclude: ex})
			if err != nil {
				return Plan{}, Candidate{}, "", false, err
			}
			if plan.Deferred {
				continue
			}
			for _, cand := range plan.Candidates {
				if !cand.NeedsApproval {
					return plan, cand, "", true, nil
				}
			}
			gated = true
		}
		if gated {
			notes = append(notes, fmt.Sprintf("band %d: only models that need launch approval", b))
		}
	}
	why = fmt.Sprintf("no reviewer model was available from band %d to %d on %s", start, model.BandMax, worker.Machine)
	if len(notes) > 0 {
		why += " (" + strings.Join(notes, "; ") + ")"
	}
	return Plan{}, Candidate{}, why, false, nil
}

// startReview hands a checked-in, scope-verified worker run with no verify_cmds to a reviewer
// run, or to the user when no reviewer can run.
func (o *Orchestrator) startReview(ctx context.Context, worker model.DispatchRun, t model.Task) (model.DispatchRun, error) {
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return worker, err
	}
	plan, c, why, ok, err := o.reviewer(ctx, worker, t, settings, 0)
	if err != nil {
		return o.awaitReview(ctx, worker, t, "ptm could not pick a reviewer model: "+err.Error(), 0)
	}
	if !ok {
		return o.awaitReview(ctx, worker, t, why, 0)
	}
	// Mark the worker first: a reviewer whose launch fails falls back to the user at once.
	worker, err = o.transition(ctx, worker, Transition{To: stepReviewing, Set: withNote("checks passed; no verify_cmds, so a reviewer model reviews the diff"),
		Meta: func(m *model.RunMeta) { m.ReviewRound++ }})
	if err != nil {
		return worker, err
	}
	return o.launchReviewer(ctx, worker, t, plan, c, "")
}

// launchReviewer starts the reviewer c of worker's change, which is in PhaseReviewing. earlier says what this round's
// earlier reviewers found, for the user's review if this one cannot start.
func (o *Orchestrator) launchReviewer(ctx context.Context, worker model.DispatchRun, t model.Task, plan Plan, c Candidate, earlier string) (model.DispatchRun, error) {
	rv, err := o.start(ctx, t, plan, c, startOpts{prev: &worker, role: model.RoleConsult, move: model.MoveConsult, purpose: model.PurposeReview})
	if err != nil {
		if cur, rerr := o.Store.Run(ctx, worker.ID); rerr == nil && stepOf(cur) == stepReviewing {
			return o.awaitReview(ctx, cur, t, joinNotes(earlier, "the reviewer run could not start: "+err.Error()), 0)
		}
		return o.Store.Run(ctx, worker.ID)
	}
	cur, err := o.Store.Run(ctx, worker.ID)
	if err != nil {
		return cur, err
	}
	if stepOf(cur) != stepReviewing {
		// The worker moved on while the reviewer launched: this launch failed and handed the
		// change on, or another process ended the worker.
		o.withdrawConsults(ctx, cur, 0, "dispatch run "+itoa(cur.ID)+" is "+stepOf(cur).String())
		return cur, nil
	}
	if model.RunStateTerminal(rv.State) || !isReview(rv) {
		return cur, nil // a failed launch gave the worker back; the next reviewer wrote the note
	}
	return o.transition(ctx, cur, Transition{Set: withNote(fmt.Sprintf(
		"checks passed; no verify_cmds, so reviewer run %d (%s/%s, band %d) reviews the diff", rv.ID, rv.Provider, rv.Model, rv.Band))})
}

// reviewedWorker is the worker run a reviewer reviews; ok says whether it still waits on that
// review.
func (o *Orchestrator) reviewedWorker(ctx context.Context, rv model.DispatchRun) (w model.DispatchRun, ok bool, err error) {
	if rv.ParentRunID == nil {
		return w, false, nil
	}
	w, err = o.Store.Run(ctx, *rv.ParentRunID)
	return w, err == nil && stepOf(w) == stepReviewing, err
}

// reviewerName names a reviewer run for notes and resolutions.
func reviewerName(rv model.DispatchRun) string {
	return fmt.Sprintf("reviewer run %d (%s/%s %s, band %d)", rv.ID, orDefault(rv.Provider, "-"), orDefault(rv.Model, "-"), orDefault(rv.Effort, "default"), rv.Band)
}

// reviewFinished acts on a reviewer's verdict. The worker is moved on before the reviewer is
// marked done, and the reviewer is marked done before the change merges. If the worker cannot
// be moved on (the database is busy, say), the reviewer stays active with its report saved as
// its summary, and Tick acts on it again (checkReviewer).
func (o *Orchestrator) reviewFinished(ctx context.Context, rv model.DispatchRun, rep model.WorkerReport) (out model.DispatchRun, err error) {
	v, parsed := ParseVerdict(rep.Summary)
	summary := strings.TrimSpace(rep.Summary)
	note := "no verdict"
	if parsed {
		raw, _ := json.Marshal(map[string]string{"verdict": v.Verdict, "reasons": string(v.Reasons), "changes": string(v.Changes)})
		summary, note = string(raw), "verdict: "+v.Verdict
	}
	ended := false
	done := func() {
		if ended {
			return
		}
		ended = true
		_, _ = o.transition(ctx, rv, Transition{To: stepSucceeded, Set: model.DispatchRunPatch{Summary: &summary, StatusNote: &note},
			Meta: func(m *model.RunMeta) { m.ReviewVerdict = v.Verdict }})
		o.leaveConsult(ctx, rv)
	}
	if _, err := o.transition(ctx, rv, Transition{Set: model.DispatchRunPatch{Summary: ptr(orDefault(summary, "(no report)"))}}); err != nil {
		return rv, err
	}
	w, ok, err := o.reviewedWorker(ctx, rv)
	if err != nil {
		return rv, err
	}
	if !ok {
		done()
		return rv, nil // the worker moved on (cancelled, say): the verdict is moot
	}
	defer func() {
		if err == nil {
			done()
		}
	}()
	t, err := o.Store.Task(ctx, w.ProjectKey, w.TaskKey)
	if err != nil {
		return w, err
	}
	who := reviewerName(rv)
	switch {
	case parsed && v.Verdict == VerdictApprove:
		s := strings.TrimSpace(w.Summary)
		if s != "" {
			s += "\n\n"
		}
		s += "Reviewed and approved by " + who
		if r := strings.TrimSpace(string(v.Reasons)); r != "" {
			s += ": " + r
		}
		if w, err = o.transition(ctx, w, Transition{To: stepVerifying, Set: model.DispatchRunPatch{Summary: &s}, By: rv.ID}); err != nil {
			return w, err
		}
		done()
		return o.merge(ctx, w, t)
	case parsed && v.Verdict == VerdictRequestChanges:
		changes := strings.TrimSpace(string(v.Changes))
		if changes == "" {
			changes = strings.TrimSpace(string(v.Reasons))
		}
		text := "A reviewer model (" + who + ") asked for changes before this merges:\n" + changes
		if r := strings.TrimSpace(string(v.Reasons)); r != "" && r != changes {
			text += "\n\nIts reasons: " + r
		}
		if w, err = o.transition(ctx, w, Transition{To: stepVerifying, By: rv.ID}); err != nil {
			return w, err
		}
		done()
		return o.verifyFailed(ctx, w, text, false, "")
	}
	if !parsed {
		notes := who + " gave no verdict"
		if summary != "" {
			notes += ". Its report:\n" + clip(summary, 1500)
		}
		done() // no verdict to lose: if the next step fails, Tick finds no reviewer and takes it
		return o.nextReviewer(ctx, w, t, rv, notes)
	}
	notes := who + " deferred to you"
	if r := strings.TrimSpace(string(v.Reasons)); r != "" {
		notes += ": " + r
	}
	if c := strings.TrimSpace(string(v.Changes)); c != "" {
		notes += "\nSuggested changes: " + c
	}
	return o.awaitReview(ctx, w, t, joinNotes(o.earlierReviews(ctx, w, rv.ID), notes), rv.ID)
}

// reviewEnded moves a worker on after its reviewer rv ended without a verdict: with climb, to a
// reviewer one band higher (PTM-521); without (the user cancelled the reviewer), to the user.
func (o *Orchestrator) reviewEnded(ctx context.Context, rv model.DispatchRun, why string, climb bool) (model.DispatchRun, error) {
	o.leaveConsult(ctx, rv)
	w, ok, err := o.reviewedWorker(ctx, rv)
	if err != nil || !ok {
		return rv, err
	}
	t, err := o.Store.Task(ctx, w.ProjectKey, w.TaskKey)
	if err != nil {
		return w, err
	}
	note := reviewerName(rv) + " " + why
	if climb {
		return o.nextReviewer(ctx, w, t, rv, note)
	}
	return o.awaitReview(ctx, w, t, joinNotes(o.earlierReviews(ctx, w, rv.ID), note), 0)
}

// MaxReviewersPerRound is how many reviewers one finish of a worker gets, each a band above the
// last, before a change no reviewer gave a verdict on goes to the user (PTM-521).
const MaxReviewersPerRound = 3

// nextReviewer hands worker w's change to a reviewer one band above rv, which ended without a
// verdict (note says how). The user reviews it instead when this round already had
// MaxReviewersPerRound reviewers or no higher reviewer is available; every reviewer's notes go
// with it.
func (o *Orchestrator) nextReviewer(ctx context.Context, w model.DispatchRun, t model.Task, rv model.DispatchRun, note string) (model.DispatchRun, error) {
	earlier := o.roundReviewers(ctx, w, rv.ID)
	notes := joinNotes(formatReviews(earlier), note)
	if len(earlier)+1 >= MaxReviewersPerRound {
		return o.awaitReview(ctx, w, t, joinNotes(notes, fmt.Sprintf("ptm stopped after %d reviewers gave no verdict.", len(earlier)+1)), 0)
	}
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return w, err
	}
	plan, c, why, ok, err := o.reviewer(ctx, w, t, settings, rv.Band+1)
	if err != nil {
		return o.awaitReview(ctx, w, t, joinNotes(notes, "ptm could not pick a higher reviewer model: "+err.Error()), 0)
	}
	if !ok {
		return o.awaitReview(ctx, w, t, joinNotes(notes, why), 0)
	}
	return o.launchReviewer(ctx, w, t, plan, c, notes)
}

// roundReviewers are the reviewers of worker w's current finish that ended, or will end, without
// a verdict, oldest first, leaving out run skip.
func (o *Orchestrator) roundReviewers(ctx context.Context, w model.DispatchRun, skip int64) []model.DispatchRun {
	runs, err := o.Store.Runs(ctx, w.ProjectKey, w.TaskKey, false)
	if err != nil {
		return nil
	}
	var mine []model.DispatchRun
	for _, r := range runs {
		if isReview(r) && r.ParentRunID != nil && *r.ParentRunID == w.ID && r.ID != skip &&
			r.Meta.ReviewRound == w.Meta.ReviewRound && r.Meta.ReviewVerdict == "" {
			mine = append(mine, r)
		}
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].ID < mine[j].ID })
	return mine
}

// earlierReviews is what this round's reviewers other than skip found, for the user's review.
func (o *Orchestrator) earlierReviews(ctx context.Context, w model.DispatchRun, skip int64) string {
	return formatReviews(o.roundReviewers(ctx, w, skip))
}

// formatReviews says, for each of these reviewers without a verdict, how it ended and what it
// reported.
func formatReviews(rs []model.DispatchRun) string {
	var parts []string
	for _, r := range rs {
		s := reviewerName(r) + " ended without a verdict: " + r.State
		if n := strings.TrimSpace(r.StatusNote); n != "" {
			s += " (" + n + ")"
		}
		if sum := strings.TrimSpace(r.Summary); sum != "" {
			s += ". Its report:\n" + clip(sum, 800)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "\n\n")
}

func joinNotes(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n\n" + b
}

// checkReviewer is Tick's safety net for a worker waiting on a reviewer. A reviewer whose
// verdict could not be acted on yet (reviewFinished) is taken up again; if no reviewer run of
// it is active any more (it ended in a way nothing reported), the next one reviews the change,
// or the user.
func (o *Orchestrator) checkReviewer(ctx context.Context, w model.DispatchRun) error {
	runs, err := o.Store.Runs(ctx, w.ProjectKey, w.TaskKey, false)
	if err != nil {
		return err
	}
	var reported *model.DispatchRun
	for i, r := range runs {
		if isReview(r) && r.ParentRunID != nil && *r.ParentRunID == w.ID && !model.RunStateTerminal(r.State) {
			if r.Summary == "" {
				return nil
			}
			reported = &runs[i]
		}
	}
	if reported != nil {
		_, err := o.reviewFinished(ctx, *reported, model.WorkerReport{Outcome: model.OutcomeDone, Summary: reported.Summary})
		return err
	}
	t, err := o.Store.Task(ctx, w.ProjectKey, w.TaskKey)
	if err != nil {
		return err
	}
	if round := o.roundReviewers(ctx, w, 0); len(round) > 0 {
		last := round[len(round)-1]
		_, err = o.nextReviewer(ctx, w, t, last, reviewerName(last)+" ended without a verdict")
		return err
	}
	_, err = o.awaitReview(ctx, w, t, "the reviewer run ended without a verdict", 0)
	return err
}

// reviewBrief is a reviewer's instructions, after the task's packet.
func reviewBrief(rv, w model.DispatchRun, earlier string) string {
	report := clip(strings.TrimSpace(w.Summary), 3000)
	if report == "" {
		report = "(none)"
	}
	if e := strings.TrimSpace(earlier); e != "" {
		report += "\n\nEarlier reviewers of this change gave no verdict, so you review it at a higher band. What they found:\n" + clip(e, 3000)
	}
	return fmt.Sprintf("## You are a read-only reviewer\n"+
		"Dispatch run %d (%s/%s %s, band %d) finished this task on branch %s. The task has no verify_cmds, so nothing tested the change: "+
		"you review it before it merges into %s.\n\n"+
		"Read the change with `git diff %s...%s` and the files it touches, and judge it against the task's description and acceptance criteria above. "+
		"Do not edit files, commit, or run anything that changes state.\n\n"+
		"The worker's report:\n%s\n\n"+
		"Approve only if the change meets the acceptance criteria, follows any Review Craft rubric above, maintains clean boundaries and error handling, and has no bug, regression, weakened test, or suppressed check. Request changes when there are concrete fixes the worker can make. "+
		"Defer when the user must judge: taste, a product decision, or a risk you cannot assess from the diff.\n\n"+
		"%s\n",
		w.ID, orDefault(w.Provider, "-"), orDefault(w.Model, "-"), orDefault(w.Effort, "default"), w.Band, w.TaskBranch, w.ParentBranch,
		w.ParentBranch, w.TaskBranch, report, reviewStop(rv.Adapter))
}

// reviewStop tells a reviewer how to hand in its verdict. An openai_compat reviewer's finish
// tool has verdict, reasons and changes arguments (PTM-519): asking it for JSON inside the
// report string as well made models split the object across the two and lose the verdict.
func reviewStop(adapter string) string {
	if adapter == model.AdapterOpenAICompat {
		return "Finish with finish: outcome done, what you checked and found in report, and your verdict in its verdict " +
			"(approve, request_changes or defer), reasons (why, briefly) and changes (numbered changes the worker must make, " +
			"request_changes only) arguments."
	}
	return consultStop(adapter) + " End your report with one JSON object, and nothing after it:\n" +
		"{\"verdict\": \"approve\" | \"request_changes\" | \"defer\", \"reasons\": \"why, briefly\", " +
		"\"changes\": \"numbered changes the worker must make (request_changes only)\"}"
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "\n…[truncated]"
	}
	return s
}

// needsReview reports whether a worker's change must be reviewed before it merges: its task has
// no verify_cmds, so verification checked only the file scope and nothing ran the change.
func needsReview(t model.Task) bool {
	for _, c := range t.VerifyCmds {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

// reviewTitle is the title of the decision awaitReview raises for a run.
func reviewTitle(run model.DispatchRun) string {
	return fmt.Sprintf("Review run %d's change to %s before it merges?", run.ID, run.TaskKey)
}

// awaitReview parks a checked-in, scope-verified run whose task has no verify_cmds behind a
// for:user review of its diff. The run stays verifying, in PhaseAwaitingReview; Tick merges
// it once the user resolves the review and stops it if they cancel the review. notes says what
// the automated reviewer (PTM-428) found, or why there was none; by is that reviewer's run if it
// has yet to end.
func (o *Orchestrator) awaitReview(ctx context.Context, run model.DispatchRun, t model.Task, notes string, by int64) (model.DispatchRun, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Dispatch run %d (%s/%s %s, band %d on %s) finished %s (%s), and it passed the file-scope check. "+
		"The task has no verify_cmds, so nothing tested the change: ptm will not merge it until you review the diff.\n\n",
		run.ID, orDefault(run.Provider, "-"), orDefault(run.Model, "-"), orDefault(run.Effort, "default"), run.Band, run.Machine, t.Key, t.Title)
	fmt.Fprintf(&b, "The change is committed on branch %s", run.TaskBranch)
	if run.WorktreePath != "" {
		fmt.Fprintf(&b, " (worktree %s on %s)", run.WorktreePath, run.Machine)
	}
	fmt.Fprintf(&b, ". Review it with: git diff %s...%s", run.ParentBranch, run.TaskBranch)
	if run.ThreadURL != "" {
		fmt.Fprintf(&b, "\nWorker thread: %s", run.ThreadURL)
	}
	if s := strings.TrimSpace(run.Summary); s != "" {
		if len(s) > 2000 {
			s = s[:2000] + "\n…[truncated]"
		}
		b.WriteString("\n\nThe worker's report:\n" + s)
	}
	if ac := strings.TrimSpace(t.AcceptanceCriteria); ac != "" {
		b.WriteString("\n\nAcceptance criteria:\n" + ac)
	}
	if n := strings.TrimSpace(notes); n != "" {
		b.WriteString("\n\nAutomated review: " + clip(n, 2500))
	}
	b.WriteString("\n\nResolve this to merge the change into " + run.ParentBranch + " and complete " + t.Key +
		"; cancel it to stop the run, keep the branch, and decide what happens next.")
	// Claim the run for the user's review before asking, so two routes to the same fallback (a
	// reviewer's report and Tick's checkReviewer) never raise the review twice.
	run, err := o.transition(ctx, run, Transition{To: stepAwaitingReview, Set: model.DispatchRunPatch{ReviewTaskKey: ptr("")}, By: by})
	if err != nil {
		return run, err
	}
	key, err := o.Store.Ask(ctx, run.ProjectKey, Question{
		Title:   reviewTitle(run),
		Context: b.String(),
		Options: []string{"Approve: resolve this decision to merge", "Reject: cancel this decision"},
		Blocks:  []string{t.Key},
	})
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "could not ask for a review: " + err.Error()})
	}
	out, err := o.transition(ctx, run, Transition{Set: model.DispatchRunPatch{ReviewTaskKey: &key,
		StatusNote: ptr("checks passed; no verify_cmds, so waiting for the user's review of the diff (" + key + ")")}})
	if err == nil {
		o.notifyRequester(ctx, out, fmt.Sprintf("Dispatch run %d (%s) needs user review before merging (%s).", out.ID, out.TaskKey, key))
	}
	return out, err
}

// checkReview merges a run awaiting review once the user resolved the review, and stops it if
// they cancelled it: the task goes back to todo and the user decides what happens next.
func (o *Orchestrator) checkReview(ctx context.Context, run model.DispatchRun) error {
	if run.ReviewTaskKey == "" {
		return nil
	}
	rv, err := o.Store.Task(ctx, run.ProjectKey, run.ReviewTaskKey)
	if err != nil {
		return err
	}
	switch rv.Status {
	case model.StatusDone:
		if rv.OwnerRole != model.OwnerUser {
			// An agent closed the review (the user had handed it to agents, PTM-521): that is
			// not an approval, so say so on the run instead of waiting in silence.
			return o.note(ctx, run, fmt.Sprintf("%s was completed with owner %s, not by the user, so ptm does not merge on it: set its owner back to "+
				"User to approve the change as the user, or cancel the run", rv.Key, orDefault(string(rv.OwnerRole), "agent")))
		}
		t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
		if err != nil {
			return err
		}
		_, err = o.merge(ctx, run, t)
		return err
	case model.StatusCancelled:
		reason := "the user rejected the change in review (" + rv.Key + " cancelled)"
		if r := strings.TrimSpace(rv.Resolution); r != "" {
			reason += ": " + r
		}
		_, err := o.giveUp(ctx, run, Failure{Trigger: TriggerReview, Reason: reason}, "")
		return err
	}
	return nil
}
