package link

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"ptm/internal/model"
)

// Client talks to the ptm server.
type Client struct {
	Server string // base URL, with or without /mcp
	Token  string
}

// BaseURL is the server's base URL, without a trailing / or /mcp.
func (c Client) BaseURL() string {
	return strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(c.Server), "/"), "/mcp")
}

func (c Client) request(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer resp.Body.Close()
	var e struct {
		Error *model.AppError `json:"error"`
	}
	if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Error != nil {
		return nil, e.Error
	}
	return nil, statusError(resp.Status)
}

// statusError is an HTTP answer from the server that carried no ptm error.
type statusError string

func (e statusError) Error() string { return "the ptm server answered " + string(e) }

func (c Client) call(ctx context.Context, path string, timeout time.Duration, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := c.request(ctx, "POST", path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(&struct {
		Data any `json:"data"`
	}{out})
}

// stream reads the team stream until it ends. A stream silent for 45 seconds is dead.
func (c Client) stream(ctx context.Context, machine string, handle func(model.StreamLine)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	dead := time.AfterFunc(45*time.Second, func() { cancel(errors.New("no data for 45 seconds")) })
	defer dead.Stop()
	// os and arch tell the server which build to offer (see Updater).
	q := url.Values{"machine": {machine}, "addr": localAddrs(), "os": {runtime.GOOS}, "arch": {runtime.GOARCH}}
	resp, err := c.request(ctx, "GET", "/v1/team/stream?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	for {
		var l model.StreamLine
		if err := dec.Decode(&l); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		dead.Reset(45 * time.Second)
		handle(l)
	}
}

// localAddrs lists this machine's network addresses, so that the server knows agents calling
// from any of them need no word about installing ptm-link.
func localAddrs() []string {
	addrs, _ := net.InterfaceAddrs()
	var out []string
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLoopback() || n.IP.IsLinkLocalUnicast() || n.IP.IsMulticast() {
			continue
		}
		if out = append(out, n.IP.String()); len(out) == 16 {
			break
		}
	}
	return out
}

// VerifySpec fetches what ptm-link needs to verify a task: its verify_cmds, file_refs and
// file_scope_policy.
func (c Client) VerifySpec(ctx context.Context, task string) (model.VerifySpec, error) {
	var s model.VerifySpec
	err := c.call(ctx, "/v1/team/verify-spec", 15*time.Second, model.VerifyRequest{Task: task}, &s)
	return s, err
}

// ReportVerify records a finished verification run in the task's telemetry.
func (c Client) ReportVerify(ctx context.Context, task string, passed bool) (model.TaskTelemetrySummary, error) {
	var s model.TaskTelemetrySummary
	err := c.call(ctx, "/v1/team/verify-report", 15*time.Second, model.VerifyReport{Task: task, Passed: passed}, &s)
	return s, err
}

// ReportVerifyRecheck records a re-verification of work already verified (the merge-time
// verify): passing after a passing run, it is not counted as another attempt. A server too old to
// know the recheck field rejects it; the report is then sent as an ordinary run.
func (c Client) ReportVerifyRecheck(ctx context.Context, task string, passed bool) (model.TaskTelemetrySummary, error) {
	var s model.TaskTelemetrySummary
	err := c.call(ctx, "/v1/team/verify-report", 15*time.Second, model.VerifyReport{Task: task, Passed: passed, Recheck: true}, &s)
	if err != nil && strings.Contains(err.Error(), "unknown field") {
		return c.ReportVerify(ctx, task, passed)
	}
	return s, err
}

// MergeStart acquires or queues a merge turn for agent on branch.
func (c Client) MergeStart(ctx context.Context, agent, branch string) (model.MergeStartReply, error) {
	var r model.MergeStartReply
	err := c.call(ctx, "/v1/team/merge-start", 15*time.Second, model.MergeStartRequest{Agent: agent, Branch: branch}, &r)
	return r, err
}

// MergeDone releases or completes a merge turn for agent.
func (c Client) MergeDone(ctx context.Context, req model.MergeDoneRequest) error {
	var ok map[string]any
	return c.call(ctx, "/v1/team/merge-done", 15*time.Second, req, &ok)
}

// TaskResolutions fetches task titles and resolutions for the given task keys.
func (c Client) TaskResolutions(ctx context.Context, tasks []string) (model.TaskResolutionsReply, error) {
	var r model.TaskResolutionsReply
	err := c.call(ctx, "/v1/team/task-resolutions", 15*time.Second, model.TaskResolutionsRequest{Tasks: tasks}, &r)
	return r, err
}

// PostCommandResult reports the outcome of a LinkCommand back to the ptm server.
func (c Client) PostCommandResult(ctx context.Context, res model.LinkCommandResult) error {
	var ok map[string]any
	return c.call(ctx, "/v1/link/command-result", 15*time.Second, res, &ok)
}
