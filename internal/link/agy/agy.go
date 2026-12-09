// Package agy wakes Antigravity conversations that run outside T3 Code, by resuming them.
package agy

import (
	"context"
	"errors"
	"os/exec"
	"syscall"

	"ptm/internal/link"
	"ptm/internal/model"
)

type Connector struct {
	Bin  string // path of the agy command
	Logf func(string, ...any)
}

// State allows a wake only when the program that ran the conversation has exited: resuming a
// conversation that is still open in a terminal would fork it.
func (c Connector) State(_ context.Context, t link.Target) (string, error) {
	if c.Bin == "" {
		return "", errors.New("the agy command was not found")
	}
	if t.PID <= 1 || t.Session == "" {
		return "", errors.New("it is not known whether the conversation is open")
	}
	if err := syscall.Kill(t.PID, 0); !errors.Is(err, syscall.ESRCH) {
		return "", errors.New("the conversation is open in another program")
	}
	return model.AgentIdle, nil
}

// Deliver starts the turn and returns; its hooks report the rest.
func (c Connector) Deliver(_ context.Context, t link.Target, text string) error {
	cmd := exec.Command(c.Bin, "--conversation", t.Session, "-p", text)
	cmd.Dir = t.Dir
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			c.Logf("agy conversation %s: %v", t.Session, err)
		}
	}()
	return nil
}

func (c Connector) Open(context.Context, link.Target) string { return "" }
