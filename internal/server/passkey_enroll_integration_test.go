package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/descope/virtualwebauthn"
)

// Fixture roles (scripts/setup_test_db.sh):
//   - pgarachne_pk_nopass: LOGIN, no password at all
//   - pgarachne_pk_locked: has a password but is a member of
//     pgarachne_passkey_only, which the Docker test container rejects in
//     pg_hba.conf (scripts/test-initdb-hba.sh)
const (
	pkNoPass = "pgarachne_pk_nopass"
	pkLocked = "pgarachne_pk_locked"
)

// doHeader is like do but sends a raw Authorization header ("" for none).
func (e *pkEnv) doHeader(t *testing.T, method, path, authHeader string, body any) pkResp {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.url(path), rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return pkResp{resp.StatusCode, string(raw)}
}

func (e *pkEnv) basicHeader(user string) string {
	req, _ := http.NewRequest("GET", "http://x", nil)
	req.SetBasicAuth(user, e.testPass)
	return req.Header.Get("Authorization")
}

// issueEnrollment issues a token as an administrator would (the test service
// role is a member of pgarachne_admin).
func (e *pkEnv) issueEnrollment(t *testing.T, role string, revoke bool) string {
	t.Helper()
	var token string
	if err := e.db.QueryRow(`SELECT pgarachne.passkey_enrollment_issue($1, interval '1 hour', $2)`, role, revoke).Scan(&token); err != nil {
		t.Fatalf("issue enrollment for %s: %v", role, err)
	}
	return token
}

// registerOptions runs register/options and returns the response plus the
// attestation options for the authenticator.
func (e *pkEnv) registerOptions(t *testing.T, header string, body any) (pkResp, *virtualwebauthn.AttestationOptions) {
	t.Helper()
	res := e.doHeader(t, "POST", "/register/options", header, body)
	if res.status != http.StatusOK {
		return res, nil
	}
	parsed, err := virtualwebauthn.ParseAttestationOptions(res.body)
	if err != nil {
		t.Fatalf("parse attestation options: %v", err)
	}
	return res, parsed
}

func (e *pkEnv) registerFinish(t *testing.T, header string, opts pkResp, parsed *virtualwebauthn.AttestationOptions, d *device, name string) pkResp {
	t.Helper()
	d.auth.Options.UserHandle = []byte(parsed.UserID)
	att := virtualwebauthn.CreateAttestationResponse(e.rp, d.auth, d.cred, *parsed)
	res := e.doHeader(t, "POST", "/register", header, map[string]any{
		"challenge_id": opts.json(t)["challenge_id"],
		"device_name":  name,
		"credential":   json.RawMessage(att),
	})
	if res.status == http.StatusCreated {
		d.id = res.json(t)["credential_id"].(string)
	}
	return res
}

// registerVia runs the full registration with the given proof; both steps
// must be accepted by the server up to the final response, which is returned.
func (e *pkEnv) registerVia(t *testing.T, header string, optBody any, d *device, name string) pkResp {
	t.Helper()
	opts, parsed := e.registerOptions(t, header, optBody)
	if parsed == nil {
		t.Fatalf("register/options = %d %s", opts.status, opts.body)
	}
	return e.registerFinish(t, header, opts, parsed, d, name)
}

func enrollmentHeader(token string) string { return "Enrollment " + token }

// requireHBABlocksLocked asserts that pg_hba.conf rejects pgarachne_pk_locked.
// Where PostgreSQL is not the Docker test container (trust auth, no reject
// rule) the test is skipped; with PGARACHNE_TEST_HBA=1 (scripts/run_tests.sh)
// a missing rule is a failure instead.
func (e *pkEnv) requireHBABlocksLocked(t *testing.T) {
	t.Helper()
	db, err := sql.Open("postgres", buildConnStrWithCreds(e.cfg, e.dbName, pkLocked, e.testPass))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return
	}
	if os.Getenv("PGARACHNE_TEST_HBA") == "1" {
		t.Fatal("pg_hba.conf does not reject members of pgarachne_passkey_only (see scripts/test-initdb-hba.sh)")
	}
	t.Skip("PostgreSQL does not reject pgarachne_passkey_only in pg_hba.conf (not the Docker test container)")
}

func (e *pkEnv) jsonrpcStatusBasic(t *testing.T, user, password string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", e.apiURL(), strings.NewReader(`{"jsonrpc":"2.0","method":"capabilities","params":{},"id":1}`))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(user, password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestPasskeyEnrollmentWithoutPassword(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	token := e.issueEnrollment(t, pkNoPass, false)
	if !strings.HasPrefix(token, "pke_") || len(token) != enrollmentTokenLen {
		t.Fatalf("unexpected token shape %q", token)
	}
	// Only the hash is stored.
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM pgarachne.webauthn_enrollments WHERE token_hash = $1`, hashEnrollmentToken(token)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("token hash not stored as sha256 (n=%d err=%v)", n, err)
	}

	d := newDevice()
	if res := e.registerVia(t, enrollmentHeader(token), nil, d, "Phone"); res.status != http.StatusCreated {
		t.Fatalf("register with token = %d %s", res.status, res.body)
	}
	res := e.login(t, d)
	if res.status != http.StatusOK {
		t.Fatalf("login = %d %s", res.status, res.body)
	}
	jwt := res.json(t)["token"].(string)
	claims, err := e.server.jwtSign.Parse(e.cfg.JWTSecret, jwt)
	if err != nil || claims.DBRole != pkNoPass {
		t.Fatalf("claims = %+v err=%v", claims, err)
	}
	if _, err := fetchCapabilitiesEndpoints(e.testEnv, jwt); err != nil {
		t.Fatalf("JWT of a password-less role rejected by /jsonrpc: %v", err)
	}
}

func TestPasskeyPasswordBlockedByHBA(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	e.requireHBABlocksLocked(t)

	// Every password path is closed…
	if resp, err := requestToken(e.testEnv, pkLocked, e.testPass); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("/token with password = %d, want 401", resp.StatusCode)
		}
	}
	if st := e.jsonrpcStatusBasic(t, pkLocked, e.testPass); st != http.StatusUnauthorized {
		t.Fatalf("/jsonrpc with Basic = %d, want 401", st)
	}
	if res := e.do(t, "POST", "/register/options", pkLocked, "", nil); res.status != http.StatusUnauthorized {
		t.Fatalf("register/options with Basic = %d, want 401", res.status)
	}

	// …yet a passkey can still be enrolled with a token and used to log in.
	token := e.issueEnrollment(t, pkLocked, false)
	d := newDevice()
	if res := e.registerVia(t, enrollmentHeader(token), nil, d, ""); res.status != http.StatusCreated {
		t.Fatalf("register = %d %s", res.status, res.body)
	}
	res := e.login(t, d)
	if res.status != http.StatusOK {
		t.Fatalf("passkey login = %d %s", res.status, res.body)
	}
	if _, err := fetchCapabilitiesEndpoints(e.testEnv, res.json(t)["token"].(string)); err != nil {
		t.Fatalf("passkey JWT rejected: %v", err)
	}
}

func TestPasskeyEnrollmentTokenIsSingleUse(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	token := e.issueEnrollment(t, pkNoPass, false)
	h := enrollmentHeader(token)

	// Two ceremonies may be started (options only looks the token up)…
	d1, d2 := newDevice(), newDevice()
	opts1, p1 := e.registerOptions(t, h, nil)
	opts2, p2 := e.registerOptions(t, h, nil)
	if p1 == nil || p2 == nil {
		t.Fatalf("options = %d / %d", opts1.status, opts2.status)
	}
	// …but only one can finish.
	if res := e.registerFinish(t, h, opts1, p1, d1, ""); res.status != http.StatusCreated {
		t.Fatalf("first finish = %d %s", res.status, res.body)
	}
	if res := e.registerFinish(t, h, opts2, p2, d2, ""); res.status != http.StatusUnauthorized {
		t.Fatalf("second finish = %d, want 401", res.status)
	}
	// And the token is gone for new ceremonies.
	if res, _ := e.registerOptions(t, h, nil); res.status != http.StatusUnauthorized {
		t.Fatalf("options with used token = %d, want 401", res.status)
	}
}

func TestPasskeyEnrollmentExpiryAndReissue(t *testing.T) {
	e := requirePasskeyEnv(t, nil)

	expired := e.issueEnrollment(t, pkNoPass, false)
	if _, err := e.db.Exec(`UPDATE pgarachne.webauthn_enrollments SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if res, _ := e.registerOptions(t, enrollmentHeader(expired), nil); res.status != http.StatusUnauthorized {
		t.Fatalf("expired token = %d, want 401", res.status)
	}

	// A new token replaces the previous one of the same role.
	first := e.issueEnrollment(t, pkNoPass, false)
	second := e.issueEnrollment(t, pkNoPass, false)
	if res, _ := e.registerOptions(t, enrollmentHeader(first), nil); res.status != http.StatusUnauthorized {
		t.Fatalf("superseded token = %d, want 401", res.status)
	}
	if res, _ := e.registerOptions(t, enrollmentHeader(second), nil); res.status != http.StatusOK {
		t.Fatalf("current token = %d, want 200", res.status)
	}

	// Explicit revocation.
	var revoked bool
	if err := e.db.QueryRow(`SELECT pgarachne.passkey_enrollment_revoke($1)`, pkNoPass).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("revoke = %v err=%v", revoked, err)
	}
	if res, _ := e.registerOptions(t, enrollmentHeader(second), nil); res.status != http.StatusUnauthorized {
		t.Fatalf("revoked token = %d, want 401", res.status)
	}

	// Malformed tokens get the same answer as unknown ones.
	for _, h := range []string{"Enrollment ", "Enrollment nope", "Enrollment pke_" + strings.Repeat("g", 64), "Enrollment " + strings.ToUpper(first)} {
		if res, _ := e.registerOptions(t, h, nil); res.status != http.StatusUnauthorized {
			t.Fatalf("%q = %d, want 401", h, res.status)
		}
	}

	// TTL bounds.
	for _, ttl := range []string{"1 minute", "8 days"} {
		if _, err := e.db.Exec(`SELECT pgarachne.passkey_enrollment_issue($1, $2::interval)`, pkNoPass, ttl); err == nil {
			t.Fatalf("ttl %s accepted", ttl)
		}
	}
}

func TestPasskeyEnrollmentIneligibleRoles(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	for _, role := range []string{"pgarachne_pk_nologin", "pgarachne_pk_expired", "no_such_role_xyz", "postgres"} {
		if _, err := e.db.Exec(`SELECT pgarachne.passkey_enrollment_issue($1)`, role); err == nil {
			t.Fatalf("token issued for ineligible role %q", role)
		}
	}
}

func TestPasskeyEnrollmentBoundToRoleAndMethod(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	tokenA := e.issueEnrollment(t, pkNoPass, false)
	tokenB := e.issueEnrollment(t, pkUserB, false)

	// A challenge issued for role A's token cannot be finished with role B's.
	optsA, pA := e.registerOptions(t, enrollmentHeader(tokenA), nil)
	if pA == nil {
		t.Fatalf("options = %d", optsA.status)
	}
	if res := e.registerFinish(t, enrollmentHeader(tokenB), optsA, pA, newDevice(), ""); res.status != http.StatusUnauthorized {
		t.Fatalf("foreign token = %d, want 401", res.status)
	}

	// A challenge issued under Basic cannot be finished with a token, and
	// the other way round; the token survives the mismatch.
	tokenC := e.issueEnrollment(t, pkNoPass, false)
	basicOpts, basicParsed := e.registerOptions(t, e.basicHeader(pkUserA), nil)
	if basicParsed == nil {
		t.Fatalf("basic options = %d", basicOpts.status)
	}
	if res := e.registerFinish(t, enrollmentHeader(tokenC), basicOpts, basicParsed, newDevice(), ""); res.status != http.StatusForbidden {
		t.Fatalf("basic challenge with token = %d, want 403", res.status)
	}
	tokOpts, tokParsed := e.registerOptions(t, enrollmentHeader(tokenC), nil)
	if tokParsed == nil {
		t.Fatalf("token still valid? options = %d", tokOpts.status)
	}
	if res := e.registerFinish(t, e.basicHeader(pkUserA), tokOpts, tokParsed, newDevice(), ""); res.status != http.StatusForbidden {
		t.Fatalf("token challenge with Basic = %d, want 403", res.status)
	}
}

func TestPasskeyEnrollmentRevokeExisting(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	old := newDevice()
	e.register(t, pkUserA, old, "lost phone")

	token := e.issueEnrollment(t, pkUserA, true)
	fresh := newDevice()
	if res := e.registerVia(t, enrollmentHeader(token), nil, fresh, "new phone"); res.status != http.StatusCreated {
		t.Fatalf("recovery register = %d %s", res.status, res.body)
	}
	if res := e.login(t, old); res.status != http.StatusUnauthorized {
		t.Fatalf("revoked passkey login = %d, want 401", res.status)
	}
	if res := e.login(t, fresh); res.status != http.StatusOK {
		t.Fatalf("new passkey login = %d %s", res.status, res.body)
	}
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM pgarachne.passkey_list($1)`, pkUserA).Scan(&n); err != nil || n != 1 {
		t.Fatalf("passkeys after recovery = %d (err=%v), want 1", n, err)
	}
}

func TestPasskeyEnrollmentFunctionsRestricted(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	e.issueEnrollment(t, pkNoPass, false)
	for _, q := range []string{
		`SELECT pgarachne.passkey_enrollment_issue('pgarachne_pk_user')`,
		`SELECT pgarachne.passkey_enrollment_revoke('pgarachne_pk_nopass')`,
		`SELECT * FROM pgarachne.passkey_enrollment_peek('\x00')`,
		`SELECT * FROM pgarachne.passkey_enrollment_take('00000000-0000-0000-0000-000000000000', '\x00')`,
		`SELECT * FROM pgarachne.webauthn_enrollments`,
	} {
		tx, err := e.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`SELECT set_config('role', $1, true)`, pkUserA); err != nil {
			_ = tx.Rollback()
			t.Skipf("cannot SET ROLE: %v", err)
		}
		if _, err := tx.Exec(q); err == nil {
			_ = tx.Rollback()
			t.Fatalf("impersonated role could run: %s", q)
		}
		_ = tx.Rollback()
	}
}

func TestPasskeyEnrollmentTokenNotAcceptedElsewhere(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	token := e.issueEnrollment(t, pkNoPass, false)
	h := enrollmentHeader(token)

	if res := e.doHeader(t, "GET", "/credentials", h, nil); res.status != http.StatusUnauthorized {
		t.Fatalf("/passkey/credentials = %d, want 401", res.status)
	}
	for _, path := range []string{e.apiURL(), strings.TrimSuffix(e.apiURL(), "/jsonrpc") + "/token"} {
		req, _ := http.NewRequest("POST", path, strings.NewReader(`{"jsonrpc":"2.0","method":"capabilities","params":{},"id":1}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", h)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s = %d, want 401", path, resp.StatusCode)
		}
	}
	// The failed attempts did not use the token up.
	if res, _ := e.registerOptions(t, h, nil); res.status != http.StatusOK {
		t.Fatalf("token after misuse = %d, want 200", res.status)
	}
}

func TestPasskeyStepUp(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	first := newDevice()
	e.register(t, pkUserA, first, "laptop")

	stepUp := func(d *device) map[string]any {
		chID, opts := e.loginOptions(t)
		return map[string]any{"step_up": e.loginBody(chID, opts, d)}
	}

	// No Authorization header, no step-up: rejected.
	if res := e.doHeader(t, "POST", "/register/options", "", nil); res.status != http.StatusUnauthorized {
		t.Fatalf("bare options = %d, want 401", res.status)
	}
	// Assertion by an unknown authenticator: rejected.
	if res := e.doHeader(t, "POST", "/register/options", "", stepUp(newDevice())); res.status != http.StatusUnauthorized {
		t.Fatalf("unknown device step-up = %d, want 401", res.status)
	}
	// Garbage credential: rejected.
	chID, _ := e.loginOptions(t)
	if res := e.doHeader(t, "POST", "/register/options", "", map[string]any{"step_up": map[string]any{"challenge_id": chID, "credential": map[string]any{"id": "x"}}}); res.status != http.StatusUnauthorized {
		t.Fatalf("garbage step-up = %d, want 401", res.status)
	}

	// A valid assertion of the existing passkey authorises the new one…
	body := stepUp(first)
	second := newDevice()
	if res := e.registerVia(t, "", body, second, "phone"); res.status != http.StatusCreated {
		t.Fatalf("step-up register = %d %s", res.status, res.body)
	}
	// …exactly once: the login challenge is spent.
	if res := e.doHeader(t, "POST", "/register/options", "", body); res.status != http.StatusUnauthorized {
		t.Fatalf("replayed step-up = %d, want 401", res.status)
	}
	for _, d := range []*device{first, second} {
		if res := e.login(t, d); res.status != http.StatusOK {
			t.Fatalf("login = %d %s", res.status, res.body)
		}
	}
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM pgarachne.passkey_list($1)`, pkUserA).Scan(&n); err != nil || n != 2 {
		t.Fatalf("passkeys = %d (err=%v), want 2", n, err)
	}

	// A bearer token never works, step-up body or not.
	jwt := e.login(t, first).json(t)["token"].(string)
	if res := e.do(t, "POST", "/register/options", "", jwt, stepUp(first)); res.status != http.StatusForbidden {
		t.Fatalf("JWT + step-up = %d, want 403", res.status)
	}

	// A challenge issued under Basic cannot be finished without credentials.
	basicOpts, basicParsed := e.registerOptions(t, e.basicHeader(pkUserA), nil)
	if basicParsed == nil {
		t.Fatalf("basic options = %d", basicOpts.status)
	}
	if res := e.registerFinish(t, "", basicOpts, basicParsed, newDevice(), ""); res.status != http.StatusForbidden {
		t.Fatalf("basic challenge without credentials = %d, want 403", res.status)
	}
	// And a step-up challenge cannot be finished with another user's Basic credentials.
	suOpts, suParsed := e.registerOptions(t, "", stepUp(first))
	if suParsed == nil {
		t.Fatalf("step-up options = %d", suOpts.status)
	}
	if res := e.registerFinish(t, e.basicHeader(pkUserB), suOpts, suParsed, newDevice(), ""); res.status != http.StatusForbidden {
		t.Fatalf("step-up challenge with foreign Basic = %d, want 403", res.status)
	}
}
