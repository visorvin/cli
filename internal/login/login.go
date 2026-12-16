// Copyright 2026 Visor. Licensed under Apache-2.0. See LICENSE.

// Package login signs a person in through their browser. The CLI asks the
// authorization server for a short code, the person approves that code on a
// web page, and the CLI collects an API key.
package login

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Claim is a sign-in that is waiting for a person to approve it.
type Claim struct {
	ClaimToken              string    `json:"claim_token"`
	ClientID                string    `json:"client_id"`
	TokenEndpoint           string    `json:"token_endpoint"`
	UserCode                string    `json:"user_code"`
	VerificationURI         string    `json:"verification_uri"`
	VerificationURIComplete string    `json:"verification_uri_complete"`
	IssuedAt                time.Time `json:"issued_at"`
	ExpiresAt               time.Time `json:"expires_at"`
	// Interval is the number of seconds the server wants between checks.
	Interval int `json:"interval"`
}

// ExpiresIn is the number of seconds left before the code expires.
func (c Claim) ExpiresIn(now time.Time) int {
	return int(c.ExpiresAt.Sub(now).Round(time.Second) / time.Second)
}

// Status is where a claim stands.
type Status string

const (
	Pending  Status = "pending"
	Approved Status = "approved"
	Denied   Status = "denied"
	Expired  Status = "expired"
	// Invalid means the server no longer accepts the claim: it was already
	// redeemed, or it was revoked.
	Invalid Status = "invalid"

	// slowDown is the server asking for a longer interval. Await absorbs it.
	slowDown Status = "slow_down"
)

// Result is the answer to a claim. APIKey is set only when Status is Approved.
type Result struct {
	Status Status
	APIKey string
}

// ServerError is a refusal from the authorization server.
type ServerError struct {
	HTTPStatus  int
	Code        string // for example "rate_limited"; empty when the body was not the server's JSON
	Description string
	RetryAfter  string // the Retry-After header, when the server sent one
}

func (e *ServerError) Error() string {
	msg := fmt.Sprintf("authorization server returned HTTP %d", e.HTTPStatus)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Description != "" {
		msg += ": " + e.Description
	}
	return msg
}

// Client talks to the authorization server. Every field is required.
type Client struct {
	AuthURL   string
	HTTP      *http.Client
	UserAgent string
	Now       func() time.Time
	Sleep     func(context.Context, time.Duration) error
}

// Start asks the authorization server for a new claim. loginHint is the
// email address the person expects to sign in with, or empty.
func (c *Client) Start(ctx context.Context, clientName, loginHint string) (Claim, error) {
	body, err := json.Marshal(struct {
		Type       string `json:"type"`
		ClientName string `json:"client_name"`
		LoginHint  string `json:"login_hint,omitempty"`
	}{"service_auth", clientName, loginHint})
	if err != nil {
		return Claim{}, err
	}

	resp, err := c.post(ctx, strings.TrimRight(c.AuthURL, "/")+"/agent/identity", "application/json", body)
	if err != nil {
		return Claim{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Claim{}, readServerError(resp)
	}

	var reg registration
	if err := decodeBody(resp, &reg); err != nil {
		return Claim{}, fmt.Errorf("reading the authorization server's response: %w", err)
	}
	return reg.claim(c.Now())
}

// Await checks the claim every interval until the person approves or declines
// it, the code expires, or giveUp passes. It returns Pending when it gave up
// with the claim still open.
//
// A claim that was only just issued cannot have been approved yet, so the
// first check waits one interval from IssuedAt. A claim read back from disk
// is usually past that point and is checked immediately.
func (c *Client) Await(ctx context.Context, claim Claim, giveUp time.Time) (Result, error) {
	interval := time.Duration(claim.Interval) * time.Second
	next := claim.IssuedAt.Add(interval)
	if now := c.Now(); next.Before(now) {
		next = now
	}
	failures := 0
	var lastFailure error

	for {
		if !next.Before(claim.ExpiresAt) {
			return Result{Status: Expired}, nil
		}
		if next.After(giveUp) {
			if lastFailure != nil {
				return Result{}, lastFailure
			}
			return Result{Status: Pending}, nil
		}
		if err := c.Sleep(ctx, next.Sub(c.Now())); err != nil {
			return Result{}, err
		}

		result, err := c.redeem(ctx, claim)
		var outage *outageError
		switch {
		case errors.As(err, &outage):
			failures++
			lastFailure = outage.err
		case err != nil:
			return Result{}, err
		case result.Status == slowDown:
			interval += 5 * time.Second
			failures, lastFailure = 0, nil
		case result.Status == Pending:
			failures, lastFailure = 0, nil
		default:
			return result, nil
		}
		next = c.Now().Add(backoff(interval, failures))
	}
}

// Check asks once where the claim stands, without waiting. It is for a caller
// that will come back later rather than wait.
func (c *Client) Check(ctx context.Context, claim Claim) (Result, error) {
	result, err := c.redeem(ctx, claim)
	var outage *outageError
	switch {
	case errors.As(err, &outage):
		return Result{}, outage.err
	case err != nil:
		return Result{}, err
	case result.Status == slowDown:
		return Result{Status: Pending}, nil
	}
	return result, nil
}

// redeem asks the token endpoint once whether the claim has been approved.
func (c *Client) redeem(ctx context.Context, claim Claim) (Result, error) {
	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {claim.ClaimToken},
		"client_id":   {claim.ClientID},
	}
	resp, err := c.post(ctx, claim.TokenEndpoint, "application/x-www-form-urlencoded", []byte(form.Encode()))
	if err != nil {
		return Result{}, &outageError{err}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		var granted struct {
			AccessToken string `json:"access_token"`
		}
		if err := decodeBody(resp, &granted); err != nil || granted.AccessToken == "" {
			return Result{}, errors.New("the authorization server approved the sign-in but did not send an API key")
		}
		return Result{Status: Approved, APIKey: granted.AccessToken}, nil
	}

	refusal := readServerError(resp)
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return Result{}, &outageError{refusal}
	}
	switch refusal.Code {
	case "authorization_pending":
		return Result{Status: Pending}, nil
	case "slow_down":
		return Result{Status: slowDown}, nil
	case "access_denied":
		return Result{Status: Denied}, nil
	case "expired_token":
		return Result{Status: Expired}, nil
	case "invalid_grant":
		return Result{Status: Invalid}, nil
	}
	return Result{}, refusal
}

func (c *Client) post(ctx context.Context, endpoint, contentType string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	return c.HTTP.Do(req)
}

// outageError marks a failure worth retrying: the server could not be reached
// or could not answer.
type outageError struct{ err error }

func (e *outageError) Error() string { return e.err.Error() }

const maxBackoff = time.Minute

// backoff doubles the wait for each failure in a row, up to about a minute.
func backoff(interval time.Duration, failures int) time.Duration {
	wait := interval
	for i := 0; i < failures && wait < maxBackoff; i++ {
		wait *= 2
	}
	return wait
}

// registration is the authorization server's answer to Start.
type registration struct {
	ClientID      string `json:"client_id"`
	ClaimToken    string `json:"claim_token"`
	TokenEndpoint string `json:"token_endpoint"`
	Claim         struct {
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	} `json:"claim"`
}

// claim turns the server's answer into a Claim, or fails when a part the CLI
// depends on is missing. Link fields must be web addresses because the CLI
// hands one to the operating system to open.
func (r registration) claim(now time.Time) (Claim, error) {
	if r.ClientID == "" || r.ClaimToken == "" || r.Claim.UserCode == "" || r.Claim.ExpiresIn <= 0 {
		return Claim{}, errors.New("the authorization server sent an incomplete sign-in response")
	}
	for _, link := range []string{r.TokenEndpoint, r.Claim.VerificationURI, r.Claim.VerificationURIComplete} {
		if !isWebURL(link) {
			return Claim{}, errors.New("the authorization server sent a sign-in response with a missing or invalid link")
		}
	}
	interval := r.Claim.Interval
	if interval <= 0 {
		interval = 5
	}
	return Claim{
		ClaimToken:              r.ClaimToken,
		ClientID:                r.ClientID,
		TokenEndpoint:           r.TokenEndpoint,
		UserCode:                r.Claim.UserCode,
		VerificationURI:         r.Claim.VerificationURI,
		VerificationURIComplete: r.Claim.VerificationURIComplete,
		IssuedAt:                now,
		ExpiresAt:               now.Add(time.Duration(r.Claim.ExpiresIn) * time.Second),
		Interval:                interval,
	}, nil
}

func isWebURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

func readServerError(resp *http.Response) *ServerError {
	refusal := &ServerError{HTTPStatus: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After")}
	var body struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if decodeBody(resp, &body) == nil {
		refusal.Code = body.Error
		refusal.Description = body.Description
	}
	return refusal
}

func decodeBody(resp *http.Response, v any) error {
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}
