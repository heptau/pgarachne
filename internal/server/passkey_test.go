package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/heptau/pgarachne/internal/config"
)

func passkeyTestConfig(rpID string) *config.Config {
	cfg := &config.Config{
		DBHost: "localhost", DBPort: 5432, DBUser: "pgarachne",
		JWTSecret: "unit-test-secret-0123456789abcdef-0123456789abcdef", JWTExpiryHours: 1,
		APIPrefix: "db", MaxRequestBytes: 1 << 20,
		LoginRateLimit: 5, LoginRateLimitPerIP: 25, LoginRateWindow: 60e9,
	}
	if rpID != "" {
		cfg.WebAuthnRPID = rpID
		cfg.WebAuthnRPDisplayName = "PgArachne"
		cfg.WebAuthnRPOrigins = []string{"https://" + rpID}
		cfg.WebAuthnChallengeTTL = 120e9
	}
	return cfg
}

func doPasskeyReq(t *testing.T, srv *Server, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(method, path, bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.buildRouter().ServeHTTP(rec, req)
	return rec
}

func TestCredentialJSONRoundTrip(t *testing.T) {
	in := webauthn.Credential{
		ID:              []byte{1, 2, 3, 4},
		PublicKey:       []byte{9, 8, 7},
		AttestationType: "none",
		Transport:       []protocol.AuthenticatorTransport{protocol.Internal, protocol.USB},
		Flags: webauthn.CredentialFlags{
			UserPresent: true, UserVerified: true, BackupEligible: true, BackupState: true,
		},
		Authenticator: webauthn.Authenticator{AAGUID: bytes.Repeat([]byte{0xAB}, 16), SignCount: 42},
	}
	raw, err := marshalCredential(&in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out, err := unmarshalCredentials(append(append([]byte("["), raw...), ']'))
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("got %d credentials", len(out))
	}
	got := out[0]
	if !bytes.Equal(got.ID, in.ID) || !bytes.Equal(got.PublicKey, in.PublicKey) ||
		got.Authenticator.SignCount != 42 || !bytes.Equal(got.Authenticator.AAGUID, in.Authenticator.AAGUID) ||
		!reflect.DeepEqual(got.Transport, in.Transport) || got.Flags != in.Flags {
		t.Fatalf("round trip mismatch:\n in=%+v\nout=%+v", in, got)
	}
	// BE/BS flags must survive: go-webauthn rejects a login whose flags changed.
	if !got.Flags.BackupEligible || !got.Flags.BackupState {
		t.Fatalf("backup flags lost: %+v", got.Flags)
	}

	if d := credentialsToDescriptors(out); len(d) != 1 || !bytes.Equal(d[0].CredentialID, in.ID) {
		t.Fatalf("descriptors = %+v", d)
	}
	if c, err := unmarshalCredentials(nil); err != nil || c != nil {
		t.Fatalf("empty input: %v %v", c, err)
	}
	if _, err := unmarshalCredentials([]byte("{not json")); err == nil {
		t.Fatal("garbage must fail")
	}
}

func TestPasskeyUserAdapter(t *testing.T) {
	u := &passkeyUser{handle: []byte("handle-bytes-0123456789abcdef"), role: "alice", database: "mydb"}
	if string(u.WebAuthnID()) != "handle-bytes-0123456789abcdef" {
		t.Fatal("WebAuthnID must be the stored random handle")
	}
	if strings.Contains(string(u.WebAuthnID()), "alice") {
		t.Fatal("user handle must not be derived from the role name")
	}
	if u.WebAuthnName() != "alice@mydb" || u.WebAuthnDisplayName() != "alice @ mydb" {
		t.Fatalf("name=%q display=%q", u.WebAuthnName(), u.WebAuthnDisplayName())
	}
}

func TestValidDeviceName(t *testing.T) {
	if n, ok := validDeviceName("  My iPhone  "); !ok || n != "My iPhone" {
		t.Fatalf("got %q %v", n, ok)
	}
	if _, ok := validDeviceName(strings.Repeat("x", 101)); ok {
		t.Fatal("101 chars must be rejected")
	}
	if _, ok := validDeviceName("bad\x00name"); ok {
		t.Fatal("control chars must be rejected")
	}
	if _, ok := validDeviceName(strings.Repeat("ž", 100)); !ok {
		t.Fatal("100 multi-byte runes must be accepted")
	}
}

func TestNewPasskeyRP(t *testing.T) {
	if rp, err := newPasskeyRP(passkeyTestConfig("")); rp != nil || err != nil {
		t.Fatalf("disabled config: rp=%v err=%v", rp, err)
	}
	rp, err := newPasskeyRP(passkeyTestConfig("example.com"))
	if err != nil || rp == nil {
		t.Fatalf("rp=%v err=%v", rp, err)
	}
	if sel := rp.Config.AuthenticatorSelection; sel.UserVerification != protocol.VerificationRequired ||
		sel.ResidentKey != protocol.ResidentKeyRequirementRequired {
		t.Fatalf("authenticator selection too weak: %+v", sel)
	}
}

func TestPasskeyRoutesDisabled(t *testing.T) {
	srv := New(passkeyTestConfig(""))
	for _, rt := range []struct{ method, path string }{
		{"POST", "/db/x/passkey/register/options"},
		{"POST", "/db/x/passkey/register"},
		{"POST", "/db/x/passkey/login/options"},
		{"POST", "/db/x/passkey/login"},
		{"GET", "/db/x/passkey/credentials"},
		{"DELETE", "/db/x/passkey/credentials/AAAA"},
	} {
		rec := doPasskeyReq(t, srv, rt.method, rt.path, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404 when passkeys are disabled", rt.method, rt.path, rec.Code)
		}
	}
}

func TestPasskeyDisabledWithoutJWT(t *testing.T) {
	cfg := passkeyTestConfig("example.com")
	cfg.JWTSecret = ""
	srv := New(cfg)
	if srv.passkeyEnabled() {
		t.Fatal("passkeys must stay off without JWT_SECRET")
	}
	if rec := doPasskeyReq(t, srv, "POST", "/db/x/passkey/login/options", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

// Registration must never be reachable with a bearer token (JWT or API token):
// no database is needed to refuse it.
func TestPasskeyRegistrationRejectsNonBasicAuth(t *testing.T) {
	srv := New(passkeyTestConfig("example.com"))
	if srv.passkeyInitErr != nil {
		t.Fatalf("init: %v", srv.passkeyInitErr)
	}
	for _, path := range []string{"/db/x/passkey/register/options", "/db/x/passkey/register"} {
		// Without an Authorization header, register/options needs a step-up
		// body (401); register has no body to classify (400).
		want := http.StatusUnauthorized
		if strings.HasSuffix(path, "/register") {
			want = http.StatusBadRequest
		}
		if rec := doPasskeyReq(t, srv, "POST", path, nil); rec.Code != want {
			t.Errorf("%s without auth = %d, want %d", path, rec.Code, want)
		}
		rec := doPasskeyReq(t, srv, "POST", path, map[string]string{"Authorization": "Bearer abc.def.ghi"})
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s with bearer = %d, want 403", path, rec.Code)
		}
	}
}

func TestPasskeyInvalidDatabaseName(t *testing.T) {
	srv := New(passkeyTestConfig("example.com"))
	rec := doPasskeyReq(t, srv, "POST", "/db/bad%20name/passkey/login/options", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestServerRunFailsOnBadWebAuthnConfig(t *testing.T) {
	cfg := passkeyTestConfig("example.com")
	cfg.WebAuthnRPOrigins = nil // webauthn.New requires at least one origin
	srv := New(cfg)
	if srv.passkeyInitErr == nil {
		t.Fatal("expected init error")
	}
	if err := srv.Run(); err == nil || !strings.Contains(err.Error(), "WebAuthn") {
		t.Fatalf("Run() = %v, want WebAuthn configuration error before listening", err)
	}
}

func TestPasskeyTTLDefault(t *testing.T) {
	cfg := passkeyTestConfig("example.com")
	cfg.WebAuthnChallengeTTL = 0
	if got := New(cfg).passkeyTTL(); got != 2*60*1e9 {
		t.Fatalf("ttl = %v, want 2m default", got)
	}
}

func TestPasskeyCORSDeleteOnlyWhenEnabled(t *testing.T) {
	preflight := func(srv *Server) string {
		cfg := srv.Cfg
		cfg.AllowedOrigins = []string{"https://app.example.com"}
		req := httptest.NewRequest("OPTIONS", "/db/x/passkey/credentials/AAAA", nil)
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Access-Control-Request-Method", "DELETE")
		rec := httptest.NewRecorder()
		srv.buildRouter().ServeHTTP(rec, req)
		return rec.Header().Get("Access-Control-Allow-Methods")
	}
	if m := preflight(New(passkeyTestConfig("example.com"))); !strings.Contains(m, "DELETE") {
		t.Fatalf("allow-methods with passkeys = %q", m)
	}
	if m := preflight(New(passkeyTestConfig(""))); strings.Contains(m, "DELETE") {
		t.Fatalf("allow-methods without passkeys = %q, must not include DELETE", m)
	}
}

func TestParseEnrollmentAuth(t *testing.T) {
	valid := "pke_" + strings.Repeat("0123456789abcdef", 4)
	cases := []struct {
		header string
		ok     bool
	}{
		{"Enrollment " + valid, true},
		{"enrollment " + valid, true},
		{"Enrollment   " + valid + " ", true},
		{"Enrollment " + strings.ToUpper(valid), false},
		{"Enrollment " + valid[:len(valid)-1], false},
		{"Enrollment " + valid + "0", false},
		{"Enrollment api_" + valid[4:], false},
		{"Enrollment pke_" + strings.Repeat("z", 64), false},
		{"Bearer " + valid, false},
		{"Enrollment ", false},
		{"", false},
	}
	for _, tc := range cases {
		if got, ok := parseEnrollmentAuth(tc.header); ok != tc.ok || (ok && got != valid) {
			t.Errorf("parseEnrollmentAuth(%q) = %q, %v; want ok=%v", tc.header, got, ok, tc.ok)
		}
	}
	if !hasEnrollmentScheme("Enrollment x") || hasEnrollmentScheme("Basic x") || hasEnrollmentScheme("Enrollmen") {
		t.Error("hasEnrollmentScheme misclassifies headers")
	}
}
