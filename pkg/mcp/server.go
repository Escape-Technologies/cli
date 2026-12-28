package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Escape-Technologies/cli/pkg/metrics"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const (
	shutdownTimeout    = 10 * time.Second
	healthCheckPortEnv = "HEALTH_CHECK_PORT"
)

// ServerOptions configures the embedded HTTP-based MCP server.
type ServerOptions struct {
	Version      string
	Port         int
	PublicAPIURL string
	Tools        []ToolSpec
	// IntentMode controls the tools/list interceptor. When empty the server
	// defaults to IntentModeCompactOnly, which serves compact stubs but never
	// calls a classifier. Set to IntentModeOn to enable classifier-driven
	// expansion (requires MCP_CLASSIFIER_* env vars). IntentModeOff disables
	// the middleware entirely.
	IntentMode IntentMode
	// Classifier is an optional ranker used when IntentMode == IntentModeOn.
	// If nil while IntentModeOn, the server behaves as IntentModeCompactOnly.
	Classifier Classifier

	// OAuth options. When IssuerURL and ResourceURL are both empty the
	// server skips OAuth wiring and keeps the legacy X-ESCAPE-API-KEY
	// behavior (useful for locally-run CLI MCP). In prod, both are set.
	IssuerURL           string
	ResourceURL         string
	OAuthPrivateKeyPath string
	// OAuthAPIURL and OAuthAPISecret give access to the API that makes and
	// checks MCP tokens. Without both, MCP tokens and the codes signed by the
	// API are answered 503; with only one of them Serve returns an error.
	// Ignored when OAuth is off.
	OAuthAPIURL    string
	OAuthAPISecret string
}

// Server is the embedded MCP server that exposes CLI commands over HTTP.
type Server struct {
	options ServerOptions
}

// NewServer builds a non-started embedded MCP server from the supplied options.
func NewServer(options ServerOptions) *Server {
	return &Server{options: options}
}

// Serve starts the embedded MCP server and blocks until the supplied context
// is cancelled. The shutdown path uses a detached context to give in-flight
// handlers a bounded drain window.
func (s *Server) Serve(ctx context.Context) error {
	// Pushes to VictoriaMetrics only when VICTORIA_METRICS_PUSH_URL is set;
	// otherwise the exporter stays pull-only on the health port.
	metrics.Start(ctx)

	rootServer, err := s.protocolServer()
	if err != nil {
		return err
	}

	mcpHandler := mcpserver.NewStreamableHTTPServer(
		rootServer,
		mcpserver.WithStateLess(true),
		mcpserver.WithDisableStreaming(true),
		mcpserver.WithMaxRequestBodyBytes(maxRequestBodyBytes),
		mcpserver.WithHTTPContextFunc(func(ctx context.Context, req *http.Request) context.Context {
			return InjectAuthContext(ctx, req)
		}),
	)

	healthHandler := func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok"))
	}

	mcpMode := s.options.IntentMode
	if mcpMode == "" {
		mcpMode = IntentModeCompactOnly
	}

	interceptedMCP := NewIntentMiddleware(mcpHandler, IntentOptions{
		Mode:       mcpMode,
		Classifier: s.options.Classifier,
		Specs:      s.options.Tools,
	})

	var oauth *oauthHandlers
	if s.options.IssuerURL != "" || s.options.ResourceURL != "" {
		handlers, err := newOAuthHandlers(oauthConfig{
			IssuerURL:           s.options.IssuerURL,
			ResourceURL:         s.options.ResourceURL,
			PublicAPIURL:        s.options.PublicAPIURL,
			OAuthPrivateKeyPath: s.options.OAuthPrivateKeyPath,
			APIURL:              s.options.OAuthAPIURL,
			APISecret:           s.options.OAuthAPISecret,
		})
		if err != nil {
			return fmt.Errorf("initialize oauth handlers: %w", err)
		}

		oauth = handlers
		if s.options.OAuthPrivateKeyPath == "" {
			slog.WarnContext(
				ctx,
				"oauth: using ephemeral RSA keypair (no --oauth-private-key); tokens minted before restart become unredeemable",
			)
		}

		if s.options.OAuthAPIURL == "" {
			slog.WarnContext(ctx, "oauth: MCP tokens are off (no --oauth-api-url and no API_MCP_ACCESS_TOKEN)")
		}
	}

	mainMux := http.NewServeMux()
	// wrapWithCORS wraps the /mcp handler. Claude Desktop and Cowork (and
	// any future browser-based MCP client) send an OPTIONS preflight before
	// the actual POST. Without CORS headers the browser silently drops the
	// request and reports "Couldn't reach the MCP server". Any origin is
	// reflected because MCP clients run from origins we cannot enumerate;
	// the pre-flight does not require credentials, so
	// `Access-Control-Allow-Credentials` is intentionally omitted here.
	// CORS must wrap auth: OPTIONS preflights carry no credentials and
	// must receive CORS headers (status 204) without triggering a 401.
	// Metrics wrap auth so 401s rejected at the gate are counted as auth
	// failures; PostHog also wraps auth so those 401s stay captured. Metrics
	// sit outside PostHog so the push loop never waits on telemetry.
	// Capture always reports. Hosted pods set ESCAPE_CLI_POSTHOG_DEPLOYMENT
	// to staging or prod; unset maps to the local PostHog label.
	mainMux.Handle("/mcp", wrapWithCORS(wrapWithPosthog(ctx, wrapWithMetrics(wrapWithAuthMiddleware(interceptedMCP, oauth)), s.options.PublicAPIURL)))
	mainMux.HandleFunc("/health", healthHandler)
	if oauth != nil {
		mainMux.Handle("/.well-known/oauth-protected-resource", wrapWithCORS(http.HandlerFunc(oauth.ServePRM)))
		mainMux.Handle("/oauth/mcp/jwks", wrapWithCORS(http.HandlerFunc(oauth.ServeJWKS)))
		mainMux.HandleFunc("/oauth/mcp/token", oauth.ServeToken)
	}

	httpServer := &http.Server{
		Addr:              fmt.Sprintf(":%d", s.options.Port),
		Handler:           mainMux,
		ReadHeaderTimeout: 10 * time.Second, //nolint:mnd
	}

	var healthServer *http.Server
	healthPort := parseHealthCheckPort(s.options.Port)
	if healthPort != 0 {
		healthMux := http.NewServeMux()
		healthMux.HandleFunc("/health", healthHandler)
		// /metrics lives on the health port, which is cluster-internal only:
		// the main port is publicly exposed and must not leak metric labels.
		healthMux.Handle("/metrics", metrics.Handler())
		healthServer = &http.Server{
			Addr:              fmt.Sprintf(":%d", healthPort),
			Handler:           healthMux,
			ReadHeaderTimeout: 10 * time.Second, //nolint:mnd
		}
	}

	go func() {
		<-ctx.Done()
		// Detach from the just-cancelled parent context; graceful shutdown
		// needs its own bounded window to drain in-flight tool executions.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		_ = mcpHandler.Shutdown(shutdownCtx)
		_ = httpServer.Shutdown(shutdownCtx)
		if healthServer != nil {
			_ = healthServer.Shutdown(shutdownCtx)
		}
	}()
	if healthServer != nil {
		errCh := make(chan error, 1)
		go func() {
			err := healthServer.ListenAndServe()
			if errors.Is(err, http.ErrServerClosed) {
				errCh <- nil
				return
			}

			errCh <- fmt.Errorf("health http server: %w", err)
		}()
		defer func() {
			if err := <-errCh; err != nil {
				// Health server failure shouldn't mask main server error; best-effort log via stderr.
				fmt.Fprintln(os.Stderr, err.Error())
			}
		}()
	}

	err = httpServer.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}

	return fmt.Errorf("mcp http server: %w", err)
}

// protocolServer builds the MCP protocol server: instructions, prompts, and
// tools. Serve wraps it in HTTP. Tests drive initialize and prompts/get
// through this server so they exercise the same registration Serve uses.
func (s *Server) protocolServer() (*mcpserver.MCPServer, error) {
	rootServer := mcpserver.NewMCPServer(
		"Escape.tech-API-MCP",
		s.options.Version,
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithInstructions(ServerInstructions),
	)
	RegisterBuiltinTools(rootServer, s.options.Tools)
	if err := RegisterKnowledgeTools(rootServer, KnowledgeOptions{}); err != nil {
		return nil, fmt.Errorf("register knowledge tools: %w", err)
	}

	if err := RegisterPublicAPITools(rootServer, PublicAPIOptions{
		PublicAPIURL: s.options.PublicAPIURL,
	}); err != nil {
		return nil, fmt.Errorf("register public api tools: %w", err)
	}

	RegisterCommandTools(rootServer, s.options.Tools, CommandExecutionOptions{
		PublicAPIURL: s.options.PublicAPIURL,
	})
	RegisterPrompts(rootServer)

	return rootServer, nil
}

// wrapWithAuthMiddleware wraps the MCP handler with:
//  1. auth_method telemetry (see auth.go AuthMethod).
//  2. a requireValidAuth gate when OAuth is enabled — absent creds AND
//     revoked/invalid creds both produce 401 + WWW-Authenticate so MCP
//     clients re-run discovery. An MCP token the API could not check gets a
//     503 instead: a 401 would make the client connect again for nothing.
//     When OAuth is disabled (locally-run CLI) only telemetry is added; the
//     downstream handler surfaces auth errors via its existing JSON-RPC path.
//
// The credentials it settles on travel in the context of next.
func wrapWithAuthMiddleware(next http.Handler, oauth *oauthHandlers) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		auth := authFromRequest(req)
		slog.InfoContext(ctx, "mcp.request", "auth_method", string(auth.Method))

		switch {
		case oauth == nil:
		case auth.Method == AuthMethodMCPToken:
			sessionToken, err := oauth.tokens.Exchange(ctx, credentialFromRequest(req))
			if errors.Is(err, errMCPTokenRefused) {
				recordAuthFailure("invalid_mcp_token")

				oauth.WriteUnauthorized(w, "invalid_token", "revoked, expired or invalid token")

				return
			}

			if err != nil {
				oauth.writeUnavailable(w)

				return
			}

			auth.Authorization = "Bearer " + sessionToken
			if report, ok := ctx.Value(authReportKey{}).(*Auth); ok {
				*report = auth
			}
		case auth.publicAPIAuthorization() == "":
			recordAuthFailure("missing_credentials")

			oauth.WriteUnauthorized(w, "invalid_token", "missing credentials")

			return
		case !oauth.validateCredential(ctx, auth.publicAPIAuthorization()):
			if auth.Method == AuthMethodSessionToken {
				recordAuthFailure("invalid_session_token")

				oauth.WriteUnauthorized(w, "invalid_token", "expired or invalid session token")

				return
			}

			recordAuthFailure("invalid_api_key")

			oauth.WriteUnauthorized(w, "invalid_token", "revoked or invalid api key")

			return
		}

		next.ServeHTTP(w, req.WithContext(context.WithValue(ctx, authContextKey{}, auth)))
	})
}

// wrapWithCORS adds the CORS headers required by browser-based MCP clients
// (Claude Desktop, Cowork) so OPTIONS preflights don't silently drop the
// request and produce "Couldn't reach the MCP server" errors. We reflect
// the origin from the request rather than a hardcoded list to avoid
// maintenance — the actual API-key auth gates the sensitive operations;
// CORS here only controls which origins the browser allows to read
// responses, not who can mint tokens.
func wrapWithCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		origin := req.Header.Get("Origin")
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, DELETE")
			w.Header().Set("Access-Control-Allow-Headers",
				"Authorization, Content-Type, Mcp-Session-Id, Accept")
			w.Header().Set("Vary", "Origin")
		}

		if req.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, req)
	})
}

// credentialFromRequest returns the credential as the client sent it: an API
// key, an MCP token or a session token. Same order as authFromRequest.
func credentialFromRequest(req *http.Request) string {
	if key := strings.TrimSpace(req.Header.Get("X-ESCAPE-API-KEY")); key != "" {
		return key
	}

	return credentialFromAuthorization(strings.TrimSpace(req.Header.Get("Authorization")))
}

func parseHealthCheckPort(mainPort int) int {
	raw := os.Getenv(healthCheckPortEnv)
	if raw == "" {
		return 0
	}

	port, err := strconv.Atoi(raw)
	if err != nil || port <= 0 || port > 65535 || port == mainPort { //nolint:mnd
		return 0
	}

	return port
}
