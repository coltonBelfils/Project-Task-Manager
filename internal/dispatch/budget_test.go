package dispatch_test

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

// spend records usage the provider charged at usd today, by an agent holding no task.
func (e *env) spend(usd float64) {
	e.t.Helper()
	if _, err := e.st.JoinTeam(e.ctx, model.JoinRequest{Project: "DSP", Name: "spender", Provider: "claude"}); err != nil &&
		!strings.Contains(err.Error(), "already") {
		e.t.Fatal(err)
	}
	if _, err := e.st.ReportAgent(e.ctx, model.TeamEvent{Agent: "spender", Quiet: true, Usage: []model.UsageDelta{
		{Provider: "claude", Model: "claude-opus-5-5", InputTokens: 1000, CostUSD: &usd}}}); err != nil {
		e.t.Fatal(err)
	}
}

// PTM-468: the daily budget gates a paid run whose estimate would pass it, never a free one.
func TestDailyBudgetGatesPaidRuns(t *testing.T) {
	cases := []struct {
		name          string
		budget, spent float64
		wantGated     bool
	}{
		{"under budget", 1, 0.85, false},
		{"over budget", 1, 0.95, true},
		{"no budget", 0, 50, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.0), DailyBudgetUSD: ptr(c.budget)})
			// Sonnet at $0.25/M input and nothing else: band 4's default 400K input tokens is $0.10.
			if _, err := e.st.SaveModelPrice(e.ctx, model.ModelPrice{Model: "claude-sonnet-5-5", Input: 0.25}); err != nil {
				t.Fatal(err)
			}
			if usd, priced, err := e.st.EstimateRunCostUSD(e.ctx, "claude", "claude-sonnet-5-5", 4); err != nil || !priced || usd < 0.0999 || usd > 0.1001 {
				t.Fatalf("estimate = %v %v %v, want $0.10", usd, priced, err)
			}
			e.spend(c.spent)
			if got, err := e.st.SpendOn(e.ctx, e.now.Format("2006-01-02")); err != nil || got.USD < c.spent-1e-9 || got.USD > c.spent+1e-9 {
				t.Fatalf("spent = %v %v, want %v", got, err, c.spent)
			}
			tk := e.task("Paid work", model.DifficultyMedium)
			r := e.dispatch(tk.Key)
			if r.Model != "claude-sonnet-5-5" {
				t.Fatalf("routed to %s, want sonnet", r.Model)
			}
			gated := r.State == model.RunAwaitingApproval
			if gated != c.wantGated {
				t.Fatalf("gated = %v, want %v: %+v", gated, c.wantGated, r)
			}
			if gated {
				if r.RiskLevel != model.RiskR3 || r.ApprovalTaskKey == "" || len(e.link.launched) != 0 {
					t.Fatalf("over budget needs the user's approval (R3): %+v", r)
				}
				d, err := e.st.GetTask(e.ctx, "DSP", r.ApprovalTaskKey)
				if err != nil || !strings.Contains(d.Task.Description+d.Task.Title, "daily budget") {
					t.Fatalf("approval should name the daily budget: %v %+v", err, d.Task)
				}
			}
		})
	}
}

func TestDailyBudgetLetsFreeModelsRun(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(false, "nvidia", "zai")
	e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.0), DailyBudgetUSD: ptr(1.0)})
	e.spend(5) // well past the budget
	tk := e.smallTask("Free work", model.DifficultyEasy)
	r := e.dispatch(tk.Key)
	if !isFree(r) || r.State != model.RunRunning || r.ApprovalTaskKey != "" {
		t.Fatalf("a free model still starts over budget: %+v", r)
	}
}

// PTM-904: usage today on a model with no price is not free. Within the budget as far as ptm can
// tell, a paid run still asks the user, naming the model and its tokens; usage of a free model
// (expense tier 0) needs no price.
func TestDailyBudgetAsksWhenUsageHasNoPrice(t *testing.T) {
	for _, c := range []struct {
		name, provider, slug string
		budget               float64
		wantGated            bool
	}{
		{"unpriced", "antigravity", "gemini-pro-orchestrator-neon", 100, true},
		{"unpriced without a budget", "antigravity", "gemini-pro-orchestrator-neon", 0, false},
		{"free tier", "nvidia", "z-ai/glm-5.3-flash", 100, false},
		{"priced", "antigravity", "gemini-4-neon", 100, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.0), DailyBudgetUSD: ptr(c.budget)})
			if err := e.st.EnsureDefaultModelProfiles(e.ctx); err != nil {
				t.Fatal(err)
			}
			e.use(c.provider, c.slug, 1)
			r := e.dispatch(e.task("Paid work", model.DifficultyMedium).Key)
			if isFree(r) {
				t.Fatalf("test needs a paid run: %+v", r)
			}
			if gated := r.State == model.RunAwaitingApproval; gated != c.wantGated {
				t.Fatalf("gated = %v, want %v: %+v", gated, c.wantGated, r)
			}
			if !c.wantGated {
				return
			}
			d, err := e.st.GetTask(e.ctx, "DSP", r.ApprovalTaskKey)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"daily budget", c.provider + "/" + c.slug, "10 tokens", "price"} {
				if !strings.Contains(d.Task.Description+d.Task.Title, want) {
					t.Errorf("approval should say %q: %s\n%s", want, d.Task.Title, d.Task.Description)
				}
			}
		})
	}
}

// A model with no price has no estimate.
func TestEstimateRunCostUnpriced(t *testing.T) {
	e := newEnv(t)
	if usd, priced, err := e.st.EstimateRunCostUSD(e.ctx, "claude", "mystery-9", 4); err != nil || priced || usd != 0 {
		t.Fatalf("unpriced estimate = %v %v %v", usd, priced, err)
	}
}

// use records requests on provider/model today, by an agent holding no task.
func (e *env) use(provider, slug string, requests int64) {
	e.t.Helper()
	if _, err := e.st.JoinTeam(e.ctx, model.JoinRequest{Project: "DSP", Name: "user1", Provider: "claude"}); err != nil &&
		!strings.Contains(err.Error(), "already") {
		e.t.Fatal(err)
	}
	if _, err := e.st.ReportAgent(e.ctx, model.TeamEvent{Agent: "user1", Quiet: true, Usage: []model.UsageDelta{
		{Provider: provider, Model: slug, InputTokens: 10, Requests: requests}}}); err != nil {
		e.t.Fatal(err)
	}
}

// PTM-469: the orchestrator routes by real quota headroom: of two free band-1 pools, the one
// with more of today's daily requests left goes first.
func TestDispatchRoutesByQuotaHeadroom(t *testing.T) {
	const groq, router = "openai/gpt-oss-20b", "openrouter/free" // rpd 100 and 50
	for _, c := range []struct {
		groqUsed, routerUsed int64
		want                 string
	}{
		{95, 5, "openrouter"}, // groq 5% left, openrouter 90%
		{10, 45, "groq"},      // groq 90% left, openrouter 10%
	} {
		e := newEnv(t)
		e.freeMachine(false, "groq", "openrouter")
		e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.0)})
		e.use("groq", groq, c.groqUsed)
		e.use("openrouter", router, c.routerUsed)
		r := e.dispatch(e.smallTask("Free work", model.DifficultyTrivial).Key)
		if r.Provider != c.want {
			t.Fatalf("groq used %d, openrouter %d: routed to %s/%s, want %s", c.groqUsed, c.routerUsed, r.Provider, r.Model, c.want)
		}
	}
}
