package runner

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCancelRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "ptm", "cancelled.json")
	r := NewCancelRegistry(path)
	if ok, _ := r.Cancelled("t3:a"); ok {
		t.Fatal("empty registry reports a cancel")
	}
	if err := r.Mark("t3:a", "user cancel Bearer abcdefghijkl"); err != nil {
		t.Fatal(err)
	}
	ok, reason := NewCancelRegistry(path).Cancelled("t3:a") // a separate process sees it
	if !ok || reason != "user cancel [redacted]" {
		t.Fatalf("cancelled = %v %q", ok, reason)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", fi.Mode())
	}
	if ok, _ := r.Cancelled("t3:b"); ok {
		t.Fatal("other session cancelled")
	}
	if err := r.Clear("t3:a"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.Cancelled("t3:a"); ok {
		t.Fatal("clear ignored")
	}
	if err := r.Mark(" ", ""); err == nil {
		t.Fatal("empty key accepted")
	}

	// Entries expire, and expired ones are dropped on the next write.
	now := time.Now()
	r.now = func() time.Time { return now }
	r.Mark("t3:old", "")
	r.now = func() time.Time { return now.Add(cancelRetention + time.Hour) }
	if ok, _ := r.Cancelled("t3:old"); ok {
		t.Fatal("expired cancel still active")
	}
	r.Mark("t3:new", "")
	if _, ok := r.read()["t3:old"]; ok {
		t.Fatal("expired entry not pruned")
	}

	// Concurrent writers do not lose each other's marks.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			NewCancelRegistry(path).Mark("t3:c"+string(rune('a'+i)), "")
		}(i)
	}
	wg.Wait()
	for i := 0; i < 20; i++ {
		if ok, _ := NewCancelRegistry(path).Cancelled("t3:c" + string(rune('a'+i))); !ok {
			t.Fatalf("lost concurrent mark %d", i)
		}
	}

	// Garbage on disk reads as nothing cancelled, and a nil registry is safe.
	os.WriteFile(path, []byte("not json"), 0o600)
	if ok, _ := r.Cancelled("t3:new"); ok {
		t.Fatal("garbage file reported a cancel")
	}
	var nilReg *CancelRegistry
	if ok, _ := nilReg.Cancelled("x"); ok {
		t.Fatal("nil registry")
	}
}

func TestDefaultCancelPath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/xdg")
	if got := DefaultCancelPath(); got != "/xdg/ptm/link-cancelled.json" {
		t.Fatalf("got %q", got)
	}
}
