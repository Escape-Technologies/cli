package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInjectAuthContextWithAPIKey(t *testing.T) {
	t.Parallel()

	req := buildTestRequest(t, "X-ESCAPE-API-KEY", "1234")

	auth, err := AuthFromContext(InjectAuthContext(context.Background(), req))
	if err != nil {
		t.Fatalf("expected auth context, got error: %v", err)
	}

	if auth.APIKey != "1234" {
		t.Fatalf("expected api key 1234, got %q", auth.APIKey)
	}

	if auth.Authorization != "" {
		t.Fatalf("expected empty authorization, got %q", auth.Authorization)
	}

	if auth.Method != AuthMethodAPIKeyHeader {
		t.Fatalf("expected method %q, got %q", AuthMethodAPIKeyHeader, auth.Method)
	}
}

func TestInjectAuthContextWithKeyAuthorizationHeader(t *testing.T) {
	t.Parallel()

	req := buildTestRequest(t, "Authorization", "Key 1234")

	auth, err := AuthFromContext(InjectAuthContext(context.Background(), req))
	if err != nil {
		t.Fatalf("expected auth context, got error: %v", err)
	}

	if auth.APIKey != "1234" {
		t.Fatalf("expected api key 1234, got %q", auth.APIKey)
	}

	if auth.Authorization != "Key 1234" {
		t.Fatalf("expected authorization header to be preserved, got %q", auth.Authorization)
	}

	if auth.Method != AuthMethodAuthorizationKey {
		t.Fatalf("expected method %q, got %q", AuthMethodAuthorizationKey, auth.Method)
	}
}

// TestInjectAuthContextWithBearerAuthorizationHeader is the regression that
// Codex flagged as a critical blocker: a raw Bearer header passed to the
// child CLI would be forwarded via ESCAPE_AUTHORIZATION and beat the
// normalized API key, which in turn would 401 against the backend API
// (which treats Bearer as a JWT). We must extract the api key from the
// Bearer header AND clear the Authorization field so only ESCAPE_API_KEY
// propagates downstream.
func TestInjectAuthContextWithBearerAuthorizationHeader(t *testing.T) {
	t.Parallel()

	req := buildTestRequest(t, "Authorization", "Bearer my-api-key")

	auth, err := AuthFromContext(InjectAuthContext(context.Background(), req))
	if err != nil {
		t.Fatalf("expected auth context, got error: %v", err)
	}

	if auth.APIKey != "my-api-key" {
		t.Fatalf("expected api key my-api-key, got %q", auth.APIKey)
	}

	if auth.Authorization != "" {
		t.Fatalf(
			"expected authorization to be cleared to prevent leak into child CLI, got %q",
			auth.Authorization,
		)
	}

	if auth.Method != AuthMethodAuthorizationBearer {
		t.Fatalf("expected method %q, got %q", AuthMethodAuthorizationBearer, auth.Method)
	}
}

func TestInjectAuthContextBearerCaseInsensitive(t *testing.T) {
	t.Parallel()

	for _, scheme := range []string{"Bearer", "bearer", "BEARER", "BeArEr"} {
		scheme := scheme
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			req := buildTestRequest(t, "Authorization", scheme+" my-api-key")
			auth, err := AuthFromContext(InjectAuthContext(context.Background(), req))
			if err != nil {
				t.Fatalf("expected auth context, got error: %v", err)
			}

			if auth.APIKey != "my-api-key" {
				t.Fatalf("expected api key my-api-key, got %q", auth.APIKey)
			}

			if auth.Method != AuthMethodAuthorizationBearer {
				t.Fatalf("expected bearer method, got %q", auth.Method)
			}
		})
	}
}

// TestInjectAuthContextXEscapeAPIKeyTakesPrecedenceOverBearer documents the
// explicit precedence rule: when both headers are present, X-ESCAPE-API-KEY
// wins AND the losing Authorization header is dropped. If we kept the raw
// Bearer header around, executor.go would forward it as
// ESCAPE_AUTHORIZATION and env/key.go would prefer that over the winning
// API key, so a mixed-header request would still 401 the backend.
func TestInjectAuthContextXEscapeAPIKeyTakesPrecedenceOverBearer(t *testing.T) {
	t.Parallel()

	req := buildTestRequest(t, "X-ESCAPE-API-KEY", "from-header")
	req.Header.Set("Authorization", "Bearer from-bearer")

	auth, err := AuthFromContext(InjectAuthContext(context.Background(), req))
	if err != nil {
		t.Fatalf("expected auth context, got error: %v", err)
	}

	if auth.APIKey != "from-header" {
		t.Fatalf("expected X-ESCAPE-API-KEY to win, got %q", auth.APIKey)
	}

	if auth.Authorization != "" {
		t.Fatalf(
			"expected losing Authorization to be cleared to prevent leak into child CLI, got %q",
			auth.Authorization,
		)
	}

	if auth.Method != AuthMethodAPIKeyHeader {
		t.Fatalf("expected method %q, got %q", AuthMethodAPIKeyHeader, auth.Method)
	}
}

func TestInjectAuthContextMissingCredentialsMethodNone(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/mcp", nil)
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}

	ctx := InjectAuthContext(context.Background(), req)

	// AuthFromContext must surface the missing-credentials error for the
	// existing defense-in-depth path.
	if _, err := AuthFromContext(ctx); err == nil {
		t.Fatalf("expected missing-credentials error")
	}

	// But the Method must still be captured so the middleware can log
	// the "none" bucket for telemetry.
	raw, ok := ctx.Value(authContextKey{}).(Auth)
	if !ok {
		t.Fatalf("expected Auth struct in context")
	}

	if raw.Method != AuthMethodNone {
		t.Fatalf("expected method %q, got %q", AuthMethodNone, raw.Method)
	}
}

func buildTestRequest(t *testing.T, header, value string) *http.Request {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/mcp", nil)
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}

	req.Header.Set(header, value)

	return req
}

func TestAuthCheckSendsBearerAPIKeyAsKeyAndRemembersIt(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	publicAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v3/me" || r.Header.Get("Authorization") != "Key user-api-key" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(publicAPI.Close)

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:    "https://app.test",
		ResourceURL:  "https://mcp.test/mcp",
		PublicAPIURL: publicAPI.URL,
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	first := httptest.NewRecorder()
	gate.ServeHTTP(first, buildTestRequest(t, "Authorization", "Bearer user-api-key"))
	second := httptest.NewRecorder()
	gate.ServeHTTP(second, buildTestRequest(t, "Authorization", "Bearer user-api-key"))

	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("expected 200 twice, got %d and %d", first.Code, second.Code)
	}

	if calls.Load() != 1 {
		t.Fatalf("expected one call to /v3/me, got %d", calls.Load())
	}
}

func TestAuthCheckAcceptsKeyAuthorization(t *testing.T) {
	t.Parallel()

	oauth, _ := newTestOAuth(t, "user-api-key")

	var seen Auth
	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen, _ = AuthFromContext(InjectAuthContext(r.Context(), r))
	}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Key user-api-key"))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	if seen.APIKey != "user-api-key" || seen.Authorization != "Key user-api-key" {
		t.Fatalf("unexpected credential in the handler: %+v", seen)
	}
}

func TestAuthCheckAcceptsAPIKeyHeader(t *testing.T) {
	t.Parallel()

	oauth, _ := newTestOAuth(t, "user-api-key")

	var seen Auth
	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen, _ = AuthFromContext(InjectAuthContext(r.Context(), r))
	}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "X-ESCAPE-API-KEY", "user-api-key"))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	if seen.APIKey != "user-api-key" || seen.Authorization != "" {
		t.Fatalf("unexpected credential in the handler: %+v", seen)
	}
}

func TestAuthCheckAnswers401ForAPIKeyWhenPublicAPIIsDown(t *testing.T) {
	t.Parallel()

	oauth, publicAPI := newTestOAuth(t, "user-api-key")
	publicAPI.Close()

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer user-api-key"))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestAuthCheckIsSkippedWithoutOAuth(t *testing.T) {
	t.Parallel()

	var seen Auth
	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen, _ = AuthFromContext(InjectAuthContext(r.Context(), r))
	}), nil)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer user-api-key"))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	if seen.APIKey != "user-api-key" {
		t.Fatalf("expected the handler to see the api key, got %+v", seen)
	}
}

func TestRequestLogNamesBearerAPIKey(t *testing.T) {
	logs := captureLogs(t)

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), nil)
	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "Authorization", "Bearer user-api-key"))

	if !strings.Contains(logs.String(), "msg=mcp.request auth_method=bearer\n") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
}

func TestRequestLogNamesKeyAuthorization(t *testing.T) {
	logs := captureLogs(t)

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), nil)
	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "Authorization", "Key user-api-key"))

	if !strings.Contains(logs.String(), "msg=mcp.request auth_method=key\n") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
}

func TestRequestLogNamesAPIKeyHeader(t *testing.T) {
	logs := captureLogs(t)

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), nil)
	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "X-ESCAPE-API-KEY", "user-api-key"))

	if !strings.Contains(logs.String(), "msg=mcp.request auth_method=x-escape-api-key\n") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
}

func TestMCPTokenIsExchangedOnEveryRequest(t *testing.T) {
	t.Parallel()

	var exchanges atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"session_token":"session.number.%d","expires_in":3600}`, exchanges.Add(1))
	}))
	t.Cleanup(api.Close)

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	var seen Auth
	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen, _ = AuthFromContext(InjectAuthContext(r.Context(), r))
	}), oauth)

	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))
	first := seen
	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	if first != (Auth{Authorization: "Bearer session.number.1", Method: AuthMethodMCPToken}) {
		t.Fatalf("unexpected credential of the first request: %+v", first)
	}

	if seen != (Auth{Authorization: "Bearer session.number.2", Method: AuthMethodMCPToken}) {
		t.Fatalf("unexpected credential of the second request: %+v", seen)
	}
}

func TestExchangeSendsTheTokenWithTheSharedSecret(t *testing.T) {
	t.Parallel()

	received := make(chan map[string]string, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input map[string]string
		_ = json.NewDecoder(r.Body).Decode(&input)
		input["called"] = r.Method + " " + r.URL.Path
		input["secret"] = r.Header.Get("x-mcp-access-token")
		received <- input
		_, _ = w.Write([]byte(`{"session_token":"a.b.c","expires_in":3600}`))
	}))
	t.Cleanup(api.Close)

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	want := map[string]string{
		"called":       "POST /internal/mcp/exchange",
		"secret":       "shared-secret",
		"access_token": "esc_mcp_1",
	}
	close(received)

	if got := <-received; !maps.Equal(got, want) {
		t.Fatalf("the API received %v, want %v", got, want)
	}
}

func TestRefusedMCPTokenIs401WithDiscovery(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
	}))
	t.Cleanup(api.Close)

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the handler ran for a refused token")
	}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	assertCounted(t, `mcp_auth_failures_total{`, `reason="invalid_mcp_token"}`)

	if !strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) ||
		!strings.Contains(rec.Header().Get("WWW-Authenticate"), `resource_metadata="https://mcp.test/.well-known/oauth-protected-resource"`) {
		t.Fatalf("unexpected WWW-Authenticate: %q", rec.Header().Get("WWW-Authenticate"))
	}
}

func TestMCPTokenWhenTheAPIIsUnreachableIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.NotFoundHandler())
	api.Close()

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")

	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("a 503 must not ask the client to connect again: %q", rec.Header().Get("WWW-Authenticate"))
	}
}

func TestMCPTokenWhenTheAPIIsTooSlowIs503(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(api.Close)
	t.Cleanup(func() { close(release) })

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	oauth.tokens.client.Timeout = 50 * time.Millisecond

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")

	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("a 503 must not ask the client to connect again: %q", rec.Header().Get("WWW-Authenticate"))
	}
}

func TestMCPTokenWhenTheAPIFailsIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"server_error"}`))
	}))
	t.Cleanup(api.Close)

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")

	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("a 503 must not ask the client to connect again: %q", rec.Header().Get("WWW-Authenticate"))
	}
}

func TestMCPTokenWithTheWrongSecretIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(api.Close)

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")

	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("a 503 must not ask the client to connect again: %q", rec.Header().Get("WWW-Authenticate"))
	}
}

func TestMCPTokenWithoutAPISettingsIs503(t *testing.T) {
	t.Parallel()

	oauth, _ := newTestOAuth(t, "user-api-key")

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")

	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("a 503 must not ask the client to connect again: %q", rec.Header().Get("WWW-Authenticate"))
	}
}

func TestSessionTokenIsCheckedOnceAndPassedOn(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v3/me" || r.Header.Get("Authorization") != "Bearer header.payload.signature" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(api.Close)

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:    "https://app.test",
		ResourceURL:  "https://mcp.test/mcp",
		PublicAPIURL: api.URL,
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	var seen Auth
	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen, _ = AuthFromContext(InjectAuthContext(r.Context(), r))
	}), oauth)

	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "Authorization", "Bearer header.payload.signature"))
	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "Authorization", "Bearer header.payload.signature"))

	if seen != (Auth{Authorization: "Bearer header.payload.signature", Method: AuthMethodSessionToken}) {
		t.Fatalf("unexpected credential in the handler: %+v", seen)
	}

	if calls.Load() != 1 {
		t.Fatalf("expected one call to /v3/me, got %d", calls.Load())
	}
}

func TestRefusedSessionTokenIs401WithDiscovery(t *testing.T) {
	t.Parallel()

	oauth, _ := newTestOAuth(t, "user-api-key")

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, buildTestRequest(t, "Authorization", "Bearer header.payload.signature"))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	assertCounted(t, `mcp_auth_failures_total{`, `reason="invalid_session_token"}`)

	if !strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("unexpected WWW-Authenticate: %q", rec.Header().Get("WWW-Authenticate"))
	}
}

func TestExchangeAbandonedByTheClientIsNotAFailureOfTheAPI(t *testing.T) {
	logs := captureLogs(t)
	api := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(api.Close)

	oauth, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	ctx, hangUp := context.WithCancel(t.Context())
	hangUp()

	if _, err := oauth.tokens.Exchange(ctx, "esc_mcp_1"); !errors.Is(err, errTokenAPIUnavailable) {
		t.Fatalf("expected errTokenAPIUnavailable, got %v", err)
	}

	if logs.String() != "" {
		t.Fatalf("expected no log, got: %s", logs.String())
	}
}

func TestRequestLogNamesMCPToken(t *testing.T) {
	logs := captureLogs(t)
	oauth, _ := newTestOAuth(t, "user-api-key")

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "Authorization", "Bearer esc_mcp_1"))

	if !strings.Contains(logs.String(), "msg=mcp.request auth_method=mcp-token\n") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
}

func TestRequestLogNamesSessionToken(t *testing.T) {
	logs := captureLogs(t)
	oauth, _ := newTestOAuth(t, "user-api-key")

	gate := wrapWithAuthMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), oauth)

	gate.ServeHTTP(httptest.NewRecorder(), buildTestRequest(t, "Authorization", "Bearer header.payload.signature"))

	if !strings.Contains(logs.String(), "msg=mcp.request auth_method=session-token\n") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
}

// logBuffer collects log lines written from several goroutines.
type logBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *logBuffer) Write(line []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.text.Write(line) //nolint:wrapcheck // never fails
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.text.String()
}

// captureLogs redirects the default logger for the length of a test, so a test
// that calls it cannot be parallel.
func captureLogs(t *testing.T) *logBuffer {
	t.Helper()

	logs := &logBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return logs
}
