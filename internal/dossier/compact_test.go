package dossier

import "testing"

func TestClipRunes(t *testing.T) {
	if got, cut := ClipRunes("short", 10); got != "short" || cut {
		t.Fatalf("short text is kept: %q %v", got, cut)
	}
	got, cut := ClipRunes("alpha beta gamma delta epsilon", 14)
	if !cut || got != "alpha beta…" {
		t.Fatalf("cut at a word boundary: %q %v", got, cut)
	}
	if got, _ := ClipRunes("ééééééééééé", 4); got != "éééé…" {
		t.Fatalf("cuts runes, not bytes: %q", got)
	}
}
