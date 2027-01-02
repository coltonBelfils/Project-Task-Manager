package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"

	"ptm/internal/model"
)

// ErrEnrollUnsupported is returned when the ptm server predates device-code enrollment (HTTP 404).
var ErrEnrollUnsupported = errors.New("server does not support device enrollment")

// StartEnrollment asks the ptm server to open a pending device-code enrollment request.
func StartEnrollment(ctx context.Context, server, machine, osName, arch string) (model.StartEnrollmentResult, error) {
	base := strings.TrimRight(strings.TrimSpace(server), "/")
	body, err := json.Marshal(map[string]string{"machine": machine, "os": osName, "arch": arch})
	if err != nil {
		return model.StartEnrollmentResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/link/enroll", bytes.NewReader(body))
	if err != nil {
		return model.StartEnrollmentResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return model.StartEnrollmentResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return model.StartEnrollmentResult{}, ErrEnrollUnsupported
	}
	var env struct {
		OK    bool                        `json:"ok"`
		Data  model.StartEnrollmentResult `json:"data"`
		Error *model.AppError             `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return model.StartEnrollmentResult{}, fmt.Errorf("enrollment start HTTP %d: invalid response", resp.StatusCode)
	}
	if !env.OK {
		if env.Error != nil {
			return model.StartEnrollmentResult{}, env.Error
		}
		return model.StartEnrollmentResult{}, fmt.Errorf("enrollment start HTTP %d", resp.StatusCode)
	}
	return env.Data, nil
}

// PollEnrollment checks the enrollment state using pollToken in the POST JSON body.
func PollEnrollment(ctx context.Context, server, pollToken string) (model.PollEnrollmentResult, error) {
	base := strings.TrimRight(strings.TrimSpace(server), "/")
	body, err := json.Marshal(map[string]string{"poll_token": pollToken})
	if err != nil {
		return model.PollEnrollmentResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/link/enroll/poll", bytes.NewReader(body))
	if err != nil {
		return model.PollEnrollmentResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return model.PollEnrollmentResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return model.PollEnrollmentResult{}, ErrEnrollUnsupported
	}
	var env struct {
		OK    bool                       `json:"ok"`
		Data  model.PollEnrollmentResult `json:"data"`
		Error *model.AppError            `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return model.PollEnrollmentResult{}, fmt.Errorf("enrollment poll HTTP %d: invalid response", resp.StatusCode)
	}
	if !env.OK {
		if env.Error != nil {
			return model.PollEnrollmentResult{}, env.Error
		}
		return model.PollEnrollmentResult{}, fmt.Errorf("enrollment poll HTTP %d", resp.StatusCode)
	}
	return env.Data, nil
}

// Enroll starts device-code enrollment, notifies onCode with the verification code and optional
// approval URL, and polls until approved (returning the minted token and user handle once),
// denied, expired, or ctx is cancelled.
func Enroll(ctx context.Context, server, machine string, pollInterval time.Duration, onCode func(model.StartEnrollmentResult)) (token, handle string, err error) {
	start, err := StartEnrollment(ctx, server, machine, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", "", err
	}
	if onCode != nil {
		onCode(start)
	}
	interval := pollInterval
	if interval <= 0 {
		if start.PollIntervalSec > 0 {
			interval = time.Duration(start.PollIntervalSec) * time.Second
		} else {
			interval = 2 * time.Second
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-ticker.C:
		}
		res, err := PollEnrollment(ctx, server, start.PollToken)
		if err != nil {
			return "", "", err
		}
		switch res.Status {
		case model.EnrollPending:
			continue
		case model.EnrollApproved:
			if res.Token == "" {
				return "", "", errors.New("enrollment was approved but no token was returned")
			}
			return res.Token, res.Handle, nil
		case model.EnrollDenied:
			return "", "", errors.New("enrollment request was denied")
		case model.EnrollExpired:
			return "", "", errors.New("enrollment code expired; re-run `ptm-link setup` to get a new code")
		case model.EnrollClaimed:
			return "", "", errors.New("enrollment code was already claimed")
		default:
			return "", "", fmt.Errorf("unexpected enrollment status %q", res.Status)
		}
	}
}
