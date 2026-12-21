package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
	"github.com/heptau/pgarachne/internal/config"
	"github.com/heptau/pgarachne/internal/database"
	"github.com/lib/pq"
)

// Passkeys (WebAuthn / FIDO2).
//
// A passkey login is an alternative way to obtain the same session JWT that
// POST …/token hands out for HTTP Basic credentials; everything after that
// (auth middleware, SET LOCAL ROLE, function calls) is unchanged.
//
// Security model, in short:
//   - A passkey is bound to a PostgreSQL role (sql/passkeys.sql). Eligibility
//     (login-capable, not superuser, not expired, switchable) is decided in SQL
//     by pgarachne.passkey_role_ok on every registration and every login.
//   - Registering a passkey requires one of three proofs — HTTP Basic
//     credentials, a one-time enrollment token issued by an administrator
//     (Authorization: Enrollment pke_…), or a step-up assertion of an already
//     registered passkey — and never a JWT or API token, so a stolen
//     short-lived session cannot be turned into permanent access by enrolling
//     an attacker's authenticator. See passkey_enroll.go.
//   - Challenges live in PostgreSQL, are single-use (deleted when fetched, even
//     if verification then fails) and expire after WEBAUTHN_CHALLENGE_TTL.
//   - All passkey SQL is executed by the service role; the functions are not
//     executable by `public` or by any impersonated role.

const (
	passkeyFlowRegister = "register"
	passkeyFlowLogin    = "login"

	// maxPasskeyDeviceName bounds the optional label (also a CHECK in SQL).
	maxPasskeyDeviceName = 100

	// maxPendingLoginChallenges caps unauthenticated login/options rows.
	maxPendingLoginChallenges = 10000

	passkeyDBTimeout = 5 * time.Second
)

// maxPasskeysPerRole bounds how many passkeys one role may register (also
// enforced in SQL by passkey_add_credential).
const maxPasskeysPerRole = 20

// errPasskeyNotInstalled marks a database where sql/passkeys.sql was not applied.
var errPasskeyNotInstalled = errors.New("passkey support is not installed in this database")

// newPasskeyRP builds the WebAuthn relying party from configuration. It
// returns (nil, nil) when passkeys are not configured.
func newPasskeyRP(cfg *config.Config) (*webauthn.WebAuthn, error) {
	if cfg.WebAuthnRPID == "" {
		return nil, nil
	}
	ttl := cfg.WebAuthnChallengeTTL
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	timeout := webauthn.TimeoutConfig{Enforce: true, Timeout: ttl, TimeoutUVD: ttl}
	return webauthn.New(&webauthn.Config{
		RPID:                  cfg.WebAuthnRPID,
		RPDisplayName:         cfg.WebAuthnRPDisplayName,
		RPOrigins:             cfg.WebAuthnRPOrigins,
		AttestationPreference: protocol.PreferNoAttestation,
		// A passkey is the only factor here, so require a discoverable
		// credential and user verification (biometric / PIN).
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			RequireResidentKey: protocol.ResidentKeyRequired(),
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			UserVerification:   protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{Login: timeout, Registration: timeout},
	})
}

// passkeyEnabled is the single switch for all /passkey/* routes, like
// jwtEnabled for /token: they need both the relying party and the JWT secret.
func (s *Server) passkeyEnabled() bool {
	return s.passkeys != nil && s.jwtEnabled()
}

func (s *Server) registerPasskeyRoutes(router *gin.Engine) {
	base := "/" + s.Cfg.APIPrefix + "/:database/passkey"
	router.POST(base+"/register/options", s.handlePasskeyRegisterOptions)
	router.POST(base+"/register", s.handlePasskeyRegister)
	router.POST(base+"/login/options", s.handlePasskeyLoginOptions)
	router.POST(base+"/login", s.handlePasskeyLogin)
	router.GET(base+"/credentials", s.handlePasskeyList)
	router.DELETE(base+"/credentials/:credential_id", s.handlePasskeyDelete)
}

// passkeyUser adapts a PostgreSQL role to webauthn.User. The WebAuthn user
// handle is the random value stored in pgarachne.webauthn_users, never derived
// from the role name.
type passkeyUser struct {
	handle      []byte
	role        string
	database    string
	credentials []webauthn.Credential
}

func (u *passkeyUser) WebAuthnID() []byte { return u.handle }

// The name/display name are what the authenticator shows when the user picks
// a passkey. Passkeys are per database but the RP ID is per server, so the
// database name is part of the label.
func (u *passkeyUser) WebAuthnName() string        { return u.role + "@" + u.database }
func (u *passkeyUser) WebAuthnDisplayName() string { return u.role + " @ " + u.database }
func (u *passkeyUser) WebAuthnCredentials() []webauthn.Credential {
	return u.credentials
}

// marshalCredential / unmarshalCredentials convert between go-webauthn's
// Credential and the jsonb stored in pgarachne.webauthn_credentials. The whole
// struct is stored (not individual columns) so BE/BS flags, AAGUID, transports
// and future library fields survive round trips.
func marshalCredential(c *webauthn.Credential) ([]byte, error) { return json.Marshal(c) }

func unmarshalCredentials(raw []byte) ([]webauthn.Credential, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var creds []webauthn.Credential
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, fmt.Errorf("decode stored credentials: %w", err)
	}
	return creds, nil
}

// credentialsToDescriptors builds the excludeCredentials list for registration.
func credentialsToDescriptors(creds []webauthn.Credential) []protocol.CredentialDescriptor {
	out := make([]protocol.CredentialDescriptor, 0, len(creds))
	for i := range creds {
		out = append(out, creds[i].Descriptor())
	}
	return out
}

// validDeviceName trims and validates the optional device label.
func validDeviceName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > maxPasskeyDeviceName {
		return "", false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	return name, true
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// passkeyPrologue performs the checks every passkey route shares and returns
// the database name.
func (s *Server) passkeyPrologue(c *gin.Context) (string, bool) {
	databaseName := c.Param("database")
	if !isSafeDatabaseName(databaseName) {
		jsonError(c, http.StatusBadRequest, 0, "Invalid database name")
		return "", false
	}
	if !s.passkeyEnabled() {
		jsonError(c, http.StatusNotFound, -32601,
			"Passkeys are disabled: WEBAUTHN_RP_ID and JWT_SECRET must both be configured")
		return "", false
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	return databaseName, true
}

// passkeyTTL is the lifetime of a started ceremony, with the same default
// newPasskeyRP applies, so a Config built without config.Load still works.
func (s *Server) passkeyTTL() time.Duration {
	if s.Cfg.WebAuthnChallengeTTL > 0 {
		return s.Cfg.WebAuthnChallengeTTL
	}
	return 2 * time.Minute
}

// newPasskeyLoginLimiter builds the budget for the unauthenticated passkey
// login routes. It is separate from (and 4x larger than) the per-IP failure
// budget: login/options is called on every visit of a login page, so it must
// not eat the budget that guards password and token guessing. Nil when
// LOGIN_RATE_LIMIT_PER_IP is 0 (limits disabled).
func newPasskeyLoginLimiter(cfg *config.Config) *loginLimiter {
	if cfg == nil || cfg.LoginRateLimitPerIP == 0 {
		return nil
	}
	return newLoginLimiter(cfg.LoginRateLimitPerIP*4, cfg.LoginRateWindow)
}

// passkeyUnavailable is the single answer the unauthenticated routes give when
// the database cannot serve passkeys — it does not exist, is unreachable, or
// lacks sql/passkeys.sql — so callers cannot tell those cases apart.
func passkeyUnavailable(c *gin.Context) {
	jsonError(c, http.StatusNotFound, 0, "Passkey login is not available for this database")
}

// isPasskeyMissingObject reports a "module not installed" SQL error.
func isPasskeyMissingObject(err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return false
	}
	switch pqErr.Code {
	case "42883", "42P01", "3F000":
		return true
	}
	return false
}

// passkeyDB returns the service-role pool for the database.
func (s *Server) passkeyDB(databaseName string) (*sql.DB, error) {
	return database.GetConnection(s.Cfg, databaseName)
}

func passkeyCtx(c *gin.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(c.Request.Context(), passkeyDBTimeout)
}

// writePasskeyDBError maps a failed passkey SQL call to an HTTP response.
func writePasskeyDBError(c *gin.Context, op string, err error) {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		switch pqErr.Code {
		case "42883", "42P01", "3F000": // undefined_function / undefined_table / invalid_schema_name
			slog.Error("Passkey SQL objects missing — apply sql/passkeys.sql", "op", op, "error", err)
			jsonError(c, http.StatusServiceUnavailable, 0, errPasskeyNotInstalled.Error())
			return
		case "42501": // insufficient_privilege: role not eligible, or the service role lacks EXECUTE
			jsonError(c, http.StatusForbidden, 0, "This role cannot use passkeys")
			return
		case "54000": // program_limit_exceeded: too many passkeys for the role
			jsonError(c, http.StatusConflict, 0, "Too many passkeys registered for this user; delete one first")
			return
		case "53400": // configuration_limit_exceeded: too many pending challenges
			jsonError(c, http.StatusTooManyRequests, 0, "Too many pending passkey requests. Please try again later.")
			return
		}
	}
	slog.Error("Passkey database error", "op", op, "error", err)
	jsonError(c, http.StatusInternalServerError, 0, "Internal passkey error")
}

// putChallenge stores session data and returns the new challenge id.
// authMethod / enrollmentID record how a registration was authorised (see
// the auth* constants); login challenges use authMethodBasic and no enrollment.
func putChallenge(ctx context.Context, db *sql.DB, flow, role string, session *webauthn.SessionData, ttl time.Duration, authMethod, enrollmentID string) (string, error) {
	data, err := json.Marshal(session)
	if err != nil {
		return "", err
	}
	var roleArg, enrollArg any
	if role != "" {
		roleArg = role
	}
	if enrollmentID != "" {
		enrollArg = enrollmentID
	}
	var id string
	err = db.QueryRowContext(ctx,
		`SELECT pgarachne.passkey_challenge_put($1, $2, $3::jsonb, make_interval(secs => $4), $5, $6, $7::uuid)`,
		flow, roleArg, string(data), ttl.Seconds(), maxPendingLoginChallenges, authMethod, enrollArg,
	).Scan(&id)
	return id, err
}

// takenChallenge is a consumed challenge.
type takenChallenge struct {
	role         string
	session      webauthn.SessionData
	authMethod   string
	enrollmentID string
}

// takeChallenge atomically consumes a challenge. found is false for an
// unknown, already used, expired or wrong-flow challenge.
func takeChallenge(ctx context.Context, db *sql.DB, id, flow string) (ch takenChallenge, found bool, err error) {
	if _, perr := uuid.Parse(id); perr != nil {
		return ch, false, nil
	}
	var (
		roleNull   sql.NullString
		raw        []byte
		method     string
		enrollNull sql.NullString
	)
	err = db.QueryRowContext(ctx,
		`SELECT role_name, session_data, auth_method, enrollment_id::text FROM pgarachne.passkey_challenge_take($1::uuid, $2)`, id, flow,
	).Scan(&roleNull, &raw, &method, &enrollNull)
	if errors.Is(err, sql.ErrNoRows) {
		return ch, false, nil
	}
	if err != nil {
		return ch, false, err
	}
	if err := json.Unmarshal(raw, &ch.session); err != nil {
		return ch, false, fmt.Errorf("decode session data: %w", err)
	}
	ch.role, ch.authMethod, ch.enrollmentID = roleNull.String, method, enrollNull.String
	return ch, true, nil
}

// requireBasicRole authenticates the caller with HTTP Basic credentials only
// and returns the (PostgreSQL) role they belong to. It is used by passkey
// registration, which must never be reachable with a bearer token.
func (s *Server) requireBasicRole(c *gin.Context, databaseName string) (string, bool) {
	username, _, ok := parseBasicAuth(c.GetHeader("Authorization"))
	if !ok {
		if c.GetHeader("Authorization") == "" {
			jsonError(c, http.StatusUnauthorized, 0, "Authorization header is missing")
		} else {
			jsonError(c, http.StatusForbidden, 0,
				"Passkey registration requires password authentication (HTTP Basic), not a token")
		}
		return "", false
	}
	if _, _, err := s.authenticateForDatabase(c, databaseName); err != nil {
		var af *authFailure
		if errors.As(err, &af) {
			jsonError(c, af.status, 0, af.message)
		} else {
			jsonError(c, http.StatusUnauthorized, 0, "Authentication failed")
		}
		return "", false
	}
	return username, true
}

// authenticatedRole authenticates with any supported method and returns the
// PostgreSQL role the caller acts as.
func (s *Server) authenticatedRole(c *gin.Context, databaseName string) (string, bool) {
	_, role, err := s.authenticateForDatabase(c, databaseName)
	if err != nil {
		var af *authFailure
		if errors.As(err, &af) {
			jsonError(c, af.status, 0, af.message)
		} else {
			jsonError(c, http.StatusUnauthorized, 0, "Authentication failed")
		}
		return "", false
	}
	if role == "" { // direct (Basic) auth: the role is the username
		username, _, _ := parseBasicAuth(c.GetHeader("Authorization"))
		role = username
	}
	return role, role != ""
}

// loadPasskeyUser returns the WebAuthn user for a role, creating its handle on
// first use. It fails with 42501 for roles that may not use passkeys.
func (s *Server) loadPasskeyUser(ctx context.Context, db *sql.DB, role, databaseName string) (*passkeyUser, error) {
	newHandle := make([]byte, 32)
	if _, err := rand.Read(newHandle); err != nil {
		return nil, err
	}
	var (
		handle []byte
		raw    []byte
	)
	if err := db.QueryRowContext(ctx,
		`SELECT user_handle, credentials FROM pgarachne.passkey_user_for_role($1, $2)`, role, newHandle,
	).Scan(&handle, &raw); err != nil {
		return nil, err
	}
	creds, err := unmarshalCredentials(raw)
	if err != nil {
		return nil, err
	}
	return &passkeyUser{handle: handle, role: role, database: databaseName, credentials: creds}, nil
}

// ---------------------------------------------------------------------------
// registration
// ---------------------------------------------------------------------------

// POST /passkey/register/options — begin enrolling a passkey. The caller
// proves who they are with Basic credentials, an enrollment token or a
// step-up assertion (see authorizeRegisterOptions).
func (s *Server) handlePasskeyRegisterOptions(c *gin.Context) {
	databaseName, ok := s.passkeyPrologue(c)
	if !ok {
		return
	}
	ctx, cancel := passkeyCtx(c)
	defer cancel()

	proof, db, ok := s.authorizeRegisterOptions(ctx, c, databaseName)
	if !ok {
		recordPasskeyEvent("register_options", "denied")
		return
	}
	role := proof.role

	user, err := s.loadPasskeyUser(ctx, db, role, databaseName)
	if err != nil {
		recordPasskeyEvent("register_options", "error")
		writePasskeyDBError(c, "register_options.user", err)
		return
	}
	// A recovery token (revoke_existing) replaces all passkeys, so the limit
	// that matters is the one after the replacement.
	if len(user.credentials) >= maxPasskeysPerRole && proof.method != authMethodEnrollment {
		recordPasskeyEvent("register_options", "limit")
		jsonError(c, http.StatusConflict, 0, "Too many passkeys registered for this user; delete one first")
		return
	}
	creation, session, err := s.passkeys.BeginRegistration(user,
		webauthn.WithExclusions(credentialsToDescriptors(user.credentials)))
	if err != nil {
		recordPasskeyEvent("register_options", "error")
		slog.Error("BeginRegistration failed", "error", err)
		jsonError(c, http.StatusInternalServerError, 0, "Internal passkey error")
		return
	}
	id, err := putChallenge(ctx, db, passkeyFlowRegister, role, session, s.passkeyTTL(), proof.method, proof.enrollmentID)
	if err != nil {
		recordPasskeyEvent("register_options", "error")
		writePasskeyDBError(c, "register_options.put", err)
		return
	}
	recordPasskeyEvent("register_options", "success")
	c.JSON(http.StatusOK, gin.H{"challenge_id": id, "publicKey": creation.Response})
}

type passkeyFinishRequest struct {
	ChallengeID string          `json:"challenge_id"`
	DeviceName  string          `json:"device_name"`
	Credential  json.RawMessage `json:"credential"`
}

// POST /passkey/register — verify the authenticator's response and store the key.
func (s *Server) handlePasskeyRegister(c *gin.Context) {
	databaseName, ok := s.passkeyPrologue(c)
	if !ok {
		return
	}
	ctx, cancel := passkeyCtx(c)
	defer cancel()

	method, basicRole, tokenHash, ok := s.authorizeRegisterFinish(c, databaseName)
	if !ok {
		recordPasskeyEvent("register", "denied")
		return
	}
	var req passkeyFinishRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.ChallengeID == "" || len(req.Credential) == 0 {
		jsonError(c, http.StatusBadRequest, 0, "challenge_id and credential are required")
		return
	}
	deviceName, ok := validDeviceName(req.DeviceName)
	if !ok {
		jsonError(c, http.StatusBadRequest, 0, "Invalid device_name")
		return
	}
	db, err := s.passkeyDB(databaseName)
	if err != nil {
		slog.Error("Database connection failed", "database", databaseName, "error", err)
		if method == authMethodBasic {
			jsonError(c, http.StatusServiceUnavailable, 0, "Database connection failed")
		} else {
			passkeyUnavailable(c)
		}
		return
	}

	// The challenge is consumed first, so it is single-use whatever happens next.
	challenge, found, err := takeChallenge(ctx, db, req.ChallengeID, passkeyFlowRegister)
	if err != nil {
		recordPasskeyEvent("register", "error")
		writePasskeyDBError(c, "register.take", err)
		return
	}
	if !found {
		recordPasskeyEvent("register", "invalid_challenge")
		jsonError(c, http.StatusBadRequest, 0, "Passkey challenge is invalid or expired")
		return
	}
	// The challenge must have been issued under the same kind of proof.
	if challenge.authMethod != method {
		slog.Warn("Passkey registration challenge issued under another authorisation", "method", method, "challenge_method", challenge.authMethod)
		recordPasskeyEvent("register", "method_mismatch")
		jsonError(c, http.StatusForbidden, 0, "Passkey challenge does not belong to this user")
		return
	}
	role, replaceExisting := challenge.role, false
	switch method {
	case authMethodBasic:
		// …and to this very caller.
		if challenge.role != basicRole {
			slog.Warn("Passkey registration challenge belongs to another role", "caller", basicRole, "challenge_role", challenge.role)
			recordPasskeyEvent("register", "role_mismatch")
			jsonError(c, http.StatusForbidden, 0, "Passkey challenge does not belong to this user")
			return
		}
	case authMethodEnrollment:
		// Consume the token before verifying anything: it works once, and a
		// failed attempt burns it (the administrator issues a new one).
		tokenRole, revoke, ok := s.takeEnrollment(ctx, c, db, challenge.enrollmentID, tokenHash)
		if !ok {
			return
		}
		if tokenRole != challenge.role {
			recordPasskeyEvent("register", "role_mismatch")
			jsonError(c, http.StatusForbidden, 0, "Passkey challenge does not belong to this user")
			return
		}
		replaceExisting = revoke
	case authMethodStepUp:
		// The challenge was only handed out after a fresh assertion by one of
		// this role's passkeys; it carries the role.
	}

	user, err := s.loadPasskeyUser(ctx, db, role, databaseName)
	if err != nil {
		recordPasskeyEvent("register", "error")
		writePasskeyDBError(c, "register.user", err)
		return
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(req.Credential)
	if err != nil {
		recordPasskeyEvent("register", "invalid")
		slog.Warn("Passkey registration response unparsable", "role", role, "error", err)
		jsonError(c, http.StatusBadRequest, 0, "Invalid passkey response")
		return
	}
	credential, err := s.passkeys.CreateCredential(user, challenge.session, parsed)
	if err != nil {
		recordPasskeyEvent("register", "invalid")
		slog.Warn("Passkey registration verification failed", "role", role, "error", err)
		jsonError(c, http.StatusBadRequest, 0, "Passkey registration failed")
		return
	}
	credJSON, err := marshalCredential(credential)
	if err != nil {
		recordPasskeyEvent("register", "error")
		slog.Error("Marshal credential failed", "error", err)
		jsonError(c, http.StatusInternalServerError, 0, "Internal passkey error")
		return
	}
	if _, err := db.ExecContext(ctx,
		`SELECT pgarachne.passkey_add_credential($1, $2, $3, $4::jsonb, $5, $6, $7)`,
		role, user.handle, credential.ID, string(credJSON), int64(credential.Authenticator.SignCount), deviceName, replaceExisting,
	); err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			recordPasskeyEvent("register", "duplicate")
			jsonError(c, http.StatusConflict, 0, "This passkey is already registered")
			return
		}
		recordPasskeyEvent("register", "error")
		writePasskeyDBError(c, "register.add", err)
		return
	}
	recordPasskeyEvent("register", "success")
	slog.Info("Passkey registered", "role", role, "database", databaseName, "method", method, "replaced_existing", replaceExisting)
	c.JSON(http.StatusCreated, gin.H{
		"credential_id": base64.RawURLEncoding.EncodeToString(credential.ID),
		"device_name":   deviceName,
	})
}

// ---------------------------------------------------------------------------
// login
// ---------------------------------------------------------------------------

// POST /passkey/login/options — unauthenticated; begins a discoverable login.
func (s *Server) handlePasskeyLoginOptions(c *gin.Context) {
	databaseName, ok := s.passkeyPrologue(c)
	if !ok {
		return
	}
	// Unauthenticated, opens a DB pool and writes a row: charge the passkey
	// login budget before touching the database.
	if s.passkeyLimiter != nil && !s.passkeyLimiter.Allow(c.ClientIP()) {
		recordPasskeyEvent("login_options", "rate_limited")
		jsonError(c, http.StatusTooManyRequests, 0, "Too many login attempts. Please try again later.")
		return
	}
	db, err := s.passkeyDB(databaseName)
	if err != nil {
		slog.Warn("Passkey login: database connection failed", "database", databaseName, "error", err)
		passkeyUnavailable(c)
		return
	}
	ctx, cancel := passkeyCtx(c)
	defer cancel()

	assertion, session, err := s.passkeys.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		recordPasskeyEvent("login_options", "error")
		slog.Error("BeginDiscoverableLogin failed", "error", err)
		jsonError(c, http.StatusInternalServerError, 0, "Internal passkey error")
		return
	}
	id, err := putChallenge(ctx, db, passkeyFlowLogin, "", session, s.passkeyTTL(), authMethodBasic, "")
	if err != nil {
		recordPasskeyEvent("login_options", "error")
		if isPasskeyMissingObject(err) {
			slog.Error("Passkey SQL objects missing — apply sql/passkeys.sql", "database", databaseName, "error", err)
			passkeyUnavailable(c)
			return
		}
		writePasskeyDBError(c, "login_options.put", err)
		return
	}
	recordPasskeyEvent("login_options", "success")
	c.JSON(http.StatusOK, gin.H{"challenge_id": id, "publicKey": assertion.Response})
}

// POST /passkey/login — unauthenticated; verifies the assertion and issues the JWT.
func (s *Server) handlePasskeyLogin(c *gin.Context) {
	databaseName, ok := s.passkeyPrologue(c)
	if !ok {
		return
	}
	ip := c.ClientIP()
	if s.passkeyLimiter != nil && !s.passkeyLimiter.Allow(ip) {
		recordPasskeyEvent("login", "rate_limited")
		jsonError(c, http.StatusTooManyRequests, 0, "Too many login attempts. Please try again later.")
		return
	}
	if s.authThrottled(ip, "") {
		recordPasskeyEvent("login", "rate_limited")
		jsonError(c, http.StatusTooManyRequests, 0, "Too many login attempts. Please try again later.")
		return
	}
	// Every failure looks the same to the caller; detail goes to the log.
	fail := func(result string, args ...any) {
		recordPasskeyEvent("login", result)
		recordLoginResult("invalid")
		s.recordAuthFailure(ip, "")
		slog.Warn("Passkey login failed", append([]any{"result", result, "database", databaseName}, args...)...)
		jsonError(c, http.StatusUnauthorized, 0, "Passkey authentication failed")
	}

	var req passkeyFinishRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.ChallengeID == "" || len(req.Credential) == 0 {
		jsonError(c, http.StatusBadRequest, 0, "challenge_id and credential are required")
		return
	}
	db, err := s.passkeyDB(databaseName)
	if err != nil {
		slog.Warn("Passkey login: database connection failed", "database", databaseName, "error", err)
		passkeyUnavailable(c)
		return
	}
	ctx, cancel := passkeyCtx(c)
	defer cancel()

	out, err := s.verifyPasskeyAssertion(ctx, db, databaseName, req.ChallengeID, req.Credential)
	if err != nil {
		recordPasskeyEvent("login", "error")
		if isPasskeyMissingObject(err) {
			slog.Error("Passkey SQL objects missing — apply sql/passkeys.sql", "database", databaseName, "error", err)
			passkeyUnavailable(c)
			return
		}
		writePasskeyDBError(c, assertionOp(err, "login"), err)
		return
	}
	if out.reason != "" {
		fail(out.reason, out.attrs...)
		return
	}

	if s.issueSessionToken(c, out.role, databaseName, []string{"hwk"}) {
		recordPasskeyEvent("login", "success")
	} else {
		recordPasskeyEvent("login", "error")
	}
}

// ---------------------------------------------------------------------------
// key management
// ---------------------------------------------------------------------------

// GET /passkey/credentials — the caller's registered passkeys (no key material).
func (s *Server) handlePasskeyList(c *gin.Context) {
	databaseName, ok := s.passkeyPrologue(c)
	if !ok {
		return
	}
	role, ok := s.authenticatedRole(c, databaseName)
	if !ok {
		return
	}
	db, err := s.passkeyDB(databaseName)
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, 0, "Database connection failed")
		return
	}
	ctx, cancel := passkeyCtx(c)
	defer cancel()

	rows, err := db.QueryContext(ctx,
		`SELECT credential_id, device_name, created_at, last_used_at FROM pgarachne.passkey_list($1)`, role)
	if err != nil {
		writePasskeyDBError(c, "list", err)
		return
	}
	defer rows.Close()

	type item struct {
		CredentialID string     `json:"credential_id"`
		DeviceName   string     `json:"device_name"`
		CreatedAt    time.Time  `json:"created_at"`
		LastUsedAt   *time.Time `json:"last_used_at"`
	}
	out := []item{}
	for rows.Next() {
		var (
			id       []byte
			name     sql.NullString
			created  time.Time
			lastUsed sql.NullTime
		)
		if err := rows.Scan(&id, &name, &created, &lastUsed); err != nil {
			writePasskeyDBError(c, "list.scan", err)
			return
		}
		it := item{CredentialID: base64.RawURLEncoding.EncodeToString(id), DeviceName: name.String, CreatedAt: created}
		if lastUsed.Valid {
			t := lastUsed.Time
			it.LastUsedAt = &t
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		writePasskeyDBError(c, "list.rows", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"credentials": out})
}

// DELETE /passkey/credentials/:credential_id — remove one of the caller's passkeys.
// A credential that belongs to another role is indistinguishable from a
// missing one (404), and is never touched.
func (s *Server) handlePasskeyDelete(c *gin.Context) {
	databaseName, ok := s.passkeyPrologue(c)
	if !ok {
		return
	}
	role, ok := s.authenticatedRole(c, databaseName)
	if !ok {
		return
	}
	id, err := base64.RawURLEncoding.DecodeString(c.Param("credential_id"))
	if err != nil || len(id) == 0 || len(id) > 1024 {
		jsonError(c, http.StatusBadRequest, 0, "Invalid credential_id")
		return
	}
	db, err := s.passkeyDB(databaseName)
	if err != nil {
		jsonError(c, http.StatusServiceUnavailable, 0, "Database connection failed")
		return
	}
	ctx, cancel := passkeyCtx(c)
	defer cancel()

	var deleted bool
	if err := db.QueryRowContext(ctx, `SELECT pgarachne.passkey_delete($1, $2)`, role, id).Scan(&deleted); err != nil {
		recordPasskeyEvent("delete", "error")
		writePasskeyDBError(c, "delete", err)
		return
	}
	if !deleted {
		recordPasskeyEvent("delete", "not_found")
		jsonError(c, http.StatusNotFound, 0, "Passkey not found")
		return
	}
	recordPasskeyEvent("delete", "success")
	slog.Info("Passkey deleted", "role", role, "database", databaseName)
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}
