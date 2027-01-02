package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"ptm/internal/model"
)

func TestEnrollFlowStatuses(t *testing.T) {
	t.Run("approved after pending", func(t *testing.T) {
		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/link/enroll":
				_, _ = w.Write([]byte(`{"ok":true,"data":{"id":1,"user_code":"ABCD-EFGH","poll_token":"tok123","machine":"mba","expires_at":"2027-01-02T20:00:00Z","poll_interval_sec":1,"approve_url":"https://web.example/inbox?enroll=ABCD-EFGH"}}`))
			case "/v1/link/enroll/poll":
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["poll_token"] != "tok123" {
					t.Errorf("unexpected poll body: %v %v", body, err)
				}
				if polls.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"ok":true,"data":{"status":"pending"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"ok":true,"data":{"status":"approved","token":"ptm_abc","handle":"local"}}`))
			}
		}))
		defer srv.Close()

		var gotCode string
		tok, handle, err := Enroll(context.Background(), srv.URL, "mba", 5*time.Millisecond, func(s model.StartEnrollmentResult) {
			gotCode = s.UserCode
		})
		if err != nil || tok != "ptm_abc" || handle != "local" || gotCode != "ABCD-EFGH" {
			t.Fatalf("tok=%q handle=%q code=%q err=%v", tok, handle, gotCode, err)
		}
	})

	t.Run("denied and expired", func(t *testing.T) {
		for _, status := range []string{model.EnrollDenied, model.EnrollExpired} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v1/link/enroll" {
					_, _ = w.Write([]byte(`{"ok":true,"data":{"id":1,"user_code":"ABCD-EFGH","poll_token":"tok","machine":"mba","poll_interval_sec":1}}`))
					return
				}
				_, _ = w.Write([]byte(`{"ok":true,"data":{"status":"` + status + `"}}`))
			}))
			_, _, err := Enroll(context.Background(), srv.URL, "mba", 5*time.Millisecond, nil)
			srv.Close()
			if err == nil {
				t.Fatalf("expected error for status %s", status)
			}
		}
	})

	t.Run("404 returns ErrEnrollUnsupported", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()
		_, _, err := Enroll(context.Background(), srv.URL, "mba", 5*time.Millisecond, nil)
		if !errors.Is(err, ErrEnrollUnsupported) {
			t.Fatalf("err = %v; want ErrEnrollUnsupported", err)
		}
	})
}
