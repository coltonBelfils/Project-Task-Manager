// Package t3 connects ptm-link to T3 Code threads through the t3 command.
package t3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"ptm/internal/link"
	"ptm/internal/model"
)

type Connector struct {
	Bin string // path of the t3 command
}

func (c Connector) run(ctx context.Context, t link.Target, stdin string, args ...string) ([]byte, error) {
	if c.Bin == "" {
		return nil, errors.New("the t3 command was not found")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = os.Environ()
	if t.T3Home != "" {
		cmd.Env = append(cmd.Env, "T3CODE_HOME="+t.T3Home)
	}
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("t3 %s: %w", strings.Join(args[:2], " "), err)
	}
	return out, nil
}

type thread struct {
	Link        string  `json:"link"`
	Status      string  `json:"status"`
	ActiveRunID *string `json:"activeRunId"`
	Archived    bool    `json:"archived"`
}

func (c Connector) show(ctx context.Context, t link.Target) (thread, error) {
	var r struct {
		Thread thread `json:"thread"`
	}
	out, err := c.run(ctx, t, "", "thread", "show", "--messages", "1", "--json", t.Thread)
	if err == nil {
		err = json.Unmarshal(out, &r)
	}
	return r.Thread, err
}

func (c Connector) State(ctx context.Context, t link.Target) (string, error) {
	th, err := c.show(ctx, t)
	switch {
	case err != nil && strings.Contains(err.Error(), "no longer available"):
		return "", fmt.Errorf("the thread was deleted: %w", link.ErrGone)
	case err != nil:
		return "", err
	case th.Archived:
		return "", fmt.Errorf("the thread is archived: %w", link.ErrGone)
	case th.ActiveRunID != nil && *th.ActiveRunID != "":
		return model.AgentBusy, nil
	case strings.Contains(th.Status, "interrupt") || strings.Contains(th.Status, "cancel"):
		return model.AgentInterrupted, nil
	}
	return model.AgentIdle, nil
}

func (c Connector) Deliver(ctx context.Context, t link.Target, text string) error {
	_, err := c.run(ctx, t, text, "thread", "send", t.Thread, "-")
	return err
}

func (c Connector) Open(ctx context.Context, t link.Target) string {
	th, err := c.show(ctx, t)
	if err != nil || !strings.HasPrefix(th.Link, "https://") {
		return ""
	}
	return th.Link
}
