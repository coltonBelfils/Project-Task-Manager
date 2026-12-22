package link

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ptm/internal/model"
)

func hashOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestUpdaterReplacesItself(t *testing.T) {
	newProgram := []byte("#!/bin/sh\n# new program\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/link/ptm-link-darwin-arm64" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(newProgram)
	}))
	defer srv.Close()
	c := Client{Server: srv.URL + "/mcp", Token: "t"}

	setup := func(t *testing.T) (*Updater, string, chan string) {
		exe := filepath.Join(t.TempDir(), "ptm-link")
		if err := os.WriteFile(exe, []byte("old program"), 0o755); err != nil {
			t.Fatal(err)
		}
		done := make(chan string, 4)
		u := &Updater{Exe: exe, Logf: t.Logf,
			Refresh: func(_ context.Context, e string) error { done <- "refresh " + e; return nil },
			Done:    func() { done <- "done" }}
		return u, exe, done
	}
	content := func(t *testing.T, exe string) string {
		b, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("same build", func(t *testing.T) {
		u, exe, done := setup(t)
		u.Offer(context.Background(), c, model.LinkBuild{File: "ptm-link-darwin-arm64", SHA256: hashOf([]byte("old program"))})
		select {
		case got := <-done:
			t.Fatalf("updated to the build it runs: %s", got)
		case <-time.After(200 * time.Millisecond):
		}
		if content(t, exe) != "old program" {
			t.Fatal("program changed")
		}
	})

	t.Run("new build", func(t *testing.T) {
		u, exe, done := setup(t)
		u.Offer(context.Background(), c, model.LinkBuild{File: "ptm-link-darwin-arm64", SHA256: hashOf(newProgram)})
		for _, want := range []string{"refresh " + exe, "done"} {
			select {
			case got := <-done:
				if got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("no %q", want)
			}
		}
		if content(t, exe) != string(newProgram) || u.Build() != hashOf(newProgram) {
			t.Fatalf("program: %q build %s", content(t, exe), u.Build())
		}
		if got := content(t, exe+PreviousSuffix); got != "old program" {
			t.Fatalf("previous program = %q", got)
		}
		if st, _ := os.Stat(exe); st.Mode().Perm() != 0o755 {
			t.Fatalf("mode %v", st.Mode())
		}
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".ptm-link-update-*")); len(left) != 0 {
			t.Fatalf("left behind: %v", left)
		}
	})

	t.Run("wrong hash or missing build", func(t *testing.T) {
		for _, b := range []model.LinkBuild{
			{File: "ptm-link-darwin-arm64", SHA256: hashOf([]byte("something else"))},
			{File: "ptm-link-linux-amd64", SHA256: hashOf(newProgram)},
		} {
			u, exe, done := setup(t)
			u.Offer(context.Background(), c, b)
			select {
			case got := <-done:
				t.Fatalf("%+v: %s", b, got)
			case <-time.After(300 * time.Millisecond):
			}
			if content(t, exe) != "old program" {
				t.Fatalf("%+v: program changed", b)
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".ptm-link-update-*")); len(left) != 0 {
				t.Fatalf("left behind: %v", left)
			}
		}
	})
}

func TestDaemonPassesOffersOn(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "ptm-link")
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{Logf: t.Logf, sessions: map[string]*session{}}
	// Without an Updater, an offer is ignored.
	d.handleLine(context.Background(), model.StreamLine{Type: "update", Update: &model.LinkBuild{File: "f", SHA256: "abc"}})
	if st := d.status().(map[string]any); st["updates"] != false {
		t.Fatalf("status: %+v", st)
	}
	d.Update = &Updater{Exe: exe, Logf: t.Logf}
	if st := d.status().(map[string]any); st["updates"] != true || st["build"] != short(hashOf([]byte("x"))) {
		t.Fatalf("status: %+v", st)
	}
}

func TestUpdaterRetriesNetworkTrouble(t *testing.T) {
	old := updateRetry
	updateRetry = 10 * time.Millisecond
	defer func() { updateRetry = old }()
	program := []byte("#!/bin/sh\n# new program\n")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls == 1 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close() // the connection drops
			return
		}
		_, _ = w.Write(program)
	}))
	defer srv.Close()
	exe := filepath.Join(t.TempDir(), "ptm-link")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	u := &Updater{Exe: exe, Logf: t.Logf, Done: func() { close(done) }}
	u.Offer(context.Background(), Client{Server: srv.URL}, model.LinkBuild{File: "ptm-link-linux-arm64", SHA256: hashOf(program)})
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("no update after a dropped download")
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

// PTM-954: a build that does not run here never replaces the running program, which would
// leave the service restarting a broken one that cannot fetch a fixed build.
func TestUpdaterRefusesProgramThatDoesNotRun(t *testing.T) {
	for name, program := range map[string]string{
		"not executable here": "not a program",
		"fails":               "#!/bin/sh\necho cannot start >&2\nexit 3\n",
	} {
		t.Run(name, func(t *testing.T) {
			var downloads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				downloads.Add(1)
				_, _ = w.Write([]byte(program))
			}))
			defer srv.Close()
			exe := filepath.Join(t.TempDir(), "ptm-link")
			if err := os.WriteFile(exe, []byte("old program"), 0o755); err != nil {
				t.Fatal(err)
			}
			logged := make(chan string, 8)
			u := &Updater{Exe: exe, Logf: func(f string, a ...any) { logged <- fmt.Sprintf(f, a...) },
				Refresh: func(context.Context, string) error { t.Error("hooks refreshed"); return nil },
				Done:    func() { t.Error("restarted") }}
			offer := func() {
				u.Offer(context.Background(), Client{Server: srv.URL}, model.LinkBuild{File: "f", SHA256: hashOf([]byte(program))})
			}
			offer()
			select {
			case msg := <-logged:
				if !strings.Contains(msg, "does not run on this computer") {
					t.Fatalf("logged %q", msg)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("nothing logged")
			}
			if b, err := os.ReadFile(exe); err != nil || string(b) != "old program" {
				t.Fatalf("program = %q %v", b, err)
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), "*ptm-link*")); len(left) != 1 {
				t.Fatalf("files: %v", left)
			}
			// The server offers it again on each connection: it is not downloaded each time.
			offer()
			time.Sleep(200 * time.Millisecond)
			if n := downloads.Load(); n != 1 {
				t.Fatalf("downloaded %d times", n)
			}
		})
	}
}
