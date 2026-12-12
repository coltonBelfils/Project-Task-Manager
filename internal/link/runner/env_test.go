package runner

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestCleanEnvAllowlist(t *testing.T) {
	realHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realHome, ".cargo"), 0o755); err != nil {
		t.Fatal(err)
	}
	parent := []string{
		"PATH=/usr/bin:/bin", "HOME=" + realHome, "LANG=C.UTF-8", "LC_ALL=C", "TMPDIR=/tmp/x",
		"GOFLAGS=-mod=mod", "GOPROXY=https://proxy.golang.org",
		"PTM_TOKEN=t1", "PTM_SERVER=https://ptm", "OPENROUTER_API_KEY=k1", "GITHUB_TOKEN=g1",
		"GO_SECRET=s1", "GOOGLE_CLOUD_PROJECT=p", "GOOGLE_API_KEY=k2", "AWS_ACCESS_KEY_ID=a",
		"SSH_AUTH_SOCK=/tmp/agent", "RANDOM_THING=1",
	}
	got := envMap(CleanEnv(parent, "/tmp/fresh-home"))
	want := map[string]string{
		"PATH": "/usr/bin:/bin", "LANG": "C.UTF-8", "LC_ALL": "C", "TMPDIR": "/tmp/x",
		"GOFLAGS": "-mod=mod", "GOPROXY": "https://proxy.golang.org", "HOME": "/tmp/fresh-home",
		"GOPATH": filepath.Join(realHome, "go"), "GOCACHE": filepath.Join(goCacheBase(runtime.GOOS, realHome, ""), "go-build"),
		"CARGO_HOME": filepath.Join(realHome, ".cargo"),
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for _, k := range []string{"PTM_TOKEN", "PTM_SERVER", "OPENROUTER_API_KEY", "GITHUB_TOKEN", "GO_SECRET",
		"GOOGLE_CLOUD_PROJECT", "GOOGLE_API_KEY", "AWS_ACCESS_KEY_ID", "SSH_AUTH_SOCK", "RANDOM_THING",
		"RUSTUP_HOME", "GOENV"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s inherited, want it dropped", k)
		}
	}
	if len(got) != len(want) {
		t.Errorf("env = %v, want exactly %v", got, want)
	}
}

func TestCleanEnvKeepsExplicitCaches(t *testing.T) {
	got := envMap(CleanEnv([]string{"HOME=/h", "GOPATH=/gp", "GOCACHE=/gc", "XDG_CACHE_HOME=/xc"}, "/new"))
	if got["GOPATH"] != "/gp" || got["GOCACHE"] != "/gc" || got["XDG_CACHE_HOME"] != "/xc" || got["HOME"] != "/new" {
		t.Fatalf("env = %v", got)
	}
}

func TestRunScriptCleanEnvHidesSecrets(t *testing.T) {
	t.Setenv("PTM_LINK_TEST_API_KEY", "sk-very-secret-value")
	t.Setenv("PTM_LINK_TEST_PLAIN", "plain")
	r := RunScript(context.Background(), ScriptSpec{
		Shell:    `env; echo "home=$HOME"; test -d "$HOME" && test -w "$HOME" && echo home-ok; command -v sh >/dev/null && echo path-ok`,
		Env:      map[string]string{"EXTRA": "added"},
		CleanEnv: true,
	})
	if !r.OK() {
		t.Fatalf("run failed: %+v", r)
	}
	for _, bad := range []string{"sk-very-secret-value", "PTM_LINK_TEST_PLAIN"} {
		if strings.Contains(r.Output, bad) {
			t.Errorf("output contains %q:\n%s", bad, r.Output)
		}
	}
	for _, good := range []string{"EXTRA=added", "home-ok", "path-ok"} {
		if !strings.Contains(r.Output, good) {
			t.Errorf("output lacks %q:\n%s", good, r.Output)
		}
	}
	var home string
	for _, l := range strings.Split(r.Output, "\n") {
		if h, ok := strings.CutPrefix(l, "home="); ok {
			home = h
		}
	}
	if real, _ := os.UserHomeDir(); home == "" || home == real {
		t.Fatalf("HOME = %q, want a fresh temporary directory", home)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("temporary HOME %s not removed after the run: %v", home, err)
	}
}

// Go's default cache and config folders differ by OS (os.UserCacheDir, os.UserConfigDir).
func TestGoCacheAndConfigBase(t *testing.T) {
	for _, c := range []struct{ goos, xdg, cache, config string }{
		{"linux", "", "/h/.cache", "/h/.config"},
		{"linux", "/x", "/x", "/x"},
		{"darwin", "", "/h/Library/Caches", "/h/Library/Application Support"},
		{"darwin", "/x", "/h/Library/Caches", "/h/Library/Application Support"},
	} {
		if got := goCacheBase(c.goos, "/h", c.xdg); got != c.cache {
			t.Errorf("goCacheBase(%s, xdg=%q) = %q, want %q", c.goos, c.xdg, got, c.cache)
		}
		if got := goConfigBase(c.goos, "/h", c.xdg); got != c.config {
			t.Errorf("goConfigBase(%s, xdg=%q) = %q, want %q", c.goos, c.xdg, got, c.config)
		}
	}
}
