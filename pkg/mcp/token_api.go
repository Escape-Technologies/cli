package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Escape-Technologies/cli/pkg/metrics"
)

const (
	// mcpTokenPrefix starts every access token the API makes for an MCP client.
	mcpTokenPrefix = "esc_mcp_"
	// tokenAPISecretHeader proves to the API that the caller is the MCP server.
	tokenAPISecretHeader = "X-Mcp-Access-Token"
	tokenAPITimeout      = 5 * time.Second
	// tokenAPIIdleTimeout is below the 5 seconds after which the API, a Node
	// server, closes an idle connection. Reusing one as it closes would fail the
	// call, and Go does not send a POST again.
	tokenAPIIdleTimeout = 3 * time.Second
	// maxTokenAPIAnswer bounds an answer; a real one is a few hundred bytes.
	maxTokenAPIAnswer = 64 << 10
)

var (
	// errMCPTokenRefused means the API answered that the MCP token is not
	// valid. Only this error may become a 401: a client connects again on one.
	errMCPTokenRefused = errors.New("mcp token refused")
	// errTokenAPIUnavailable means there is no usable answer, so nothing is
	// known about the credential. It becomes a 503. The failure is already
	// logged and counted, except when the MCP client itself hung up.
	errTokenAPIUnavailable = errors.New("token api unavailable")
)

var tokenAPIFailuresTotal = metrics.NewCounter(
	"mcp_token_api_failures_total",
	"route", "reason",
)

// tokenAPI creates, renews and exchanges the tokens of MCP clients. The API
// owns those tokens; the MCP server stores none of them. No call is retried.
//
// Built without a URL and a secret it is disabled: every call returns
// errTokenAPIUnavailable.
type tokenAPI struct {
	baseURL string
	secret  string
	client  *http.Client
}

func newTokenAPI(baseURL, secret string) (*tokenAPI, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	secret = strings.TrimSpace(secret)

	if (baseURL == "") != (secret == "") {
		return nil, errors.New("--oauth-api-url and API_MCP_ACCESS_TOKEN must be set together, or neither")
	}

	if baseURL != "" {
		if _, err := originOf(baseURL); err != nil {
			return nil, fmt.Errorf("parse --oauth-api-url: %w", err)
		}
	}

	return &tokenAPI{
		baseURL: baseURL,
		secret:  secret,
		client: &http.Client{
			Timeout:   tokenAPITimeout,
			Transport: &http.Transport{IdleConnTimeout: tokenAPIIdleTimeout},
			// Go copies a custom header to the target of a redirect, which
			// would hand the secret and the token to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Redeem trades an authorization code signed by the API for the first pair of
// tokens of a connection. The API checks every input and that the code is used
// once. The answer is the tokens (200) or an OAuth error (400), and goes to the
// MCP client byte for byte.
func (a *tokenAPI) Redeem(ctx context.Context, code, codeVerifier, clientID, redirectURI string) (*tokenAPIAnswer, error) {
	return a.grant(ctx, "redeem", map[string]string{
		"code":          code,
		"code_verifier": codeVerifier,
		"client_id":     clientID,
		"redirect_uri":  redirectURI,
	})
}

// Refresh trades a refresh token for a new pair. Same answers as Redeem.
func (a *tokenAPI) Refresh(ctx context.Context, refreshToken string) (*tokenAPIAnswer, error) {
	return a.grant(ctx, "refresh", map[string]string{"refresh_token": refreshToken})
}

// Exchange trades the MCP token of a client for a one-hour session token of its
// user. A token can be revoked at any moment, so the result is not to be
// remembered from one request to the next.
func (a *tokenAPI) Exchange(ctx context.Context, accessToken string) (string, error) {
	const route = "exchange"

	answer, err := a.post(ctx, route, map[string]string{"access_token": accessToken})
	if err != nil {
		return "", err
	}

	if answer.status == http.StatusOK && answer.SessionToken != "" {
		return answer.SessionToken, nil
	}

	// The API also answers 401, with an empty body, to a wrong secret.
	if answer.status == http.StatusUnauthorized && answer.Error == "invalid_token" {
		return "", errMCPTokenRefused
	}

	return "", unexpectedAnswer(ctx, route, answer.status)
}

func (a *tokenAPI) grant(ctx context.Context, route string, input map[string]string) (*tokenAPIAnswer, error) {
	answer, err := a.post(ctx, route, input)
	if err != nil {
		return nil, err
	}

	issued := answer.status == http.StatusOK && answer.AccessToken != ""
	refused := answer.status == http.StatusBadRequest && answer.Error != ""
	if issued || refused {
		return answer, nil
	}

	return nil, unexpectedAnswer(ctx, route, answer.status)
}

type tokenAPIAnswer struct {
	status int
	body   []byte

	Error        string `json:"error"`
	AccessToken  string `json:"access_token"`
	SessionToken string `json:"session_token"`
}

func (a *tokenAPI) post(ctx context.Context, route string, input map[string]string) (*tokenAPIAnswer, error) {
	if a.baseURL == "" {
		return nil, tokenAPIFailure(ctx, route, "not_configured")
	}

	payload, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("marshal %s request: %w", route, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/internal/mcp/"+route, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build %s request: %w", route, err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set(tokenAPISecretHeader, a.secret)

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, a.unreachable(ctx, route, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenAPIAnswer))
	if err != nil {
		return nil, a.unreachable(ctx, route, err)
	}

	answer := &tokenAPIAnswer{status: resp.StatusCode, body: body}
	// A body that is not JSON leaves the fields empty, and the callers accept
	// no answer without the field they need.
	_ = json.Unmarshal(body, answer)

	return answer, nil
}

func (a *tokenAPI) unreachable(ctx context.Context, route string, err error) error {
	// The MCP client hung up. That says nothing about the API.
	if errors.Is(ctx.Err(), context.Canceled) {
		return errTokenAPIUnavailable
	}

	return tokenAPIFailure(ctx, route, "unreachable", "error", err)
}

func unexpectedAnswer(ctx context.Context, route string, status int) error {
	reason := "unexpected_answer"
	switch {
	case status == http.StatusUnauthorized:
		reason = "wrong_secret"
	case status >= http.StatusInternalServerError:
		reason = "server_error"
	}

	return tokenAPIFailure(ctx, route, reason, "status", status)
}

// tokenAPIFailure logs and counts a failed call. The body of a request or of
// an answer holds tokens and must not be passed in attrs.
func tokenAPIFailure(ctx context.Context, route, reason string, attrs ...any) error {
	tokenAPIFailuresTotal.Inc(route, reason)
	slog.ErrorContext(ctx, "oauth: token api call failed", append([]any{"route", route, "reason", reason}, attrs...)...)

	return errTokenAPIUnavailable
}

// isSignedToken tells a token signed by the API (three parts separated by
// dots) from an encrypted code (five parts), an API key and an MCP token
// (one part).
func isSignedToken(value string) bool {
	const separators = 2

	return strings.Count(value, ".") == separators
}
