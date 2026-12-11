package link

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ptm/internal/link/runner"
)

func TestDaemonRegistersOpenAICompatRunnerWithLocalKeys(t *testing.T) {
	for _, env := range []string{"GEMINI_API_KEY", "GROQ_API_KEY", "OPENROUTER_API_KEY", "NVIDIA_API_KEY", "MISTRAL_API_KEY",
		"CEREBRAS_API_KEY", "SAMBANOVA_API_KEY", "ZAI_API_KEY", "COHERE_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(env, "")
	}
	keyFile := filepath.Join(t.TempDir(), "providers.env")
	const key = "gsk_testkey0123456789abcdefABCDEF"
	if err := os.WriteFile(keyFile, []byte("# test\nGROQ_API_KEY="+key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PTM_PROVIDERS_ENV", keyFile)

	d := &Daemon{Machine: "test", NoProviderProbe: true}
	caps := d.Capabilities(context.Background())
	var adapters []runner.Capabilities
	if err := json.Unmarshal(caps.Adapters, &adapters); err != nil {
		t.Fatal(err)
	}
	var oc *runner.Capabilities
	for i := range adapters {
		if adapters[i].Adapter == runner.AdapterOpenAICompat {
			oc = &adapters[i]
		}
	}
	if oc == nil || !oc.Available || oc.CancelMode != runner.CancelHardKill {
		t.Fatalf("openai_compat adapter missing: %+v", adapters)
	}
	var names []string
	for _, p := range oc.Providers {
		names = append(names, p.Provider)
	}
	// groq has its key in the file; ovh needs none; the rest have no key here.
	if len(names) != 2 || names[0] != "groq" || names[1] != "ovh" {
		t.Fatalf("providers = %v", names)
	}

	// The key from the file reaches the provider (with the preset swapped for a mock URL).
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "pong"}}}})
	}))
	defer srv.Close()
	r, err := d.runnerFor(runner.AdapterOpenAICompat)
	if err != nil {
		t.Fatal(err)
	}
	oa := r.(*runner.OpenAICompatRunner)
	p := oa.Providers["groq"]
	p.BaseURL = srv.URL + "/v1"
	oa.Providers["groq"] = p
	h, err := oa.Launch(context.Background(), runner.LaunchSpec{Provider: "groq", Model: "openai/gpt-oss-20b", Prompt: "ping",
		Options: map[string]string{runner.OptMode: "chat"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := oa.Wait(ctx, h)
	if err != nil || st.State != runner.StateSucceeded || gotAuth != "Bearer "+key {
		t.Fatalf("status %+v err %v auth %q", st, err, gotAuth)
	}
	if _, err := oa.Launch(context.Background(), runner.LaunchSpec{Provider: "gemini", Model: "m", Prompt: "p",
		Options: map[string]string{runner.OptMode: "chat"}}); err == nil {
		t.Fatal("launched gemini without a key")
	}
	if _, err := oa.Launch(context.Background(), runner.LaunchSpec{Provider: "groq", Model: "m", Prompt: "p",
		Options: map[string]string{runner.OptMode: "chat", runner.OptBaseURL: "https://evil.example/v1"}}); err == nil {
		t.Fatal("groq's key could be sent to another base URL")
	}

	// The model's commands get the script.run risk guard, with no approval escape.
	if err := oa.CommandGuard([]string{"git", "push", "--force"}); err == nil {
		t.Fatal("force push allowed")
	}
	if err := oa.CommandGuard([]string{"go", "test", "./..."}); err != nil {
		t.Fatalf("go test refused: %v", err)
	}
}
