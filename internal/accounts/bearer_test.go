package accounts

import (
	"net/http/httptest"
	"testing"
)

func TestBearerToken(t *testing.T) {
	for header, want := range map[string]string{
		"":                   "",
		"Bearer ptm_abc":     "ptm_abc",
		"bearer   ptm_abc  ": "ptm_abc",
		"  BEARER ptm_abc":   "ptm_abc",
		"Basic dXNlcjpwYXNz": "",
		"Bearer":             "",
		"ptm_abc":            "",
		"Token ptm_abc":      "",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		if got := BearerToken(r); got != want {
			t.Errorf("BearerToken(%q) = %q, want %q", header, got, want)
		}
	}
}
