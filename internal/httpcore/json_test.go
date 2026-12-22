package httpcore

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestWriteError(t *testing.T) {
	var logged []string
	logf := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	rec := httptest.NewRecorder()
	WriteError(rec, fmt.Errorf("read /home/x/secret.db: %w", errors.New("no such table: tasks")), logf)
	if b := rec.Body.String(); rec.Code != 500 || strings.Contains(b, "secret") || strings.Contains(b, "table") || !strings.Contains(b, model.ErrCodeGeneral) {
		t.Errorf("internal error: %d %s", rec.Code, b)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "no such table") {
		t.Errorf("logged %q", logged)
	}

	rec = httptest.NewRecorder()
	WriteError(rec, fmt.Errorf("show: %w", model.NewAppError(model.ErrCodeNotFound, "no task A-1", "Check the key.")), logf)
	if want := `{"error":{"code":"NOT_FOUND","message":"no task A-1","hint":"Check the key."},"ok":false}`; rec.Code != 404 || strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("app error: %d %s", rec.Code, rec.Body)
	}
	if len(logged) != 1 {
		t.Errorf("an expected error was logged: %q", logged)
	}

	rec = httptest.NewRecorder()
	WriteData(rec, 200, func() {})
	if rec.Code != 500 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("a reply JSON cannot say: %d %s", rec.Code, rec.Body)
	}
}

func TestDecodeJSON(t *testing.T) {
	for _, c := range []struct {
		body   string
		strict bool
		want   string
		ok     bool
	}{
		{`{"name":"a"}`, true, "a", true},
		{``, true, "", true},
		{`{"name":"a","x":1}`, false, "a", true},
		{`{"name":"a","x":1}`, true, "", false},
		{`{"name":`, false, "", false},
		{`{"name":"a"} {"name":"b"}`, false, "", false},
		{`{"name":"` + strings.Repeat("a", 100) + `"}`, false, "", false},
	} {
		var v struct {
			Name string `json:"name"`
		}
		err := DecodeJSON(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(c.body)), &v, 64, c.strict)
		if (err == nil) != c.ok || c.ok && v.Name != c.want || err != nil && model.HTTPStatusFor(err) != 400 {
			t.Errorf("%.40s strict=%v: %q, %v", c.body, c.strict, v.Name, err)
		}
	}
}
