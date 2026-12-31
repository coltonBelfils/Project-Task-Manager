package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"ptm/internal/model"
	"ptm/internal/risk"
)

// Info returns the agent- and UI-facing snapshot of available models, machines, active limits
// with current usage/headroom, and active runs for project.
func (o *Orchestrator) Info(ctx context.Context, project, callerAgent string, filter model.DispatchInfoFilter) (model.DispatchInfo, error) {
	project = strings.TrimSpace(project)
	callerAgent = strings.TrimSpace(callerAgent)
	settings, err := o.Store.Settings(ctx, project)
	if err != nil {
		return model.DispatchInfo{}, err
	}
	projectKey := settings.ProjectKey
	projectRoot, err := o.Store.ProjectRoot(ctx, projectKey)
	if err != nil {
		return model.DispatchInfo{}, err
	}
	profiles, err := o.Store.Profiles(ctx, projectKey)
	if err != nil {
		return model.DispatchInfo{}, err
	}
	health, err := o.Store.Health(ctx)
	if err != nil {
		return model.DispatchInfo{}, err
	}
	machines, err := o.Store.Machines(ctx)
	if err != nil {
		return model.DispatchInfo{}, err
	}
	now := o.now()
	if o.Online != nil {
		for i := range machines {
			m := &machines[i]
			m.DisconnectedAt = ""
			if online, since := o.Online(m.Machine); !online {
				m.DisconnectedAt = since.UTC().Format(time.RFC3339Nano)
			}
		}
	}
	allActive, err := o.Store.Runs(ctx, "", "", true)
	if err != nil {
		return model.DispatchInfo{}, err
	}
	agents, err := o.Store.Agents(ctx, projectKey)
	if err != nil {
		return model.DispatchInfo{}, err
	}
	headroom, err := o.headroom(ctx, profiles)
	if err != nil {
		return model.DispatchInfo{}, err
	}
	spawnsLastHour, oldestSpawn, err := o.Store.AgentSpawnsSince(ctx, projectKey, now.Add(-time.Hour).Format(time.RFC3339Nano))
	if err != nil {
		return model.DispatchInfo{}, err
	}
	isDispatched := false
	if callerAgent != "" {
		if isDispatched, err = o.Store.IsDispatchedAgent(ctx, callerAgent); err != nil {
			return model.DispatchInfo{}, err
		}
	}
	var spentToday float64
	if settings.DailyBudgetUSD > 0 {
		if sp, err := o.Store.SpendOn(ctx, now.Format("2006-01-02")); err == nil {
			spentToday = sp.USD
		}
	}

	// Count machine loads across all projects, plus project-scoped active/caller/pending counts.
	machineLoad := map[string]int{}
	activeProjectRuns := 0
	pendingApprovals := 0
	callerActiveRuns := 0
	totalAgentActive := 0
	activeSummaries := make([]model.DispatchRunSummary, 0)
	for _, r := range allActive {
		if occupiesMachine(r) && r.Machine != "" {
			machineLoad[strings.ToLower(r.Machine)]++
		}
		if !strings.EqualFold(r.ProjectKey, projectKey) {
			continue
		}
		activeProjectRuns++
		if r.State == model.RunAwaitingApproval {
			pendingApprovals++
		}
		owned := false
		if r.RequestedByAgent != "" {
			totalAgentActive++
			if callerAgent != "" && strings.EqualFold(r.RequestedByAgent, callerAgent) {
				callerActiveRuns++
				owned = true
			}
		}
		activeSummaries = append(activeSummaries, model.DispatchRunSummary{
			ID:               r.ID,
			TaskKey:          r.TaskKey,
			State:            r.State,
			Phase:            r.Phase,
			Provider:         r.Provider,
			Model:            r.Model,
			Effort:           r.Effort,
			Band:             r.Band,
			Machine:          r.Machine,
			AgentName:        r.AgentName,
			RequestedByAgent: r.RequestedByAgent,
			OwnedByYou:       owned,
			ReadOnly:         r.Meta.ReadOnly,
			ApprovalTaskKey:  r.ApprovalTaskKey,
			ReviewTaskKey:    r.ReviewTaskKey,
			StatusNote:       r.StatusNote,
			Summary:          clip(r.Summary, 400),
			CreatedAt:        r.CreatedAt,
			UpdatedAt:        r.UpdatedAt,
		})
	}

	routeIn := RouteInput{
		Task:        model.Task{ProjectKey: projectKey},
		ProjectRoot: projectRoot,
		Settings:    settings,
		Health:      health,
		Now:         now,
	}
	var usableMachines []machineView
	machineInfos := make([]model.DispatchMachineInfo, 0, len(machines))
	for _, m := range machines {
		var caps []model.RunnerCapabilities
		_ = json.Unmarshal(m.Adapters, &caps)
		var adapters []string
		for _, c := range caps {
			if c.Available && c.SupportsLaunch {
				adapters = append(adapters, c.Adapter)
			}
		}
		sort.Strings(adapters)
		active := machineLoad[strings.ToLower(m.Machine)]
		free := 0
		if m.MaxConcurrency > 0 && m.MaxConcurrency > active {
			free = m.MaxConcurrency - active
		}
		hasCheckout := routeIn.hasCheckout(m)
		gone := offlineSince(m)
		online := gone == ""
		reason := ""
		switch {
		case !m.DispatchEnabled:
			reason = "dispatch disabled"
		case !hasCheckout:
			reason = "no checkout of " + projectKey
		case m.MaxConcurrency > 0 && active >= m.MaxConcurrency:
			reason = fmt.Sprintf("full (%d/%d runs)", active, m.MaxConcurrency)
		case !online:
			reason = gone
		}
		machineInfos = append(machineInfos, model.DispatchMachineInfo{
			Machine:            m.Machine,
			Online:             online,
			DispatchEnabled:    m.DispatchEnabled,
			HasProjectCheckout: hasCheckout,
			ActiveRuns:         active,
			MaxConcurrency:     m.MaxConcurrency,
			FreeSlots:          free,
			Adapters:           adapters,
			Reason:             reason,
		})
		if reason == "" {
			usableMachines = append(usableMachines, machineView{name: m.Machine, active: active, adapters: caps})
		}
	}
	sort.SliceStable(machineInfos, func(i, j int) bool {
		if machineInfos[i].Online != machineInfos[j].Online {
			return machineInfos[i].Online
		}
		return machineInfos[i].Machine < machineInfos[j].Machine
	})

	preferred := settings.PreferredAdapter
	if preferred == "" {
		preferred = model.AdapterT3
	}
	allMachineViews := make([]machineView, 0, len(machines))
	for _, m := range machines {
		var caps []model.RunnerCapabilities
		_ = json.Unmarshal(m.Adapters, &caps)
		allMachineViews = append(allMachineViews, machineView{name: m.Machine, active: machineLoad[strings.ToLower(m.Machine)], adapters: caps, offline: offlineSince(m)})
	}
	modelInfos := make([]model.DispatchModelInfo, 0)
	for _, p := range effective(profiles) {
		if filter.Band != 0 && p.Band != filter.Band {
			continue
		}
		if filter.Provider != "" && !strings.EqualFold(p.Provider, filter.Provider) {
			continue
		}
		if filter.MaxExpenseTier != nil && (p.ExpenseTier == nil || *p.ExpenseTier > *filter.MaxExpenseTier) {
			continue
		}
		pool := model.QuotaPool(p.Provider, p.ModelSlug)
		var quotaPtr *model.QuotaEnvelope
		if q, ok := model.QuotaOf(p.Capabilities); ok {
			qc := q
			quotaPtr = &qc
		}
		var hrPtr *float64
		if headroom != nil {
			if v, ok := headroom[pool]; ok {
				vc := v
				hrPtr = &vc
			}
		}
		var offerMachines []string
		for _, mv := range usableMachines {
			if p.MachineFilter != "" && !machineMatches(p.MachineFilter, mv.name) {
				continue
			}
			if pickAdapter(mv.adapters, preferred, p.Provider, p.ModelSlug) != "" {
				offerMachines = append(offerMachines, mv.name)
			}
		}
		sort.Strings(offerMachines)

		poolState := model.ProviderHealthy
		cooldownUntil := ""
		if until, cooling := routeIn.coolingUntil(pool, ""); cooling {
			poolState = model.ProviderRateLimited
			if !until.IsZero() {
				cooldownUntil = until.UTC().Format(time.RFC3339)
			}
		} else {
			for _, h := range health {
				if strings.EqualFold(h.Provider, pool) && h.Scope == model.ProviderScopeGlobal && h.State == model.ProviderDegraded {
					poolState = model.ProviderDegraded
					break
				}
			}
		}

		status, unavail := "", ""
		switch {
		case !p.Enabled:
			status, unavail = model.ModelStatusUnavailable, "disabled"
		case !risk.TrainingAllowed(settings, p.TrainsOnData):
			status, unavail = model.ModelStatusUnavailable, "trains on data; project disallows allow_training_free_tiers"
		case len(offerMachines) == 0:
			status = model.ModelStatusUnavailable
			unavail = noOfferReason(allMachineViews, p, preferred, routeIn, machines)
		default:
			var earliest time.Time
			runnable := false
			for _, mName := range offerMachines {
				until, cooling := routeIn.coolingUntil(pool, mName)
				if !cooling {
					runnable = true
					break
				}
				if !until.IsZero() && (earliest.IsZero() || until.Before(earliest)) {
					earliest = until
				}
			}
			if !runnable {
				status = model.ModelStatusUnavailable
				if !earliest.IsZero() {
					poolState = model.ProviderRateLimited
					cooldownUntil = earliest.UTC().Format(time.RFC3339)
					unavail = "rate limited until " + cooldownUntil
				} else {
					unavail = "quota pool is cooling down"
				}
			} else if risk.AgentNeedsApproval(settings, p.ExpenseTier) {
				status = model.ModelStatusNeedsApproval
			} else {
				status = model.ModelStatusAutonomous
			}
		}
		if filter.RunnableOnly && status == model.ModelStatusUnavailable {
			continue
		}
		modelInfos = append(modelInfos, model.DispatchModelInfo{
			Provider:          p.Provider,
			Model:             p.ModelSlug,
			Effort:            p.Effort,
			Band:              p.Band,
			ExpenseTier:       p.ExpenseTier,
			CostWeight:        p.CostWeight,
			Locality:          p.Locality,
			Enabled:           p.Enabled,
			TrainsOnData:      p.TrainsOnData,
			NonCommercialOnly: p.NonCommercialOnly,
			ZeroDataRetention: p.ZeroDataRetention,
			QuotaPool:         pool,
			Quota:             quotaPtr,
			Headroom:          hrPtr,
			PoolState:         poolState,
			CooldownUntil:     cooldownUntil,
			Machines:          offerMachines,
			Status:            status,
			UnavailableReason: unavail,
		})
	}

	diffBands := make(map[string]int, len(model.ValidDifficulties))
	for _, d := range model.ValidDifficulties {
		b := model.DifficultyBand(d)
		if learned, ok := settings.StartBands[string(d)]; ok && model.ValidBand(learned, false) {
			b = learned
		}
		diffBands[string(d)] = b
	}

	agentActive := totalAgentActive
	if callerAgent != "" {
		agentActive = callerActiveRuns
	}
	nextSlot := ""
	if settings.AgentMaxSpawnsPerHour > 0 && spawnsLastHour >= settings.AgentMaxSpawnsPerHour && oldestSpawn != "" {
		if t, perr := time.Parse(time.RFC3339Nano, oldestSpawn); perr == nil {
			nextSlot = t.Add(time.Hour).UTC().Format(time.RFC3339)
		}
	}
	projApprove := settings.ApproveFromExpense
	if projApprove == 0 {
		projApprove = model.DefaultApproveFromExpense
	}
	limits := model.DispatchLimits{
		DispatchPaused:              settings.DispatchPaused,
		Mode:                        settings.Mode,
		AllowTrainingFreeTiers:      settings.AllowTrainingFreeTiers,
		ScriptsAllowedForAgents:     false,
		RecursionDepthMax:           1,
		ControlsAllowed:             []string{"info", "plan", "run", "runs", "cancel", "retry", "redirect"},
		MaxParallelRuns:             settings.MaxParallelRuns,
		SoftParallelRuns:            settings.SoftParallelRuns,
		ActiveProjectRuns:           activeProjectRuns,
		RemainingParallelSlots:      max(settings.MaxParallelRuns-activeProjectRuns, 0),
		AgentMaxActiveRuns:          settings.AgentMaxActiveRuns,
		AgentActiveRuns:             agentActive,
		AgentRemainingActive:        max(settings.AgentMaxActiveRuns-agentActive, 0),
		AgentMaxSpawnsPerHour:       settings.AgentMaxSpawnsPerHour,
		SpawnsLastHour:              spawnsLastHour,
		RemainingSpawnsThisHour:     max(settings.AgentMaxSpawnsPerHour-spawnsLastHour, 0),
		NextSpawnSlotAt:             nextSlot,
		AgentMaxPendingApprovals:    settings.AgentMaxPendingApprovals,
		PendingApprovals:            pendingApprovals,
		RemainingPendingApprovals:   max(settings.AgentMaxPendingApprovals-pendingApprovals, 0),
		ProjectApproveFromExpense:   projApprove,
		AgentApproveFromExpense:     settings.AgentApproveFromExpense,
		EffectiveApproveFromExpense: risk.EffectiveAgentApproveFromExpense(settings),
		DailyBudgetUSD:              settings.DailyBudgetUSD,
		SpentTodayUSD:               spentToday,
		MaxVerifyRetries:            settings.MaxVerifyRetries,
		MaxEscalations:              settings.MaxEscalations,
		MaxFailovers:                settings.MaxFailovers,
		DifficultyBands:             diffBands,
	}

	caller := o.callerInfo(projectKey, callerAgent, agents, isDispatched, callerActiveRuns, settings, activeProjectRuns, spawnsLastHour)
	guidance := "Create a leaf task with ptm_add before dispatching — you can also create a task purely to verify or cross-check your work with another model. Pass read_only: true (and parent_branch for an unmerged branch) to skip FILE_OVERLAP, enforce zero edits, tear down without merging, and record findings in the task resolution. Runs at or above effective_approve_from_expense wait for the user's approval (for:user decision). Completion and failure arrive as ptm messages (waking you if idle)."
	return model.DispatchInfo{
		Project:    projectKey,
		Caller:     caller,
		Limits:     limits,
		Machines:   machineInfos,
		Models:     modelInfos,
		ActiveRuns: activeSummaries,
		Guidance:   guidance,
	}, nil
}

func noOfferReason(all []machineView, p model.ModelProfile, preferred string, routeIn RouteInput, raw []model.MachineCapabilities) string {
	var reasons []string
	for i, mv := range all {
		if p.MachineFilter != "" && !machineMatches(p.MachineFilter, mv.name) {
			continue
		}
		if pickAdapter(mv.adapters, preferred, p.Provider, p.ModelSlug) == "" {
			continue
		}
		m := raw[i]
		switch {
		case !m.DispatchEnabled:
			reasons = append(reasons, m.Machine+": dispatch disabled")
		case !routeIn.hasCheckout(m):
			reasons = append(reasons, m.Machine+": no checkout")
		case m.MaxConcurrency > 0 && mv.active >= m.MaxConcurrency:
			reasons = append(reasons, fmt.Sprintf("%s: full (%d/%d)", m.Machine, mv.active, m.MaxConcurrency))
		case mv.offline != "":
			reasons = append(reasons, m.Machine+": "+mv.offline)
		}
	}
	if len(reasons) == 0 {
		return "no connected machine offers this model"
	}
	return "no eligible online machine (" + strings.Join(reasons, "; ") + ")"
}

func (o *Orchestrator) callerInfo(projectKey, callerAgent string, agents []model.Agent, isDispatched bool, callerActive int, settings model.DispatchSettings, activeProject, spawnsLastHour int) model.DispatchCallerInfo {
	c := model.DispatchCallerInfo{
		Agent:              callerAgent,
		IsDispatchedWorker: isDispatched,
		ActiveSpawnedRuns:  callerActive,
	}
	onTeam := false
	for _, a := range agents {
		if strings.EqualFold(a.Name, callerAgent) && !a.Stale {
			onTeam = true
			break
		}
	}
	switch {
	case callerAgent == "":
		c.CannotSpawnReason = "pass your team agent name (or join with ptm_team)"
	case isDispatched:
		c.CannotSpawnReason = "dispatched workers cannot spawn sub-agents (recursion depth max 1)"
	case !onTeam:
		c.CannotSpawnReason = fmt.Sprintf("agent %q is not active on project %s's team", callerAgent, projectKey)
	case settings.DispatchPaused:
		c.CannotSpawnReason = "dispatch is paused for " + projectKey
	case settings.AgentMaxActiveRuns == 0 || settings.AgentMaxSpawnsPerHour == 0:
		c.CannotSpawnReason = "agent spawning is disabled for " + projectKey
	case activeProject >= settings.MaxParallelRuns:
		c.CannotSpawnReason = fmt.Sprintf("project is at max_parallel_runs (%d/%d)", activeProject, settings.MaxParallelRuns)
	case callerActive >= settings.AgentMaxActiveRuns:
		c.CannotSpawnReason = fmt.Sprintf("agent is at agent_max_active_runs (%d/%d)", callerActive, settings.AgentMaxActiveRuns)
	case spawnsLastHour >= settings.AgentMaxSpawnsPerHour:
		c.CannotSpawnReason = fmt.Sprintf("project reached agent_max_spawns_per_hour (%d/%d)", spawnsLastHour, settings.AgentMaxSpawnsPerHour)
	default:
		c.CanSpawn = true
	}
	return c
}
