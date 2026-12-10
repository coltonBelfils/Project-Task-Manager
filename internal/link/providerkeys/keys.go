// Package providerkeys loads API keys for model providers on the machine that runs ptm-link
// (PTM-306). Keys come from the process environment or a local providers.env file and are
// never sent to the ptm server or stored in ptm.db.
package providerkeys

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnvPath names an environment variable that overrides the key file's location.
const EnvPath = "PTM_PROVIDERS_ENV"

// Path returns the key file: $PTM_PROVIDERS_ENV, else ~/.config/ptm/providers.env.
func Path() string {
	if p := strings.TrimSpace(os.Getenv(EnvPath)); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "ptm", "providers.env")
}

// Keys holds provider keys by environment variable name.
type Keys struct {
	file map[string]string
	env  func(string) (string, bool)
}

// Get returns the key for envVar: the process environment wins over the file.
func (k Keys) Get(envVar string) (string, bool) {
	if k.env != nil {
		if v, ok := k.env(envVar); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), true
		}
	}
	v, ok := k.file[envVar]
	return v, ok && v != ""
}

// Load reads Path(). A missing file is not an error. A file that group or others can read is
// refused, so a key never sits world-readable on a shared machine.
func Load() (Keys, error) { return LoadFile(Path()) }

// LoadFile reads KEY=value lines (blank lines and # comments ignored; an optional "export "
// prefix and matching quotes around the value are stripped).
func LoadFile(path string) (Keys, error) {
	k := Keys{file: map[string]string{}, env: os.LookupEnv}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return k, nil
	}
	if err != nil {
		return k, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return k, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return k, fmt.Errorf("%s is readable by other users (mode %04o); run: chmod 600 %s", path, st.Mode().Perm(), path)
	}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		name, val, ok := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			// Never echo the line: it may hold a key.
			return k, fmt.Errorf("%s:%d: expected NAME=value", path, n)
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		k.file[name] = val
	}
	return k, sc.Err()
}
