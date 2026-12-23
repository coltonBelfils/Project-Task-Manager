package link

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ptm/internal/model"
)

func claudeLine(id, mod, effort string, in, out, read, write int) string {
	return fmt.Sprintf(`{"type":"assistant","effort":%q,"message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d}}}`+"\n",
		effort, id, mod, in, out, read, write)
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeUsageCountsEachMessageOnce(t *testing.T) {
	dir := t.TempDir()
	state, tr := filepath.Join(dir, "usage.json"), filepath.Join(dir, "s.jsonl")
	appendFile(t, tr, claudeLine("old", "claude-opus-5-5", "high", 9, 9, 9, 9))
	tracker := &usageTracker{path: state}
	if got := tracker.collect("claude", tr, "s", false); len(got) != 0 {
		t.Fatalf("history counted: %+v", got)
	}
	line := claudeLine("m1", "claude-sonnet-5-5", "medium", 2, 300, 4000, 500)
	appendFile(t, tr, line+line)
	appendFile(t, filepath.Join(dir, "s", "subagents", "agent-a.jsonl"), claudeLine("m2", "claude-haiku-5-5", "low", 1, 10, 20, 30))
	want := []model.UsageDelta{
		{Model: "claude-sonnet-5-5", Effort: "medium", InputTokens: 2, OutputTokens: 300, CachedTokens: 4000, CacheWriteTokens: 500, Requests: 1},
		{Model: "claude-haiku-5-5", Effort: "low", InputTokens: 1, OutputTokens: 10, CachedTokens: 20, CacheWriteTokens: 30, Requests: 1},
	}
	if got := tracker.collect("claude", tr, "s", false); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	// A restart keeps the position; a later line of m1 adds nothing, a partial line waits.
	tracker = &usageTracker{path: state}
	appendFile(t, tr, line+`{"type":"assistant","message":{"id":"m3","usage"`)
	if got := tracker.collect("claude", tr, "s", false); len(got) != 0 {
		t.Fatalf("counted twice: %+v", got)
	}
}

// at stamps a transcript line as Claude Code does.
func at(when time.Time, line string) string {
	return `{"timestamp":"` + when.UTC().Format("2006-01-02T15:04:05.000Z") + `",` + line[1:]
}

// PTM-461: a transcript first seen after it was written to is counted from when this computer
// began to track usage; what is older, or was there when the session started, is history.
func TestClaudeUsageOfTranscriptFirstSeenLate(t *testing.T) {
	now := time.Now()
	hour := func(n int) time.Time { return now.Add(time.Duration(n) * time.Hour) }
	line := func(id string, when time.Time, out int) string {
		return at(when, claudeLine(id, "claude-opus-5-5", "high", 0, out, 0, 0))
	}
	for _, c := range []struct {
		name     string
		since    time.Time // when tracking began; zero: only now
		starting bool
		want     int64
	}{
		{"new session, first hook after a turn", hour(-5), false, 100 + 1000},
		{"resumed session", hour(-5), true, 0},
		{"tracking began in the middle", hour(-2), false, 1000},
		{"tracking began now", time.Time{}, false, 0},
		{"older than a cursor lives", hour(-24 * 90), false, 10 + 100 + 1000}, // "ancient" may have been counted
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			state, tr := filepath.Join(dir, "usage.json"), filepath.Join(dir, "s.jsonl")
			if !c.since.IsZero() {
				(&usageTracker{path: state, now: func() time.Time { return c.since }}).collect("claude", filepath.Join(dir, "other.jsonl"), "o", false)
			}
			appendFile(t, tr, line("ancient", hour(-24*40), 1)+line("old", hour(-24*20), 10)+line("m1", hour(-3), 100)+
				claudeLine("undated", "claude-opus-5-5", "high", 0, 5, 0, 0))
			appendFile(t, filepath.Join(dir, "s", "subagents", "agent-a.jsonl"), line("m2", hour(-1), 1000))
			tracker := &usageTracker{path: state}
			sum := func(us []model.UsageDelta) (n int64) {
				for _, u := range us {
					n += u.OutputTokens
				}
				return n
			}
			if got := sum(tracker.collect("claude", tr, "s", c.starting)); got != c.want {
				t.Errorf("counted %d output tokens, want %d", got, c.want)
			}
			// From here on everything new counts once, in files known and new.
			appendFile(t, tr, line("m3", time.Now(), 7))
			appendFile(t, filepath.Join(dir, "s", "subagents", "agent-b.jsonl"), line("m4", time.Now(), 8))
			tracker = &usageTracker{path: state}
			if got := sum(tracker.collect("claude", tr, "s", false)); got != 15 {
				t.Errorf("then counted %d, want 15", got)
			}
			if got := sum(tracker.collect("claude", tr, "s", false)); got != 0 {
				t.Errorf("counted %d twice", got)
			}
		})
	}
}

// The start of tracking outlives cursors that are dropped.
func TestUsageTrackingStartIsKept(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "usage.json")
	began := time.Now().Add(-90 * 24 * time.Hour)
	(&usageTracker{path: state, now: func() time.Time { return began }}).collect("claude", filepath.Join(dir, "a.jsonl"), "a", false)
	(&usageTracker{path: state}).collect("claude", filepath.Join(dir, "b.jsonl"), "b", false)
	tr := &usageTracker{path: state}
	tr.load()
	if got := tr.cursors[trackingSince]; got == nil || !got.Used.Equal(began) {
		t.Fatalf("tracking since %+v, want %s", got, began)
	}
	if tr.cursors[filepath.Join(dir, "a.jsonl")] != nil {
		t.Error("an unused cursor is kept for ever")
	}
}

func pbInt(field int, v uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3), v)
}

func pbBytes(field int, v []byte) []byte {
	b := binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3|2), uint64(len(v)))
	return append(b, v...)
}

func TestAntigravityUsage(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".gemini", "antigravity-cli", "conversations", "abc-1.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE gen_metadata (idx integer primary key, data blob, size integer)`); err != nil {
		t.Fatal(err)
	}
	insert := func(idx int, extra string) {
		usage := append(append(pbInt(2, 100), pbInt(3, 20)...), pbInt(5, 3000)...)
		top := append(pbBytes(4, usage), pbBytes(19, []byte("gemini-4-hydrogen"))...)
		data := pbBytes(1, top)
		if extra != "" {
			data = append(data, pbBytes(3, []byte(extra))...)
		}
		if _, err := db.Exec(`INSERT INTO gen_metadata VALUES (?, ?, 0)`, idx, data); err != nil {
			t.Fatal(err)
		}
	}
	insert(0, "gemini-4-hydrogen-low")
	tracker := &usageTracker{home: home}
	if got := tracker.collect("antigravity", "", "abc-1", false); len(got) != 0 {
		t.Fatalf("history counted: %+v", got)
	}
	insert(1, "")
	insert(2, "")
	want := []model.UsageDelta{{Model: "gemini-4-hydrogen", Effort: "low", InputTokens: 200, OutputTokens: 40, CachedTokens: 6000, Requests: 2}}
	if got := tracker.collect("antigravity", "", "abc-1", false); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if got := tracker.collect("antigravity", "", "../x", false); len(got) != 0 {
		t.Fatal("path escape")
	}
}

func TestHooksReportTranscriptUsage(t *testing.T) {
	w := newWorld(t)
	tr := filepath.Join(t.TempDir(), "s.jsonl")
	more := `,"transcript_path":"` + tr + `"`
	w.claude("s1", "SessionStart", more)
	name := w.name("s1")
	appendFile(t, tr, claudeLine("m1", "claude-opus-5-5", "high", 3, 70, 900, 80))
	w.claude("s1", "PostToolUse", more)
	w.until(name+"'s usage is stored", func() bool {
		rep, err := w.st.EfficiencyReport(context.Background(), "TM", false)
		if err != nil || len(rep.Usage) != 1 || rep.Usage[0].CostBasis != model.CostEstimate {
			return false
		}
		got := rep.Usage[0]
		got.CostUSD, got.CostBasis = nil, ""
		return got == model.UsageDelta{Provider: "claude", Model: "claude-opus-5-5",
			Effort: "high", InputTokens: 3, OutputTokens: 70, CachedTokens: 900, CacheWriteTokens: 80, Requests: 1}
	})
}

// T3 Code's folder moves with $T3CODE_HOME, and its Antigravity conversations with it.
func TestConversationInMovedT3Home(t *testing.T) {
	home, t3 := t.TempDir(), t.TempDir()
	t.Setenv("T3CODE_HOME", t3)
	want := filepath.Join(t3, "userdata", "providers", "antigravity", "p1", "antigravity-acp", "conversations", "abc.db")
	appendFile(t, want, "")
	if got := (&usageTracker{home: home}).conversation("abc"); got != want {
		t.Fatalf("conversation = %q, want %q", got, want)
	}
}
