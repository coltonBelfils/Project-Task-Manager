package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestPrimeUsesSavedRemote(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var auth []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	dir := filepath.Join(home, ".config", "ptm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"prime-remote": ts.URL + "\n", "token": "ptm_saved\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var out bytes.Buffer
	if code := Execute([]string{"-p", "X", "prime"}, &out, &out, nil); code == 0 {
		t.Errorf("rejected token should fail: %s", out.String())
	}
	if len(auth) != 1 || auth[0] != "Bearer ptm_saved" {
		t.Errorf("server saw %q", auth)
	}

	// An explicit database wins, so scratch runs never reach the server.
	t.Setenv("PTM_DB", filepath.Join(home, "scratch.db"))
	Execute([]string{"prime"}, &out, &out, nil)
	if len(auth) != 1 {
		t.Errorf("prime with $PTM_DB called the server")
	}
}
