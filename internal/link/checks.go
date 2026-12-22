package link

import (
	"context"
	"time"

	"ptm/internal/model"

	linkverify "ptm/internal/link/verify"
)

// TaskChecks reads what verifying a task takes: its verify_cmds, file_refs and file_scope_policy.
func (c Client) TaskChecks(ctx context.Context, task string) (linkverify.Spec, error) {
	s, err := c.VerifySpec(ctx, task)
	return linkverify.Spec{TaskKey: s.Key, Commands: s.VerifyCmds, FileRefs: s.FileRefs, Policy: string(s.FileScopePolicy)}, err
}

// ReportChecks records a finished run in its task's telemetry (Client.ReportVerify or
// Client.ReportVerifyRecheck).
type ReportChecks func(ctx context.Context, task string, passed bool) (model.TaskTelemetrySummary, error)

// RunChecks runs spec in its checkout and reports the run, unless report is nil, nothing was
// checked, or ctx was cancelled, which says nothing about the work. The error is the report's.
func RunChecks(ctx context.Context, spec linkverify.Spec, differ linkverify.Differ, report ReportChecks) (linkverify.Result, error) {
	res := linkverify.Run(ctx, spec, linkverify.ShellExec, differ)
	if report == nil || spec.TaskKey == "" || !res.Ran() || ctx.Err() != nil {
		return res, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := report(ctx, spec.TaskKey, res.Passed)
	return res, err
}
