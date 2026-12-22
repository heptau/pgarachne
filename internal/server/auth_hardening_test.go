package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"
	"github.com/heptau/pgarachne/internal/auth"
	"github.com/heptau/pgarachne/internal/config"
)

func TestParseDatabaseName(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"mydb", "mydb", true},
		{`"my-db"`, "my-db", true},
		{`"we""ird"`, `we"ird`, true},
		{"my-db", "", false},
		{`""`, "", false},
		{"\"x\x00user\x00postgres\"", "", false}, // startup-parameter injection
		{"\"a\nb\"", "", false},
	} {
		if got, ok := parseDatabaseName(tc.in); got != tc.want || ok != tc.ok {
			t.Errorf("parseDatabaseName(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseBasicAuthRejectsNUL(t *testing.T) {
	h := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice\x00database\x00other:pw"))
	if _, _, ok := parseBasicAuth(h); ok {
		t.Fatal("a NUL in the credentials must be rejected")
	}
}

func TestRateLimitKey(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.7":            "192.0.2.7",
		"::ffff:192.0.2.7":     "192.0.2.7",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2::1":      "2001:db8:1:2::/64",
		"2001:db8:1:3::1":      "2001:db8:1:3::/64",
		"fe80::1%eth0":         "fe80::/64",
		"":                     "",
	} {
		if got := rateLimitKey(in); got != want {
			t.Errorf("rateLimitKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoginLimiterBeginBoundsParallelAttempts(t *testing.T) {
	l := newLoginLimiter(3, time.Minute)
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		verified int
	)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !l.Begin(context.Background(), "k") {
				return
			}
			time.Sleep(time.Millisecond)
			mu.Lock()
			verified++
			mu.Unlock()
			l.End("k", true)
		}()
	}
	wg.Wait()
	if verified != 3 {
		t.Fatalf("%d failing attempts were let through, want 3", verified)
	}
}

func TestLoginLimiterBeginDoesNotRejectValidBurst(t *testing.T) {
	l := newLoginLimiter(3, time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !l.Begin(context.Background(), "k") {
				t.Error("a burst of successful attempts must not be throttled")
				return
			}
			l.End("k", false)
		}()
	}
	wg.Wait()
	if len(l.inflight) != 0 {
		t.Fatalf("inflight not cleaned up: %v", l.inflight)
	}
}

func TestLoginLimiterBeginHonoursContext(t *testing.T) {
	l := newLoginLimiter(1, time.Minute)
	if !l.Begin(context.Background(), "k") {
		t.Fatal("first attempt must be admitted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if l.Begin(ctx, "k") {
		t.Fatal("must give up when the context ends")
	}
}

func TestIPv6RotationSharesBudget(t *testing.T) {
	cfg := &config.Config{DBHost: "127.0.0.1", DBPort: 1, DBUser: "x", DBSSLMode: "disable",
		JWTSecret: strings.Repeat("a", 32), JWTExpiryHours: 1, MaxRequestBytes: 1 << 20, APIPrefix: "db",
		LoginRateLimit: 5, LoginRateLimitPerIP: 25, LoginRateWindow: time.Minute}
	h := New(cfg).buildRouter()
	codes := map[int]int{}
	for i := 0; i < 20; i++ {
		req := httptest.NewRequest("POST", "/db/x/token", nil)
		req.SetBasicAuth("victim", "guess")
		req.RemoteAddr = fmt.Sprintf("[2001:db8::%x]:1000", i+16)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		codes[w.Code]++
	}
	if codes[http.StatusUnauthorized] != 5 || codes[http.StatusTooManyRequests] != 15 {
		t.Fatalf("codes = %v, want 5x401 and 15x429", codes)
	}
}

// ---------------------------------------------------------------------------
// integration
// ---------------------------------------------------------------------------

// restartServer replaces the env's HTTP server after its config was changed.
func (e *testEnv) restartServer() {
	e.httpServer.Close()
	e.server = New(e.cfg)
	e.httpServer = httptest.NewServer(e.server.buildRouter())
}

// adminDB connects as the test container's superuser; tests that need it are
// skipped against a database set up some other way.
func adminDB(t *testing.T, e *testEnv) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", buildConnStrWithCreds(e.cfg, e.dbName,
		getenvDefault("DB_ADMIN_USER", "postgres"), getenvDefault("DB_ADMIN_PASSWORD", "postgres")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Skipf("no superuser access to the test database: %v", err)
	}
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func callStatus(t *testing.T, url, authHeader, body string) (int, string) {
	t.Helper()
	resp := postJSONRPC(t, url, authHeader, body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func basicHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

const capabilitiesCall = `{"jsonrpc":"2.0","method":"capabilities","id":1}`

// A cached per-user pool must not vouch for a password that was changed.
func TestChangedPasswordIsRefusedDespiteCachedPool(t *testing.T) {
	requireEnforcedPasswordAuth(t).close()
	e := requirePasskeyEnv(t, nil)
	admin := adminDB(t, e.testEnv)

	if code, body := callStatus(t, e.apiURL(), basicHeader(pkUserA, e.testPass), capabilitiesCall); code != http.StatusOK {
		t.Fatalf("warm-up call = %d %s", code, body)
	}
	// A registration started with the still-valid password…
	opts := e.do(t, "POST", "/register/options", pkUserA, "", nil)
	if opts.status != http.StatusOK {
		t.Fatalf("register/options = %d %s", opts.status, opts.body)
	}

	mustExec(t, admin, `ALTER ROLE `+pkUserA+` PASSWORD 'rotated_password'`)
	t.Cleanup(func() { mustExec(t, admin, `ALTER ROLE `+pkUserA+` PASSWORD '`+e.testPass+`'`) })

	// …cannot be finished with it any more.
	parsed, err := virtualwebauthn.ParseAttestationOptions(opts.body)
	if err != nil {
		t.Fatal(err)
	}
	d := newDevice()
	d.auth.Options.UserHandle = []byte(parsed.UserID)
	att := virtualwebauthn.CreateAttestationResponse(e.rp, d.auth, d.cred, *parsed)
	if r := e.do(t, "POST", "/register", pkUserA, "", map[string]any{
		"challenge_id": opts.json(t)["challenge_id"], "credential": json.RawMessage(att),
	}); r.status != http.StatusUnauthorized {
		t.Errorf("register with the old password = %d, want 401", r.status)
	}
	if r := e.do(t, "POST", "/register/options", pkUserA, "", nil); r.status != http.StatusUnauthorized {
		t.Errorf("register/options with the old password = %d, want 401", r.status)
	}
	if r := e.do(t, "GET", "/credentials", pkUserA, "", nil); r.status != http.StatusUnauthorized {
		t.Errorf("credentials with the old password = %d, want 401", r.status)
	}
	req, _ := http.NewRequest("GET", e.sseURL()+"?channels=x", nil)
	req.SetBasicAuth(pkUserA, e.testPass)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("SSE with the old password = %d, want 401", resp.StatusCode)
	}
}

func TestUnknownDatabaseLooksLikeBadToken(t *testing.T) {
	e := requireTestEnv(t)
	defer e.close()
	e.cfg.LoginRateLimitPerIP = 6
	e.restartServer()

	call := func(db string) (int, string) {
		return callStatus(t, e.httpServer.URL+"/"+e.cfg.APIPrefix+"/"+db+"/jsonrpc", "Bearer junk", capabilitiesCall)
	}
	wantCode, wantBody := call(e.dbName)
	if wantCode != http.StatusUnauthorized {
		t.Fatalf("existing database = %d, want 401", wantCode)
	}
	for i := 0; i < 5; i++ {
		if code, body := call(fmt.Sprintf("no_such_db_%d", i)); code != wantCode || body != wantBody {
			t.Fatalf("unknown database = %d %s, want %d %s", code, body, wantCode, wantBody)
		}
	}
	if code, _ := call("no_such_db_6"); code != http.StatusTooManyRequests {
		t.Fatalf("after 6 failures = %d, want 429", code)
	}
}

func TestParallelPasswordGuessesAreThrottled(t *testing.T) {
	e := requireEnforcedPasswordAuth(t)
	defer e.close()
	e.cfg.LoginRateLimit, e.cfg.LoginRateLimitPerIP = 5, 25
	e.restartServer()

	burst := func(n int, pass func(int) string) map[int]int {
		var (
			mu    sync.Mutex
			wg    sync.WaitGroup
			codes = map[int]int{}
		)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, _ := http.NewRequest("POST", e.apiURL(), strings.NewReader(capabilitiesCall))
				req.SetBasicAuth(e.testUser, pass(i))
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
				mu.Lock()
				codes[resp.StatusCode]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		return codes
	}

	if codes := burst(30, func(int) string { return e.testPass }); codes[http.StatusOK] != 30 {
		t.Fatalf("valid burst = %v, want 30x200", codes)
	}
	codes := burst(40, func(i int) string { return fmt.Sprintf("wrong%d", i) })
	if codes[http.StatusUnauthorized] != 5 || codes[http.StatusTooManyRequests] != 35 {
		t.Fatalf("guesses = %v, want 5x401 and 35x429", codes)
	}
}

func TestDatabaseNameWithHyphen(t *testing.T) {
	e := requireTestEnv(t)
	defer e.close()
	admin := adminDB(t, e)
	const name = "pgarachne-hyphen test"
	mustExec(t, admin, `DROP DATABASE IF EXISTS "`+name+`"`)
	mustExec(t, admin, `CREATE DATABASE "`+name+`"`)
	t.Cleanup(func() { mustExec(t, admin, `DROP DATABASE "`+name+`" WITH (FORCE)`) })

	req, _ := http.NewRequest("POST", e.httpServer.URL+"/"+e.cfg.APIPrefix+"/"+url.PathEscape(`"`+name+`"`)+"/token", nil)
	req.SetBasicAuth(e.testUser, e.testPass)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Token string }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("token = %d, %v", resp.StatusCode, err)
	}
	if got := jwtClaims(t, out.Token)["db_name"]; got != name {
		t.Fatalf("db_name = %v, want %q", got, name)
	}
}

func TestSSEStreamEndsWhenJWTExpires(t *testing.T) {
	e := requireTestEnv(t)
	defer e.close()
	e.cfg.JWTLeeway = time.Millisecond
	e.restartServer()

	token, err := auth.Issue(e.cfg.JWTSecret, e.testUser, e.dbName, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := openSSE(t, e, token, "expiry_test")
	defer resp.Body.Close()

	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, resp.Body); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its JWT")
	}
}

func TestAPITokenOfExpiredRoleIsRefused(t *testing.T) {
	e := requireTestEnv(t)
	defer e.close()
	db, err := sql.Open("postgres", buildConnStr(e.cfg, e.dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for role, want := range map[string]int{
		"pgarachne_pk_expired": http.StatusUnauthorized,
		"pgarachne_pk_nologin": http.StatusOK, // gateway-only roles stay supported
	} {
		var token string
		if err := db.QueryRow(`SELECT pgarachne.add_api_token('hardening test', $1)`, role).Scan(&token); err != nil {
			t.Fatal(err)
		}
		code, body := callStatus(t, e.apiURL(), "Bearer "+token, capabilitiesCall)
		mustExec(t, db, `DELETE FROM pgarachne.api_tokens WHERE token_hash = $1`, auth.HashToken(token))
		if code != want {
			t.Errorf("token of %s = %d %s, want %d", role, code, body, want)
		}
	}
}
