package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
)

// Registering a passkey without a password.
//
// A role whose password is blocked (pg_hba.conf reject, or PASSWORD NULL)
// cannot use HTTP Basic, so registration accepts two more proofs besides it:
//
//   - an enrollment token (Authorization: Enrollment pke_…) issued by an
//     administrator with pgarachne.passkey_enrollment_issue — one-time, short
//     lived, bound to one role, stored hashed. For a first passkey or recovery.
//   - a step-up assertion: a fresh login assertion of one of the role's
//     existing passkeys, sent in the body of register/options. For adding
//     another passkey.
//
// A JWT or API token is never accepted (a stolen session must not be able to
// enrol its own authenticator). The proof used at register/options is stored
// with the challenge (auth_method) and register must present the same kind.

const (
	authMethodBasic      = "basic"
	authMethodEnrollment = "enrollment"
	authMethodStepUp     = "stepup"

	enrollmentScheme      = "Enrollment "
	enrollmentTokenPrefix = "pke_"
	// "pke_" + 64 hex characters (see passkey_enrollment_issue).
	enrollmentTokenLen = len(enrollmentTokenPrefix) + 64
)

// parseEnrollmentAuth extracts a well-formed enrollment token from an
// Authorization header value.
func parseEnrollmentAuth(header string) (string, bool) {
	if len(header) <= len(enrollmentScheme) || !strings.EqualFold(header[:len(enrollmentScheme)], enrollmentScheme) {
		return "", false
	}
	token := strings.TrimSpace(header[len(enrollmentScheme):])
	if len(token) != enrollmentTokenLen || !strings.HasPrefix(token, enrollmentTokenPrefix) {
		return "", false
	}
	for _, r := range token[len(enrollmentTokenPrefix):] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return "", false
		}
	}
	return token, true
}

// hasEnrollmentScheme reports whether the header claims the Enrollment scheme
// (also when the token is missing: HTTP strips the trailing space).
func hasEnrollmentScheme(header string) bool {
	return strings.EqualFold(header, strings.TrimSpace(enrollmentScheme)) ||
		(len(header) >= len(enrollmentScheme) && strings.EqualFold(header[:len(enrollmentScheme)], enrollmentScheme))
}

// hashEnrollmentToken is the value stored in webauthn_enrollments.token_hash
// (SQL: sha256(convert_to(token, 'UTF8'))).
func hashEnrollmentToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// registerProof says who may register and how they proved it.
type registerProof struct {
	method       string
	role         string
	enrollmentID string
}

// passkeyThrottled charges the unauthenticated-passkey budget and reports
// whether the caller is over it (and has been answered with 429).
func (s *Server) passkeyThrottled(c *gin.Context, event string) bool {
	ip := c.ClientIP()
	if (s.passkeyLimiter != nil && !s.passkeyLimiter.Allow(ip)) || s.authThrottled(ip, "") {
		recordPasskeyEvent(event, "rate_limited")
		jsonError(c, http.StatusTooManyRequests, 0, "Too many attempts. Please try again later.")
		return true
	}
	return false
}

// enrollmentInvalid answers every bad-token case identically and charges the
// failure to the caller's IP.
func (s *Server) enrollmentInvalid(c *gin.Context, event string) {
	recordPasskeyEvent(event, "enrollment_invalid")
	s.recordAuthFailure(c.ClientIP(), "")
	jsonError(c, http.StatusUnauthorized, 0, "Invalid or expired enrollment token")
}

// authorizeRegisterOptions decides who is asking to register a passkey. On
// success it returns the proof and the service-role pool; otherwise the
// response has been written.
func (s *Server) authorizeRegisterOptions(ctx context.Context, c *gin.Context, databaseName string) (registerProof, *sql.DB, bool) {
	header := c.GetHeader("Authorization")
	switch {
	case header == "":
		return s.authorizeStepUp(ctx, c, databaseName)
	case hasEnrollmentScheme(header):
		return s.authorizeEnrollmentOptions(ctx, c, databaseName, header)
	default:
		role, ok := s.requireBasicRole(c, databaseName)
		if !ok {
			return registerProof{}, nil, false
		}
		db, err := s.passkeyDB(databaseName)
		if err != nil {
			slog.Error("Database connection failed", "database", databaseName, "error", err)
			jsonError(c, http.StatusServiceUnavailable, 0, "Database connection failed")
			return registerProof{}, nil, false
		}
		return registerProof{method: authMethodBasic, role: role}, db, true
	}
}

func (s *Server) authorizeEnrollmentOptions(ctx context.Context, c *gin.Context, databaseName, header string) (registerProof, *sql.DB, bool) {
	if s.passkeyThrottled(c, "register_options") {
		return registerProof{}, nil, false
	}
	token, ok := parseEnrollmentAuth(header)
	if !ok {
		s.enrollmentInvalid(c, "register_options")
		return registerProof{}, nil, false
	}
	db, err := s.passkeyDB(databaseName)
	if err != nil {
		slog.Warn("Passkey enrollment: database connection failed", "database", databaseName, "error", err)
		passkeyUnavailable(c)
		return registerProof{}, nil, false
	}
	var id, role string
	err = db.QueryRowContext(ctx,
		`SELECT enrollment_id::text, role_name FROM pgarachne.passkey_enrollment_peek($1)`,
		hashEnrollmentToken(token),
	).Scan(&id, &role)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		s.enrollmentInvalid(c, "register_options")
		return registerProof{}, nil, false
	case err != nil && isPasskeyMissingObject(err):
		slog.Error("Passkey SQL objects missing — apply sql/passkeys.sql", "database", databaseName, "error", err)
		passkeyUnavailable(c)
		return registerProof{}, nil, false
	case err != nil:
		writePasskeyDBError(c, "register_options.peek", err)
		return registerProof{}, nil, false
	}
	return registerProof{method: authMethodEnrollment, role: role, enrollmentID: id}, db, true
}

// authorizeStepUp handles register/options without an Authorization header:
// the body must carry a login assertion of one of the role's passkeys.
func (s *Server) authorizeStepUp(ctx context.Context, c *gin.Context, databaseName string) (registerProof, *sql.DB, bool) {
	var body struct {
		StepUp *passkeyFinishRequest `json:"step_up"`
	}
	if err := json.NewDecoder(c.Request.Body).Decode(&body); err != nil ||
		body.StepUp == nil || body.StepUp.ChallengeID == "" || len(body.StepUp.Credential) == 0 {
		jsonError(c, http.StatusUnauthorized, 0, "Authorization header is missing")
		return registerProof{}, nil, false
	}
	if s.passkeyThrottled(c, "stepup") {
		return registerProof{}, nil, false
	}
	db, err := s.passkeyDB(databaseName)
	if err != nil {
		slog.Warn("Passkey step-up: database connection failed", "database", databaseName, "error", err)
		passkeyUnavailable(c)
		return registerProof{}, nil, false
	}
	out, err := s.verifyPasskeyAssertion(ctx, db, databaseName, body.StepUp.ChallengeID, body.StepUp.Credential)
	if err != nil {
		recordPasskeyEvent("stepup", "error")
		if isPasskeyMissingObject(err) {
			slog.Error("Passkey SQL objects missing — apply sql/passkeys.sql", "database", databaseName, "error", err)
			passkeyUnavailable(c)
			return registerProof{}, nil, false
		}
		writePasskeyDBError(c, assertionOp(err, "stepup"), err)
		return registerProof{}, nil, false
	}
	if out.reason != "" {
		recordPasskeyEvent("stepup", out.reason)
		s.recordAuthFailure(c.ClientIP(), "")
		slog.Warn("Passkey step-up failed", append([]any{"result", out.reason, "database", databaseName}, out.attrs...)...)
		jsonError(c, http.StatusUnauthorized, 0, "Passkey authentication failed")
		return registerProof{}, nil, false
	}
	recordPasskeyEvent("stepup", "success")
	return registerProof{method: authMethodStepUp, role: out.role}, db, true
}

// authorizeRegisterFinish classifies the proof presented at register. Basic
// credentials are verified here; the other two are verified against the
// challenge (and, for tokens, consumed) by the handler.
func (s *Server) authorizeRegisterFinish(c *gin.Context, databaseName string) (method, basicRole string, tokenHash []byte, ok bool) {
	header := c.GetHeader("Authorization")
	switch {
	case header == "":
		if s.passkeyThrottled(c, "register") {
			return "", "", nil, false
		}
		return authMethodStepUp, "", nil, true
	case hasEnrollmentScheme(header):
		if s.passkeyThrottled(c, "register") {
			return "", "", nil, false
		}
		token, valid := parseEnrollmentAuth(header)
		if !valid {
			s.enrollmentInvalid(c, "register")
			return "", "", nil, false
		}
		return authMethodEnrollment, "", hashEnrollmentToken(token), true
	default:
		role, valid := s.requireBasicRole(c, databaseName)
		return authMethodBasic, role, nil, valid
	}
}

// takeEnrollment consumes the enrollment token the challenge was issued for.
func (s *Server) takeEnrollment(ctx context.Context, c *gin.Context, db *sql.DB, enrollmentID string, tokenHash []byte) (role string, revokeExisting, ok bool) {
	if _, err := uuid.Parse(enrollmentID); err != nil {
		s.enrollmentInvalid(c, "register")
		return "", false, false
	}
	err := db.QueryRowContext(ctx,
		`SELECT role_name, revoke_existing FROM pgarachne.passkey_enrollment_take($1::uuid, $2)`,
		enrollmentID, tokenHash,
	).Scan(&role, &revokeExisting)
	if errors.Is(err, sql.ErrNoRows) {
		s.enrollmentInvalid(c, "register")
		return "", false, false
	}
	if err != nil {
		recordPasskeyEvent("register", "error")
		writePasskeyDBError(c, "register.enrollment", err)
		return "", false, false
	}
	return role, revokeExisting, true
}

// ---------------------------------------------------------------------------
// assertion verification (shared by login and step-up)
// ---------------------------------------------------------------------------

// assertionOutcome is the result of verifying a login assertion: either the
// authenticated role, or a short failure reason (callers answer with one
// uniform 401 and log the attributes).
type assertionOutcome struct {
	role   string
	reason string
	attrs  []any
}

// passkeyOpError tags an infrastructure error with the operation it came from.
type passkeyOpError struct {
	op  string
	err error
}

func (e *passkeyOpError) Error() string { return e.op + ": " + e.err.Error() }
func (e *passkeyOpError) Unwrap() error { return e.err }

func assertionOp(err error, fallback string) string {
	var oe *passkeyOpError
	if errors.As(err, &oe) {
		return oe.op
	}
	return fallback
}

// verifyPasskeyAssertion consumes a login challenge and verifies the
// authenticator's assertion against the stored credentials, updating the
// signature counter. A non-nil error is an infrastructure failure.
func (s *Server) verifyPasskeyAssertion(ctx context.Context, db *sql.DB, databaseName, challengeID string, credential json.RawMessage) (assertionOutcome, error) {
	challenge, found, err := takeChallenge(ctx, db, challengeID, passkeyFlowLogin)
	if err != nil {
		return assertionOutcome{}, &passkeyOpError{"login.take", err}
	}
	if !found {
		return assertionOutcome{reason: "invalid_challenge"}, nil
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(credential)
	if err != nil {
		return assertionOutcome{reason: "unparsable", attrs: []any{"error", err}}, nil
	}

	var role string
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		var (
			roleName string
			raw      []byte
		)
		err := db.QueryRowContext(ctx,
			`SELECT role_name, credentials FROM pgarachne.passkey_find_for_login($1)`, userHandle,
		).Scan(&roleName, &raw)
		if err != nil {
			return nil, err // sql.ErrNoRows: unknown user or role no longer eligible
		}
		creds, err := unmarshalCredentials(raw)
		if err != nil {
			return nil, err
		}
		role = roleName
		return &passkeyUser{handle: userHandle, role: roleName, database: databaseName, credentials: creds}, nil
	}
	_, cred, err := s.passkeys.ValidatePasskeyLogin(handler, challenge.session, parsed)
	if err != nil {
		if isPasskeyMissingObject(err) {
			return assertionOutcome{}, &passkeyOpError{"login.validate", err}
		}
		return assertionOutcome{reason: "verification_failed", attrs: []any{"error", err}}, nil
	}
	if role == "" || cred == nil {
		return assertionOutcome{reason: "no_role"}, nil
	}
	// A counter that did not advance (non-zero counters only) means the
	// credential may have been cloned.
	if cred.Authenticator.CloneWarning {
		return assertionOutcome{reason: "clone_warning", attrs: []any{"role", role}}, nil
	}

	credJSON, err := marshalCredential(cred)
	if err != nil {
		return assertionOutcome{}, &passkeyOpError{"login.marshal", err}
	}
	var stored bool
	if err := db.QueryRowContext(ctx, `SELECT pgarachne.passkey_touch($1, $2::jsonb, $3)`,
		cred.ID, string(credJSON), int64(cred.Authenticator.SignCount)).Scan(&stored); err != nil {
		return assertionOutcome{}, &passkeyOpError{"login.touch", err}
	}
	if !stored {
		// The credential vanished, or a concurrent login already stored a
		// higher counter: treat it like a counter regression.
		return assertionOutcome{reason: "stale_counter", attrs: []any{"role", role}}, nil
	}
	return assertionOutcome{role: role}, nil
}
