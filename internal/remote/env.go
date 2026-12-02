package remote

import (
	"errors"
	"strings"
)

// DefaultBootstrapAdmin is the bootstrap admin's handle when PTM_BOOTSTRAP_ADMIN is unset.
const DefaultBootstrapAdmin = "admin"

// BootstrapFromEnv reads PTM_BOOTSTRAP_TOKEN_SHA256 and PTM_BOOTSTRAP_ADMIN. It returns nil
// when no digest is configured. Plaintext tokens are rejected so they never end up in a
// server's configuration.
func BootstrapFromEnv(getenv func(string) string) (*Bootstrap, error) {
	sum := strings.TrimSpace(getenv("PTM_BOOTSTRAP_TOKEN_SHA256"))
	if sum == "" {
		if strings.TrimSpace(getenv("PTM_BOOTSTRAP_ADMIN")) != "" {
			return nil, errors.New("PTM_BOOTSTRAP_ADMIN is set but PTM_BOOTSTRAP_TOKEN_SHA256 is not")
		}
		return nil, nil
	}
	if strings.HasPrefix(sum, "ptm_") {
		return nil, errors.New("PTM_BOOTSTRAP_TOKEN_SHA256 must be the SHA-256 hex digest of the token, not the token itself")
	}
	handle := strings.TrimSpace(getenv("PTM_BOOTSTRAP_ADMIN"))
	if handle == "" {
		handle = DefaultBootstrapAdmin
	}
	return &Bootstrap{Handle: handle, TokenSHA256: sum}, nil
}
