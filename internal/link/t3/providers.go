package t3

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"

	"ptm/internal/link/runner"
)

// driverCLI is the command each T3 provider driver runs. T3 lists a configured provider even
// when its CLI is missing (codex here, PTM-299), and launching on it would fail.
var driverCLI = map[string]string{"claudeAgent": "claude", "antigravity": "agy", "codex": "codex"}

// LogicalProvider maps a T3 provider instance id to ptm's provider name, the inverse of
// InstanceID: claudeAgent is ptm's claude; other ids pass through.
func LogicalProvider(instance string) string {
	if instance == "claudeAgent" {
		return "claude"
	}
	return instance
}

// settingsPath is T3's settings.json: SettingsPath, else <BaseDir or $T3CODE_HOME or
// ~/.t3>/userdata/settings.json.
func (r *Runner) settingsPath() string {
	if r.SettingsPath != "" {
		return r.SettingsPath
	}
	home := r.BaseDir
	if home == "" {
		home = os.Getenv("T3CODE_HOME")
	}
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(h, ".t3")
	}
	return filepath.Join(home, "userdata", "settings.json")
}

// providers lists what T3 on this machine can launch, for the router (dispatch.adapterOffers):
// T3's enabled provider instances (settings.json providerInstances) whose driver CLI is
// installed, under ptm's provider names, with no model restriction. Without a readable
// settings.json it assumes T3's built-in instances.
func (r *Runner) providers() []runner.ProviderOffering {
	look := r.LookPath
	if look == nil {
		look = exec.LookPath
	}
	type instance struct {
		Driver  string `json:"driver"`
		Enabled *bool  `json:"enabled"`
	}
	instances := map[string]instance{}
	var settings struct {
		ProviderInstances map[string]instance `json:"providerInstances"`
	}
	if p := r.settingsPath(); p != "" {
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &settings) == nil && settings.ProviderInstances != nil {
			instances = settings.ProviderInstances
		}
	}
	if len(instances) == 0 {
		for id := range driverCLI {
			instances[id] = instance{Driver: id}
		}
	}
	seen := map[string]bool{}
	var out []runner.ProviderOffering
	for id, in := range instances {
		if in.Enabled != nil && !*in.Enabled {
			continue
		}
		driver := in.Driver
		if driver == "" {
			driver = id
		}
		if cli, known := driverCLI[driver]; known {
			if _, err := look(cli); err != nil {
				continue
			}
		}
		if p := LogicalProvider(id); !seen[p] {
			seen[p] = true
			out = append(out, runner.ProviderOffering{Provider: p})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}
