package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"ptm/internal/model"
)

// Client is the Service over a hosted ptm server's /v1 API, acting as the token's user.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

// NewClient returns a Client for the server at baseURL (its root, or its /mcp endpoint).
// Plain http is only accepted for loopback hosts, so tokens never cross a network in clear.
func NewClient(baseURL, token string, hc *http.Client) (*Client, error) {
	raw := strings.TrimSpace(baseURL)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid server URL %q", baseURL),
			"use the deployment's base URL, e.g. https://abc.lambda-url.us-east-1.on.aws")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, model.NewAppError(model.ErrCodeValidation, "refusing to send a token over plain http to a non-loopback host",
			"use https")
	}
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/mcp")
	u.RawQuery, u.Fragment = "", ""
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "an API token is required for a remote server",
			"set $PTM_REMOTE_TOKEN or $PTM_REMOTE_TOKEN_FILE, or pass --token-file")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{base: u, token: token, http: hc}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func handlePath(handle string) string {
	if strings.TrimSpace(handle) == "" {
		return "me"
	}
	return url.PathEscape(strings.TrimSpace(handle))
}

// do sends a /v1 request and decodes the envelope's data into out.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("request to %s failed: %v", c.base.Host, err), "")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("read response from %s: %v", c.base.Host, err), "")
	}
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *model.AppError `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.NewAppError(model.ErrCodeGeneral,
			fmt.Sprintf("unexpected response from %s (HTTP %d): %s", c.base.Host, resp.StatusCode, truncate(string(raw), 200)),
			"check the server URL; it should be the deployment's base URL")
	}
	if !env.OK {
		if env.Error != nil && env.Error.Code != "" {
			return env.Error
		}
		return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("server returned HTTP %d", resp.StatusCode), "")
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("decode response: %v", err), "")
	}
	return nil
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (c *Client) Me(ctx context.Context) (model.User, error) {
	var u model.User
	return u, c.do(ctx, http.MethodGet, "/v1/me", nil, &u)
}

func (c *Client) ListUsers(ctx context.Context) ([]model.User, error) {
	var us []model.User
	return us, c.do(ctx, http.MethodGet, "/v1/users", nil, &us)
}

func (c *Client) GetUser(ctx context.Context, handle string) (model.User, error) {
	var u model.User
	return u, c.do(ctx, http.MethodGet, "/v1/users/"+handlePath(handle), nil, &u)
}

func (c *Client) CreateUser(ctx context.Context, in CreateUserRequest) (model.User, error) {
	var u model.User
	return u, c.do(ctx, http.MethodPost, "/v1/users", in, &u)
}

func (c *Client) UpdateUser(ctx context.Context, handle string, in UpdateUserRequest) (model.User, error) {
	var u model.User
	return u, c.do(ctx, http.MethodPatch, "/v1/users/"+handlePath(handle), in, &u)
}

func (c *Client) ListTokens(ctx context.Context, handle string) ([]model.APIToken, error) {
	var ts []model.APIToken
	return ts, c.do(ctx, http.MethodGet, "/v1/users/"+handlePath(handle)+"/tokens", nil, &ts)
}

func (c *Client) CreateToken(ctx context.Context, handle string, in CreateTokenRequest) (model.NewAPIToken, error) {
	var t model.NewAPIToken
	return t, c.do(ctx, http.MethodPost, "/v1/users/"+handlePath(handle)+"/tokens", in, &t)
}

func (c *Client) RevokeToken(ctx context.Context, handle, ref string) (model.APIToken, error) {
	var t model.APIToken
	return t, c.do(ctx, http.MethodDelete, "/v1/users/"+handlePath(handle)+"/tokens/"+url.PathEscape(strings.TrimSpace(ref)), nil, &t)
}

var (
	_ Service = (*Local)(nil)
	_ Service = (*Client)(nil)
)
