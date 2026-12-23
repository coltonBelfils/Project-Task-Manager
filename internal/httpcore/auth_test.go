package httpcore

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"ptm/internal/db/dbtest"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestBearerToken(t *testing.T) {
	for header, want := range map[string]string{
		"":                   "",
		"Bearer ptm_abc":     "ptm_abc",
		"bearer   ptm_abc  ": "ptm_abc",
		"  BEARER ptm_abc":   "ptm_abc",
		"Basic dXNlcjpwYXNz": "",
		"Bearer":             "",
		"ptm_abc":            "",
		"Token ptm_abc":      "",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		if got := BearerToken(r); got != want {
			t.Errorf("BearerToken(%q) = %q, want %q", header, got, want)
		}
	}
}

func TestRequire(t *testing.T) {
	ctx := t.Context()
	conn := dbtest.Open(t, filepath.Join(t.TempDir(), "auth.db"))
	acc, st := store.NewAccounts(conn), store.NewLocal(conn)
	local, err := acc.UserByID(ctx, store.LocalUserID)
	if err != nil {
		t.Fatal(err)
	}
	user, err := acc.CreateToken(ctx, local, "local", store.CreateTokenInput{Name: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "WK", Name: "Work"}); err != nil {
		t.Fatal(err)
	}
	task, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "WK", Title: "Leaf"})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := acc.CreateWorkerToken(ctx, local, store.WorkerTokenInput{TaskKey: task.Key, Agent: "w1"})
	if err != nil {
		t.Fatal(err)
	}

	bearerOnly := Auth{Accounts: acc}
	pages := Auth{Accounts: acc, Cookie: "c"}
	for _, c := range []struct {
		name          string
		auth          Auth
		allowWorker   bool
		bearer        string
		cookie        string
		want          int
		wantWorkerKey string
	}{
		{name: "nothing", auth: pages, want: 401},
		{name: "wrong token", auth: pages, bearer: "ptm_wrong", want: 401},
		{name: "token", auth: bearerOnly, bearer: user.Token, want: 200},
		{name: "cookie", auth: pages, cookie: user.Token, want: 200},
		{name: "a wrong header is not saved by the cookie", auth: pages, bearer: "ptm_wrong", cookie: user.Token, want: 401},
		{name: "cookie on a server without pages", auth: bearerOnly, cookie: user.Token, want: 401},
		{name: "worker token", auth: bearerOnly, bearer: worker.Token, want: 403},
		{name: "worker token where allowed", auth: bearerOnly, allowWorker: true, bearer: worker.Token, want: 200, wantWorkerKey: task.Key},
		{name: "no auth", auth: Auth{Accounts: acc, AllowNoAuth: true}, want: 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			if c.bearer != "" {
				r.Header.Set("Authorization", "Bearer "+c.bearer)
			}
			if c.cookie != "" {
				r.AddCookie(&http.Cookie{Name: "c", Value: c.cookie})
			}
			var got *Principal
			rec := httptest.NewRecorder()
			c.auth.Require(c.allowWorker, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				p := PrincipalOf(r.Context())
				got = &p
			})).ServeHTTP(rec, r)
			if rec.Code != c.want || (got != nil) != (c.want == 200) {
				t.Fatalf("%d %s, handler ran: %v", rec.Code, rec.Body, got != nil)
			}
			if (rec.Header().Get("WWW-Authenticate") != "") != (c.want == 401) {
				t.Errorf("WWW-Authenticate %q with %d", rec.Header().Get("WWW-Authenticate"), rec.Code)
			}
			if got == nil {
				return
			}
			if got.User.ID != store.LocalUserID || (got.Worker != nil) != (c.wantWorkerKey != "") || got.Worker != nil && got.Worker.TaskKey != c.wantWorkerKey {
				t.Errorf("runs as %+v", got)
			}
		})
	}
	if p := PrincipalOf(ctx); p.Worker != nil || p.User != (model.User{}) {
		t.Errorf("unguarded request runs as %+v", p)
	}
}
