package dossier

import (
	"fmt"
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
)

func TestNoteDigestBudget(t *testing.T) {
	var notes []model.Note
	for i := 1; i <= 60; i++ {
		n := model.Note{ID: int64(i), Title: fmt.Sprintf("Title %d", i), UpdatedAt: fmt.Sprintf("2026-12-%02d", i%28+1)}
		if i%2 == 0 {
			n.Summary = strings.Repeat("s", store.MaxNoteSummaryRunes)
		}
		notes = append(notes, n)
	}
	notes[59].Pinned = true
	got := noteDigest(notes, noteDigestBytes)
	if len(got) > noteDigestBytes {
		t.Fatalf("digest is %d bytes, over %d", len(got), noteDigestBytes)
	}
	lines := strings.Split(got, "\n")
	if !strings.HasPrefix(lines[0], "- #60 ") {
		t.Errorf("pinned note should lead: %q", lines[0])
	}
	last := lines[len(lines)-1]
	if want := fmt.Sprintf("- (+%d more)", 60-(len(lines)-1)); last != want {
		t.Errorf("last line %q, want %q", last, want)
	}
	if longest := len("- #60 ") + store.MaxNoteSummaryRunes + 1; len(got) < noteDigestBytes-longest {
		t.Errorf("digest stopped early at %d bytes", len(got))
	}

	few := noteDigest(notes[:3], noteDigestBytes)
	if strings.Contains(few, "more)") || strings.Count(few, "\n") != 2 {
		t.Errorf("three notes should all fit with no more line:\n%s", few)
	}
	if noteDigest(nil, noteDigestBytes) != "" {
		t.Error("no notes should give no digest")
	}
}

func TestBriefAudienceFiltering(t *testing.T) {
	d := model.ContextDossier{
		Project: model.Project{Key: "P"},
		Task:    model.Task{Key: "P-1", Title: "Fix bug", FileRefs: []string{"a.go"}},
		Notes: []model.Note{
			{ID: 1, Title: "Lead craft", Body: "lead-only-body", Pinned: true, Audience: model.NoteAudienceLead},
			{ID: 2, Title: "Worker craft", Body: "worker-only-body", Pinned: true, Audience: model.NoteAudienceWorker},
			{ID: 3, Title: "Review craft", Body: "review-only-body", Pinned: true, Audience: model.NoteAudienceReview},
			{ID: 4, Title: "Shared pinned", Body: "shared-pinned-body", Pinned: true, Audience: model.NoteAudienceAll},
			{ID: 5, Title: "File match", Body: "file-match-body", FileRefs: []string{"a.go"}, Audience: model.NoteAudienceAll},
		},
	}

	wb := WorkerBrief(d)
	for _, want := range []string{"worker-only-body", "file-match-body", "Shared pinned"} {
		if !strings.Contains(wb, want) {
			t.Errorf("WorkerBrief missing %q:\n%s", want, wb)
		}
	}
	for _, not := range []string{"lead-only-body", "Lead craft", "review-only-body", "Review craft", "shared-pinned-body"} {
		if strings.Contains(wb, not) {
			t.Errorf("WorkerBrief should omit %q:\n%s", not, wb)
		}
	}

	rb := ReviewBrief(d)
	for _, want := range []string{"review-only-body", "file-match-body", "Shared pinned"} {
		if !strings.Contains(rb, want) {
			t.Errorf("ReviewBrief missing %q:\n%s", want, rb)
		}
	}
	for _, not := range []string{"lead-only-body", "Lead craft", "worker-only-body", "Worker craft", "shared-pinned-body"} {
		if strings.Contains(rb, not) {
			t.Errorf("ReviewBrief should omit %q:\n%s", not, rb)
		}
	}

	lead, _ := Shape(d, true, nil)
	joined := strings.Join(lead.NoteTitles, "\n")
	if !strings.Contains(joined, "Lead craft") || !strings.Contains(joined, "Shared pinned") {
		t.Errorf("Shape(lead) missing expected note titles: %v", lead.NoteTitles)
	}
	if strings.Contains(joined, "Worker craft") || strings.Contains(joined, "Review craft") {
		t.Errorf("Shape(lead) leaked worker/review note titles: %v", lead.NoteTitles)
	}
}
