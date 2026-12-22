package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// cleanEnv gives the test a home of its own and none of ptm's variables.
func cleanEnv(t *testing.T) (dir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "PTM_") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv(EnvT3CodeHome, "")
	dir = filepath.Join(home, ".config", "ptm")
	if Dir() != dir {
		t.Fatalf("Dir() = %q, want %q", Dir(), dir)
	}
	return dir
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBooleanVariables(t *testing.T) {
	cleanEnv(t)
	read := map[string]func() bool{
		EnvNoDispatch: func() bool { return LoadLinkConfig().NoDispatch != "" },
		EnvNoUpdate:   func() bool { return LoadLinkConfig().NoUpdate != "" },
		EnvTrustProxy: func() bool { c, err := LoadServerConfig(); return c.TrustProxy && err == nil },
		EnvAllowNewer: AllowNewerSchema,
	}
	for name, get := range read {
		for raw, want := range map[string]bool{"": false, "0": false, "false": false, "no": false, "OFF": false, " f ": false,
			"1": true, "true": true, "yes": true, "On": true, " T ": true} {
			t.Setenv(name, raw)
			if v, err := ParseBoolEnv(name); v != want || err != nil {
				t.Errorf("ParseBoolEnv %s=%q: %v, %v", name, raw, v, err)
			}
			if got := get(); got != want {
				t.Errorf("%s=%q means %v, want %v", name, raw, got, want)
			}
		}
		t.Setenv(name, "")
	}
}

// The limit for git hooks is a duration in the environment or in a file.
func TestGitHookTimeout(t *testing.T) {
	dir := cleanEnv(t)
	check := func(want time.Duration, warned bool) {
		t.Helper()
		if c := LoadLinkConfig(); c.GitHookTimeout != want || (c.Warning != "") != warned {
			t.Errorf("got %s and warning %q, want %s and a warning: %v", c.GitHookTimeout, c.Warning, want, warned)
		}
	}
	check(0, false)
	write(t, filepath.Join(dir, fileHookLimit), "90s\n")
	check(90*time.Second, false)
	t.Setenv(EnvGitHookTimeout, "2m")
	check(2*time.Minute, false)
	for _, bad := range []string{"soon", "120", "0s", "-1m"} {
		t.Setenv(EnvGitHookTimeout, bad)
		check(0, true)
	}
}

// What an unclear value means depends on which way is safe.
func TestUnclearBooleanVariables(t *testing.T) {
	cleanEnv(t)
	for _, name := range []string{EnvNoDispatch, EnvNoUpdate, EnvTrustProxy, EnvAllowNewer} {
		t.Setenv(name, "maybe")
		if _, err := ParseBoolEnv(name); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=maybe: %v", name, err)
		}
	}
	if c := LoadLinkConfig(); c.NoDispatch == "" || c.NoUpdate == "" {
		t.Errorf("an unclear opt-out was ignored: %+v", c)
	}
	if AllowNewerSchema() {
		t.Error("an unclear value opened a newer database")
	}
	if _, err := LoadServerConfig(); err == nil {
		t.Error("the server started with an unclear PTM_TRUST_PROXY")
	}
}

func TestOptOutFiles(t *testing.T) {
	dir := cleanEnv(t)
	write(t, filepath.Join(dir, "link-no-dispatch"), "")
	if c := LoadLinkConfig(); c.NoDispatch != "~/.config/ptm/link-no-dispatch exists" || c.NoUpdate != "" {
		t.Errorf("%+v", c)
	}
	write(t, filepath.Join(dir, "link-no-update"), "")
	t.Setenv(EnvNoUpdate, "0") // the file still opts out
	if c := LoadLinkConfig(); c.NoUpdate != "~/.config/ptm/link-no-update exists" {
		t.Errorf("%+v", c)
	}
}

// providers.env is looked for in ~/.config/ptm like ptm's other files, but ptm once kept it in
// the system's configuration folder (~/Library/Application Support on macOS).
func TestProvidersEnvPath(t *testing.T) {
	dir := cleanEnv(t)
	path := filepath.Join(dir, "providers.env")
	if got := ProvidersEnvPath(); got != path {
		t.Errorf("no file yet: %q", got)
	}
	if runtime.GOOS != "darwin" {
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(os.Getenv("HOME"), "Library", "Application Support"))
	}
	system, err := os.UserConfigDir()
	if err != nil || system == filepath.Dir(dir) {
		t.Fatalf("the system's folder must differ here: %q, %v", system, err)
	}
	old := filepath.Join(system, "ptm", "providers.env")
	write(t, old, "A=1")
	if got := ProvidersEnvPath(); got != old {
		t.Errorf("only the old file: %q", got)
	}
	write(t, path, "A=2")
	if got := ProvidersEnvPath(); got != path {
		t.Errorf("both files: %q", got)
	}
	t.Setenv(EnvProvidersEnv, "/elsewhere/keys")
	if got := ProvidersEnvPath(); got != "/elsewhere/keys" {
		t.Errorf("$PTM_PROVIDERS_ENV: %q", got)
	}
}

func TestT3CodeHome(t *testing.T) {
	cleanEnv(t)
	if got := T3CodeHome("/h"); got != "/h/.t3" {
		t.Error(got)
	}
	t.Setenv(EnvT3CodeHome, "/t3")
	if got := T3CodeHome("/h"); got != "/t3" {
		t.Error(got)
	}
}

func TestLoadServerConfig(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	for _, c := range []struct {
		env     map[string]string
		want    ServerConfig
		wantErr string
	}{
		{want: ServerConfig{}},
		{env: map[string]string{EnvBootstrapSHA256: sum}, want: ServerConfig{BootstrapTokenSHA256: sum, BootstrapAdmin: DefaultBootstrapAdmin}},
		{env: map[string]string{EnvBootstrapSHA256: " " + sum + " ", EnvBootstrapAdmin: "colt"}, want: ServerConfig{BootstrapTokenSHA256: sum, BootstrapAdmin: "colt"}},
		{env: map[string]string{EnvBootstrapAdmin: "colt"}, wantErr: EnvBootstrapSHA256},
		{env: map[string]string{EnvBootstrapSHA256: "ptm_plaintext"}, wantErr: "digest"},
		{env: map[string]string{EnvPublicURL: " https://a.example:8443/ ", EnvTrustProxy: "yes"}, want: ServerConfig{PublicURL: "https://a.example:8443/", TrustProxy: true}},
	} {
		cleanEnv(t)
		for _, k := range []string{EnvBootstrapSHA256, EnvBootstrapAdmin, EnvPublicURL, EnvTrustProxy} {
			t.Setenv(k, c.env[k])
		}
		got, err := LoadServerConfig()
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%v: error %v, want one about %s", c.env, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%v: %+v, %v; want %+v", c.env, got, err, c.want)
		}
	}
}

func TestLoadRemoteClientConfig(t *testing.T) {
	cleanEnv(t)
	check := func(what, flagURL, flagFile string, want RemoteClientConfig) {
		t.Helper()
		if got := LoadRemoteClientConfig(flagURL, flagFile); got != want {
			t.Errorf("%s: %+v, want %+v", what, got, want)
		}
	}
	check("nothing set", "", "", RemoteClientConfig{})
	t.Setenv(EnvRemoteURL, "https://env")
	t.Setenv(EnvLinkServer, "https://link")
	t.Setenv(EnvLegacyToken, "legacy")
	check("legacy token", "", "", RemoteClientConfig{URL: "https://env", Token: "legacy"})
	t.Setenv(EnvRemoteTokenFile, "/token")
	check("token file", "", "", RemoteClientConfig{URL: "https://env", TokenFile: "/token"})
	t.Setenv(EnvRemoteToken, "tok")
	check("token", "", "", RemoteClientConfig{URL: "https://env", Token: "tok"})
	check("flags", " https://flag ", " /flag ", RemoteClientConfig{URL: "https://flag", TokenFile: "/flag"})
	t.Setenv(EnvRemoteURL, "")
	if got := LoadRemoteClientConfig("", ""); got.URL != "" {
		t.Errorf("ptm-link's server redirected a ptm command to %s", got.URL)
	}
}

func TestLoadPrimeConfig(t *testing.T) {
	dir := cleanEnv(t)
	write(t, filepath.Join(dir, "prime-remote"), "https://saved\n")
	saved := RemoteClientConfig{URL: "https://saved", TokenFile: filepath.Join(dir, "token")}
	check := func(what string, got, want RemoteClientConfig) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %+v, want %+v", what, got, want)
		}
	}
	check("saved", LoadPrimeConfig("", "", false), saved)
	t.Setenv(EnvRemoteToken, "for another server")
	check("saved, with another server's token", LoadPrimeConfig("", "", false), saved)
	t.Setenv(EnvLegacyToken, "legacy")
	check("saved, $PTM_TOKEN", LoadPrimeConfig("", "", false), RemoteClientConfig{URL: "https://saved", Token: "legacy"})
	check("saved, --token-file", LoadPrimeConfig("", "/flag", false), RemoteClientConfig{URL: "https://saved", TokenFile: "/flag"})
	if got := LoadPrimeConfig("", "", true); got.URL != "" {
		t.Errorf("--db: %+v", got)
	}
	t.Setenv("PTM_DB", "/x.db")
	if got := LoadPrimeConfig("", "", false); got.URL != "" {
		t.Errorf("$PTM_DB: %+v", got)
	}
	t.Setenv(EnvRemoteURL, "https://env")
	check("$PTM_REMOTE_URL", LoadPrimeConfig("", "", false), RemoteClientConfig{URL: "https://env", Token: "for another server"})
}

func TestLoadLinkConfig(t *testing.T) {
	dir := cleanEnv(t)
	c := LoadLinkConfig()
	if want := filepath.Join(filepath.Dir(filepath.Dir(dir)), ".local", "state", "ptm-link", "link.sock"); c != (LinkConfig{Socket: want}) {
		t.Errorf("nothing set: %+v", c)
	}
	t.Setenv(EnvRemoteURL, "https://env/mcp/")
	if got := LoadLinkConfig().Server; got != "https://env" {
		t.Errorf("$PTM_REMOTE_URL: %q", got)
	}
	write(t, filepath.Join(dir, "prime-remote"), "https://saved/\n")
	write(t, filepath.Join(dir, "token"), "saved\n")
	if c := LoadLinkConfig(); c.Server != "https://saved" || c.Token != "saved" {
		t.Errorf("saved: %+v", c)
	}
	t.Setenv(EnvLinkServer, "https://link/")
	t.Setenv(EnvRemoteToken, "tok")
	t.Setenv(EnvLinkSocket, "/s")
	t.Setenv(EnvT3CodeHome, "/t3")
	if c := LoadLinkConfig(); c != (LinkConfig{Server: "https://link", Token: "tok", Socket: "/s", T3Home: "/t3"}) || SavedToken() != "saved" {
		t.Errorf("environment: %+v", c)
	}
}
