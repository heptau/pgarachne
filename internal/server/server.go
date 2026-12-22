package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/goccy/go-yaml"
	"github.com/heptau/pgarachne/internal/auth"
	"github.com/heptau/pgarachne/internal/config"
	"github.com/heptau/pgarachne/internal/database"
	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Server struct {
	Cfg     *config.Config
	sseHub  *sseHub
	jwtSign *auth.Signer
	// loginLimiter throttles attempts per (client IP, username) pair;
	// ipLoginLimiter throttles per client IP regardless of username, so an
	// attacker cannot get a fresh budget by rotating usernames.
	loginLimiter   *loginLimiter
	ipLoginLimiter *loginLimiter
	// passkeyLimiter is the budget for the unauthenticated passkey login routes.
	passkeyLimiter *loginLimiter
	// passkeys is nil unless WEBAUTHN_RP_ID is configured (see passkeyEnabled).
	passkeys *webauthn.WebAuthn
	// passkeyInitErr is a WebAuthn configuration error found by New; Run
	// returns it before listening so a bad setup never serves traffic.
	passkeyInitErr error
}

var (
	// Postgres identifier (unquoted): starts with letter or underscore, then letters/digits/underscore/$
	pgIdentPattern = `[A-Za-z_][A-Za-z0-9_$]*`
	// Postgres quoted identifier: "..." with doubled quotes for escaping
	pgQuotedIdentPattern = `"([^"]|"")+"`

	pgIdentRe       = regexp.MustCompile(`^` + pgIdentPattern + `$`)
	pgQuotedIdentRe = regexp.MustCompile(`^` + pgQuotedIdentPattern + `$`)
	// schema.function where each part is quoted or unquoted
	pgFunctionRe = regexp.MustCompile(`^(` + pgIdentPattern + `|` + pgQuotedIdentPattern + `)\.(` + pgIdentPattern + `|` + pgQuotedIdentPattern + `)$`)
)

func New(cfg *config.Config) *Server {
	s := &Server{
		Cfg:            cfg,
		sseHub:         newSSEHub(cfg),
		jwtSign:        auth.NewSigner(&auth.Options{Issuer: cfg.JWTIssuer, Audience: cfg.JWTAudience, Leeway: cfg.JWTLeeway}),
		loginLimiter:   newLoginLimiterFromConfig(cfg),
		ipLoginLimiter: newIPLoginLimiterFromConfig(cfg),
	}
	s.passkeyLimiter = newPasskeyLoginLimiter(cfg)
	s.passkeys, s.passkeyInitErr = newPasskeyRP(cfg)
	return s
}

func (s *Server) Run() error {
	if s.passkeyInitErr != nil {
		return fmt.Errorf("invalid WebAuthn configuration: %w", s.passkeyInitErr)
	}
	gin.SetMode(gin.ReleaseMode)
	router := s.buildRouter()
	metricsRouter := s.buildMetricsRouter()

	srv := s.newHTTPServer(router)
	metricsSrv := &http.Server{
		Handler:           metricsRouter,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		WriteTimeout:      15 * time.Second,
	}

	// Bind the port before starting the goroutine so that a "port already in
	// use" error is returned synchronously from Run() rather than being lost
	// inside a goroutine where it can only be logged.
	ln, err := net.Listen("tcp", ":"+s.Cfg.HTTPPort)
	if err != nil {
		return fmt.Errorf("failed to listen on port %s: %w", s.Cfg.HTTPPort, err)
	}
	slog.Info("Starting PgArachne server", "port", s.Cfg.HTTPPort)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
		}
	}()

	if s.Cfg.MetricsEnabled {
		metricsLn, err := net.Listen("tcp", s.Cfg.MetricsListenAddr)
		if err != nil {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_ = srv.Shutdown(shutCtx)
			return fmt.Errorf("failed to listen on metrics addr %s: %w", s.Cfg.MetricsListenAddr, err)
		}
		slog.Info("Starting metrics server", "listen_addr", s.Cfg.MetricsListenAddr)
		go func() {
			if err := metricsSrv.Serve(metricsLn); err != nil && err != http.ErrServerClosed {
				slog.Error("metrics server error", "error", err)
			}
		}()
	} else {
		slog.Info("Metrics endpoint disabled")
	}

	// Wait for interrupt signal to gracefully shutdown the server with
	// a timeout of 5 seconds.
	quit := make(chan os.Signal, 1)
	// kill (no param) default send syscall.SIGTERM
	// kill -2 is syscall.SIGINT
	// kill -9 is syscall.SIGKILL but can't be caught, so don't need to add it
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	slog.Info("Shutting down server...")

	// The context is used to inform the server it has 5 seconds to finish
	// the request it is currently handling. A failed drain must not skip the
	// rest of the cleanup below, so the error is kept and returned at the end.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var shutdownErr error
	if err := srv.Shutdown(ctx); err != nil {
		slog.Error("Server forced to shutdown", "error", err)
		shutdownErr = err
	}
	if s.Cfg.MetricsEnabled {
		if err := metricsSrv.Shutdown(ctx); err != nil {
			slog.Error("Metrics server forced to shutdown", "error", err)
			if shutdownErr == nil {
				shutdownErr = err
			}
		}
	}

	// The SSE hub was already shut down by the hook newHTTPServer registers
	// (otherwise open streams would keep srv.Shutdown waiting); this second,
	// idempotent call catches a stream that slipped in while the server was
	// draining. It only has to release sockets and goroutines, so it should
	// be fast — the timeout is for a slow Postgres.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	if err := s.sseHub.Shutdown(sseCtx); err != nil {
		slog.Warn("SSE hub shutdown incomplete", "error", err)
	}
	// DB pools are independent of the HTTP lifecycle and must be closed
	// explicitly. Without this, sql.DB holds idle connections open until
	// the OS reaps them or PostgreSQL's idle_in_transaction_session_timeout
	// fires, both of which are out of our control.
	database.CloseAll()

	slog.Info("Server exiting")
	return shutdownErr
}

// newHTTPServer builds the public HTTP server around handler.
//
// WriteTimeout bounds ordinary request/response cycles; SSE streams outlive
// it by design and manage their own per-write deadline (see handleSSE).
//
// SSE streams also never end on their own, and http.Server.Shutdown waits for
// every active request. The registered hook therefore drops all SSE clients
// as soon as Shutdown starts, so their handlers return and the server can
// drain instead of running into the shutdown deadline.
func (s *Server) newHTTPServer(handler http.Handler) *http.Server {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	srv.RegisterOnShutdown(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.sseHub.Shutdown(ctx); err != nil {
			slog.Warn("SSE hub shutdown incomplete", "error", err)
		}
	})
	return srv
}

func (s *Server) buildRouter() *gin.Engine {
	router := gin.New()
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, recovered any) {
		buf := make([]byte, 4096)
		n := runtime.Stack(buf, false)
		slog.Error("Panic recovered", "error", recovered, "path", c.Request.URL.Path, "method", c.Request.Method, "stack", string(buf[:n]))
		c.AbortWithStatus(http.StatusInternalServerError)
	}))
	router.Use(func(c *gin.Context) {
		start := time.Now()
		c.Next()

		latency := time.Since(start)
		status := c.Writer.Status()

		attrs := []any{
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", status,
			"latency_ms", latency.Milliseconds(),
			"client_ip", c.ClientIP(),
		}

		switch {
		case status >= http.StatusInternalServerError:
			slog.Error("HTTP request", attrs...)
		case status >= http.StatusBadRequest:
			slog.Warn("HTTP request", attrs...)
		default:
			slog.Debug("HTTP request", attrs...)
		}
	})

	// Always configure trusted proxies explicitly.
	// Empty list disables proxy headers for ClientIP() and avoids spoofing via X-Forwarded-For.
	trustedProxies := s.Cfg.TrustedProxies
	if len(trustedProxies) == 0 {
		trustedProxies = nil
	}
	if err := router.SetTrustedProxies(trustedProxies); err != nil {
		slog.Warn("Invalid TRUSTED_PROXIES configuration", "error", err)
	}

	// CORS setup
	allowAnyOrigin := len(s.Cfg.AllowedOrigins) == 1 && s.Cfg.AllowedOrigins[0] == "*"
	allowMethods := []string{"POST", "OPTIONS", "GET"}
	if s.passkeyEnabled() {
		allowMethods = append(allowMethods, "DELETE") // DELETE …/passkey/credentials/{id}
	}
	router.Use(cors.New(cors.Config{
		AllowMethods: allowMethods,
		// The Mcp-* headers are mandatory on every MCP request (see
		// mcpValidateRequest); without them here a browser-based MCP client
		// fails its CORS preflight.
		AllowHeaders: []string{"Origin", "Content-Type", "Accept", "Authorization", "MCP-Protocol-Version", "Mcp-Method", "Mcp-Name"},
		// Do not allow credentials with wildcard origins.
		AllowCredentials: !allowAnyOrigin,
		AllowOriginFunc: func(origin string) bool {
			if allowAnyOrigin {
				return true
			}
			for _, allowedOrigin := range s.Cfg.AllowedOrigins {
				if allowedOrigin == origin {
					return true
				}
			}
			return false
		},
	}))

	// Limit request body size to prevent DoS via oversized payloads.
	router.Use(func(c *gin.Context) {
		if s.Cfg.MaxRequestBytes > 0 && c.Request.ContentLength > s.Cfg.MaxRequestBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Request body too large"})
			c.Abort()
			return
		}
		// A zero limit (Config built without Load) means "no limit", not
		// "reject every body" — MaxBytesReader(…, 0) would do the latter.
		if s.Cfg.MaxRequestBytes > 0 {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, s.Cfg.MaxRequestBytes)
		}
		c.Next()
	})
	router.Use(httpMetricsMiddleware())

	// Public API - not database-scoped, always at fixed path
	router.GET("/health", s.handleHealthCheck)

	prefix := s.Cfg.APIPrefix

	// Primary database endpoints under /{prefix}/:database/
	// JSON-RPC 2.0 gateway
	router.POST("/"+prefix+"/:database/jsonrpc", s.handleFunctionCall)
	router.POST("/"+prefix+"/:database/jsonrpc/", s.handleFunctionCall)
	// JWT login: exchanges HTTP Basic credentials for a session token.
	router.POST("/"+prefix+"/:database/token", s.handleToken)
	router.POST("/"+prefix+"/:database/token/", s.handleToken)
	// Passkeys (WebAuthn): registration, login and key management.
	s.registerPasskeyRoutes(router)
	// Binary download (single file or ZIP) from set-returning functions.
	router.POST("/"+prefix+"/:database/file", s.handleFile)
	router.POST("/"+prefix+"/:database/file/", s.handleFile)
	// SSE stream for PostgreSQL NOTIFY
	router.GET("/"+prefix+"/:database/sse", s.handleSSE)

	// MCP (Model Context Protocol) endpoint — Streamable HTTP transport.
	// Translates MCP tools/list and tools/call to PostgreSQL function calls,
	// using the same auth and role-switching logic as the JSON-RPC endpoint.
	router.POST("/"+prefix+"/:database/mcp", s.handleMCP)
	// Protocol version 2026-07-28 removed the GET SSE stream and DELETE
	// session-termination requests used by earlier Streamable HTTP revisions.
	router.GET("/"+prefix+"/:database/mcp", mcpMethodNotAllowed)
	router.DELETE("/"+prefix+"/:database/mcp", mcpMethodNotAllowed)

	// OpenAPI 3.1 spec, generated by pgarachne.generate_openapi_spec on
	// the fly. The spec is database-scoped because each database exposes
	// its own set of JSON-RPC methods, filtered to what the authenticated
	// caller may execute. Returns the spec as application/json (or YAML
	// at the .yaml route / ?format=yaml) for OpenAPI tooling to consume.
	router.GET("/"+prefix+"/:database/openapi.json", s.handleOpenAPISpec)
	router.GET("/"+prefix+"/:database/openapi.yaml", s.handleOpenAPISpecYAML)

	// Static files
	if s.Cfg.StaticFilesPath != "" {
		staticRoot, err := filepath.Abs(s.Cfg.StaticFilesPath)
		if err != nil {
			slog.Error("Failed to resolve static files path", "path", s.Cfg.StaticFilesPath, "error", err)
			staticRoot = s.Cfg.StaticFilesPath
		}

		// os.OpenRoot pins the directory once, at startup. Every later
		// Open on the returned *os.Root is resolved by the OS relative to
		// that directory, so no request path can reach outside it.
		root, err := os.OpenRoot(staticRoot)
		if err != nil {
			slog.Error("Failed to open static files directory", "path", staticRoot, "error", err)
		} else {
			// Use NoRoute to serve static files when no other route matches.
			// Fallback to root 404.html if file not found (useful for SPA or clean documentation).
			router.NoRoute(staticFileHandler(root))
			slog.Info("Serving static files with 404 fallback", "path", s.Cfg.StaticFilesPath)
		}
	}

	return router
}

func (s *Server) buildMetricsRouter() http.Handler {
	mux := http.NewServeMux()
	if s.Cfg.MetricsEnabled {
		mux.Handle("/metrics", promhttp.Handler())
	}
	return mux
}

// callerIdentity is the result of a successful authentication.
type callerIdentity struct {
	// db is the pool to execute on. It is nil for Basic credentials verified
	// by authenticateCaller, which never touches the per-user pool cache.
	db *sql.DB
	// role is the role to SET LOCAL ROLE to; empty for Basic credentials,
	// where the connection is already authenticated as the user.
	role string
	// expiresAt is when a JWT stops being valid; zero for other methods.
	expiresAt time.Time
}

// authFailure carries the HTTP status and public-facing message for an
// authentication failure from authenticateForDatabase. Kept as a distinct
// error type (rather than a bare string) so callers can format their own
// response envelope (JSON-RPC vs plain JSON) without authenticateForDatabase
// needing to know which shape to use.
type authFailure struct {
	status  int
	message string
}

func (e *authFailure) Error() string { return e.message }

const (
	msgAuthThrottled = "Too many failed authentication attempts. Please try again later."
	msgBadToken      = "Invalid or expired token" //nolint:gosec // G101: an error message, not a credential
)

// authenticateForDatabase resolves the authenticated execution context for
// databaseName using the three-mode logic shared by all endpoints that run
// SQL as the caller: Basic direct-connection auth, Bearer JWT, or API token.
//
// On success it returns the DB handle to execute on and the role to
// SET LOCAL ROLE to (empty string for direct auth, where the connection is
// already authenticated as the user, so the role switch is skipped).
//
// On failure execDB and dbRole are zero values and err is an *authFailure
// carrying the HTTP status and message to report; use errors.As to recover it.
//
// Failed attempts in every mode count against LOGIN_RATE_LIMIT (per IP and
// username, Basic only) and LOGIN_RATE_LIMIT_PER_IP, the same budgets the
// login endpoint (POST /{prefix}/{database}/token) uses. Only failures are counted here, because every
// request carries credentials; once a budget is exhausted the request is
// rejected with 429 before the credentials are checked at all.
//
// Basic credentials may be answered from the per-user pool cache, i.e.
// without PostgreSQL re-checking the password. That is only safe when the
// caller goes on to use execDB. Endpoints that merely need to know who the
// caller is must use authenticateCaller instead.
func (s *Server) authenticateForDatabase(c *gin.Context, databaseName string) (execDB *sql.DB, dbRole string, err error) {
	id, err := s.authenticate(c, databaseName, false)
	return id.db, id.role, err
}

// authenticateCaller is authenticateForDatabase for endpoints that do not run
// SQL on the caller's own connection (SSE, passkey registration and
// management). Basic credentials are always verified against PostgreSQL with
// a new connection: a cached pool would keep accepting a password that has
// since been changed or revoked.
func (s *Server) authenticateCaller(c *gin.Context, databaseName string) (callerIdentity, error) {
	return s.authenticate(c, databaseName, true)
}

func (s *Server) authenticate(c *gin.Context, databaseName string, verifyPassword bool) (callerIdentity, error) {
	clientIP := rateLimitIP(c)
	authHeader := c.GetHeader("Authorization")

	if username, password, ok := parseBasicAuth(authHeader); ok {
		return s.authenticateBasic(c, clientIP, databaseName, username, password, verifyPassword)
	}

	// Reject header-less requests before touching the database, so an
	// anonymous caller cannot make PgArachne open pools for arbitrary
	// database names.
	if authHeader == "" {
		recordAuthResult("unknown", "missing_header")
		return callerIdentity{}, &authFailure{http.StatusUnauthorized, "Authorization header is missing"}
	}
	if s.authThrottled(clientIP, "") {
		recordAuthResult("unknown", "rate_limited")
		return callerIdentity{}, &authFailure{http.StatusTooManyRequests, msgAuthThrottled}
	}

	id, failure := s.authenticateToken(c, databaseName, authHeader)
	if failure != nil {
		// 503 is an infrastructure problem, not a failed attempt.
		if failure.status != http.StatusServiceUnavailable {
			s.recordAuthFailure(clientIP)
		}
		return callerIdentity{}, failure
	}
	return id, nil
}

// authenticateBasic checks HTTP Basic credentials. With verifyPassword the
// password is always checked by PostgreSQL and no pool is cached or returned.
func (s *Server) authenticateBasic(c *gin.Context, clientIP, databaseName, username, password string, verifyPassword bool) (callerIdentity, error) {
	throttled := func() (callerIdentity, error) {
		recordAuthResult("direct", "rate_limited")
		return callerIdentity{}, &authFailure{http.StatusTooManyRequests, msgAuthThrottled}
	}

	// Direct credential auth: validate size then open/reuse a user pool.
	if len(username) == 0 || len(username) > MaxLoginLength || len(password) > MaxPasswordLength {
		recordAuthResult("direct", "malformed")
		return callerIdentity{}, &authFailure{http.StatusUnauthorized, "Invalid credentials"}
	}
	if s.authThrottled(clientIP, username) {
		return throttled()
	}
	if !verifyPassword {
		if db, ok := database.CachedUserConnection(databaseName, username, password); ok {
			recordAuthResult("direct", "success")
			return callerIdentity{db: db}, nil
		}
	}

	// From here on the password is a guess until PostgreSQL confirms it, so
	// the attempt has to hold a slot of the failure budget while in flight.
	finish, ok := s.beginAuthAttempt(c.Request.Context(), clientIP, username)
	if !ok {
		return throttled()
	}
	var (
		db  *sql.DB
		err error
	)
	if verifyPassword {
		err = database.VerifyCredentials(c.Request.Context(), s.Cfg, databaseName, username, password)
	} else {
		db, err = database.GetUserConnection(s.Cfg, databaseName, username, password)
	}
	finish(err != nil)
	if err != nil {
		slog.Warn("Direct authentication failed", "user", username, "database", databaseName, "error", err)
		recordAuthResult("direct", "invalid")
		return callerIdentity{}, &authFailure{http.StatusUnauthorized, "Invalid credentials"}
	}
	recordAuthResult("direct", "success")
	// role stays "" — SET LOCAL ROLE is skipped by callers.
	return callerIdentity{db: db}, nil
}

// authenticateToken checks a JWT or a long-lived API token. A JWT is verified
// before any database connection is opened.
func (s *Server) authenticateToken(c *gin.Context, databaseName, authHeader string) (callerIdentity, *authFailure) {
	authType, tokenString, ok := strings.Cut(authHeader, " ")
	if !ok {
		recordAuthResult("unknown", "malformed_header")
		return callerIdentity{}, &authFailure{http.StatusUnauthorized, "Authorization header is malformed"}
	}

	// 1. Try JWT (only when JWT_SECRET is configured; otherwise Bearer values
	// can only be long-lived API tokens).
	var id callerIdentity
	if s.jwtEnabled() && strings.EqualFold(authType, "bearer") {
		claims, err := s.jwtSign.Parse(s.Cfg.JWTSecret, tokenString)
		if err == nil {
			if claims.DBName != databaseName {
				slog.Warn("JWT token used for wrong database", "token_db", claims.DBName, "requested_db", databaseName)
				recordAuthResult("jwt", "wrong_db")
				return callerIdentity{}, &authFailure{http.StatusUnauthorized, "Invalid token for this database"}
			}
			id.role, id.expiresAt = claims.DBRole, claims.ExpiresAt
		} else {
			recordAuthResult("jwt", "invalid")
		}
	}

	db, err := database.GetConnection(s.Cfg, databaseName)
	if err != nil {
		// Without a valid JWT the caller is anonymous: "no such database"
		// must look exactly like a bad token (and cost as much), or the
		// endpoint could be used to enumerate database names.
		if id.role == "" && isDatabaseRefusedError(err) {
			slog.Warn("Token presented for an unavailable database", "database", databaseName, "error", err)
			recordAuthResult("api_token", "invalid")
			return callerIdentity{}, &authFailure{http.StatusUnauthorized, msgBadToken}
		}
		slog.Error("Database connection failed", "database", databaseName, "error", err)
		return callerIdentity{}, &authFailure{http.StatusServiceUnavailable, "Database connection failed"}
	}
	id.db = db
	if id.role != "" {
		recordAuthResult("jwt", "success")
		return id, nil
	}

	// 2. Try Long-lived API Token
	var (
		currentCatalog string
		nullRole       sql.NullString
	)
	err = db.QueryRowContext(c.Request.Context(),
		`SELECT current_catalog, pgarachne.verify_api_token($1)`, tokenString).Scan(&currentCatalog, &nullRole)
	if err != nil || !nullRole.Valid {
		recordAuthResult("api_token", "invalid")
		return callerIdentity{}, &authFailure{http.StatusUnauthorized, msgBadToken}
	}
	if currentCatalog != databaseName {
		slog.Warn("API token used for wrong database", "token_db", currentCatalog, "requested_db", databaseName)
		recordAuthResult("api_token", "wrong_db")
		return callerIdentity{}, &authFailure{http.StatusUnauthorized, "Invalid token for this database"}
	}
	recordAuthResult("api_token", "success")
	id.role = nullRole.String
	return id, nil
}

// isDatabaseRefusedError reports whether PostgreSQL is up but refuses the
// service role this particular database: it does not exist (3D000), CONNECT is
// not granted (42501), or pg_hba.conf has no matching entry (28000).
func isDatabaseRefusedError(err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return false
	}
	switch pqErr.Code {
	case "3D000", "42501", "28000":
		return true
	}
	return false
}

// jwtEnabled reports whether JWT sessions are configured. Without
// JWT_SECRET the token endpoint is unavailable and Bearer values are only
// checked as long-lived API tokens.
func (s *Server) jwtEnabled() bool {
	return s.Cfg.JWTSecret != ""
}

func (s *Server) handleFunctionCall(c *gin.Context) {
	databaseName, ok := parseDatabaseName(c.Param("database"))
	if !ok {
		c.JSON(http.StatusBadRequest, JSONRPCResponse{Error: &JSONRPCError{Message: "Invalid database name"}})
		return
	}

	var req JSONRPCRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, JSONRPCResponse{Error: &JSONRPCError{Message: "Invalid JSON request"}})
		return
	}

	functionName := strings.TrimSpace(req.Method)
	if functionName == "" {
		recordJSONRPC("", "error")
		c.JSON(http.StatusBadRequest, JSONRPCResponse{Error: &JSONRPCError{Message: "JSON-RPC method is required"}, ID: req.ID})
		return
	}
	if len(functionName) > MaxMethodLength {
		recordJSONRPC("", "error")
		c.JSON(http.StatusBadRequest, JSONRPCResponse{Error: &JSONRPCError{Message: "JSON-RPC method is too long"}, ID: req.ID})
		return
	}
	if len(req.IdempotencyKey) > MaxIdempotencyKeyLength {
		recordJSONRPC("", "error")
		c.JSON(http.StatusBadRequest, JSONRPCResponse{Error: &JSONRPCError{Message: "idempotencyKey is too long"}, ID: req.ID})
		return
	}

	// get_jwt used to be a JSON-RPC method that took the credentials in the
	// request body. It was replaced by POST /{prefix}/{database}/token with
	// HTTP Basic authentication; say so instead of a bare "invalid name".
	if functionName == "get_jwt" {
		recordJSONRPC("", "error")
		c.JSON(http.StatusNotFound, JSONRPCResponse{Error: &JSONRPCError{
			Code:    -32601,
			Message: "get_jwt was removed; request a token with POST /" + s.Cfg.APIPrefix + "/" + databaseName + "/token using HTTP Basic credentials",
		}, ID: req.ID})
		return
	}

	if !isSafeFunctionName(functionName) {
		recordJSONRPC("", "error")
		c.JSON(http.StatusBadRequest, JSONRPCResponse{Error: &JSONRPCError{Message: "Invalid function name"}, ID: req.ID})
		return
	}

	c.Set("jsonrpc_id", req.ID)

	// --- Authentication ---
	// Three modes, checked in order:
	//   1. Basic Auth   → direct DB connection as the user; no SET LOCAL ROLE.
	//   2. Bearer JWT   → system DB connection; SET LOCAL ROLE to the JWT subject.
	//   3. API token    → system DB connection; SET LOCAL ROLE to the token's role.
	//
	// For modes 2 and 3, dbRole is non-empty and SET LOCAL ROLE is performed.
	// For mode 1, dbRole is "" and SET LOCAL ROLE is skipped — the connection is
	// already authenticated as the user.
	execDB, dbRole, authErr := s.authenticateForDatabase(c, databaseName)
	if authErr != nil {
		var af *authFailure
		errors.As(authErr, &af)
		// Preserves the pre-refactor behavior of recording a JSON-RPC metric
		// specifically for the "couldn't reach the database at all" case —
		// the only authenticateForDatabase failure that returns 503.
		// Not authenticated: never label the metric with the caller-chosen name.
		if af.status == http.StatusServiceUnavailable {
			recordJSONRPC("", "error")
		}
		c.JSON(af.status, JSONRPCResponse{Error: &JSONRPCError{Message: af.message}, ID: req.ID})
		return
	}

	paramsJSON := req.Params
	if len(paramsJSON) == 0 || string(paramsJSON) == "null" {
		paramsJSON = json.RawMessage("{}")
	}

	tx, err := execDB.BeginTx(c.Request.Context(), nil)
	if err != nil {
		slog.Error("Failed to begin transaction", "error", err)
		recordJSONRPC(functionName, "error")
		c.JSON(http.StatusServiceUnavailable, JSONRPCResponse{Error: &JSONRPCError{Message: "Database unavailable"}, ID: req.ID})
		return
	}
	defer rollbackQuietly(tx)

	if err := s.setupRequestTx(c.Request.Context(), tx, dbRole, req.IdempotencyKey); err != nil {
		switch {
		case errors.Is(err, errIdempotencyDuplicate):
			slog.Warn("Duplicate request rejected", "key", req.IdempotencyKey, "function", functionName)
			recordJSONRPC(functionName, "duplicate")
			c.JSON(http.StatusConflict, JSONRPCResponse{
				JSONRPC: "2.0",
				Error:   &JSONRPCError{Code: -32000, Message: "This request has already been processed"},
				ID:      req.ID,
			})
		case errors.Is(err, errIdempotencyCheckFailed):
			slog.Error("Idempotency check failed", "key", req.IdempotencyKey, "function", functionName, "error", err)
			recordJSONRPC(functionName, "error")
			c.JSON(http.StatusInternalServerError, JSONRPCResponse{Error: &JSONRPCError{Message: "Idempotency check failed"}, ID: req.ID})
		default:
			slog.Error("Failed to SET ROLE", "role", dbRole, "error", err)
			recordJSONRPC(functionName, "error")
			c.JSON(http.StatusForbidden, JSONRPCResponse{Error: &JSONRPCError{Code: -32001, Message: "Permission denied for the specified role"}, ID: req.ID})
		}
		return
	}

	// functionName is part of SQL syntax (it names the function to call), not
	// a value, so it can't be passed as a bind parameter — isSafeFunctionName
	// above is the mitigation instead, requiring a strict schema.function
	// identifier shape before functionName ever reaches buildFunctionQuery.
	// TestFunctionNameValidationIsInert and FuzzFunctionNameValidation pin the
	// property that makes this safe: nothing that barrier accepts can be read
	// as anything but a single identifier. CodeQL's go/sql-injection flags this
	// line regardless — it does not model the regex as a barrier, and code
	// scanning ignores in-source suppression comments — so the alert is
	// dismissed as a false positive in the repository's Security tab.
	query := buildFunctionQuery(functionName)

	resultJSON, err := scanJSONResult(tx.QueryRowContext(c.Request.Context(), query, paramsJSON))
	if err != nil {
		slog.Error("Function call failed", "function", functionName, "error", err)
		if isUndefinedFunctionError(err) {
			recordJSONRPC("", "error")
			c.JSON(http.StatusNotFound, JSONRPCResponse{Error: &JSONRPCError{Code: -32601, Message: "Function does not exist"}, ID: req.ID})
		} else {
			recordJSONRPC(functionName, "error")
			c.JSON(http.StatusInternalServerError, JSONRPCResponse{Error: &JSONRPCError{Message: "Function call failed"}, ID: req.ID})
		}
		return
	}

	if err := tx.Commit(); err != nil {
		slog.Error("Transaction commit failed", "error", err)
		recordJSONRPC(functionName, "error")
		c.JSON(http.StatusInternalServerError, JSONRPCResponse{Error: &JSONRPCError{Message: "Transaction commit failed"}, ID: req.ID})
		return
	}

	recordJSONRPC(functionName, "success")
	c.JSON(http.StatusOK, JSONRPCResponse{
		JSONRPC: "2.0", Result: resultJSON, ID: req.ID,
	})
}

// handleToken implements POST /{prefix}/{database}/token: it exchanges
// PostgreSQL credentials, sent with HTTP Basic authentication, for a signed
// JWT. The credentials are only verified here (with a one-off connection, so
// no pool is cached per user); every later request authenticates with the
// returned Bearer token.
//
// Every attempt counts against the login rate limits (LOGIN_RATE_LIMIT per IP
// and username, LOGIN_RATE_LIMIT_PER_IP), checked before the credentials are
// used. The response is never cacheable.
func (s *Server) handleToken(c *gin.Context) {
	databaseName, ok := parseDatabaseName(c.Param("database"))
	if !ok {
		jsonError(c, http.StatusBadRequest, 0, "Invalid database name")
		return
	}
	if !s.jwtEnabled() {
		jsonError(c, http.StatusNotFound, -32601,
			"JWT is disabled: JWT_SECRET is not configured; authenticate with HTTP Basic credentials or an API token")
		return
	}

	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")

	login, password, ok := parseBasicAuth(c.GetHeader("Authorization"))
	if !ok {
		recordLoginResult("invalid")
		jsonError(c, http.StatusUnauthorized, 0, "HTTP Basic credentials are required")
		return
	}
	// Reject oversized or empty credentials before they reach the rate limiter
	// or the connection string. The limits (types.go) are wide enough for any
	// legitimate user but keep an attacker from blowing up memory with a huge
	// password.
	if login == "" || len(login) > MaxLoginLength || len(password) > MaxPasswordLength {
		recordLoginResult("invalid")
		jsonError(c, http.StatusBadRequest, 0, "Invalid login or password")
		return
	}

	// Per-IP check first: it has the higher limit, and checking it before the
	// per-(IP, username) limiter means a spraying attacker burns the IP budget
	// even when each individual username is below its own limit.
	if s.ipLoginLimiter != nil && !s.ipLoginLimiter.Allow(rateLimitIP(c)) {
		recordLoginResult("rate_limited")
		jsonError(c, http.StatusTooManyRequests, 0, "Too many login attempts. Please try again later.")
		return
	}
	if s.loginLimiter != nil && !s.loginLimiter.Allow(rateLimitIP(c)+"|"+login) {
		recordLoginResult("rate_limited")
		jsonError(c, http.StatusTooManyRequests, 0, "Too many login attempts. Please try again later.")
		return
	}

	if err := database.VerifyCredentials(c.Request.Context(), s.Cfg, databaseName, login, password); err != nil {
		slog.Warn("Authentication failed", "user", login, "error", err)
		recordLoginResult("invalid")
		jsonError(c, http.StatusUnauthorized, 0, "Invalid login or password")
		return
	}

	s.issueSessionToken(c, login, databaseName, []string{"pwd"})
}

// issueSessionToken signs the session JWT for an already-authenticated role
// and writes the standard login response. It is the single exit point shared
// by every login method (HTTP Basic via /token, passkeys), so all of them
// return an identical token shape. On failure it writes a 500 and returns
// false.
func (s *Server) issueSessionToken(c *gin.Context, dbRole, databaseName string, amr []string) bool {
	lifetime := time.Duration(s.Cfg.JWTExpiryHours) * time.Hour
	tokenString, err := s.jwtSign.IssueWithAMR(s.Cfg.JWTSecret, dbRole, databaseName, lifetime, amr)
	if err != nil {
		slog.Error("Failed to sign JWT", "error", err)
		recordLoginResult("error")
		jsonError(c, http.StatusInternalServerError, 0, "Failed to create session token")
		return false
	}
	recordLoginResult("success")
	c.JSON(http.StatusOK, gin.H{
		"token":      tokenString,
		"token_type": "Bearer",
		"expires_in": int(lifetime.Seconds()),
	})
	return true
}

func (s *Server) handleHealthCheck(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// handleOpenAPISpec returns an OpenAPI 3.1 document for the requested
// database, generated by calling pgarachne.generate_openapi_spec with the
// request's Host header as the public base URL (so the spec is portable
// across reverse-proxy configurations).
//
// The endpoint requires the same authentication as /jsonrpc (Basic / Bearer
// JWT / API token) and, via SET LOCAL ROLE inside the same transaction,
// the generated spec is filtered to only the methods the authenticated
// role may execute — mirroring how MCP's tools/list behaves for the same
// role. generate_openapi_spec() is SECURITY INVOKER (see sql/schema.sql)
// specifically so that filtering works: capabilities() checks
// has_function_privilege(current_user, ...) internally.
//
// We do not cache the result because pgarachne.capabilities() reflects
// the live state of pg_proc and any function changes (additions, drops,
// comment edits, or grants) should be visible in the spec immediately.
//
// Served as application/json by default; ?format=yaml (or the
// /openapi.yaml route) returns the same document as YAML for tools that
// prefer it.
func (s *Server) handleOpenAPISpec(c *gin.Context) {
	s.handleOpenAPISpecFormat(c, "json")
}

func (s *Server) handleOpenAPISpecYAML(c *gin.Context) {
	s.handleOpenAPISpecFormat(c, "yaml")
}

func (s *Server) handleOpenAPISpecFormat(c *gin.Context, defaultFormat string) {
	databaseName, ok := parseDatabaseName(c.Param("database"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid database name"})
		return
	}

	format := defaultFormat
	if q := c.Query("format"); q != "" {
		format = q
	}
	if format != "json" && format != "yaml" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "format must be 'json' or 'yaml'"})
		return
	}

	// --- Authentication --- same three-mode logic as handleFunctionCall
	// (Basic direct-connection auth / Bearer JWT / API token), so the spec
	// this endpoint returns is scoped by the same role the caller would
	// actually run functions as.
	execDB, dbRole, authErr := s.authenticateForDatabase(c, databaseName)
	if authErr != nil {
		var af *authFailure
		errors.As(authErr, &af)
		c.JSON(af.status, gin.H{"error": af.message})
		return
	}

	// Build a best-effort public base URL. The Host header is what the
	// client sent; in a typical deployment behind a reverse proxy this
	// will be the public hostname. Operators who need a different
	// origin in the spec can override the apiPrefix config and put
	// their public host in front.
	//
	// X-Forwarded-Proto is only trusted when the request originates from a
	// configured trusted proxy (gin sets c.Request.Header only after proxy
	// validation). We check TLS first; only fall back to the header when
	// TrustedProxies is non-empty, mirroring gin's own proxy-trust logic.
	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	} else if len(s.Cfg.TrustedProxies) > 0 && strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	serverURLBase := scheme + "://" + c.Request.Host

	ctx := c.Request.Context()
	tx, err := execDB.BeginTx(ctx, nil)
	if err != nil {
		slog.Error("OpenAPI spec: begin tx failed", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Database unavailable"})
		return
	}
	defer rollbackQuietly(tx)

	if err := s.setupRequestTx(ctx, tx, dbRole, ""); err != nil {
		slog.Error("OpenAPI spec: failed to SET ROLE", "role", dbRole, "error", err)
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied for the specified role"})
		return
	}

	var spec string
	if err := tx.QueryRowContext(ctx,
		`SELECT pgarachne.generate_openapi_spec($1)::text`, serverURLBase,
	).Scan(&spec); err != nil {
		slog.Warn("OpenAPI spec generation failed", "database", databaseName, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate OpenAPI spec"})
		return
	}

	if err := tx.Commit(); err != nil {
		slog.Error("OpenAPI spec: commit failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate OpenAPI spec"})
		return
	}

	c.Header("Cache-Control", "no-cache")

	if format == "yaml" {
		var doc any
		if err := json.Unmarshal([]byte(spec), &doc); err != nil {
			slog.Error("OpenAPI spec: failed to parse generated JSON for YAML conversion", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate OpenAPI spec"})
			return
		}
		yamlBytes, err := yaml.Marshal(doc)
		if err != nil {
			slog.Error("OpenAPI spec: failed to marshal YAML", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate OpenAPI spec"})
			return
		}
		c.Data(http.StatusOK, "application/yaml; charset=utf-8", yamlBytes)
		return
	}

	c.Header("Content-Type", "application/json; charset=utf-8")
	c.String(http.StatusOK, spec)
}

// scanJSONResult reads the single json column returned by a function call. A
// SQL NULL result (e.g. a lookup that found no row) becomes the JSON value
// null instead of a scan error, so it is returned as "result": null rather
// than a 500.
func scanJSONResult(row *sql.Row) (json.RawMessage, error) {
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return json.RawMessage("null"), nil
	}
	return json.RawMessage(raw), nil
}

// isUndefinedFunctionError reports whether err is PostgreSQL's
// undefined_function (42883) or invalid_schema_name (3F000), i.e. the called
// method does not exist. Matching on the SQLSTATE rather than the message
// text keeps unrelated "does not exist" errors raised inside a function
// (missing table, missing role, …) from being reported as a missing method.
func isUndefinedFunctionError(err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return false
	}
	return pqErr.Code == "42883" || pqErr.Code == "3F000"
}

func isSafeDatabaseName(name string) bool {
	_, ok := parseDatabaseName(name)
	return ok
}

// parseDatabaseName validates the {database} URL segment and returns the
// actual database name: a plain identifier as is, a quoted identifier
// ("my-db", sent as %22my-db%22) with the quotes removed. Control characters
// are refused: lib/pq writes connection parameters NUL-terminated, so a NUL
// in the name would start a new, caller-chosen startup parameter.
func parseDatabaseName(raw string) (string, bool) {
	if pgIdentRe.MatchString(raw) {
		return raw, true
	}
	if !pgQuotedIdentRe.MatchString(raw) || strings.ContainsFunc(raw, unicode.IsControl) {
		return "", false
	}
	return strings.ReplaceAll(raw[1:len(raw)-1], `""`, `"`), true
}

// buildFunctionQuery returns the SQL query string for calling a JSON-RPC
// function. The capabilities method is always routed to pgarachne.capabilities
// regardless of how the caller spelled it (with or without schema prefix).
func buildFunctionQuery(functionName string) string {
	if functionName == "capabilities" || functionName == "pgarachne.capabilities" {
		return `SELECT pgarachne.capabilities($1::jsonb)::json`
	}
	return fmt.Sprintf("SELECT %s($1::jsonb)::json", functionName)
}

// staticFileHandler serves files out of root, in this order: the exact file,
// index.html inside the requested directory, then the root 404.html.
//
// Containment is delegated to *os.Root: it resolves every path component
// against the pinned directory in the kernel, so neither a "../" segment nor a
// symlink pointing elsewhere on disk can escape it. That is stronger than a
// lexical prefix check, which only ever inspects the path string and is blind
// to symlinks planted inside the served tree.
func staticFileHandler(root *os.Root) gin.HandlerFunc {
	return func(c *gin.Context) {
		// URL paths are slash-separated and rooted; strip the leading slash so
		// the result is the root-relative name os.Root expects.
		name := strings.TrimPrefix(path.Clean("/"+c.Request.URL.Path), "/")

		// 1. Try exact file
		if name != "" && serveRootFile(c, root, name) {
			return
		}

		// 2. Try index.html in directory
		if serveRootFile(c, root, path.Join(name, "index.html")) {
			return
		}

		// 3. Fallback to 404.html in the root
		if serveRootFileWithStatus(c, root, "404.html", http.StatusNotFound) {
			return
		}

		// 4. Final default
		c.String(http.StatusNotFound, "404 page not found")
	}
}

// serveRootFile writes the named file from root to the response with HTTP 200
// and reports whether it did. Missing names and directories are not served.
func serveRootFile(c *gin.Context, root *os.Root, name string) bool {
	f, fi, ok := openRootFile(root, name)
	if !ok {
		return false
	}
	defer func() { _ = f.Close() }()

	// ServeContent adds Content-Type, Last-Modified and Range support.
	http.ServeContent(c.Writer, c.Request, fi.Name(), fi.ModTime(), f)
	return true
}

// serveRootFileWithStatus is serveRootFile for responses that must keep a
// non-200 status. http.ServeContent always writes 200, so the body is copied
// directly after the status has been committed.
func serveRootFileWithStatus(c *gin.Context, root *os.Root, name string, status int) bool {
	f, fi, ok := openRootFile(root, name)
	if !ok {
		return false
	}
	defer func() { _ = f.Close() }()

	if ctype := mime.TypeByExtension(filepath.Ext(fi.Name())); ctype != "" {
		c.Header("Content-Type", ctype)
	}
	c.Status(status)
	c.Writer.WriteHeaderNow()
	if _, err := io.Copy(c.Writer, f); err != nil {
		slog.Debug("Failed to write static file", "name", name, "error", err)
	}
	return true
}

// openRootFile opens name inside root, rejecting anything that is not a
// regular readable file. The caller closes the returned file.
func openRootFile(root *os.Root, name string) (*os.File, os.FileInfo, bool) {
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, false
	}
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		_ = f.Close()
		return nil, nil, false
	}
	return f, fi, true
}

func isSafeFunctionName(name string) bool {
	if name == "" {
		return false
	}
	if name == "capabilities" {
		return true
	}
	return pgFunctionRe.MatchString(name)
}

// parseBasicAuth parses an HTTP Basic-Auth header value of the form
// "Basic base64(username:password)" and returns the decoded credentials.
// Returns ok=false for any malformed input (wrong scheme, bad base64, no colon).
// The password may itself contain colons — only the first colon is treated as
// the separator, consistent with RFC 7617 §2.
func parseBasicAuth(header string) (username, password string, ok bool) {
	const prefix = "Basic "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", "", false
	}
	payload, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header[len(prefix):]))
	if err != nil {
		return "", "", false
	}
	pair := string(payload)
	// No PostgreSQL login or password can contain a NUL, and lib/pq would
	// send what follows it as a separate startup parameter.
	if strings.IndexByte(pair, 0) >= 0 {
		return "", "", false
	}
	idx := strings.IndexByte(pair, ':')
	if idx < 0 {
		return "", "", false
	}
	return pair[:idx], pair[idx+1:], true
}

func newLoginLimiterFromConfig(cfg *config.Config) *loginLimiter {
	if cfg == nil {
		return newLoginLimiter(5, time.Minute)
	}
	if cfg.LoginRateLimit == 0 {
		return nil
	}
	return newLoginLimiter(cfg.LoginRateLimit, cfg.LoginRateWindow)
}

func newIPLoginLimiterFromConfig(cfg *config.Config) *loginLimiter {
	if cfg == nil {
		return newLoginLimiter(25, time.Minute)
	}
	if cfg.LoginRateLimitPerIP == 0 {
		return nil
	}
	return newLoginLimiter(cfg.LoginRateLimitPerIP, cfg.LoginRateWindow)
}

type loginLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	// maxEntries caps the number of distinct keys tracked. Cleanup is lazy
	// (O(n) once per window), so under a high-cardinality attack (many unique
	// IPs) the map can grow unboundedly without this bound. When full, new
	// keys are rate-limited immediately (fail-closed) rather than admitted.
	maxEntries  int
	entries     map[string][]time.Time
	lastCleanup time.Time

	// inflight counts attempts started with Begin whose outcome is not known
	// yet; released is closed and replaced whenever one of them finishes.
	inflight map[string]int
	released chan struct{}
}

func newLoginLimiter(limit int, window time.Duration) *loginLimiter {
	return &loginLimiter{
		limit:      limit,
		window:     window,
		maxEntries: 100_000,
		entries:    make(map[string][]time.Time),
		inflight:   make(map[string]int),
		released:   make(chan struct{}),
	}
}

func (l *loginLimiter) Allow(key string) bool {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	// Trigger O(n) cleanup in a goroutine so the hot Allow path is never
	// blocked by full-map iteration. We snapshot lastCleanup under the lock,
	// launch the goroutine, and update lastCleanup before releasing — this
	// prevents multiple concurrent cleanups.
	if l.lastCleanup.IsZero() || now.Sub(l.lastCleanup) > l.window {
		l.lastCleanup = now
		go l.cleanup(cutoff)
	}

	var kept []time.Time
	for _, t := range l.entries[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}

	if len(kept) >= l.limit {
		l.entries[key] = kept
		return false
	}

	// New key but map is full — fail closed to prevent unbounded memory growth.
	if _, exists := l.entries[key]; !exists && l.maxEntries > 0 && len(l.entries) >= l.maxEntries {
		return false
	}

	kept = append(kept, now)
	l.entries[key] = kept
	return true
}

// Blocked reports whether key has used up its budget within the current
// window, without recording a new attempt. Together with RecordFailure it
// implements failure-only counting for per-request authentication (Basic
// credentials, Bearer tokens), where every request carries credentials and
// counting successful ones would throttle legitimate clients.
//
// Like Allow it fails closed: an unknown key is reported as blocked when the
// map is already at maxEntries.
func (l *loginLimiter) Blocked(key string) bool {
	cutoff := time.Now().Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	entries, exists := l.entries[key]
	if !exists {
		return l.maxEntries > 0 && len(l.entries) >= l.maxEntries
	}
	n := 0
	for _, t := range entries {
		if t.After(cutoff) {
			n++
		}
	}
	return n >= l.limit
}

// RecordFailure records a failed attempt for key. It is a no-op for a new
// key when the map is full — Blocked already reports such keys as blocked.
func (l *loginLimiter) RecordFailure(key string) {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.lastCleanup.IsZero() || now.Sub(l.lastCleanup) > l.window {
		l.lastCleanup = now
		go l.cleanup(cutoff)
	}

	entries, exists := l.entries[key]
	if !exists && l.maxEntries > 0 && len(l.entries) >= l.maxEntries {
		return
	}
	var kept []time.Time
	for _, t := range entries {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	l.entries[key] = append(kept, now)
}

// Begin reserves a slot for an attempt whose outcome is not known yet, so that
// parallel guesses cannot all pass Blocked before the first failure is
// recorded. Recorded failures plus attempts in flight never exceed the limit:
// when they would, Begin waits for an attempt to finish rather than rejecting
// it, because a burst of valid first requests must not be throttled. It
// returns false when the budget is used up or ctx ends first. Every successful
// Begin must be followed by exactly one End.
func (l *loginLimiter) Begin(ctx context.Context, key string) bool {
	for {
		l.mu.Lock()
		cutoff := time.Now().Add(-l.window)
		entries, exists := l.entries[key]
		failures := 0
		for _, t := range entries {
			if t.After(cutoff) {
				failures++
			}
		}
		if failures >= l.limit ||
			(!exists && l.maxEntries > 0 && len(l.entries) >= l.maxEntries) {
			l.mu.Unlock()
			return false
		}
		if failures+l.inflight[key] < l.limit {
			l.inflight[key]++
			l.mu.Unlock()
			return true
		}
		released := l.released
		l.mu.Unlock()

		select {
		case <-released:
		case <-ctx.Done():
			return false
		}
	}
}

// End releases the slot taken by Begin, recording a failure if the attempt
// failed.
func (l *loginLimiter) End(key string, failed bool) {
	if failed {
		// Before the slot is released, so a waiter cannot slip in between.
		l.RecordFailure(key)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight[key]--; l.inflight[key] <= 0 {
		delete(l.inflight, key)
	}
	close(l.released)
	l.released = make(chan struct{})
}

// authAttemptWait bounds how long a request waits for other attempts with the
// same key to finish before it is answered with 429.
const authAttemptWait = 10 * time.Second

// beginAuthAttempt reserves a slot in the per-IP and per-(IP, username)
// failure budgets. On success the caller must call finish exactly once with
// the outcome.
func (s *Server) beginAuthAttempt(ctx context.Context, clientIP, username string) (finish func(failed bool), ok bool) {
	ctx, cancel := context.WithTimeout(ctx, authAttemptWait)
	defer cancel()

	userKey := clientIP + "|" + username
	if s.ipLoginLimiter != nil && !s.ipLoginLimiter.Begin(ctx, clientIP) {
		return nil, false
	}
	if s.loginLimiter != nil && !s.loginLimiter.Begin(ctx, userKey) {
		if s.ipLoginLimiter != nil {
			s.ipLoginLimiter.End(clientIP, false)
		}
		return nil, false
	}
	return func(failed bool) {
		if s.loginLimiter != nil {
			s.loginLimiter.End(userKey, failed)
		}
		if s.ipLoginLimiter != nil {
			s.ipLoginLimiter.End(clientIP, failed)
		}
	}, true
}

// rateLimitIP is the client address used as a rate-limit key.
func rateLimitIP(c *gin.Context) string { return rateLimitKey(c.ClientIP()) }

// rateLimitKey reduces an IPv6 address to its /64 network: a single host
// normally controls a whole /64, so per-address limits could be sidestepped by
// changing the address for every attempt. IPv4 addresses (also IPv4-mapped
// ones) are used as they are.
func rateLimitKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}

// authThrottled reports whether credential attempts from clientIP (and, when
// username is non-empty, for that username from clientIP) are currently
// blocked by LOGIN_RATE_LIMIT / LOGIN_RATE_LIMIT_PER_IP.
func (s *Server) authThrottled(clientIP, username string) bool {
	if s.ipLoginLimiter != nil && s.ipLoginLimiter.Blocked(clientIP) {
		return true
	}
	if username != "" && s.loginLimiter != nil && s.loginLimiter.Blocked(clientIP+"|"+username) {
		return true
	}
	return false
}

// recordAuthFailure charges a failed credential attempt against the per-IP
// budget. Attempts with a username go through beginAuthAttempt instead.
func (s *Server) recordAuthFailure(clientIP string) {
	if s.ipLoginLimiter != nil {
		s.ipLoginLimiter.RecordFailure(clientIP)
	}
}

// cleanup removes expired entries from the map. Called from a goroutine to
// avoid blocking Allow() callers during full-map iteration.
func (l *loginLimiter) cleanup(cutoff time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, entries := range l.entries {
		var kept []time.Time
		for _, t := range entries {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(l.entries, k)
		} else {
			l.entries[k] = kept
		}
	}
}
