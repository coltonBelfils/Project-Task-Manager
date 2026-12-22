package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ptm/internal/model"
)

// Every setting ptm and ptm-link read from the environment or from ~/.config/ptm is resolved
// here (PTM-860), so one name means one thing in both programs and every on/off variable
// understands the same words. An explicit flag wins over everything else.

// Environment variables. PTM_REMOTE_URL and PTM_REMOTE_TOKEN are the names to use; the loaders
// say where an older name still counts.
const (
	EnvRemoteURL       = "PTM_REMOTE_URL"
	EnvRemoteToken     = "PTM_REMOTE_TOKEN"
	EnvRemoteTokenFile = "PTM_REMOTE_TOKEN_FILE"
	EnvLegacyToken     = "PTM_TOKEN"       // PTM_REMOTE_TOKEN, as agents' MCP settings name it
	EnvLinkServer      = "PTM_LINK_SERVER" // PTM_REMOTE_URL for ptm-link only
	EnvLinkSocket      = "PTM_LINK_SOCKET"
	EnvNoDispatch      = "PTM_LINK_NO_DISPATCH"
	EnvNoUpdate        = "PTM_LINK_NO_UPDATE"
	EnvGitHookTimeout  = "PTM_LINK_GIT_HOOK_TIMEOUT"
	EnvProvidersEnv    = "PTM_PROVIDERS_ENV"
	EnvAllowNewer      = "PTM_ALLOW_NEWER_SCHEMA"
	EnvTrustProxy      = "PTM_TRUST_PROXY"
	EnvPublicURL       = "PTM_PUBLIC_URL"
	EnvBootstrapSHA256 = "PTM_BOOTSTRAP_TOKEN_SHA256"
	EnvBootstrapAdmin  = "PTM_BOOTSTRAP_ADMIN"
	EnvWorkerAgent     = "PTM_WORKER_AGENT"
	EnvT3CodeHome      = "T3CODE_HOME"
)

// Files in Dir.
const (
	fileToken      = "token"
	fileServer     = "prime-remote"
	fileNoDispatch = "link-no-dispatch"
	fileNoUpdate   = "link-no-update"
	fileHookLimit  = "link-git-hook-timeout"
)

// DefaultBootstrapAdmin is the bootstrap admin's handle when PTM_BOOTSTRAP_ADMIN is unset.
const DefaultBootstrapAdmin = "admin"

func invalid(format string, args ...any) error {
	return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf(format, args...), "")
}

func env(name string) string { return strings.TrimSpace(os.Getenv(name)) }

// ParseBoolEnv reads an on/off environment variable: 1, true, yes, on, or 0, false, no, off, in
// any case. Unset or empty is false; anything else is an error.
func ParseBoolEnv(name string) (bool, error) {
	raw := env(name)
	switch strings.ToLower(raw) {
	case "", "0", "f", "false", "n", "no", "off":
		return false, nil
	case "1", "t", "true", "y", "yes", "on":
		return true, nil
	}
	return false, invalid("%s must be a boolean (true/false, yes/no, on/off or 1/0), got %q", name, raw)
}

// AllowNewerSchema reports whether PTM_ALLOW_NEWER_SCHEMA lets this ptm open a database that a
// newer ptm migrated. A value it does not understand keeps the check.
func AllowNewerSchema() bool {
	on, err := ParseBoolEnv(EnvAllowNewer)
	return on && err == nil
}

// Dir is ptm's configuration folder, ~/.config/ptm on every system, or "" without a home.
func Dir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return DirIn(home)
}

// DirIn is Dir for the user whose home folder is home.
func DirIn(home string) string { return filepath.Join(home, ".config", "ptm") }

// file returns the trimmed content of a file in Dir, or "".
func file(name string) string {
	dir := Dir()
	if dir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// T3CodeHome is T3 Code's folder for the user whose home folder is home: $T3CODE_HOME or ~/.t3.
func T3CodeHome(home string) string {
	return cmp.Or(env(EnvT3CodeHome), filepath.Join(home, ".t3"))
}

// ProvidersEnvPath is the file with the model providers' API keys: $PTM_PROVIDERS_ENV, else
// providers.env in Dir. A file only in the system's own configuration folder still counts: ptm
// used to look there (~/Library/Application Support on macOS, $XDG_CONFIG_HOME on Linux).
func ProvidersEnvPath() string {
	if p := env(EnvProvidersEnv); p != "" {
		return p
	}
	path := filepath.Join(Dir(), "providers.env")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if dir, err := os.UserConfigDir(); err == nil {
			old := filepath.Join(dir, "ptm", "providers.env")
			if _, err := os.Stat(old); err == nil {
				return old
			}
		}
	}
	return path
}

// ServerConfig is what a hosted ptm server reads from its environment.
type ServerConfig struct {
	// BootstrapTokenSHA256 is empty when no bootstrap admin is configured.
	BootstrapTokenSHA256 string
	BootstrapAdmin       string
	PublicURL            string
	TrustProxy           bool
}

// LoadServerConfig reads PTM_BOOTSTRAP_TOKEN_SHA256, PTM_BOOTSTRAP_ADMIN, PTM_PUBLIC_URL and
// PTM_TRUST_PROXY. Plaintext bootstrap tokens are rejected so they never end up in a server's
// configuration.
func LoadServerConfig() (ServerConfig, error) {
	if env("PTM_MCP_TOKENS") != "" {
		return ServerConfig{}, model.NewAppError(model.ErrCodeValidation, "$PTM_MCP_TOKENS is no longer supported",
			"Tokens are per user and stored in the database: unset it and create one with `ptm token create`.")
	}
	c := ServerConfig{BootstrapTokenSHA256: env(EnvBootstrapSHA256), BootstrapAdmin: env(EnvBootstrapAdmin), PublicURL: env(EnvPublicURL)}
	switch {
	case c.BootstrapTokenSHA256 == "" && c.BootstrapAdmin != "":
		return c, invalid("%s is set but %s is not", EnvBootstrapAdmin, EnvBootstrapSHA256)
	case strings.HasPrefix(c.BootstrapTokenSHA256, "ptm_"):
		return c, invalid("%s must be the SHA-256 hex digest of the token, not the token itself", EnvBootstrapSHA256)
	case c.BootstrapTokenSHA256 != "" && c.BootstrapAdmin == "":
		c.BootstrapAdmin = DefaultBootstrapAdmin
	}
	var err error
	c.TrustProxy, err = ParseBoolEnv(EnvTrustProxy)
	return c, err
}

// RemoteClientConfig says which hosted server a ptm command talks to, and as whom. An empty URL
// means the local database.
type RemoteClientConfig struct {
	URL string
	// Token is the API token, or "" to read it from TokenFile.
	Token, TokenFile string
}

// LoadRemoteClientConfig resolves the --remote and --token-file flags: the URL falls back to
// $PTM_REMOTE_URL, and the token to $PTM_REMOTE_TOKEN, then $PTM_REMOTE_TOKEN_FILE, then
// $PTM_TOKEN.
func LoadRemoteClientConfig(flagURL, flagTokenFile string) RemoteClientConfig {
	c := RemoteClientConfig{URL: cmp.Or(strings.TrimSpace(flagURL), env(EnvRemoteURL)), TokenFile: strings.TrimSpace(flagTokenFile)}
	if c.TokenFile == "" {
		if c.Token = env(EnvRemoteToken); c.Token == "" {
			if c.TokenFile = env(EnvRemoteTokenFile); c.TokenFile == "" {
				c.Token = env(EnvLegacyToken)
			}
		}
	}
	return c
}

// LoadPrimeConfig is LoadRemoteClientConfig for ptm prime, which also uses the server saved in
// ~/.config/ptm/prime-remote with $PTM_TOKEN or the token beside it, unless a local database was
// named; $PTM_REMOTE_TOKEN goes with $PTM_REMOTE_URL, which may be another server. Only
// prime reads it, so hooks shared through a repository can use a server without redirecting
// commands that change data (as $PTM_REMOTE_URL does).
func LoadPrimeConfig(flagURL, flagTokenFile string, localDB bool) RemoteClientConfig {
	c := LoadRemoteClientConfig(flagURL, flagTokenFile)
	if c.URL != "" || localDB || env("PTM_DB") != "" {
		return c
	}
	saved := file(fileServer)
	if saved == "" {
		return c
	}
	c = RemoteClientConfig{URL: saved, TokenFile: strings.TrimSpace(flagTokenFile)}
	if c.TokenFile == "" {
		if c.Token = env(EnvLegacyToken); c.Token == "" {
			c.TokenFile = filepath.Join(Dir(), fileToken)
		}
	}
	return c
}

// LinkConfig is what ptm-link reads from the environment and ~/.config/ptm.
type LinkConfig struct {
	Server, Token, Socket string
	// T3Home is $T3CODE_HOME, or "" for T3 Code's own default.
	T3Home string
	// NoDispatch and NoUpdate say why this computer opted out of dispatched work and of
	// self-updates; "" means it did not.
	NoDispatch, NoUpdate string
	// GitHookTimeout is how long a git command that runs hooks may take; 0 is the default.
	GitHookTimeout time.Duration
	// Warning is about a setting that was ignored because it makes no sense.
	Warning string
}

// LoadLinkConfig resolves ptm-link's settings. The server is $PTM_LINK_SERVER, then
// ~/.config/ptm/prime-remote, then $PTM_REMOTE_URL: a saved token is for the saved server, so
// a URL set for other commands must not redirect it. The token is $PTM_REMOTE_TOKEN or
// ~/.config/ptm/token.
func LoadLinkConfig() LinkConfig {
	c := LinkConfig{
		Server:     cmp.Or(baseURL(env(EnvLinkServer)), baseURL(file(fileServer)), baseURL(env(EnvRemoteURL))),
		Token:      cmp.Or(env(EnvRemoteToken), SavedToken()),
		Socket:     env(EnvLinkSocket),
		T3Home:     env(EnvT3CodeHome),
		NoDispatch: optedOut(EnvNoDispatch, fileNoDispatch),
		NoUpdate:   optedOut(EnvNoUpdate, fileNoUpdate),
	}
	name, raw := EnvGitHookTimeout, env(EnvGitHookTimeout)
	if raw == "" {
		name, raw = "~/.config/ptm/"+fileHookLimit, file(fileHookLimit)
	}
	if raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			c.GitHookTimeout = d
		} else {
			c.Warning = fmt.Sprintf("%s must be a duration such as 90s or 4m, got %q; using the default", name, raw)
		}
	}
	if c.Socket == "" {
		home, _ := os.UserHomeDir()
		c.Socket = filepath.Join(home, ".local", "state", "ptm-link", "link.sock")
	}
	return c
}

// baseURL is a server's address without the /mcp path agents use, which PTM_REMOTE_URL may have.
func baseURL(u string) string {
	return strings.TrimRight(strings.TrimSuffix(strings.TrimRight(u, "/"), "/mcp"), "/")
}

// WorkerAgent is the name a stdio worker-mode server acts under, when its launcher sets one.
func WorkerAgent() string { return env(EnvWorkerAgent) }

// SavedToken is the API token in ~/.config/ptm/token, all that ptm-link's background service
// sees.
func SavedToken() string { return file(fileToken) }

// optedOut says why this computer opted out of something, or "". A value ParseBoolEnv does not
// understand counts as opting out: whoever set it meant to.
func optedOut(name, marker string) string {
	if on, err := ParseBoolEnv(name); on || err != nil {
		return "$" + name + " is set"
	}
	if dir := Dir(); dir != "" {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return "~/.config/ptm/" + marker + " exists"
		}
	}
	return ""
}
