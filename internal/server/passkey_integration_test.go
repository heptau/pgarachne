package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/descope/virtualwebauthn"
	"github.com/gin-gonic/gin"
	"github.com/heptau/pgarachne/internal/config"
	"github.com/heptau/pgarachne/internal/database"
)

const (
	pkUserA = "pgarachne_pk_user"
	pkUserB = "pgarachne_pk_other"
)

// pkEnv is the integration environment with passkeys enabled for RP "localhost".
type pkEnv struct {
	*testEnv
	rp virtualwebauthn.RelyingParty
	db *sql.DB
}

func requirePasskeyEnv(t *testing.T, mutate func(*config.Config)) *pkEnv {
	t.Helper()
	env := requireTestEnv(t)
	env.httpServer.Close()
	env.cfg.WebAuthnRPID = "localhost"
	env.cfg.WebAuthnRPDisplayName = "PgArachne test"
	env.cfg.WebAuthnRPOrigins = []string{"http://localhost"}
	env.cfg.WebAuthnChallengeTTL = 120e9
	if mutate != nil {
		mutate(env.cfg)
	}
	srv := New(env.cfg)
	if srv.passkeyInitErr != nil {
		t.Fatalf("passkey init: %v", srv.passkeyInitErr)
	}
	gin.SetMode(gin.TestMode)
	env.server = srv
	env.httpServer = httptest.NewServer(srv.buildRouter())

	db, err := database.GetConnection(env.cfg, env.dbName)
	if err != nil {
		env.close()
		t.Fatalf("service connection: %v", err)
	}
	var installed bool
	if err := db.QueryRow(`SELECT to_regprocedure('pgarachne.passkey_role_ok(name)') IS NOT NULL`).Scan(&installed); err != nil || !installed {
		env.close()
		// Fail, never skip: a skipped suite would hide a missing setup step.
		t.Fatal("sql/passkeys.sql is not applied to the test database (run scripts/setup_test_db.sh)")
	}
	pe := &pkEnv{testEnv: env, db: db, rp: virtualwebauthn.RelyingParty{ID: "localhost", Name: "PgArachne test", Origin: "http://localhost"}}
	pe.cleanup(t)
	t.Cleanup(func() { pe.cleanup(t); env.close() })
	return pe
}

func (e *pkEnv) cleanup(t *testing.T) {
	t.Helper()
	if _, err := e.db.Exec(`DELETE FROM pgarachne.webauthn_users WHERE role_name::text LIKE 'pgarachne\_pk\_%'`); err != nil {
		t.Fatalf("cleanup users: %v", err)
	}
	if _, err := e.db.Exec(`DELETE FROM pgarachne.webauthn_challenges`); err != nil {
		t.Fatalf("cleanup challenges: %v", err)
	}
	if _, err := e.db.Exec(`DELETE FROM pgarachne.webauthn_enrollments`); err != nil {
		t.Fatalf("cleanup enrollments: %v", err)
	}
}

func (e *pkEnv) url(path string) string {
	return e.httpServer.URL + "/" + e.cfg.APIPrefix + "/" + e.dbName + "/passkey" + path
}

type pkResp struct {
	status int
	body   string
}

func (r pkResp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("decode %q: %v", r.body, err)
	}
	return m
}

func (e *pkEnv) do(t *testing.T, method, path string, basicUser, bearer string, body any) pkResp {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.url(path), rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if basicUser != "" {
		req.SetBasicAuth(basicUser, e.testPass)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return pkResp{resp.StatusCode, string(raw)}
}

// device is a virtual authenticator holding one credential.
type device struct {
	auth virtualwebauthn.Authenticator
	cred virtualwebauthn.Credential
	id   string // base64url credential id (after registration)
}

func newDevice() *device {
	return &device{auth: virtualwebauthn.NewAuthenticator(), cred: virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)}
}

// register enrols d for role via the full two-step flow.
func (e *pkEnv) register(t *testing.T, role string, d *device, name string) {
	t.Helper()
	opts := e.do(t, "POST", "/register/options", role, "", nil)
	if opts.status != http.StatusOK {
		t.Fatalf("register/options = %d %s", opts.status, opts.body)
	}
	parsed, err := virtualwebauthn.ParseAttestationOptions(opts.body)
	if err != nil {
		t.Fatalf("parse attestation options: %v", err)
	}
	d.auth.Options.UserHandle = []byte(parsed.UserID)
	att := virtualwebauthn.CreateAttestationResponse(e.rp, d.auth, d.cred, *parsed)
	fin := e.do(t, "POST", "/register", role, "", map[string]any{
		"challenge_id": opts.json(t)["challenge_id"],
		"device_name":  name,
		"credential":   json.RawMessage(att),
	})
	if fin.status != http.StatusCreated {
		t.Fatalf("register = %d %s", fin.status, fin.body)
	}
	d.id = fin.json(t)["credential_id"].(string)
}

// loginOptions starts a discoverable login and returns challenge id + parsed options.
func (e *pkEnv) loginOptions(t *testing.T) (string, *virtualwebauthn.AssertionOptions) {
	t.Helper()
	opts := e.do(t, "POST", "/login/options", "", "", nil)
	if opts.status != http.StatusOK {
		t.Fatalf("login/options = %d %s", opts.status, opts.body)
	}
	parsed, err := virtualwebauthn.ParseAssertionOptions(opts.body)
	if err != nil {
		t.Fatalf("parse assertion options: %v", err)
	}
	return opts.json(t)["challenge_id"].(string), parsed
}

func (e *pkEnv) loginBody(chID string, opts *virtualwebauthn.AssertionOptions, d *device) map[string]any {
	return map[string]any{
		"challenge_id": chID,
		"credential":   json.RawMessage(virtualwebauthn.CreateAssertionResponse(e.rp, d.auth, d.cred, *opts)),
	}
}

func (e *pkEnv) login(t *testing.T, d *device) pkResp {
	t.Helper()
	chID, opts := e.loginOptions(t)
	return e.do(t, "POST", "/login", "", "", e.loginBody(chID, opts, d))
}

func jwtClaims(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPasskeyRegisterLoginFlow(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	d := newDevice()
	e.register(t, pkUserA, d, "Test laptop")

	// Listing shows metadata only — never key material.
	list := e.do(t, "GET", "/credentials", pkUserA, "", nil)
	if list.status != http.StatusOK {
		t.Fatalf("list = %d %s", list.status, list.body)
	}
	for _, forbidden := range []string{"public_key", "publicKey", "credential\":"} {
		if strings.Contains(list.body, forbidden) {
			t.Fatalf("list leaks %q: %s", forbidden, list.body)
		}
	}
	creds := list.json(t)["credentials"].([]any)
	if len(creds) != 1 || creds[0].(map[string]any)["device_name"] != "Test laptop" || creds[0].(map[string]any)["credential_id"] != d.id {
		t.Fatalf("unexpected list: %s", list.body)
	}

	// Login -> same token shape as /token, for the right role, tagged amr=hwk.
	res := e.login(t, d)
	if res.status != http.StatusOK {
		t.Fatalf("login = %d %s", res.status, res.body)
	}
	body := res.json(t)
	if body["token_type"] != "Bearer" || body["expires_in"] == nil {
		t.Fatalf("unexpected login body: %s", res.body)
	}
	token := body["token"].(string)
	claims, err := e.server.jwtSign.Parse(e.cfg.JWTSecret, token)
	if err != nil {
		t.Fatalf("issued JWT does not parse: %v", err)
	}
	if claims.DBRole != pkUserA || claims.DBName != e.dbName {
		t.Fatalf("claims = %+v", claims)
	}
	if amr, _ := jwtClaims(t, token)["amr"].([]any); len(amr) != 1 || amr[0] != "hwk" {
		t.Fatalf("amr = %v, want [hwk]", amr)
	}
	if endpoints, err := fetchCapabilitiesEndpoints(e.testEnv, token); err != nil {
		t.Fatalf("JWT from passkey login rejected by /jsonrpc: %v", err)
	} else {
		_ = endpoints
	}

	// last_used_at is recorded.
	list = e.do(t, "GET", "/credentials", "", token, nil)
	if list.status != http.StatusOK {
		t.Fatalf("list with JWT = %d %s", list.status, list.body)
	}
	if c := list.json(t)["credentials"].([]any)[0].(map[string]any); c["last_used_at"] == nil {
		t.Fatalf("last_used_at not set: %s", list.body)
	}

	// Delete, then the passkey no longer works.
	if del := e.do(t, "DELETE", "/credentials/"+d.id, pkUserA, "", nil); del.status != http.StatusOK {
		t.Fatalf("delete = %d %s", del.status, del.body)
	}
	if res := e.login(t, d); res.status != http.StatusUnauthorized {
		t.Fatalf("login after delete = %d, want 401", res.status)
	}
}

func TestPasskeyPasswordLoginUnchanged(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	token, err := loginAndGetToken(e.testEnv, e.testUser, e.testPass)
	if err != nil {
		t.Skipf("test user not set up: %v", err)
	}
	if amr, _ := jwtClaims(t, token)["amr"].([]any); len(amr) != 1 || amr[0] != "pwd" {
		t.Fatalf("amr = %v, want [pwd]", amr)
	}
}

func TestPasskeyRegistrationRequiresPassword(t *testing.T) {
	e := requirePasskeyEnv(t, nil)

	if res := e.do(t, "POST", "/register/options", "", "", nil); res.status != http.StatusUnauthorized {
		t.Fatalf("no auth = %d, want 401", res.status)
	}
	// A valid session JWT must NOT be enough to enrol an authenticator.
	token, err := loginAndGetToken(e.testEnv, pkUserA, e.testPass)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if res := e.do(t, "POST", "/register/options", "", token, nil); res.status != http.StatusForbidden {
		t.Fatalf("JWT = %d, want 403", res.status)
	}
	if res := e.do(t, "POST", "/register", "", token, map[string]any{"challenge_id": "x", "credential": map[string]any{}}); res.status != http.StatusForbidden {
		t.Fatalf("JWT finish = %d, want 403", res.status)
	}
}

func TestPasskeyRegistrationRejectsWrongPassword(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	req, _ := http.NewRequest("POST", e.url("/register/options"), nil)
	req.SetBasicAuth(pkUserA, "definitely-wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Skip("PostgreSQL accepted a wrong password (trust auth); cannot test")
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d, want 401", resp.StatusCode)
	}
}

func TestPasskeyChallengeIsSingleUse(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	d := newDevice()
	e.register(t, pkUserA, d, "")

	// Replaying a successful assertion fails: the challenge is gone.
	chID, opts := e.loginOptions(t)
	body := e.loginBody(chID, opts, d)
	if res := e.do(t, "POST", "/login", "", "", body); res.status != http.StatusOK {
		t.Fatalf("first login = %d %s", res.status, res.body)
	}
	d.cred.Counter++ // a legitimate authenticator would not repeat; even so the challenge is spent
	if res := e.do(t, "POST", "/login", "", "", body); res.status != http.StatusUnauthorized {
		t.Fatalf("replayed login = %d, want 401", res.status)
	}

	// A failed attempt still burns the challenge.
	chID, opts = e.loginOptions(t)
	if res := e.do(t, "POST", "/login", "", "", map[string]any{"challenge_id": chID, "credential": map[string]any{"id": "x"}}); res.status != http.StatusUnauthorized {
		t.Fatalf("garbage assertion = %d, want 401", res.status)
	}
	d.cred.Counter++
	if res := e.do(t, "POST", "/login", "", "", e.loginBody(chID, opts, d)); res.status != http.StatusUnauthorized {
		t.Fatalf("valid assertion on burnt challenge = %d, want 401", res.status)
	}

	// Expired challenge.
	chID, opts = e.loginOptions(t)
	if _, err := e.db.Exec(`UPDATE pgarachne.webauthn_challenges SET expires_at = now() - interval '1 second' WHERE challenge_id = $1`, chID); err != nil {
		t.Fatal(err)
	}
	d.cred.Counter++
	if res := e.do(t, "POST", "/login", "", "", e.loginBody(chID, opts, d)); res.status != http.StatusUnauthorized {
		t.Fatalf("expired challenge = %d, want 401", res.status)
	}
	var left int
	if err := e.db.QueryRow(`SELECT count(*) FROM pgarachne.webauthn_challenges WHERE challenge_id = $1`, chID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("expired challenge must be deleted when presented (left=%d err=%v)", left, err)
	}

	// Unknown / malformed ids.
	for _, id := range []string{"00000000-0000-0000-0000-000000000000", "not-a-uuid", "'; drop table x; --"} {
		d.cred.Counter++
		if res := e.do(t, "POST", "/login", "", "", e.loginBody(id, opts, d)); res.status != http.StatusUnauthorized {
			t.Fatalf("challenge %q = %d, want 401", id, res.status)
		}
	}

	// A register-flow challenge cannot be redeemed as a login (and vice versa).
	reg := e.do(t, "POST", "/register/options", pkUserA, "", nil)
	d.cred.Counter++
	if res := e.do(t, "POST", "/login", "", "", e.loginBody(reg.json(t)["challenge_id"].(string), opts, d)); res.status != http.StatusUnauthorized {
		t.Fatalf("register challenge used for login = %d, want 401", res.status)
	}
}

func TestPasskeyExpiredRegistrationChallenge(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	d := newDevice()
	opts := e.do(t, "POST", "/register/options", pkUserA, "", nil)
	chID := opts.json(t)["challenge_id"].(string)
	if _, err := e.db.Exec(`UPDATE pgarachne.webauthn_challenges SET expires_at = now() - interval '1 second' WHERE challenge_id = $1`, chID); err != nil {
		t.Fatal(err)
	}
	parsed, _ := virtualwebauthn.ParseAttestationOptions(opts.body)
	d.auth.Options.UserHandle = []byte(parsed.UserID)
	att := virtualwebauthn.CreateAttestationResponse(e.rp, d.auth, d.cred, *parsed)
	res := e.do(t, "POST", "/register", pkUserA, "", map[string]any{"challenge_id": chID, "credential": json.RawMessage(att)})
	if res.status != http.StatusBadRequest {
		t.Fatalf("expired register challenge = %d %s, want 400", res.status, res.body)
	}
}

func TestPasskeyRegistrationChallengeBoundToCaller(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	opts := e.do(t, "POST", "/register/options", pkUserA, "", nil)
	if opts.status != http.StatusOK {
		t.Fatalf("options: %d %s", opts.status, opts.body)
	}
	parsed, _ := virtualwebauthn.ParseAttestationOptions(opts.body)
	d := newDevice()
	d.auth.Options.UserHandle = []byte(parsed.UserID)
	att := virtualwebauthn.CreateAttestationResponse(e.rp, d.auth, d.cred, *parsed)

	// User B tries to finish A's ceremony: refused, and nothing is stored for either.
	res := e.do(t, "POST", "/register", pkUserB, "", map[string]any{
		"challenge_id": opts.json(t)["challenge_id"], "credential": json.RawMessage(att),
	})
	if res.status != http.StatusForbidden {
		t.Fatalf("cross-role finish = %d %s, want 403", res.status, res.body)
	}
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM pgarachne.webauthn_credentials`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("credentials stored = %d (err %v), want 0", n, err)
	}
}

func TestPasskeyDuplicateRegistrationExcluded(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	d := newDevice()
	e.register(t, pkUserA, d, "first")

	opts := e.do(t, "POST", "/register/options", pkUserA, "", nil)
	parsed, err := virtualwebauthn.ParseAttestationOptions(opts.body)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.ExcludeCredentials) != 1 {
		t.Fatalf("excludeCredentials = %v, want the existing credential", parsed.ExcludeCredentials)
	}
	// Forcing the same authenticator through anyway is refused (409).
	att := virtualwebauthn.CreateAttestationResponse(e.rp, d.auth, d.cred, *parsed)
	res := e.do(t, "POST", "/register", pkUserA, "", map[string]any{"challenge_id": opts.json(t)["challenge_id"], "credential": json.RawMessage(att)})
	if res.status != http.StatusConflict {
		t.Fatalf("duplicate = %d %s, want 409", res.status, res.body)
	}
}

func TestPasskeyDeleteForeignCredential(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	a, b := newDevice(), newDevice()
	e.register(t, pkUserA, a, "a")
	e.register(t, pkUserB, b, "b")

	// B tries to delete A's credential: 404, A is unaffected.
	if res := e.do(t, "DELETE", "/credentials/"+a.id, pkUserB, "", nil); res.status != http.StatusNotFound {
		t.Fatalf("foreign delete = %d %s, want 404", res.status, res.body)
	}
	if res := e.login(t, a); res.status != http.StatusOK {
		t.Fatalf("A's passkey must still work: %d %s", res.status, res.body)
	}
	// B's list never shows A's key.
	list := e.do(t, "GET", "/credentials", pkUserB, "", nil)
	if strings.Contains(list.body, a.id) {
		t.Fatalf("B sees A's credential: %s", list.body)
	}
	// Malformed id.
	if res := e.do(t, "DELETE", "/credentials/***", pkUserA, "", nil); res.status != http.StatusBadRequest {
		t.Fatalf("bad id = %d, want 400", res.status)
	}
}

func TestPasskeyLoginRejectedWhenRoleNoLongerMatches(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	d := newDevice()
	e.register(t, pkUserA, d, "")
	if res := e.login(t, d); res.status != http.StatusOK {
		t.Fatalf("baseline login = %d %s", res.status, res.body)
	}

	// Simulate a role dropped and re-created (new OID): the stored OID no longer matches.
	if _, err := e.db.Exec(`UPDATE pgarachne.webauthn_users SET role_oid = (role_oid::text::bigint + 1000000)::text::oid WHERE role_name = $1`, pkUserA); err != nil {
		t.Fatal(err)
	}
	d.cred.Counter++
	if res := e.login(t, d); res.status != http.StatusUnauthorized {
		t.Fatalf("login after role OID change = %d, want 401", res.status)
	}

	// Simulate the handle's role now being a NOLOGIN role.
	if _, err := e.db.Exec(`UPDATE pgarachne.webauthn_users
		SET role_oid = (SELECT oid FROM pg_roles WHERE rolname = 'pgarachne_pk_nologin'), role_name = 'pgarachne_pk_nologin'
		WHERE role_name = $1`, pkUserA); err != nil {
		t.Fatal(err)
	}
	d.cred.Counter++
	if res := e.login(t, d); res.status != http.StatusUnauthorized {
		t.Fatalf("login for NOLOGIN role = %d, want 401", res.status)
	}
}

func TestPasskeyRoleEligibility(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	check := func(role string) (oid sql.NullInt64) {
		t.Helper()
		if err := e.db.QueryRow(`SELECT pgarachne.passkey_role_ok($1)::int8`, role).Scan(&oid); err != nil {
			t.Fatal(err)
		}
		return oid
	}
	if !check(pkUserA).Valid {
		t.Error("regular login role must be eligible")
	}
	for _, role := range []string{"pgarachne_pk_nologin", "pgarachne_pk_expired", "no_such_role_xyz", "postgres"} {
		if check(role).Valid {
			t.Errorf("role %q must not be eligible", role)
		}
	}
	// Superusers are never eligible, whatever the grants look like.
	var super string
	err := e.db.QueryRow(`SELECT rolname FROM pg_roles WHERE rolsuper AND rolcanlogin LIMIT 1`).Scan(&super)
	if err == nil && check(super).Valid {
		t.Errorf("superuser %q must not be eligible", super)
	}
	// Registration is refused for an ineligible role.
	_, err = e.db.Exec(`SELECT * FROM pgarachne.passkey_user_for_role('pgarachne_pk_nologin', '\x00112233445566778899aabbccddeeff')`)
	if err == nil {
		t.Error("passkey_user_for_role must raise for a NOLOGIN role")
	}
}

func TestPasskeyCloneWarningRejected(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	d := newDevice()
	e.register(t, pkUserA, d, "")

	d.cred.Counter = 5
	if res := e.login(t, d); res.status != http.StatusOK {
		t.Fatalf("login counter=5: %d %s", res.status, res.body)
	}
	d.cred.Counter = 6
	if res := e.login(t, d); res.status != http.StatusOK {
		t.Fatalf("login counter=6: %d %s", res.status, res.body)
	}
	d.cred.Counter = 3 // went backwards: cloned authenticator
	if res := e.login(t, d); res.status != http.StatusUnauthorized {
		t.Fatalf("login counter=3 = %d, want 401", res.status)
	}
}

func TestPasskeyZeroCounterAllowed(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	d := newDevice() // synced passkeys (iCloud, Google) always report 0
	e.register(t, pkUserA, d, "")
	for i := 0; i < 3; i++ {
		if res := e.login(t, d); res.status != http.StatusOK {
			t.Fatalf("login #%d with counter 0: %d %s", i, res.status, res.body)
		}
	}
}

func TestPasskeyLoginRateLimit(t *testing.T) {
	// The passkey login budget is 4x LOGIN_RATE_LIMIT_PER_IP.
	e := requirePasskeyEnv(t, func(c *config.Config) { c.LoginRateLimitPerIP = 1 })
	for i := 0; i < 4; i++ {
		if res := e.do(t, "POST", "/login/options", "", "", nil); res.status != http.StatusOK {
			t.Fatalf("options #%d = %d %s", i, res.status, res.body)
		}
	}
	if res := e.do(t, "POST", "/login/options", "", "", nil); res.status != http.StatusTooManyRequests {
		t.Fatalf("5th options = %d, want 429", res.status)
	}
	if res := e.do(t, "POST", "/login", "", "", map[string]any{"challenge_id": "x", "credential": map[string]any{}}); res.status != http.StatusTooManyRequests {
		t.Fatalf("login while throttled = %d, want 429", res.status)
	}
}

func TestPasskeyChallengeTableIsCappedAndSwept(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	ctx := context.Background()
	// Expired rows are swept by the next write.
	if _, err := e.db.ExecContext(ctx, `INSERT INTO pgarachne.webauthn_challenges (flow, session_data, expires_at)
		SELECT 'login', '{}', now() - interval '1 minute' FROM generate_series(1, 5)`); err != nil {
		t.Fatal(err)
	}
	e.do(t, "POST", "/login/options", "", "", nil)
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM pgarachne.webauthn_challenges WHERE expires_at <= now()`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expired rows left = %d (err %v)", n, err)
	}
	// The cap turns into 429.
	_, err := e.db.ExecContext(ctx, `SELECT pgarachne.passkey_challenge_put('login', NULL, '{}', interval '1 minute', 1)`)
	if err == nil {
		t.Fatal("cap of 1 pending challenge must raise on the next put")
	}
}

func TestPasskeyTablesNotReachableByImpersonatedRole(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	tx, err := e.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT set_config('role', $1, true)`, pkUserA); err != nil {
		t.Skipf("cannot SET ROLE: %v", err)
	}
	if _, err := tx.Exec(`SELECT credential FROM pgarachne.webauthn_credentials`); err == nil {
		t.Fatal("impersonated role must not read webauthn_credentials")
	}
	// Savepoint-free: the failed statement aborted the tx; use a fresh one for the function check.
	tx2, err := e.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Rollback() }()
	_, _ = tx2.Exec(`SELECT set_config('role', $1, true)`, pkUserA)
	if _, err := tx2.Exec(`SELECT pgarachne.passkey_delete('x', '\x00')`); err == nil {
		t.Fatal("impersonated role must not execute passkey functions")
	}
}

func TestPasskeyLoginOptionsDoesNotConsumeFailureBudget(t *testing.T) {
	e := requirePasskeyEnv(t, func(c *config.Config) { c.LoginRateLimitPerIP = 2 })
	for i := 0; i < 5; i++ { // more than LOGIN_RATE_LIMIT_PER_IP, within the 4x passkey budget
		if res := e.do(t, "POST", "/login/options", "", "", nil); res.status != http.StatusOK {
			t.Fatalf("options #%d = %d %s", i, res.status, res.body)
		}
	}
	if e.server.ipLoginLimiter.Blocked("127.0.0.1") {
		t.Fatal("login/options must not consume the failure budget that guards password/token guessing")
	}
}

func TestPasskeyUnauthenticatedRoutesHideDatabaseState(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	post := func(db, path string) pkResp {
		req, _ := http.NewRequest("POST", e.httpServer.URL+"/"+e.cfg.APIPrefix+"/"+db+"/passkey"+path, strings.NewReader(`{"challenge_id":"x","credential":{}}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return pkResp{resp.StatusCode, string(b)}
	}
	for _, path := range []string{"/login/options", "/login"} {
		res := post("no_such_database_xyz", path)
		if res.status != http.StatusNotFound || !strings.Contains(res.body, "not available") {
			t.Fatalf("%s on a missing database = %d %s, want generic 404", path, res.status, res.body)
		}
	}
}

func TestPasskeyLimitPerRole(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	for i := 0; i < maxPasskeysPerRole; i++ {
		e.register(t, pkUserA, newDevice(), "")
	}
	if res := e.do(t, "POST", "/register/options", pkUserA, "", nil); res.status != http.StatusConflict {
		t.Fatalf("register/options over the limit = %d %s, want 409", res.status, res.body)
	}
}

func TestPasskeyTouchIsMonotonic(t *testing.T) {
	e := requirePasskeyEnv(t, nil)
	d := newDevice()
	e.register(t, pkUserA, d, "")
	id, _ := base64.RawURLEncoding.DecodeString(d.id)
	touch := func(n int64) bool {
		var ok bool
		if err := e.db.QueryRow(`SELECT pgarachne.passkey_touch($1, '{}'::jsonb, $2)`, id, n).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !touch(8) || touch(7) || !touch(8) || !touch(9) {
		t.Fatal("passkey_touch must accept equal/higher counters and refuse lower ones")
	}
}
