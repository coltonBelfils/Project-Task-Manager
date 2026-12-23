package link

// Token usage per model and effort, read from the records agents keep on this computer
// (PTM-330): Claude Code's session transcripts and Antigravity's conversation databases.
// Only counts, model names and effort levels are read out; no content leaves this function.

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"ptm/internal/harness"
	"ptm/internal/model"

	_ "modernc.org/sqlite"
)

const (
	recentMessages = 64                  // Claude message ids remembered per file
	cursorLife     = 30 * 24 * time.Hour // unused cursors are dropped after this

	// trackingSince is the key, among the cursors, of an entry whose Used is when this computer
	// began to track usage. It is never dropped.
	trackingSince = "since"
)

type usageCursor struct {
	Offset int64            `json:"offset,omitempty"` // Claude: bytes already counted
	Recent []countedMessage `json:"recent,omitempty"` // Claude: one message spans several lines
	Next   int64            `json:"next,omitempty"`   // Antigravity: first generation not counted
	Effort string           `json:"effort,omitempty"` // Antigravity: last effort seen
	Used   time.Time        `json:"used"`
}

type countedMessage struct {
	ID    string   `json:"id"`
	Count [4]int64 `json:"count"` // input, output, cache read, cache write
}

// usageTracker remembers how far each record has been counted. path, when set, keeps that
// across restarts so nothing is counted twice.
type usageTracker struct {
	mu      sync.Mutex
	path    string
	home    string
	cursors map[string]*usageCursor
	now     func() time.Time // time.Now, except in tests
}

func (t *usageTracker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

type usageSum map[[2]string]*model.UsageDelta // by model and effort

func (s usageSum) add(mod, effort string, n [4]int64, requests int64) {
	if n == ([4]int64{}) && requests == 0 {
		return
	}
	u := s[[2]string{mod, effort}]
	if u == nil {
		u = &model.UsageDelta{Model: mod, Effort: effort}
		s[[2]string{mod, effort}] = u
	}
	u.InputTokens += n[0]
	u.OutputTokens += n[1]
	u.CachedTokens += n[2]
	u.CacheWriteTokens += n[3]
	u.Requests += requests
}

func (s usageSum) list() []model.UsageDelta {
	var out []model.UsageDelta
	for _, u := range s {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.OutputTokens != b.OutputTokens {
			return a.OutputTokens > b.OutputTokens
		}
		return a.Model+"\x00"+a.Effort < b.Model+"\x00"+b.Effort
	})
	return out
}

func (t *usageTracker) load() {
	if t.cursors != nil {
		return
	}
	t.cursors = map[string]*usageCursor{}
	if t.path != "" {
		if b, err := os.ReadFile(t.path); err == nil {
			_ = json.Unmarshal(b, &t.cursors)
		}
	}
	if t.cursors[trackingSince] == nil {
		t.cursors[trackingSince] = &usageCursor{Used: t.clock()}
	}
}

func (t *usageTracker) save() {
	for k, c := range t.cursors {
		if k != trackingSince && t.clock().Sub(c.Used) > cursorLife {
			delete(t.cursors, k)
		}
	}
	if t.path == "" {
		return
	}
	b, err := json.Marshal(t.cursors)
	if err != nil || os.MkdirAll(filepath.Dir(t.path), 0o700) != nil {
		return
	}
	if os.WriteFile(t.path+".tmp", b, 0o600) == nil {
		_ = os.Rename(t.path+".tmp", t.path)
	}
}

// collect returns what a session has used since the last call; starting says the session has just
// started or resumed. The first time a session is seen, what it already used is skipped where it
// may have been counted before or is from before this computer tracked usage. For Claude that is
// all of it when the session is starting (a resumed one), and otherwise what is older than
// uncounted allows; an Antigravity record has no times, so all of it (PTM-461).
func (t *usageTracker) collect(provider, transcript, session string, starting bool) []model.UsageDelta {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.load()
	sum := usageSum{}
	switch provider {
	case "claude":
		if filepath.Ext(transcript) != ".jsonl" {
			return nil
		}
		_, known := t.cursors[transcript]
		subs, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents", "*.jsonl"))
		var from time.Time
		switch {
		case known: // a file not seen yet is new
		case starting:
			from = t.clock().Add(cursorLife) // nothing in it is new
		default:
			from = t.uncounted()
		}
		main := usageSum{}
		t.claude(transcript, from, main)
		for _, f := range subs {
			t.claude(f, from, sum)
		}
		t.save()
		// The session's own model first: it names the task attempt.
		return append(main.list(), sum.list()...)
	case "antigravity":
		if path := t.conversation(session); path != "" {
			t.antigravity(path, sum)
			t.save()
		}
	}
	return sum.list()
}

// uncounted is the time from which nothing in a file without a cursor can have been counted:
// tracking had begun, and a cursor would not have been dropped yet.
func (t *usageTracker) uncounted() time.Time {
	from := t.clock().Add(-cursorLife)
	if since := t.cursors[trackingSince].Used; since.After(from) {
		return since
	}
	return from
}

// claude adds what is new in a transcript to sum. In one that has no cursor yet, lines older
// than from, and undated ones when from is set, are passed over.
func (t *usageTracker) claude(path string, from time.Time, sum usageSum) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) && !from.IsZero() { // not written yet: count it from the start
			t.cursors[path] = &usageCursor{Used: t.clock()}
		}
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	c := t.cursors[path]
	if c == nil {
		c = &usageCursor{}
		t.cursors[path] = c
	} else {
		from = time.Time{}
	}
	c.Used = t.clock()
	if info.Size() < c.Offset { // rewritten
		c.Offset = info.Size()
	}
	if _, err := f.Seek(c.Offset, io.SeekStart); err != nil {
		return
	}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // a partial last line is read again next time
			return
		}
		c.Offset += int64(len(line))
		if !bytes.Contains(line, []byte(`"usage"`)) {
			continue
		}
		var e struct {
			Type    string `json:"type"`
			Time    string `json:"timestamp"`
			Effort  string `json:"effort"`
			Message struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage *struct {
					Input      int64 `json:"input_tokens"`
					Output     int64 `json:"output_tokens"`
					CacheRead  int64 `json:"cache_read_input_tokens"`
					CacheWrite int64 `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message.Usage == nil {
			continue
		}
		if !from.IsZero() {
			if when, err := time.Parse(time.RFC3339, e.Time); err != nil || when.Before(from) {
				continue
			}
		}
		mod := cleanHookModel(e.Message.Model)
		if mod == "" || strings.HasPrefix(mod, "<") {
			continue
		}
		u := e.Message.Usage
		n := [4]int64{max(u.Input, 0), max(u.Output, 0), max(u.CacheRead, 0), max(u.CacheWrite, 0)}
		requests := int64(1)
		if i := slices.IndexFunc(c.Recent, func(m countedMessage) bool { return m.ID == e.Message.ID }); i >= 0 {
			// Another line of a counted message: add only what grew.
			requests = 0
			for k := range n {
				old := c.Recent[i].Count[k]
				c.Recent[i].Count[k] = max(old, n[k])
				n[k] = max(n[k]-old, 0)
			}
		} else {
			c.Recent = append(c.Recent, countedMessage{ID: e.Message.ID, Count: n})
			if len(c.Recent) > recentMessages {
				c.Recent = c.Recent[len(c.Recent)-recentMessages:]
			}
		}
		sum.add(mod, e.Effort, n, requests)
	}
}

var conversationID = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// conversation finds an Antigravity conversation database: the CLI, the app and T3 Code
// each keep their own.
func (t *usageTracker) conversation(id string) string {
	if !conversationID.MatchString(id) {
		return ""
	}
	home := t.home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	gemini := harness.Antigravity.Dir(home)
	dirs := []string{filepath.Join(gemini, "antigravity-cli"), filepath.Join(gemini, "antigravity")}
	for _, profile := range harness.T3AntigravityProfiles(home) {
		dirs = append(dirs, filepath.Join(profile, "antigravity-acp"))
	}
	for _, dir := range dirs {
		if path := filepath.Join(dir, "conversations", id+".db"); isFile(path) {
			return path
		}
	}
	return ""
}

func (t *usageTracker) antigravity(path string, sum usageSum) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(500)")
	if err != nil {
		return
	}
	defer db.Close()
	c := t.cursors[path]
	baseline := c == nil
	if baseline {
		c = &usageCursor{}
	}
	rows, err := db.Query(`SELECT idx, data FROM gen_metadata WHERE idx >= ? ORDER BY idx`, c.Next)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var idx int64
		var data []byte
		if rows.Scan(&idx, &data) != nil {
			return
		}
		mod, effort, n, ok := antigravityUsage(data)
		if !ok {
			continue
		}
		c.Next = idx + 1
		if effort != "" {
			c.Effort = effort
		}
		if !baseline {
			sum.add(mod, c.Effort, n, 1)
		}
	}
	if rows.Err() == nil {
		c.Used = t.clock()
		t.cursors[path] = c
	}
}

func isFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// antigravityUsage reads one gen_metadata blob. It is an undocumented protobuf; as observed:
// 1.4.2 is uncached input, 1.4.3 output (thinking included), 1.4.5 cache reads and 1.19 the
// model. The effort shows only as a "<model>-<level>" string on some records.
func antigravityUsage(data []byte) (mod, effort string, n [4]int64, ok bool) {
	top := protoField(data, 1)
	usage := protoField(top, 4)
	mod = cleanHookModel(string(protoField(top, 19)))
	n = [4]int64{protoInt(usage, 2), protoInt(usage, 3), protoInt(usage, 5), 0}
	if mod == "" || n == ([4]int64{}) {
		return "", "", n, false
	}
	for _, level := range []string{"low", "medium", "high", "xhigh"} {
		if bytes.Contains(data, []byte(mod+"-"+level)) {
			effort = level
		}
	}
	return mod, effort, n, true
}

// protoScan calls f for each field of a protobuf message, stopping at malformed input.
func protoScan(b []byte, f func(field int, wire int, v uint64, bytes []byte)) {
	for len(b) > 0 {
		key, k := binary.Uvarint(b)
		if k <= 0 {
			return
		}
		b = b[k:]
		field, wire := int(key>>3), int(key&7)
		switch wire {
		case 0:
			v, k := binary.Uvarint(b)
			if k <= 0 {
				return
			}
			b = b[k:]
			f(field, wire, v, nil)
		case 1, 5:
			size := 8
			if wire == 5 {
				size = 4
			}
			if len(b) < size {
				return
			}
			b = b[size:]
		case 2:
			l, k := binary.Uvarint(b)
			if k <= 0 || l > uint64(len(b)-k) {
				return
			}
			f(field, wire, 0, b[k:k+int(l)])
			b = b[k+int(l):]
		default:
			return
		}
	}
}

func protoField(b []byte, want int) (out []byte) {
	protoScan(b, func(field, wire int, _ uint64, v []byte) {
		if field == want && wire == 2 {
			out = v
		}
	})
	return out
}

func protoInt(b []byte, want int) (out int64) {
	protoScan(b, func(field, wire int, v uint64, _ []byte) {
		if field == want && wire == 0 && v < 1<<62 {
			out = int64(v)
		}
	})
	return out
}
