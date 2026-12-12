package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// seatbeltFixture is a fake macOS layout: a home with private folders, a Go install under
// it and a worktree with a .git directory. The profile text can be checked on any OS; what
// it enforces is tested in sandbox_test.go on macOS.
func seatbeltFixture(t *testing.T, extraPath ...string) (profile string, argv, env []string, home, tmpHome, work string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home = filepath.Join(root, "home")
	tmpHome = filepath.Join(root, "tmphome")
	work = filepath.Join(root, `we"ird\work`)
	goroot := filepath.Join(home, "sdk", "go")
	for _, d := range []string{tmpHome, filepath.Join(work, ".git"), filepath.Join(goroot, "bin"), filepath.Join(home, ".ssh"), filepath.Join(home, ".config", "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(goroot, "VERSION"), filepath.Join(goroot, "bin", "go")} {
		if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s := &Sandbox{Seatbelt: "/usr/bin/sandbox-exec", GoCache: filepath.Join(home, "Library", "Caches", "ptm"), home: home}
	path := append([]string{filepath.Join(goroot, "bin"), filepath.Join(home, ".config", "bin"), home}, extraPath...)
	argv, env, err = s.wrap([]string{"go", "test"}, work, tmpHome, []string{
		"PATH=" + strings.Join(path, string(os.PathListSeparator)), "TMPDIR=/elsewhere", "GOPROXY=https://example.com", "HOME=" + tmpHome})
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) < 3 {
		t.Fatalf("argv = %q", argv)
	}
	return argv[2], argv, env, home, tmpHome, work
}

// rule returns the position of a filter for path in the last rule starting with head, or -1.
func rule(profile, head, filter, path string) int {
	q := `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`
	at := -1
	offset := 0
	for _, line := range strings.SplitAfter(profile, "\n") {
		if strings.HasPrefix(line, head+" ") && strings.Contains(line, "("+filter+" "+q+")") {
			at = offset
		}
		offset += len(line)
	}
	return at
}

func TestSeatbeltWrap(t *testing.T) {
	profile, argv, env, home, tmpHome, work := seatbeltFixture(t)
	if want := []string{"/usr/bin/sandbox-exec", "-p", profile, "go", "test"}; !slices.Equal(argv, want) {
		t.Errorf("argv = %q", argv)
	}
	tmp := filepath.Join(tmpHome, "tmp")
	for _, kv := range []string{"TMPDIR=" + tmp, "GOPROXY=off", "PWD=" + work, "GOCACHE=" + filepath.Join(home, "Library", "Caches", "ptm")} {
		if !slices.Contains(env, kv) {
			t.Errorf("env lacks %s: %q", kv, env)
		}
	}
	if slices.Contains(env, "TMPDIR=/elsewhere") {
		t.Errorf("the caller's TMPDIR was kept: %q", env)
	}
	if fi, err := os.Stat(tmp); err != nil || !fi.IsDir() {
		t.Errorf("TMPDIR was not made: %v", err)
	}
	if !strings.HasPrefix(profile, "(version 1)\n(deny default)\n(deny appleevent-send)\n") {
		t.Errorf("profile does not deny by default:\n%s", profile)
	}
}

func TestSeatbeltWrites(t *testing.T) {
	profile, _, _, home, tmpHome, work := seatbeltFixture(t)
	for _, p := range []string{work, tmpHome, filepath.Join(home, "Library", "Caches", "ptm")} {
		if rule(profile, "(allow file-read* file-write*", "subpath", p) < 0 {
			t.Errorf("%s is not writable:\n%s", p, profile)
		}
	}
	git := filepath.Join(work, ".git")
	allow := rule(profile, "(allow file-read* file-write*", "subpath", work)
	if deny := rule(profile, "(deny file-write*", "subpath", git); deny < allow {
		t.Errorf(".git is not denied after the worktree is allowed:\n%s", profile)
	}
	// Nothing else is writable.
	var writable []string
	for _, line := range strings.Split(profile, "\n") {
		if strings.HasPrefix(line, "(allow") && strings.Contains(line, "file-write*") {
			writable = append(writable, line)
		}
	}
	if len(writable) != 3 {
		t.Errorf("writable: %q", writable)
	}
}

func TestSeatbeltReads(t *testing.T) {
	profile, _, _, home, _, _ := seatbeltFixture(t)
	denyHome := rule(profile, "(deny file-read*", "subpath", home)
	if denyHome < 0 {
		t.Fatalf("home is readable:\n%s", profile)
	}
	for _, p := range []string{"/Users", "/Volumes", "/private/tmp", "/private/var/folders", "/Library/Keychains"} {
		if rule(profile, "(deny file-read*", "subpath", p) < 0 {
			t.Errorf("%s is readable", p)
		}
	}
	// A Go install under the home: its bin is on PATH, and go needs the rest of it too.
	goroot := filepath.Join(home, "sdk", "go")
	if rule(profile, "(allow file-read*", "subpath", goroot) < denyHome {
		t.Errorf("GOROOT is not readable:\n%s", profile)
	}
	if rule(profile, "(allow file-read*", "subpath", home) >= 0 {
		t.Errorf("the home on PATH was allowed:\n%s", profile)
	}
	if rule(profile, "(allow file-read*", "subpath", filepath.Join(home, ".config", "bin")) >= 0 {
		t.Errorf("a private folder on PATH was allowed:\n%s", profile)
	}
	if rule(profile, "(deny file-read*", "subpath", filepath.Join(home, ".ssh")) < denyHome {
		t.Errorf("private folders are not denied again after the allows:\n%s", profile)
	}
}

func TestSeatbeltSymlinkIntoPrivateFolder(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "bin")
	// seatbeltFixture makes its own home, so point the link at a private folder of a fixed one.
	home := filepath.Join(root, "home")
	secret := filepath.Join(home, ".ssh")
	work, tmpHome := filepath.Join(root, "work"), filepath.Join(root, "tmp")
	for _, d := range []string{secret, work, tmpHome} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	s := &Sandbox{Seatbelt: "/usr/bin/sandbox-exec", home: home}
	argv, _, err := s.wrap([]string{"true"}, work, tmpHome, []string{"PATH=" + link})
	if err != nil {
		t.Fatal(err)
	}
	if rule(argv[2], "(allow file-read*", "subpath", link) >= 0 {
		t.Errorf("a link into a private folder was allowed:\n%s", argv[2])
	}
}

func TestSeatbeltNetworkIsLoopbackOnly(t *testing.T) {
	profile, _, _, _, _, _ := seatbeltFixture(t)
	for _, line := range strings.Split(profile, "\n") {
		if !strings.HasPrefix(line, "(allow network") {
			continue
		}
		if !strings.Contains(line, `ip "localhost:*"`) && !strings.Contains(line, "unix-socket (subpath ") {
			t.Errorf("network beyond loopback: %s", line)
		}
	}
}
