package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCheckSecretsProviderPatterns(t *testing.T) {
	positive := []struct {
		name     string
		content  string
		wantRule string
	}{
		{
			name:     "groq_key",
			content:  "GROQ_API_KEY=" + "gsk_" + strings.Repeat("aB12", 13) + "\n",
			wantRule: "groq_key",
		},
		{
			name:     "openrouter_key",
			content:  "OPENROUTER_API_KEY=" + "sk-" + "or-v1-" + strings.Repeat("a1b2c3d4", 8) + "\n",
			wantRule: "openrouter_key",
		},
		{
			name:     "nvidia_key",
			content:  "NVIDIA_API_KEY=" + "nvapi-" + strings.Repeat("Ab12_-", 10) + "Xy90\n",
			wantRule: "nvidia_key",
		},
		{
			name:     "nvidia_key_trailing_hyphen",
			content:  "NVIDIA_API_KEY=\"" + "nvapi-" + strings.Repeat("Ab12", 15) + "Xy9-\"\n",
			wantRule: "nvidia_key",
		},
		{
			name:     "openai_proj_key",
			content:  "key=" + "sk-" + "proj-" + strings.Repeat("aB12_-", 8) + "\n",
			wantRule: "openai_key",
		},
		{
			name:     "openai_svcacct_key",
			content:  "key=" + "sk-" + "svcacct-" + strings.Repeat("aB12_-", 8) + "\n",
			wantRule: "openai_key",
		},
		{
			name:     "openai_admin_key",
			content:  "key=" + "sk-" + "admin-" + strings.Repeat("aB12_-", 8) + "\n",
			wantRule: "openai_key",
		},
		{
			name:     "openai_none_key",
			content:  "key=" + "sk-" + "None-" + strings.Repeat("aB12_-", 8) + "\n",
			wantRule: "openai_key",
		},
		{
			name:     "openai_legacy_key",
			content:  "key=" + "sk-" + strings.Repeat("aB12", 12) + "\n",
			wantRule: "openai_key",
		},
		{
			name:     "anthropic_key_no_openai_overlap",
			content:  "key=" + "sk-" + "ant-api03-" + strings.Repeat("x9", 12) + "\n",
			wantRule: "anthropic_key",
		},
	}

	for _, tc := range positive {
		t.Run("positive/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			rel := tc.name + ".txt"
			writeRepoFile(t, dir, rel, tc.content)

			findings, _, err := CheckSecrets(dir, []string{rel})
			if err != nil {
				t.Fatalf("CheckSecrets(%s): %v", rel, err)
			}
			if len(findings) != 1 || findings[0].Rule != tc.wantRule || findings[0].Line != 1 {
				t.Fatalf("got findings %+v, want single finding with rule=%q line=1", findings, tc.wantRule)
			}
		})
	}

	negative := []struct {
		name    string
		content string
	}{
		{"short_groq_fixture", "key=" + "gsk_" + "testkey0123456789abcdefABCDEF\n"},
		{"short_nvidia_fixture", "key=" + "nvapi-" + "abcdefghijklmnopqrstuv\n"},
		{"short_openrouter_fixture", "key=" + "sk-" + "or-v1-abcdef0123456789\n"},
		{"short_openai_fixture", "key=" + "sk-" + "secretToken1234567890\n"},
		{"short_openai_hyphenated", "key=" + "sk-" + "rotated-but-wrong\n"},
		{"mid_identifier_groq", "prefix_" + "gsk_" + strings.Repeat("aB12", 13) + "\n"},
		{"mid_identifier_nvidia", "prefix_" + "nvapi-" + strings.Repeat("Ab12", 16) + "\n"},
		{"mid_identifier_openai", "prefix_" + "sk-" + strings.Repeat("aB12", 12) + "\n"},
	}

	for _, tc := range negative {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			rel := tc.name + ".txt"
			writeRepoFile(t, dir, rel, tc.content)

			findings, _, err := CheckSecrets(dir, []string{rel})
			if err != nil {
				t.Fatalf("CheckSecrets(%s): %v", rel, err)
			}
			if len(findings) != 0 {
				t.Fatalf("expected no findings for %s, got %+v", tc.name, findings)
			}
		})
	}
}

func TestCheckSecretsProvidersEnv(t *testing.T) {
	for _, rel := range []string{"providers.env", "config/providers.env", "PROVIDERS.ENV"} {
		t.Run("scan/"+rel, func(t *testing.T) {
			dir := t.TempDir()
			writeRepoFile(t, dir, rel, "GROQ_API_KEY=placeholder\n")

			findings, _, err := CheckSecrets(dir, []string{rel})
			if err != nil {
				t.Fatalf("CheckSecrets(%s): %v", rel, err)
			}
			if len(findings) != 1 || findings[0].Rule != "secret_filename" || findings[0].Path != rel {
				t.Fatalf("got findings %+v, want secret_filename for %q", findings, rel)
			}
		})
	}

	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, false)

	for _, rel := range []string{"providers.env", "nested/providers.env"} {
		writeRepoFile(t, mainDir, rel, "GROQ_API_KEY=placeholder\n")
		_, err := eng.Commit(ctx, CommitOptions{
			WorktreeDir: mainDir,
			Files:       []string{rel},
			Message:     "try committing providers.env",
		})
		if CodeOf(err) != ErrSecretDetected {
			t.Fatalf("expected ErrSecretDetected for %s, got %v", rel, err)
		}
		var ge *Error
		if !errors.As(err, &ge) || len(ge.Findings) != 1 || ge.Findings[0].Rule != "secret_filename" {
			t.Fatalf("expected secret_filename finding for %s, got %+v", rel, err)
		}
		st, err := eng.Status(ctx, mainDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Staged) != 0 {
			t.Fatalf("index modified after rejecting %s: %+v", rel, st.Staged)
		}
		_ = os.Remove(filepath.Join(mainDir, filepath.FromSlash(rel)))
	}

	writeRepoFile(t, mainDir, "providers.env.example", "GROQ_API_KEY=replace-me\n")
	res, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: mainDir,
		Files:       []string{"providers.env.example"},
		Message:     "allow providers.env.example",
	})
	if err != nil {
		t.Fatalf("expected providers.env.example commit to succeed, got %v", err)
	}
	if !slices.Equal(res.Files, []string{"providers.env.example"}) {
		t.Fatalf("unexpected committed files: %v", res.Files)
	}
}

func TestRedactConflictTextProviderKeys(t *testing.T) {
	groqKey := "gsk_" + strings.Repeat("aB12", 13)
	openrouterKey := "sk-" + "or-v1-" + strings.Repeat("a1b2c3d4", 8)
	nvidiaKey := "nvapi-" + strings.Repeat("Ab12_-", 10) + "Xy90"
	nvidiaTrailing := "nvapi-" + strings.Repeat("Ab12", 15) + "Xy9-"
	openaiProj := "sk-" + "proj-" + strings.Repeat("aB12_-", 8)
	openaiLegacy := "sk-" + strings.Repeat("aB12", 12)

	cases := []struct {
		name  string
		input string
		key   string
		want  string
	}{
		{"groq", "val=" + groqKey + " end", groqKey, "val=[redacted] end"},
		{"openrouter", "val=" + openrouterKey + " end", openrouterKey, "val=[redacted] end"},
		{"nvidia", "val=" + nvidiaKey + " end", nvidiaKey, "val=[redacted] end"},
		{"nvidia_trailing_hyphen", "val=\"" + nvidiaTrailing + "\" end", nvidiaTrailing, "val=\"[redacted]\" end"},
		{"openai_proj", "val=" + openaiProj + " end", openaiProj, "val=[redacted] end"},
		{"openai_legacy", "val=" + openaiLegacy + " end", openaiLegacy, "val=[redacted] end"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redactConflictText(tc.input)
			if strings.Contains(got, tc.key) {
				t.Fatalf("secret leaked in %q", got)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckSecretsCurrentRepoClean(t *testing.T) {
	repoRoot, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %s: %v", repoRoot, err)
	}

	cmd := exec.Command("git", "-C", repoRoot, "ls-files", "-z")
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || strippedGitEnv[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "LC_ALL=C")
	cmd.Env = env

	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git ls-files -z in %s: %v\nstderr: %s", repoRoot, err, stderr.String())
	}

	var paths []string
	seen := make(map[string]bool)
	for _, raw := range bytes.Split(out.Bytes(), []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		p := string(raw)
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for _, extra := range []string{"internal/link/git/secrets.go", "internal/link/git/secrets_test.go"} {
		if !seen[extra] {
			seen[extra] = true
			paths = append(paths, extra)
		}
	}

	findings, _, err := CheckSecrets(repoRoot, paths)
	if err != nil {
		t.Fatalf("CheckSecrets(repoRoot): %v", err)
	}
	if len(findings) != 0 {
		var details []string
		for _, f := range findings {
			details = append(details, fmt.Sprintf("%s:%d [%s]", f.Path, f.Line, f.Rule))
		}
		t.Fatalf("current repository has secret scan findings:\n%s", strings.Join(details, "\n"))
	}
}

// awsKey is a made-up key; it is put together here so that this file does not match itself.
func awsKey(tail string) string { return "AKI" + "A" + strings.Repeat("Q", 16-len(tail)) + tail }

func TestCheckSecretsScansLargeFilesFully(t *testing.T) {
	dir := t.TempDir()
	filler := strings.Repeat("0123456789 abcdef\n", 3<<20/18)
	line := strings.Count(filler, "\n") + 1
	writeRepoFile(t, dir, "large.txt", filler+"key="+awsKey("A")+"\nend\n")
	// One very long line, with the key at every offset around the places where a reader may cut it.
	oneLine := strings.Repeat("x ", secretScanChunk)
	cut := secretScanChunk + secretScanOverlap
	var names []string
	for back := range 24 {
		name := fmt.Sprintf("line-%02d.txt", back)
		writeRepoFile(t, dir, name, "first\n"+oneLine[:cut-6-back]+" "+awsKey("B")+" "+oneLine+"\n"+awsKey("C")+"\n")
		names = append(names, name)
	}
	findings, unscanned, err := CheckSecrets(dir, append(names, "large.txt"))
	if err != nil || len(unscanned) != 0 {
		t.Fatal(unscanned, err)
	}
	want := []SecretFinding{{Path: "large.txt", Rule: "aws_access_key", Line: line}}
	for _, name := range names {
		want = append(want, SecretFinding{Path: name, Rule: "aws_access_key", Line: 2}, SecretFinding{Path: name, Rule: "aws_access_key", Line: 3})
	}
	if !slices.Equal(findings, want) {
		t.Fatalf("got  %v\nwant %v", findings, want)
	}
}

// A binary file is not searched, and the commit says so.
func TestCommitNamesFilesItDidNotScan(t *testing.T) {
	mainDir, _ := newTestRepo(t, false)
	writeRepoFile(t, mainDir, "image.bin", "\x89PNG\x00\x00 "+awsKey("A"))
	writeRepoFile(t, mainDir, "a.txt", "a\n")
	res, err := New().Commit(t.Context(), CommitOptions{WorktreeDir: mainDir, Files: []string{"image.bin", "a.txt"}, Message: "add"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Unscanned, []string{"image.bin"}) {
		t.Fatalf("unscanned = %v", res.Unscanned)
	}
}

func TestAllowMarkerLetsAFixtureThrough(t *testing.T) {
	dir := t.TempDir()
	writeRepoFile(t, dir, "a_test.go", "x := \""+awsKey("A")+"\" // "+allowSecretMarker+"\ny := \""+awsKey("B")+"\"\n")
	writeRepoFile(t, dir, ".env", "A=1 # "+allowSecretMarker+"\n")
	findings, _, err := CheckSecrets(dir, []string{"a_test.go", ".env"})
	want := []SecretFinding{{Path: ".env", Rule: "env_file"}, {Path: "a_test.go", Rule: "aws_access_key", Line: 2}}
	if err != nil || !slices.Equal(findings, want) {
		t.Fatalf("got %v %v, want %v", findings, err, want)
	}
}

// privateKey is a made-up key block with the given body line.
func privateKey(body string) string {
	return "-----BEGIN " + "PRIVATE KEY-----\n" + body + "\n-----END " + "PRIVATE KEY-----\n"
}

// Resuming a merge refuses secrets that the resolution adds, not those a parent already has.
func TestResumeChecksOnlyNewLinesForSecrets(t *testing.T) {
	ctx := context.Background()
	fixture := "top\n" + awsKey("A") + "\n" + privateKey("old") + "end\n"
	for _, tc := range []struct {
		name, readme, fixture string
		extra                 map[string]string // staged by the agent besides the conflicted file
		want                  string            // the path refused
	}{
		{name: "what the parent already had", readme: "both\n"},
		{name: "a parent's secret in the conflicted file", readme: "main\nboth\n" + awsKey("M") + "\n"},
		{name: "a new secret in the conflicted file", readme: "both\n" + awsKey("N") + "\n", want: "README.md"},
		{name: "a new secret beside a parent's", readme: "both\n", fixture: fixture + awsKey("N") + "\n", want: "fixture_test.txt"},
		{name: "a second copy of a parent's private key header", readme: "both\n", fixture: fixture + privateKey("new"), want: "fixture_test.txt"},
		{name: "a parent's private key replaced", readme: "both\n", fixture: strings.Replace(fixture, "old", "new", 1), want: "fixture_test.txt"},
		{name: "a harmless edit of a parent's file", readme: "both\n", fixture: "new top\n" + fixture},
		{name: "a parent's env file", readme: "both\n", extra: map[string]string{".env": "A=1\n"}},
		{name: "a new line in a parent's env file", readme: "both\n", extra: map[string]string{".env": "A=1\nB=2\n"}, want: ".env"},
		{name: "a new env file", readme: "both\n", extra: map[string]string{"sub/.env": "A=1\n"}, want: "sub/.env"},
		{name: "a new empty env file", readme: "both\n", extra: map[string]string{"sub/.env": ""}, want: "sub/.env"},
	} {
		for _, inSync := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sync=%v", tc.name, inSync), func(t *testing.T) {
				eng := New()
				mainDir, _ := newTestRepo(t, false)
				opts := PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11"}
				if inSync {
					opts.Ancestors = anc("PTM-10")
				}
				wt, err := eng.PrepareWorktree(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				commitFile(t, eng, wt.WorktreePath, "PTM-11", "README.md", "task\n")
				if inSync { // the conflict is then between ptm-10 and main
					if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: opts.Ancestors, KeepWorktree: true}); err != nil || r.Status != MergeStatusMerged {
						t.Fatalf("%+v %v", r, err)
					}
					commitFile(t, eng, wt.WorktreePath, "PTM-11", "x.txt", "x\n")
				}
				writeRepoFile(t, mainDir, "README.md", "main\n"+awsKey("M")+"\n")
				writeRepoFile(t, mainDir, "fixture_test.txt", fixture)
				writeRepoFile(t, mainDir, ".env", "A=1\n")
				runGit(t, mainDir, "add", "-f", ".")
				runGit(t, mainDir, "commit", "-m", "main")

				mo := MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: opts.Ancestors}
				res, err := eng.Merge(ctx, mo)
				if err != nil || res.Status != MergeStatusConflict {
					t.Fatalf("want a conflict: %+v %v", res, err)
				}
				dir := res.Conflict.WorktreePath
				writeRepoFile(t, dir, "README.md", tc.readme)
				if tc.fixture != "" {
					writeRepoFile(t, dir, "fixture_test.txt", tc.fixture)
					runGit(t, dir, "add", "fixture_test.txt")
				}
				for name, content := range tc.extra {
					writeRepoFile(t, dir, name, content)
					runGit(t, dir, "add", "-f", name)
				}
				res, err = eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: mo})
				if tc.want == "" {
					if err != nil || res.Status != MergeStatusMerged {
						t.Fatalf("want it merged: %+v %v", res, err)
					}
					return
				}
				var ge *Error
				if !errors.As(err, &ge) || ge.Code != ErrSecretDetected || len(ge.Findings) == 0 {
					t.Fatalf("want the secret refused: %+v %v", res, err)
				}
				for _, f := range ge.Findings {
					if f.Path != tc.want {
						t.Errorf("refused %+v, want only %s", f, tc.want)
					}
				}
			})
		}
	}
}
