package link

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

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
	if got := tracker.collect("claude", tr, "s"); len(got) != 0 {
		t.Fatalf("history counted: %+v", got)
	}
	line := claudeLine("m1", "claude-sonnet-5-5", "medium", 2, 300, 4000, 500)
	appendFile(t, tr, line+line)
	appendFile(t, filepath.Join(dir, "s", "subagents", "agent-a.jsonl"), claudeLine("m2", "claude-haiku-5-5", "low", 1, 10, 20, 30))
	want := []model.UsageDelta{
		{Model: "claude-sonnet-5-5", Effort: "medium", InputTokens: 2, OutputTokens: 300, CachedTokens: 4000, CacheWriteTokens: 500, Requests: 1},
		{Model: "claude-haiku-5-5", Effort: "low", InputTokens: 1, OutputTokens: 10, CachedTokens: 20, CacheWriteTokens: 30, Requests: 1},
	}
	if got := tracker.collect("claude", tr, "s"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	// A restart keeps the position; a later line of m1 adds nothing, a partial line waits.
	tracker = &usageTracker{path: state}
	appendFile(t, tr, line+`{"type":"assistant","message":{"id":"m3","usage"`)
	if got := tracker.collect("claude", tr, "s"); len(got) != 0 {
		t.Fatalf("counted twice: %+v", got)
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
	if got := tracker.collect("antigravity", "", "abc-1"); len(got) != 0 {
		t.Fatalf("history counted: %+v", got)
	}
	insert(1, "")
	insert(2, "")
	want := []model.UsageDelta{{Model: "gemini-4-hydrogen", Effort: "low", InputTokens: 200, OutputTokens: 40, CachedTokens: 6000, Requests: 2}}
	if got := tracker.collect("antigravity", "", "abc-1"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if got := tracker.collect("antigravity", "", "../x"); len(got) != 0 {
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
