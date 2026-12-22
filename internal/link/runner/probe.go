package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Provider probe statuses (PTM-371).
const (
	ProbeOK          = "ok"           // GET /models answered 2xx with a model list
	ProbeAuthFailed  = "auth_failed"  // 401 or 403: the key is wrong, revoked or lacks access
	ProbeRateLimited = "rate_limited" // 429: the key works but is out of quota for now
	ProbeUnreachable = "unreachable"  // no HTTP answer (DNS, connection, timeout)
	ProbeError       = "error"        // any other HTTP status, or a reply that is not a model list
	ProbeNoKey       = "no_key"       // the provider needs a key and none is set
)

// Probe defaults.
const (
	DefaultProbeInterval = time.Hour        // how long a passed probe (or auth failure) is trusted
	DefaultProbeRetry    = 5 * time.Minute  // how soon a transient failure is retried
	DefaultProbeTimeout  = 15 * time.Second // one GET /models
	MaxProbeModels       = 50               // chat models kept per provider
	maxProbeBody         = 4 << 20
)

// ProviderProbe is the result of checking one provider's key with GET {base}/models, which
// burns no chat quota. It never holds the key or the provider's response body.
type ProviderProbe struct {
	Provider    string    `json:"provider"`
	KeyEnv      string    `json:"key_env,omitempty"`
	Status      string    `json:"status"`
	HTTPStatus  int       `json:"http_status,omitempty"`
	Models      []string  `json:"models,omitempty"` // chat models, sorted, at most MaxProbeModels
	ModelsTotal int       `json:"models_total,omitempty"`
	CheckedAt   time.Time `json:"checked_at,omitzero"`
}

// Offered reports whether a provider with this probe should be offered for dispatch: its key
// works (ok), or works but is momentarily out of quota (rate_limited).
func (p ProviderProbe) Offered() bool { return p.Status == ProbeOK || p.Status == ProbeRateLimited }

type probeEntry struct {
	probe   ProviderProbe
	keyHash [32]byte // in memory only, so a changed key (or providers.env) forces a re-probe
}

func (r *OpenAICompatRunner) probeTTL(status string) time.Duration {
	switch status {
	case ProbeOK, ProbeAuthFailed:
		return durOr(r.ProbeInterval, DefaultProbeInterval)
	}
	return durOr(r.ProbeRetry, DefaultProbeRetry)
}

// Probes checks every provider, sorted by name. A provider whose key is unchanged and whose
// last probe is still fresh is answered from the cache with no HTTP request; force re-probes
// them all. Providers without a key report no_key and are not called.
func (r *OpenAICompatRunner) Probes(ctx context.Context, force bool) []ProviderProbe {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	if r.probes == nil {
		r.probes = map[string]probeEntry{}
	}
	names := make([]string, 0, len(r.Providers))
	for name := range r.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]ProviderProbe, len(names))
	hashes := make([][32]byte, len(names))
	fresh := make([]bool, len(names))
	now := r.clock()
	var wg sync.WaitGroup
	for i, name := range names {
		p := r.Providers[name]
		key, ok := r.key(p)
		if !ok {
			out[i] = ProviderProbe{Provider: name, KeyEnv: p.KeyEnv, Status: ProbeNoKey}
			delete(r.probes, name)
			continue
		}
		hashes[i] = sha256.Sum256([]byte(name + "\x00" + key))
		if e, ok := r.probes[name]; ok && !force && e.keyHash == hashes[i] && now.Sub(e.probe.CheckedAt) < r.probeTTL(e.probe.Status) {
			out[i] = e.probe
			continue
		}
		fresh[i] = true
		wg.Add(1)
		go func(i int, name string, p OpenAIProvider, key string) {
			defer wg.Done()
			out[i] = r.probeOne(ctx, name, p, key)
		}(i, name, p, key)
	}
	wg.Wait()
	for i, name := range names {
		if !fresh[i] {
			continue
		}
		// A transient failure keeps the models of the last good probe with the same key.
		if prev, ok := r.probes[name]; ok && prev.keyHash == hashes[i] && len(out[i].Models) == 0 &&
			(out[i].Status == ProbeRateLimited || out[i].Status == ProbeUnreachable) {
			out[i].Models, out[i].ModelsTotal = prev.probe.Models, prev.probe.ModelsTotal
		}
		// The caller gave up: a failure then says nothing about the provider, so forget it.
		if ctx.Err() != nil && (out[i].Status == ProbeUnreachable || out[i].Status == ProbeError) {
			continue
		}
		r.probes[name] = probeEntry{probe: out[i], keyHash: hashes[i]}
	}
	return out
}

func (r *OpenAICompatRunner) probeOne(ctx context.Context, name string, p OpenAIProvider, key string) (res ProviderProbe) {
	res = ProviderProbe{Provider: name, KeyEnv: p.KeyEnv, Status: ProbeError}
	defer func() { res.CheckedAt = r.clock() }()
	if !strings.HasPrefix(p.BaseURL, "http://") && !strings.HasPrefix(p.BaseURL, "https://") {
		return res
	}
	ctx, cancel := context.WithTimeout(ctx, durOr(r.ProbeTimeout, DefaultProbeTimeout))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.BaseURL, "/")+"/models", nil)
	if err != nil {
		return res
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range p.Headers {
		req.Header.Set(k, v)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		res.Status = ProbeUnreachable
		return res
	}
	defer resp.Body.Close()
	res.HTTPStatus = resp.StatusCode
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		res.Status = ProbeAuthFailed
		return res
	case resp.StatusCode == http.StatusTooManyRequests:
		res.Status = ProbeRateLimited
		return res
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return res
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxProbeBody)).Decode(&list); err != nil {
		return res
	}
	ids := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		ids = append(ids, m.ID)
	}
	res.Models, res.ModelsTotal = chatModels(ids)
	res.Status = ProbeOK
	return res
}

// nonChatModel marks model ids that are not chat models (embeddings, speech, images, ...).
var nonChatModel = []string{"embed", "whisper", "tts", "speech", "transcri", "audio", "dall-e",
	"imagen", "veo", "lyria", "flux", "stable-diffusion", "sdxl", "image-generation", "-image",
	"moderation", "guard", "rerank", "retriever", "clip", "aqa"}

func freeModel(id string) bool {
	return strings.HasSuffix(id, ":free") || strings.HasSuffix(id, "/free")
}

// chatModels keeps the chat models among ids (Gemini's "models/" prefix stripped), sorted with
// free variants first and deduplicated, capped at MaxProbeModels. total counts them before the cap.
func chatModels(ids []string) (models []string, total int) {
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimPrefix(strings.TrimSpace(id), "models/")
		lower := strings.ToLower(id)
		if id == "" || seen[id] {
			continue
		}
		skip := false
		for _, w := range nonChatModel {
			if strings.Contains(lower, w) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		seen[id] = true
		models = append(models, id)
	}
	// Free variants (OpenRouter's ":free" and "openrouter/free") first, so the cap keeps them.
	sort.Slice(models, func(i, j int) bool {
		fi, fj := freeModel(models[i]), freeModel(models[j])
		if fi != fj {
			return fi
		}
		return models[i] < models[j]
	})
	total = len(models)
	if len(models) > MaxProbeModels {
		models = models[:MaxProbeModels]
	}
	return models, total
}
