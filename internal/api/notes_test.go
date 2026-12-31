package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The web Notes page works as the user: it lists, adds, edits and archives notes, and its edits
// to pinned notes raise no review task for the user.
func TestNotesAPI(t *testing.T) {
	srv, ts := webServer(t, nil)
	call := func(method, path string, body map[string]any, headers map[string]string, want int) map[string]any {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequest(method, ts.URL+"/api/v1"+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: want %d, got %d %v", method, path, want, resp.StatusCode, out)
		}
		return out
	}
	list := func(path string) []any {
		t.Helper()
		return call("GET", path, nil, nil, 200)["data"].([]any)
	}
	call("POST", "/projects", map[string]any{"key": "NT", "name": "Notes"}, nil, 201)
	call("POST", "/projects", map[string]any{"key": "OTH", "name": "Other"}, nil, 201)
	if got := list("/projects/NT/notes"); len(got) != 0 {
		t.Fatalf("want no notes, got %v", got)
	}

	n := call("POST", "/projects/NT/notes", map[string]any{"title": "Release", "summary": "How to ship", "body": "make install",
		"tags": []string{"Ops"}, "file_refs": []string{"Makefile"}, "pinned": true}, nil, 201)["data"].(map[string]any)
	if n["author_role"] != "user" || n["pinned"] != true || n["tags"].([]any)[0] != "ops" {
		t.Fatalf("unexpected note: %v", n)
	}
	// A partial edit leaves the other fields alone.
	up := call("PATCH", "/projects/NT/notes/1", map[string]any{"body": "make deploy", "expected_updated_at": n["updated_at"]}, nil, 200)["data"].(map[string]any)
	if up["body"] != "make deploy" || up["summary"] != "How to ship" || up["pinned"] != true {
		t.Fatalf("partial edit: %v", up)
	}
	call("PATCH", "/projects/OTH/notes/1", map[string]any{"body": "x"}, nil, 404)
	call("POST", "/projects/NT/notes/1/archive", map[string]any{"expected_updated_at": up["updated_at"]}, nil, 200)
	if live, all := list("/projects/NT/notes"), list("/projects/NT/notes?archived=1"); len(live) != 0 || len(all) != 1 {
		t.Fatalf("after archive: %d live, %d in all", len(live), len(all))
	}
	for _, task := range call("GET", "/projects/NT/tasks", nil, nil, 200)["data"].([]any) {
		if title := task.(map[string]any)["title"].(string); strings.Contains(title, "Review agent change") {
			t.Errorf("the user's own edit asked for review: %s", title)
		}
	}

	// Global notes: agent header is forbidden; user can CRUD, mute per project, and reset built-ins.
	if err := srv.store.EnsureBuiltinNotes(t.Context()); err != nil {
		t.Fatal(err)
	}
	call("POST", "/notes", map[string]any{"title": "Forbidden"}, map[string]string{"X-PTM-Actor": "agent"}, 403)
	g := call("POST", "/notes", map[string]any{"title": "Global rule", "body": "one", "audience": "lead", "pinned": true}, nil, 201)["data"].(map[string]any)
	gid := int64(g["id"].(float64))
	if g["global"] != true || g["audience"] != "lead" {
		t.Fatalf("unexpected global note: %v", g)
	}
	gPath := "/notes/" + strconvItoa(gid)
	call("PATCH", gPath, map[string]any{"body": "stale", "expected_updated_at": "2020-01-01T00:00:00Z"}, nil, 409)
	call("PATCH", gPath, map[string]any{"body": "two"}, map[string]string{"X-PTM-Actor": "agent"}, 403)
	g2 := call("PATCH", gPath, map[string]any{"body": "two", "audience": "worker", "expected_updated_at": g["updated_at"]}, nil, 200)["data"].(map[string]any)
	if g2["body"] != "two" || g2["audience"] != "worker" {
		t.Fatalf("global update: %v", g2)
	}
	call("POST", "/projects/NT/notes/"+strconvItoa(gid)+"/mute", map[string]any{}, nil, 200)
	var sawMuted bool
	for _, raw := range list("/notes?project=NT") {
		m := raw.(map[string]any)
		if int64(m["id"].(float64)) == gid && m["muted"] == true {
			sawMuted = true
		}
	}
	if !sawMuted {
		t.Fatalf("expected global note %d marked muted in ?project=NT", gid)
	}
	call("POST", "/projects/NT/notes/"+strconvItoa(gid)+"/unmute", map[string]any{}, nil, 200)
	gArch := call("POST", gPath+"/archive", map[string]any{"expected_updated_at": g2["updated_at"]}, nil, 200)["data"].(map[string]any)
	if gArch["archived"] != true {
		t.Fatalf("global archive: %v", gArch)
	}
	gRest := call("POST", gPath+"/restore", map[string]any{"expected_updated_at": gArch["updated_at"]}, nil, 200)["data"].(map[string]any)
	if gRest["archived"] == true {
		t.Fatalf("global restore: %v", gRest)
	}

	// Built-in craft note: customize then reset.
	var craftID int64
	for _, raw := range list("/notes") {
		m := raw.(map[string]any)
		if m["builtin_key"] == "engineering-craft" {
			craftID = int64(m["id"].(float64))
		}
	}
	if craftID == 0 {
		t.Fatal("missing engineering-craft built-in")
	}
	craftPath := "/notes/" + strconvItoa(craftID)
	edited := call("PATCH", craftPath, map[string]any{"body": "custom"}, nil, 200)["data"].(map[string]any)
	if edited["customized"] != true {
		t.Fatalf("expected customized: %v", edited)
	}
	call("POST", craftPath+"/reset", map[string]any{}, map[string]string{"X-PTM-Actor": "agent"}, 403)
	reset := call("POST", craftPath+"/reset", map[string]any{}, nil, 200)["data"].(map[string]any)
	if reset["customized"] == true || reset["body"] == "custom" {
		t.Fatalf("expected reset: %v", reset)
	}

	call("PATCH", "/projects/NT", map[string]any{"archived": true}, nil, 200)
	call("POST", "/projects/NT/notes", map[string]any{"title": "Late"}, nil, 422)
}

func strconvItoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
