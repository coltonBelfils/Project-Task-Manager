// Package link is ptm-link, the local messaging client. It keeps a stream open to the ptm
// server and passes messages to the agents on this machine through their hooks, or through a
// connector that can wake them. It has no database and is not a ptm server.
package link

import (
	"context"
	"errors"
)

// Target identifies an agent's conversation to a connector.
type Target struct {
	Thread  string // T3 thread ID
	T3Home  string
	Session string // the provider's own session ID
	Dir     string
	PID     int // the agent program, when known
}

// Connector reaches an agent from outside: it knows whether it is running and can start a
// new turn with a message. It wakes sessions that already exist; runner.Runner
// (internal/link/runner) launches new ones for active dispatch, and an adapter may satisfy both.
// ErrGone, wrapped in a connector's error, means the agent's session no longer exists, such as
// an archived or deleted thread. ptm-link then ends the agent.
var ErrGone = errors.New("the session no longer exists")

type Connector interface {
	// State returns model.AgentBusy, AgentIdle or AgentInterrupted. An error means the agent
	// cannot be reached now.
	State(ctx context.Context, t Target) (string, error)
	Deliver(ctx context.Context, t Target, text string) error
	// Open returns a URL where the user can see the agent, or "".
	Open(ctx context.Context, t Target) string
}
