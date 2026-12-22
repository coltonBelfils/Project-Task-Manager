package providerkeys

import (
	"fmt"
	"sort"
	"strings"

	"ptm/internal/config"
	"ptm/internal/model"
)

// Preset is a provider's static metadata; model holds it so the server can seed profiles
// without the key loader.
type Preset = model.ProviderPreset

// Presets are the known providers.
var Presets = model.ProviderPresets

// Names returns the preset provider ids, sorted.
func Names() []string {
	out := make([]string, 0, len(Presets))
	for k := range Presets {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Lookup returns provider's preset and its key from Load(). A provider that needs no key
// returns an empty key. The error names the variable and file to set, never a key.
func Lookup(provider string) (Preset, string, error) {
	keys, err := Load()
	if err != nil {
		return Preset{}, "", err
	}
	return keys.Lookup(provider)
}

// Lookup is Lookup with keys already loaded.
func (k Keys) Lookup(provider string) (Preset, string, error) {
	p, ok := Presets[strings.ToLower(strings.TrimSpace(provider))]
	if !ok {
		return Preset{}, "", fmt.Errorf("no preset for provider %q (known: %s)", provider, strings.Join(Names(), ", "))
	}
	if p.KeyEnv == "" {
		return p, "", nil
	}
	key, ok := k.Get(p.KeyEnv)
	if !ok {
		return p, "", fmt.Errorf("%s is not set: export it or add %s=... to %s (mode 0600)", p.KeyEnv, p.KeyEnv, config.ProvidersEnvPath())
	}
	return p, key, nil
}
