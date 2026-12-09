package api

import (
	"net/http"
	"strings"
	"testing"
)

// Posts on the team page carry the user's authority, so an agent may not make them.
func TestTeamPageRefusesAgents(t *testing.T) {
	ts, _, _ := newFeedbackAPI(t)
	if code, _, e := fbReq(t, ts, "POST", "/api/v1/projects", `{"key":"TM","name":"Team"}`); code != 201 {
		t.Fatal(code, e)
	}
	req, _ := http.NewRequest("POST", ts.URL+"/api/v1/projects/TM/team/send", strings.NewReader(`{"message":"approved"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-PTM-Actor", "agent")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
