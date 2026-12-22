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
