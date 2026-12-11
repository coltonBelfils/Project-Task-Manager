package providerkeys

import (
	"fmt"
	"sort"
	"strings"
)

// Preset is an OpenAI-compatible provider's endpoint, key variable and data terms. The terms
// seed a model profile's trains_on_data / non_commercial_only / zero_data_retention flags.
type Preset struct {
	Provider          string `json:"provider"`
	BaseURL           string `json:"base_url"`
	KeyEnv            string `json:"key_env,omitempty"` // "" = no key needed
	TrainsOnData      bool   `json:"trains_on_data,omitempty"`
	NonCommercialOnly bool   `json:"non_commercial_only,omitempty"`
	ZeroDataRetention bool   `json:"zero_data_retention,omitempty"`
	Note              string `json:"note,omitempty"`
}

// Presets are the free and near-free providers surveyed in PTM-302 (2026-12-10). Training
// flags are conservative: a provider whose free tier may train on inputs is tagged so.
var Presets = map[string]Preset{
	"gemini": {Provider: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", KeyEnv: "GEMINI_API_KEY",
		TrainsOnData: true, Note: "Google AI Studio free tier may use data for training"},
	"groq": {Provider: "groq", BaseURL: "https://api.groq.com/openai/v1", KeyEnv: "GROQ_API_KEY",
		Note: "free tier per model: 10 RPM, 100 RPD, 8K TPM (from 2026-12-14)"},
	"openrouter": {Provider: "openrouter", BaseURL: "https://openrouter.ai/api/v1", KeyEnv: "OPENROUTER_API_KEY",
		TrainsOnData: true, Note: ":free models route to hosts that may train; set account privacy / ZDR to narrow them"},
	"nvidia": {Provider: "nvidia", BaseURL: "https://integrate.api.nvidia.com/v1", KeyEnv: "NVIDIA_API_KEY",
		NonCommercialOnly: true, Note: "prototyping and evaluation only"},
	"mistral": {Provider: "mistral", BaseURL: "https://api.mistral.ai/v1", KeyEnv: "MISTRAL_API_KEY",
		TrainsOnData: true, Note: "Experiment plan trains on inputs and outputs by default"},
	"cerebras": {Provider: "cerebras", BaseURL: "https://api.cerebras.ai/v1", KeyEnv: "CEREBRAS_API_KEY"},
	"sambanova": {Provider: "sambanova", BaseURL: "https://api.sambanova.ai/v1", KeyEnv: "SAMBANOVA_API_KEY",
		Note: "20 requests per day; failover only"},
	"zai": {Provider: "zai", BaseURL: "https://api.z.ai/api/paas/v4", KeyEnv: "ZAI_API_KEY",
		Note: "Flash models; retry 429 codes 1302/1305 with backoff"},
	"cohere": {Provider: "cohere", BaseURL: "https://api.cohere.ai/compatibility/v1", KeyEnv: "COHERE_API_KEY",
		NonCommercialOnly: true, Note: "trial: 1,000 calls per month, evaluation only"},
	"openai": {Provider: "openai", BaseURL: "https://api.openai.com/v1", KeyEnv: "OPENAI_API_KEY",
		TrainsOnData: true, Note: "the data-sharing program's free tokens train on traffic; public or non-sensitive projects only"},
	"ovh": {Provider: "ovh", BaseURL: "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1",
		Note: "anonymous: 1 request per model per IP per calendar year (measured 2026-12-11); not seeded for dispatch (PTM-394)"},
}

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
		return p, "", fmt.Errorf("%s is not set: export it or add %s=... to %s (mode 0600)", p.KeyEnv, p.KeyEnv, Path())
	}
	return p, key, nil
}
