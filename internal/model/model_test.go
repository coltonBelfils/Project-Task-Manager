package model

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestEnumValidatorsAndHelpers(t *testing.T) {
	for _, k := range ValidKinds {
		if !k.Valid() {
			t.Fatalf("expected kind %q to be valid", k)
		}
	}
	if Kind("invalid").Valid() {
		t.Fatal("expected invalid kind to fail Valid()")
	}

	for _, s := range ValidStatuses {
		if !s.Valid() {
			t.Fatalf("expected status %q to be valid", s)
		}
	}
	if Status("bogus").Valid() {
		t.Fatal("expected bogus status to fail Valid()")
	}
	if !StatusDone.IsTerminal() || !StatusCancelled.IsTerminal() {
		t.Fatal("expected done and cancelled to be terminal")
	}
	if StatusTodo.IsTerminal() || StatusInProgress.IsTerminal() || StatusBlocked.IsTerminal() {
		t.Fatal("expected open statuses not to be terminal")
	}

	if !OwnerAgent.Valid() || !OwnerUser.Valid() || OwnerRole("bot").Valid() {
		t.Fatal("unexpected OwnerRole.Valid result")
	}

	if !PriorityCritical.Valid() || !PriorityLow.Valid() || Priority(-1).Valid() || Priority(4).Valid() {
		t.Fatal("unexpected Priority.Valid result")
	}
	if PriorityCritical.Label() != "P0-critical" || PriorityHigh.Label() != "P1-high" ||
		PriorityMedium.Label() != "P2-medium" || PriorityLow.Label() != "P3-low" ||
		Priority(9).Label() != "P9" {
		t.Fatal("unexpected Priority.Label output")
	}

	if !DifficultyNone.Valid() {
		t.Fatal("expected empty difficulty to be valid")
	}
	for _, d := range ValidDifficulties {
		if !d.Valid() {
			t.Fatalf("expected difficulty %q to be valid", d)
		}
	}
	if Difficulty("extreme").Valid() {
		t.Fatal("expected extreme difficulty to be invalid")
	}

	if got, err := NormalizeDifficulty("  NONE "); err != nil || got != DifficultyNone {
		t.Fatalf("expected 'none' to normalize to '', got %q err=%v", got, err)
	}
	if got, err := NormalizeDifficulty(" HaRd "); err != nil || got != DifficultyHard {
		t.Fatalf("expected ' HaRd ' to normalize to hard, got %q err=%v", got, err)
	}
	if _, err := NormalizeDifficulty("impossible"); ExitCodeFor(err) != ExitValidation {
		t.Fatalf("expected validation error for impossible difficulty, got %v", err)
	}

	if !FileScopeUnset.Valid() {
		t.Fatal("expected empty file_scope_policy to be valid")
	}
	for _, p := range ValidFileScopePolicies {
		if !p.Valid() {
			t.Fatalf("expected file_scope_policy %q to be valid", p)
		}
	}
	if FileScopePolicy("always").Valid() {
		t.Fatal("expected invalid file_scope_policy to fail Valid()")
	}
	if got, err := NormalizeFileScopePolicy(""); err != nil || got != FileScopeUnset {
		t.Fatalf("expected empty file_scope_policy to normalize to '', got %q err=%v", got, err)
	}
	if got, err := NormalizeFileScopePolicy("  NoNe "); err != nil || got != FileScopeUnset {
		t.Fatalf("expected 'none' to normalize to '', got %q err=%v", got, err)
	}
	if got, err := NormalizeFileScopePolicy("  StRiCt "); err != nil || got != FileScopeStrict {
		t.Fatalf("expected ' StRiCt ' to normalize to strict, got %q err=%v", got, err)
	}
	for _, p := range []string{"off", "warn", "strict"} {
		if got, err := NormalizeFileScopePolicy(p); err != nil || string(got) != p {
			t.Fatalf("expected %q, got %q err=%v", p, got, err)
		}
	}
	if _, err := NormalizeFileScopePolicy("always"); ExitCodeFor(err) != ExitValidation {
		t.Fatalf("expected validation error for invalid file_scope_policy, got %v", err)
	}

	for _, rt := range ValidRelationTypes {
		if !rt.Valid() {
			t.Fatalf("expected relation type %q to be valid", rt)
		}
	}
	if RelationType("blocks").Valid() {
		t.Fatal("expected invalid relation type to fail Valid()")
	}
}

func TestNormalizeProjectKeyAndSlugify(t *testing.T) {
	if k, err := NormalizeProjectKey("  low1 "); err != nil || k != "LOW1" {
		t.Fatalf("expected LOW1, got %q err=%v", k, err)
	}
	for _, bad := range []string{"", "A", "1AB", "ABCDEFGHIJK", "LOW-1"} {
		if _, err := NormalizeProjectKey(bad); ExitCodeFor(err) != ExitValidation {
			t.Fatalf("expected validation error for project key %q, got %v", bad, err)
		}
	}

	// Separators get a hint with the stripped key.
	for raw, want := range map[string]string{"LOW_TEMP": "LOWTEMP", "low-temp": "LOWTEMP", "my proj": "MYPROJ"} {
		_, err := NormalizeProjectKey(raw)
		var appErr *AppError
		if !errors.As(err, &appErr) || !strings.Contains(appErr.Hint, "Try "+want) {
			t.Fatalf("key %q: expected hint suggesting %s, got %v", raw, want, err)
		}
	}
	// No suggestion when stripping still leaves an invalid key.
	if _, err := NormalizeProjectKey("A_1234567890"); err == nil {
		t.Fatal("expected error")
	} else if strings.Contains(err.(*AppError).Hint, "Try ") {
		t.Fatalf("unexpected suggestion: %v", err.(*AppError).Hint)
	}

	cases := map[string]string{
		"Lowlight":             "lowlight",
		"  Project Todo Mgr! ": "project-todo-mgr",
		"foo---bar__baz":       "foo-bar-baz",
		"---":                  "",
		"":                     "",
	}
	for in, want := range cases {
		if got := Slugify(in); got != want {
			t.Fatalf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAppErrorExitAndHTTPStatusMappings(t *testing.T) {
	e1 := NewAppError(ErrCodeValidation, "bad input", "check flag")
	if e1.Error() != "bad input (hint: check flag)" {
		t.Fatalf("unexpected Error() with hint: %q", e1.Error())
	}
	e2 := NewAppError(ErrCodeNotFound, "missing", "")
	if e2.Error() != "missing" {
		t.Fatalf("unexpected Error() without hint: %q", e2.Error())
	}

	if ExitCodeFor(nil) != ExitOK || HTTPStatusFor(nil) != http.StatusOK {
		t.Fatal("nil error should map to ExitOK and 200")
	}
	generic := errors.New("boom")
	if ExitCodeFor(generic) != ExitGeneral || HTTPStatusFor(generic) != http.StatusInternalServerError {
		t.Fatal("non-AppError should map to ExitGeneral and 500")
	}

	tests := []struct {
		code       string
		wantExit   int
		wantStatus int
	}{
		{ErrCodeValidation, ExitValidation, http.StatusBadRequest},
		{ErrCodeNotFound, ExitNotFound, http.StatusNotFound},
		{ErrCodeConflict, ExitConflict, http.StatusConflict},
		{ErrCodeCycle, ExitConflict, http.StatusConflict},
		{ErrCodeVersionMismatch, ExitConflict, http.StatusConflict},
		{ErrCodeGuardrailUserTask, ExitGuardrail, http.StatusUnprocessableEntity},
		{ErrCodeGuardrailStaleTask, ExitGuardrail, http.StatusUnprocessableEntity},
		{ErrCodeGuardrailComposite, ExitGuardrail, http.StatusUnprocessableEntity},
		{ErrCodeGuardrailBlocked, ExitGuardrail, http.StatusUnprocessableEntity},
		{ErrCodeGeneral, ExitGeneral, http.StatusInternalServerError},
		// FORBIDDEN (DB file permissions, API host/origin guard) keeps CLI exit 1 but is HTTP 403.
		{ErrCodeForbidden, ExitGeneral, http.StatusForbidden},
		{ErrCodeProjectArchived, ExitGuardrail, http.StatusUnprocessableEntity},
		{ErrCodeRateLimited, ExitGuardrail, http.StatusTooManyRequests},
	}
	for _, tc := range tests {
		err := NewAppError(tc.code, "msg", "")
		if got := ExitCodeFor(err); got != tc.wantExit {
			t.Fatalf("ExitCodeFor(%s) = %d, want %d", tc.code, got, tc.wantExit)
		}
		if got := HTTPStatusFor(err); got != tc.wantStatus {
			t.Fatalf("HTTPStatusFor(%s) = %d, want %d", tc.code, got, tc.wantStatus)
		}
	}
}
