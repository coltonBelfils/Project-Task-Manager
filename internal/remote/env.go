package remote

import (
	"errors"
	"fmt"
	"strconv"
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

// PublicURLFromEnv reads PTM_PUBLIC_URL, returning "" when unset.
func PublicURLFromEnv(getenv func(string) string) string {
	return strings.TrimSpace(getenv("PTM_PUBLIC_URL"))
}

// TrustProxyFromEnv reads PTM_TRUST_PROXY as a boolean, returning false when unset.
func TrustProxyFromEnv(getenv func(string) string) (bool, error) {
	raw := strings.TrimSpace(getenv("PTM_TRUST_PROXY"))
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("PTM_TRUST_PROXY must be a boolean (true/false/1/0), got %q", raw)
	}
	return v, nil
}
