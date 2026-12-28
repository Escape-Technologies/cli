package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Escape-Technologies/cli/pkg/metrics"
)

// newTestOAuth builds a handlers instance with an ephemeral key and an
// upstream API that accepts a single fixed api key. Used across tests.
func newTestOAuth(t *testing.T, apiKey string) (*oauthHandlers, *httptest.Server) {
	t.Helper()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != upstreamValidationPath {
			http.NotFound(w, r)
			return
		}

		if r.Header.Get("Authorization") == "Key "+apiKey {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"user"}`))

			return
		}

		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:    "https://app.test",
		ResourceURL:  "https://mcp.test/mcp",
		PublicAPIURL: upstream.URL,
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	return h, upstream
}

func pkcePair(t *testing.T) (verifier, challenge string) {
	t.Helper()
	verifier = "test-verifier-with-enough-entropy-to-be-long-enough-for-s256"
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])

	return
}

func mintJWE(t *testing.T, h *oauthHandlers, mutate func(*oauthCodePayload)) string {
	t.Helper()
	_, challenge := pkcePair(t)
	payload := oauthCodePayload{
		APIKey:              "test-api-key",
		CodeChallenge:       challenge,
		CodeChallengeMethod: oauthCodeChallengeAlg,
		ClientID:            oauthClientID,
		RedirectURI:         "https://claude.ai/cb",
		Exp:                 time.Now().Add(1 * time.Minute).Unix(),
		Iat:                 time.Now().Unix(),
		JTI:                 fmt.Sprintf("jti-%d", time.Now().UnixNano()),
	}
	if mutate != nil {
		mutate(&payload)
	}

	jwe, err := h.EncryptCodeForTest(payload)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	return jwe
}

func TestPRMHasOriginRootPath(t *testing.T) {
	t.Parallel()
	h, _ := newTestOAuth(t, "test-api-key")

	// The PRM discovery URL advertised in WWW-Authenticate must live
	// at the origin root, not under the /mcp resource path. See review
	// comment: deriving from ResourceURL produced /mcp/.well-known/...
	// which is the wrong host-level URL.
	if h.prmURL != "https://mcp.test/.well-known/oauth-protected-resource" {
		t.Fatalf("unexpected prmURL: %q", h.prmURL)
	}
}

func TestPRMResponse(t *testing.T) {
	t.Parallel()
	h, _ := newTestOAuth(t, "test-api-key")
	rec := httptest.NewRecorder()
	h.ServePRM(
		rec,
		httptest.NewRequestWithContext(
			context.Background(),
			http.MethodGet,
			"/.well-known/oauth-protected-resource",
			nil,
		),
	)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("unexpected content-type: %q", ct)
	}

	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if doc["resource"] != "https://mcp.test/mcp" {
		t.Fatalf("unexpected resource: %v", doc["resource"])
	}

	if servers, ok := doc["authorization_servers"].([]any); !ok || len(servers) != 1 || servers[0] != "https://app.test" {
		t.Fatalf("unexpected authorization_servers: %v", doc["authorization_servers"])
	}
}

func TestJWKSShape(t *testing.T) {
	t.Parallel()
	h, _ := newTestOAuth(t, "test-api-key")
	rec := httptest.NewRecorder()
	h.ServeJWKS(
		rec,
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/oauth/mcp/jwks", nil),
	)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var doc struct {
		Keys []struct {
			Kty string `json:"kty"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(doc.Keys) != 1 {
		t.Fatalf("expected 1 key, got %d", len(doc.Keys))
	}

	k := doc.Keys[0]
	if k.Kty != "RSA" || k.Use != "enc" || k.Alg != "RSA-OAEP-256" || k.Kid == "" || k.N == "" || k.E == "" {
		t.Fatalf("unexpected jwk: %+v", k)
	}
}

func TestUnauthorizedResponse(t *testing.T) {
	t.Parallel()
	h, _ := newTestOAuth(t, "test-api-key")
	rec := httptest.NewRecorder()
	h.WriteUnauthorized(rec, "invalid_token", "missing credentials")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing Cache-Control: %q", rec.Header().Get("Cache-Control"))
	}

	wwwAuth := rec.Header().Get("WWW-Authenticate")
	if !strings.Contains(wwwAuth, `realm="mcp"`) {
		t.Fatalf("WWW-Authenticate missing realm: %q", wwwAuth)
	}

	if !strings.Contains(wwwAuth, `resource_metadata="https://mcp.test/.well-known/oauth-protected-resource"`) {
		t.Fatalf("WWW-Authenticate missing PRM URL: %q", wwwAuth)
	}

	if !strings.Contains(wwwAuth, `error="invalid_token"`) {
		t.Fatalf("WWW-Authenticate missing error param: %q", wwwAuth)
	}
}

type tokenTestCase struct {
	name         string
	form         url.Values
	expectStatus int
	expectError  string
}

func TestServeToken(t *testing.T) {
	t.Parallel()

	h, _ := newTestOAuth(t, "test-api-key")
	verifier, challenge := pkcePair(t)

	validForm := func() url.Values {
		code := mintJWE(t, h, func(p *oauthCodePayload) { p.CodeChallenge = challenge })

		return url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"code_verifier": {verifier},
			"redirect_uri":  {"https://claude.ai/cb"},
			"client_id":     {oauthClientID},
		}
	}

	cases := []tokenTestCase{
		{
			name:         "unsupported grant_type",
			form:         url.Values{"grant_type": {"password"}, "code": {"x"}, "code_verifier": {"y"}, "redirect_uri": {"https://claude.ai/cb"}, "client_id": {oauthClientID}},
			expectStatus: http.StatusBadRequest,
			expectError:  "unsupported_grant_type",
		},
		{
			name:         "missing code_verifier",
			form:         url.Values{"grant_type": {"authorization_code"}, "code": {"x"}, "redirect_uri": {"https://claude.ai/cb"}, "client_id": {oauthClientID}},
			expectStatus: http.StatusBadRequest,
			expectError:  "invalid_request",
		},
		{
			name:         "malformed code",
			form:         url.Values{"grant_type": {"authorization_code"}, "code": {"not-a-jwe"}, "code_verifier": {verifier}, "redirect_uri": {"https://claude.ai/cb"}, "client_id": {oauthClientID}},
			expectStatus: http.StatusBadRequest,
			expectError:  "invalid_grant",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := newFormRequest(tc.form)
			rec := httptest.NewRecorder()
			h.ServeToken(rec, req)
			assertOAuthError(t, rec, tc.expectStatus, tc.expectError)
		})
	}

	// Happy path.
	t.Run("happy_path", func(t *testing.T) {
		t.Parallel()
		req := newFormRequest(validForm())
		rec := httptest.NewRecorder()
		h.ServeToken(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}

		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("missing Cache-Control")
		}

		if rec.Header().Get("Pragma") != "no-cache" {
			t.Fatalf("missing Pragma")
		}

		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}

		if body["access_token"] != "test-api-key" {
			t.Fatalf("unexpected access_token: %v", body["access_token"])
		}

		if body["token_type"] != "Bearer" {
			t.Fatalf("unexpected token_type: %v", body["token_type"])
		}

		// Regression: expires_in must be 1y (31,536,000) not 10y.
		if v, ok := body["expires_in"].(float64); !ok || int64(v) != 31536000 {
			t.Fatalf("unexpected expires_in: %v", body["expires_in"])
		}
	})

	t.Run("wrong_verifier", func(t *testing.T) {
		t.Parallel()
		form := validForm()
		form.Set("code_verifier", "wrong-verifier-wrong-verifier-wrong")
		rec := httptest.NewRecorder()
		h.ServeToken(rec, newFormRequest(form))
		assertOAuthError(t, rec, http.StatusBadRequest, "invalid_grant")
	})

	t.Run("expired_code", func(t *testing.T) {
		t.Parallel()
		verifierLocal, challengeLocal := pkcePair(t)
		code := mintJWE(t, h, func(p *oauthCodePayload) {
			p.CodeChallenge = challengeLocal
			p.Exp = time.Now().Add(-1 * time.Minute).Unix()
		})
		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"code_verifier": {verifierLocal},
			"redirect_uri":  {"https://claude.ai/cb"},
			"client_id":     {oauthClientID},
		}
		rec := httptest.NewRecorder()
		h.ServeToken(rec, newFormRequest(form))
		assertOAuthError(t, rec, http.StatusBadRequest, "invalid_grant")
	})

	t.Run("replay_rejected", func(t *testing.T) {
		t.Parallel()
		form := validForm()
		// First redemption succeeds.
		rec1 := httptest.NewRecorder()
		h.ServeToken(rec1, newFormRequest(form))
		if rec1.Code != http.StatusOK {
			t.Fatalf("first redemption failed: %d %s", rec1.Code, rec1.Body.String())
		}

		// Second must fail with invalid_grant.
		rec2 := httptest.NewRecorder()
		h.ServeToken(rec2, newFormRequest(form))
		assertOAuthError(t, rec2, http.StatusBadRequest, "invalid_grant")
	})

	t.Run("wrong_redirect_uri_form", func(t *testing.T) {
		t.Parallel()
		form := validForm()
		form.Set("redirect_uri", "https://claude.ai/other")
		rec := httptest.NewRecorder()
		h.ServeToken(rec, newFormRequest(form))
		assertOAuthError(t, rec, http.StatusBadRequest, "invalid_grant")
	})

	t.Run("unsafe_redirect_uri_defense_in_depth", func(t *testing.T) {
		t.Parallel()
		verifierLocal, challengeLocal := pkcePair(t)
		// Mint a code whose payload redirect_uri is a shape we never accept,
		// simulating a compromised authorize step. Arbitrary hosts are fine
		// now, so the vector to keep out is the script-bearing scheme.
		const unsafeRedirect = "javascript:alert(1)"
		code := mintJWE(t, h, func(p *oauthCodePayload) {
			p.CodeChallenge = challengeLocal
			p.RedirectURI = unsafeRedirect
		})
		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"code_verifier": {verifierLocal},
			"redirect_uri":  {unsafeRedirect},
			"client_id":     {oauthClientID},
		}
		rec := httptest.NewRecorder()
		h.ServeToken(rec, newFormRequest(form))
		assertOAuthError(t, rec, http.StatusBadRequest, "invalid_grant")
	})

	t.Run("wrong_client_id", func(t *testing.T) {
		t.Parallel()
		form := validForm()
		form.Set("client_id", "someone-else")
		rec := httptest.NewRecorder()
		h.ServeToken(rec, newFormRequest(form))
		assertOAuthError(t, rec, http.StatusBadRequest, "invalid_client")
	})

	t.Run("code_of_another_client", func(t *testing.T) {
		t.Parallel()
		form := validForm()
		form.Set("code", mintJWE(t, h, func(p *oauthCodePayload) { p.ClientID = "someone-else" }))
		rec := httptest.NewRecorder()
		h.ServeToken(rec, newFormRequest(form))
		assertOAuthError(t, rec, http.StatusBadRequest, "invalid_grant")
	})

	t.Run("missing_client_id", func(t *testing.T) {
		t.Parallel()
		form := validForm()
		form.Del("client_id")
		rec := httptest.NewRecorder()
		h.ServeToken(rec, newFormRequest(form))
		assertOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
	})

	t.Run("plain_challenge_rejected", func(t *testing.T) {
		t.Parallel()
		verifierLocal := "some-verifier"
		code := mintJWE(t, h, func(p *oauthCodePayload) {
			p.CodeChallenge = verifierLocal // plain = verifier
			p.CodeChallengeMethod = "plain"
		})
		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"code_verifier": {verifierLocal},
			"redirect_uri":  {"https://claude.ai/cb"},
			"client_id":     {oauthClientID},
		}
		rec := httptest.NewRecorder()
		h.ServeToken(rec, newFormRequest(form))
		assertOAuthError(t, rec, http.StatusBadRequest, "invalid_grant")
	})
}

func TestSignedCodeGoesToTheAPIWithItsInputs(t *testing.T) {
	t.Parallel()

	received := make(chan map[string]string, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input map[string]string
		_ = json.NewDecoder(r.Body).Decode(&input)
		input["called"] = r.Method + " " + r.URL.Path
		received <- input
		_, _ = w.Write([]byte(`{"access_token":"esc_mcp_1"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	want := map[string]string{
		"called":        "POST /internal/mcp/redeem",
		"code":          "signed.by.api",
		"code_verifier": "the-verifier",
		"client_id":     "escape-mcp-public",
		"redirect_uri":  "https://claude.ai/cb",
	}
	close(received)

	if got := <-received; !maps.Equal(got, want) {
		t.Fatalf("the API received %v, want %v", got, want)
	}
}

func TestRedeemAnswerIsPassedOnUnchanged(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"esc_mcp_1","refresh_token":"esc_mcpr_1","token_type":"Bearer","expires_in":3600,"scope":"mcp"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	if rec.Body.String() != `{"access_token":"esc_mcp_1","refresh_token":"esc_mcpr_1","token_type":"Bearer","expires_in":3600,"scope":"mcp"}` {
		t.Fatalf("the answer changed: %s", rec.Body.String())
	}

	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected headers: %v", rec.Header())
	}
}

func TestRefreshGoesToTheAPIAndReturnsTheNewPair(t *testing.T) {
	t.Parallel()

	received := make(chan map[string]string, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input map[string]string
		_ = json.NewDecoder(r.Body).Decode(&input)
		input["called"] = r.Method + " " + r.URL.Path
		received <- input
		_, _ = w.Write([]byte(`{"access_token":"esc_mcp_2","refresh_token":"esc_mcpr_2","token_type":"Bearer","expires_in":3600,"scope":"mcp"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	if rec.Body.String() != `{"access_token":"esc_mcp_2","refresh_token":"esc_mcpr_2","token_type":"Bearer","expires_in":3600,"scope":"mcp"}` {
		t.Fatalf("the answer changed: %s", rec.Body.String())
	}

	want := map[string]string{"called": "POST /internal/mcp/refresh", "refresh_token": "esc_mcpr_1"}
	close(received)

	if got := <-received; !maps.Equal(got, want) {
		t.Fatalf("the API received %v, want %v", got, want)
	}
}

func TestEncryptedCodeIsRedeemedWithoutTheAPI(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to the API: %s", r.URL.Path)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {mintJWE(t, h, nil)},
		"code_verifier": {"test-verifier-with-enough-entropy-to-be-long-enough-for-s256"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"access_token":"test-api-key"`) {
		t.Fatalf("expected the api key, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRedeemInvalidGrantIsPassedOn(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"said by the API"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusBadRequest, "invalid_grant")

	if !strings.Contains(rec.Body.String(), "said by the API") {
		t.Fatalf("the answer changed: %s", rec.Body.String())
	}
}

func TestRedeemInvalidClientIsPassedOn(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"said by the API"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusBadRequest, "invalid_client")

	if !strings.Contains(rec.Body.String(), "said by the API") {
		t.Fatalf("the answer changed: %s", rec.Body.String())
	}
}

func TestRefreshInvalidGrantIsPassedOn(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"said by the API"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusBadRequest, "invalid_grant")

	if !strings.Contains(rec.Body.String(), "said by the API") {
		t.Fatalf("the answer changed: %s", rec.Body.String())
	}
}

func TestUnknownClientWithSignedCodeIsInvalidClient(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to the API: %s", r.URL.Path)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"someone-else"},
	}))

	assertOAuthError(t, rec, http.StatusBadRequest, "invalid_client")
}

func TestUnknownClientWithRefreshIsInvalidClient(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to the API: %s", r.URL.Path)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"someone-else"},
	}))

	assertOAuthError(t, rec, http.StatusBadRequest, "invalid_client")
}

func TestUnknownClientIsAnsweredBeforeTheCodeIsLookedAt(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to the API: %s", r.URL.Path)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type": {"authorization_code"},
		"client_id":  {"someone-else"},
	}))

	assertOAuthError(t, rec, http.StatusBadRequest, "invalid_client")
}

func TestRefreshWithoutClientIDIsInvalidRequest(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to the API: %s", r.URL.Path)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
	}))

	assertOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
}

func TestRefreshWithoutRefreshTokenIsInvalidRequest(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to the API: %s", r.URL.Path)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type": {"refresh_token"},
		"client_id":  {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
}

func TestRedeemCarriesTheSharedSecret(t *testing.T) {
	t.Parallel()

	received := make(chan string, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("x-mcp-access-token")
		_, _ = w.Write([]byte(`{"access_token":"esc_mcp_1"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	h.ServeToken(httptest.NewRecorder(), newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	close(received)

	if got := <-received; got != "shared-secret" {
		t.Fatalf("unexpected secret header: %q", got)
	}
}

func TestRefreshCarriesTheSharedSecret(t *testing.T) {
	t.Parallel()

	received := make(chan string, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("x-mcp-access-token")
		_, _ = w.Write([]byte(`{"access_token":"esc_mcp_1"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	h.ServeToken(httptest.NewRecorder(), newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	close(received)

	if got := <-received; got != "shared-secret" {
		t.Fatalf("unexpected secret header: %q", got)
	}
}

func TestRedeemWhenTheAPIIsUnreachableIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.NotFoundHandler())
	api.Close()

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
	assertCounted(t, `mcp_token_api_failures_total{`, `route="redeem",reason="unreachable"}`)
}

func TestRedeemWhenTheAPIIsTooSlowIs503(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(api.Close)
	t.Cleanup(func() { close(release) })

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	if h.tokens.client.Timeout != 5*time.Second {
		t.Fatalf("expected a limit of 5 seconds, got %s", h.tokens.client.Timeout)
	}

	h.tokens.client.Timeout = 50 * time.Millisecond

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
}

func TestRedeemWhenTheAPIFailsIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"server_error"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
	assertCounted(t, `mcp_token_api_failures_total{`, `route="redeem",reason="server_error"}`)
}

func TestRedeemWithTheWrongSecretIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
	assertCounted(t, `mcp_token_api_failures_total{`, `route="redeem",reason="wrong_secret"}`)
}

func TestRefreshWhenTheAPIIsUnreachableIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.NotFoundHandler())
	api.Close()

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
}

func TestRefreshWhenTheAPIIsTooSlowIs503(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(api.Close)
	t.Cleanup(func() { close(release) })

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	if h.tokens.client.Timeout != 5*time.Second {
		t.Fatalf("expected a limit of 5 seconds, got %s", h.tokens.client.Timeout)
	}

	h.tokens.client.Timeout = 50 * time.Millisecond

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
}

func TestRefreshWhenTheAPIFailsIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"server_error"}`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
}

func TestRefreshWithTheWrongSecretIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
}

func TestRedeemAnswerWithoutTokenIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html>not the API</html>`))
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
}

func TestTokenAPIRedirectIsNotFollowed(t *testing.T) {
	t.Parallel()

	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("the secret %q left for another host", r.Header.Get("x-mcp-access-token"))
	}))
	t.Cleanup(elsewhere.Close)

	api := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
}

func TestSignedCodeWithoutAPISettingsIs503(t *testing.T) {
	t.Parallel()

	h, _ := newTestOAuth(t, "test-api-key")

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"signed.by.api"},
		"code_verifier": {"the-verifier"},
		"redirect_uri":  {"https://claude.ai/cb"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
	assertCounted(t, `mcp_token_api_failures_total{`, `route="redeem",reason="not_configured"}`)
}

func TestRefreshWithoutAPISettingsIs503(t *testing.T) {
	t.Parallel()

	h, _ := newTestOAuth(t, "test-api-key")

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
}

func TestRefreshWithAnUnexpectedAnswerIs503(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(api.Close)

	h, err := newOAuthHandlers(oauthConfig{
		IssuerURL:   "https://app.test",
		ResourceURL: "https://mcp.test/mcp",
		APIURL:      api.URL,
		APISecret:   "shared-secret",
	})
	if err != nil {
		t.Fatalf("build handlers: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeToken(rec, newFormRequest(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {"esc_mcpr_1"},
		"client_id":     {"escape-mcp-public"},
	}))

	assertOAuthError(t, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
	assertCounted(t, `mcp_token_api_failures_total{`, `route="refresh",reason="unexpected_answer"}`)
}

// Kept in sync with services/api/src/lib/oauth/redirect.test.ts and
// services/frontend/src/routes/oauth/mcp/_lib/redirect.test.ts. When adding a
// case, mirror it in all three test suites.
func TestAllowRedirect(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw  string
		want bool
	}{
		// Accepted.
		{"https://claude.ai/cb", true},
		{"https://foo.anthropic.com/cb", true},
		// The customer case this policy was opened up for: an MCP gateway on
		// a host we cannot enumerate ahead of time.
		{"https://connect.aigateway.cequence.ai/oauth/callback", true},
		{"https://auth.aigateway.cequence.ai/v1/outbound/oauth/callback", true},
		{"https://mcp.customer.internal.example/cb", true},
		{"https://proxy.example:8443/cb", true},
		{"https://proxy.example/cb?tenant=acme", true},
		{"http://localhost:12345/cb", true},
		{"http://127.0.0.1:8080/cb", true},
		// IPv6 loopback — URL parsers may or may not keep brackets on
		// Hostname(); both forms must match so MCP clients binding to
		// [::1] don't get rejected at the loopback gate.
		{"http://[::1]:8080/cb", true},
		// Loopback only exempts cleartext, it does not forbid HTTPS.
		{"https://localhost:12345/cb", true},
		// Private-use URI schemes for native clients, RFC 8252 §7.1.
		{"cursor://anysphere.cursor-mcp/oauth/callback", true},
		{"com.example.app:/oauth2redirect", true},
		{"vscode://escape.escape/did-authenticate", true},

		// Rejected — the consent page navigates to the redirect URI, so a
		// script-bearing scheme would be XSS on the app origin.
		{"javascript:alert(1)", false},
		{"javascript://x/%0aalert(1)", false},
		{"data:text/html,x", false},
		{"file:///etc/passwd", false},
		{"blob:https://app.escape.tech/uuid", false},
		{"view-source:https://app.escape.tech", false},

		// Rejected — OAuth 2.1 forbids cleartext outside loopback.
		{"http://claude.ai/cb", false},
		{"http://192.168.1.10:3000/cb", false},

		// Rejected — userinfo spoofs the host shown at consent, and RFC 6749
		// §3.1.2 forbids a fragment on the redirect endpoint.
		{"https://claude.ai@evil.example/cb", false},
		{"https://claude.ai/cb#fragment", false},

		// Rejected — no destination to redirect to. net/url parses "not a url"
		// as a relative path, so it falls through to the private-use branch and
		// is rejected there for having neither a host nor an absolute path.
		{"https://", false},
		{"weird:opaque-payload", false},
		{"not a url", false},
		{"", false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			if got := allowRedirect(tc.raw); got != tc.want {
				t.Fatalf("allowRedirect(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func newFormRequest(form url.Values) *http.Request {
	req := httptest.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"/oauth/mcp/token",
		strings.NewReader(form.Encode()),
	)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	return req
}

// assertCounted checks that a counter has a series with these labels.
func assertCounted(t *testing.T, name, labels string) {
	t.Helper()

	var rendered bytes.Buffer
	metrics.WriteText(&rendered)
	for line := range strings.Lines(rendered.String()) {
		if strings.HasPrefix(line, name) && strings.Contains(line, labels) {
			return
		}
	}

	t.Fatalf("no series %s with %s in:\n%s", name, labels, rendered.String())
}

func assertOAuthError(t *testing.T, rec *httptest.ResponseRecorder, status int, expectError string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("expected status %d, got %d body=%s", status, rec.Code, rec.Body.String())
	}

	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing Cache-Control on error response")
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if body["error"] != expectError {
		t.Fatalf("expected error %q, got %q", expectError, body["error"])
	}
}

// Drain response body, used in some tests to silence linter.
func drainBody(body io.ReadCloser) { _, _ = io.Copy(io.Discard, body); _ = body.Close() }

var _ = drainBody
