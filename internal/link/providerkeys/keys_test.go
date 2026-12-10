package providerkeys

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeKeys(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "providers.env")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadFileParsesAndEnvWins(t *testing.T) {
	path := writeKeys(t, "# keys\n\nGROQ_API_KEY=gsk_file\nexport GEMINI_API_KEY=\"AIza_file\"\nEMPTY=\n", 0o600)
	k, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	k.env = func(name string) (string, bool) {
		if name == "GROQ_API_KEY" {
			return "gsk_env", true
		}
		return "", false
	}
	if v, ok := k.Get("GROQ_API_KEY"); !ok || v != "gsk_env" {
		t.Fatalf("env should win: %q %v", v, ok)
	}
	if v, ok := k.Get("GEMINI_API_KEY"); !ok || v != "AIza_file" {
		t.Fatalf("file + quotes: %q %v", v, ok)
	}
	if _, ok := k.Get("EMPTY"); ok {
		t.Fatal("empty value counts as unset")
	}
	if _, ok := k.Get("NVIDIA_API_KEY"); ok {
		t.Fatal("missing key")
	}
}

func TestLoadFileRefusesLooseModeAndHidesBadLines(t *testing.T) {
	if _, err := LoadFile(writeKeys(t, "GROQ_API_KEY=x\n", 0o644)); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("world-readable: %v", err)
	}
	_, err := LoadFile(writeKeys(t, "gsk_secretwithoutname\n", 0o600))
	if err == nil || strings.Contains(err.Error(), "gsk_secret") {
		t.Fatalf("bad line must error without echoing it: %v", err)
	}
	if _, err := LoadFile(filepath.Join(t.TempDir(), "none.env")); err != nil {
		t.Fatalf("missing file is fine: %v", err)
	}
}

func TestLookupAndPath(t *testing.T) {
	path := writeKeys(t, "NVIDIA_API_KEY=nvapi-x\n", 0o600)
	t.Setenv(EnvPath, path)
	t.Setenv("NVIDIA_API_KEY", "")
	if Path() != path {
		t.Fatalf("path %q", Path())
	}
	p, key, err := Lookup("NVIDIA")
	if err != nil || key != "nvapi-x" || !p.NonCommercialOnly || p.BaseURL == "" {
		t.Fatalf("nvidia: %+v %q %v", p, key, err)
	}
	t.Setenv("MISTRAL_API_KEY", "")
	if _, _, err := Lookup("mistral"); err == nil || !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Fatalf("unset key: %v", err)
	}
	if p, key, err := Lookup("ovh"); err != nil || key != "" || p.KeyEnv != "" {
		t.Fatalf("keyless: %+v %v", p, err)
	}
	if _, _, err := Lookup("nope"); err == nil {
		t.Fatal("unknown provider")
	}
	for _, name := range []string{"gemini", "mistral", "openrouter", "openai"} {
		if !Presets[name].TrainsOnData {
			t.Fatalf("%s must be tagged trains_on_data", name)
		}
	}
}
