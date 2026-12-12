package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// cleanEnvNames are inherited unchanged by CleanEnv (unless they look like credentials).
var cleanEnvNames = map[string]bool{
	"PATH": true, "LANG": true, "LANGUAGE": true, "TZ": true, "TERM": true,
	"USER": true, "LOGNAME": true, "SHELL": true, "TMPDIR": true,
	"CC": true, "CXX": true, "CFLAGS": true, "CXXFLAGS": true, "LDFLAGS": true,
	"CGO_ENABLED": true, "PKG_CONFIG_PATH": true, "JAVA_HOME": true,
	"XDG_CACHE_HOME": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
}

// cleanEnvPrefixes are inherited by prefix: locale and toolchain settings.
var cleanEnvPrefixes = []string{"LC_", "GO", "CARGO_", "RUSTUP_"}

// CleanEnv builds the environment for code a model wrote from parent (os.Environ() form).
// It keeps only allowlisted variables (PATH, locale, TMPDIR, compiler and Go/Rust toolchain
// settings), drops any whose names look like credentials even then, and sets HOME to home.
// So that build caches stay warm under the new HOME, the Go and Rust cache and toolchain
// locations the parent would use (GOPATH, GOCACHE, GOENV, CARGO_HOME, RUSTUP_HOME) are
// pinned to their real values when the parent does not set them.
func CleanEnv(parent []string, home string) []string {
	vals := map[string]string{}
	for _, kv := range parent {
		name, v, ok := strings.Cut(kv, "=")
		if ok {
			vals[name] = v
		}
	}
	realHome := vals["HOME"]
	if realHome == "" {
		realHome, _ = os.UserHomeDir()
	}
	cacheDir := goCacheBase(runtime.GOOS, realHome, vals["XDG_CACHE_HOME"])
	configDir := goConfigBase(runtime.GOOS, realHome, vals["XDG_CONFIG_HOME"])

	out := make([]string, 0, 24)
	seen := map[string]bool{}
	for _, kv := range parent {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || seen[name] || !cleanEnvAllowed(name) || secretEnvName.MatchString(name) {
			continue
		}
		seen[name] = true
		out = append(out, kv)
	}
	pin := func(name, value string, mustExist bool) {
		if seen[name] || value == "" {
			return
		}
		if mustExist {
			if _, err := os.Stat(value); err != nil {
				return
			}
		}
		seen[name] = true
		out = append(out, name+"="+value)
	}
	if realHome != "" {
		pin("GOPATH", filepath.Join(realHome, "go"), false)
		pin("CARGO_HOME", filepath.Join(realHome, ".cargo"), true)
		pin("RUSTUP_HOME", filepath.Join(realHome, ".rustup"), true)
	}
	if cacheDir != "" {
		pin("GOCACHE", filepath.Join(cacheDir, "go-build"), false)
	}
	if configDir != "" {
		pin("GOENV", filepath.Join(configDir, "go", "env"), true)
	}
	return append(out, "HOME="+home)
}

func cleanEnvAllowed(name string) bool {
	if cleanEnvNames[name] {
		return true
	}
	if strings.HasPrefix(name, "GOOGLE") { // cloud credentials and settings, not Go's
		return false
	}
	for _, p := range cleanEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// goCacheBase is os.UserCacheDir for another HOME: where Go puts go-build by default.
// On macOS that is ~/Library/Caches, whatever XDG_CACHE_HOME says.
func goCacheBase(goos, home, xdg string) string {
	switch {
	case goos == "darwin" && home != "":
		return filepath.Join(home, "Library", "Caches")
	case goos != "darwin" && xdg != "":
		return xdg
	case home != "":
		return filepath.Join(home, ".cache")
	}
	return ""
}

// goConfigBase is os.UserConfigDir for another HOME: where Go keeps go/env by default.
func goConfigBase(goos, home, xdg string) string {
	switch {
	case goos == "darwin" && home != "":
		return filepath.Join(home, "Library", "Application Support")
	case goos != "darwin" && xdg != "":
		return xdg
	case home != "":
		return filepath.Join(home, ".config")
	}
	return ""
}
