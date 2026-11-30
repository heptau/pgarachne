package config

import (
	"strings"
	"testing"
	"time"
)

func clearWebAuthnEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"WEBAUTHN_RP_ID", "WEBAUTHN_RP_DISPLAY_NAME", "WEBAUTHN_RP_ORIGINS", "WEBAUTHN_CHALLENGE_TTL"} {
		t.Setenv(k, "")
	}
}

func TestWebAuthnDisabledByDefault(t *testing.T) {
	setRequiredTestEnv(t)
	clearWebAuthnEnv(t)
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.WebAuthnRPID != "" {
		t.Fatalf("WebAuthnRPID = %q, want empty (feature off)", cfg.WebAuthnRPID)
	}
}

func TestWebAuthnDefaults(t *testing.T) {
	setRequiredTestEnv(t)
	clearWebAuthnEnv(t)
	t.Setenv("WEBAUTHN_RP_ID", "example.com")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.WebAuthnRPDisplayName != "PgArachne" {
		t.Errorf("display name = %q", cfg.WebAuthnRPDisplayName)
	}
	if len(cfg.WebAuthnRPOrigins) != 1 || cfg.WebAuthnRPOrigins[0] != "https://example.com" {
		t.Errorf("origins = %v, want [https://example.com]", cfg.WebAuthnRPOrigins)
	}
	if cfg.WebAuthnChallengeTTL != 2*time.Minute {
		t.Errorf("ttl = %v", cfg.WebAuthnChallengeTTL)
	}
}

func TestWebAuthnLocalhostDefaultOriginIsHTTP(t *testing.T) {
	setRequiredTestEnv(t)
	clearWebAuthnEnv(t)
	t.Setenv("WEBAUTHN_RP_ID", "localhost")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.WebAuthnRPOrigins[0] != "http://localhost" {
		t.Errorf("origins = %v", cfg.WebAuthnRPOrigins)
	}
}

func TestWebAuthnValidation(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		jwt     *string // nil = keep default secret
		wantErr string
	}{
		{"rp id with scheme", map[string]string{"WEBAUTHN_RP_ID": "https://example.com"}, nil, "WEBAUTHN_RP_ID"},
		{"rp id with port", map[string]string{"WEBAUTHN_RP_ID": "example.com:8443"}, nil, "WEBAUTHN_RP_ID"},
		{"rp id is ip", map[string]string{"WEBAUTHN_RP_ID": "127.0.0.1"}, nil, "WEBAUTHN_RP_ID"},
		{"origin http non-local", map[string]string{"WEBAUTHN_RP_ID": "example.com", "WEBAUTHN_RP_ORIGINS": "http://example.com"}, nil, "http is only allowed for localhost"},
		{"origin with path", map[string]string{"WEBAUTHN_RP_ID": "example.com", "WEBAUTHN_RP_ORIGINS": "https://example.com/app"}, nil, "WEBAUTHN_RP_ORIGINS"},
		{"origin outside rp id", map[string]string{"WEBAUTHN_RP_ID": "example.com", "WEBAUTHN_RP_ORIGINS": "https://evil.com"}, nil, "subdomains"},
		{"origin lookalike suffix", map[string]string{"WEBAUTHN_RP_ID": "example.com", "WEBAUTHN_RP_ORIGINS": "https://badexample.com"}, nil, "subdomains"},
		{"ttl too small", map[string]string{"WEBAUTHN_RP_ID": "example.com", "WEBAUTHN_CHALLENGE_TTL": "1s"}, nil, "WEBAUTHN_CHALLENGE_TTL"},
		{"ttl too large", map[string]string{"WEBAUTHN_RP_ID": "example.com", "WEBAUTHN_CHALLENGE_TTL": "1h"}, nil, "WEBAUTHN_CHALLENGE_TTL"},
		{"ttl garbage", map[string]string{"WEBAUTHN_RP_ID": "example.com", "WEBAUTHN_CHALLENGE_TTL": "soon"}, nil, "WEBAUTHN_CHALLENGE_TTL"},
		{"origins without rp id", map[string]string{"WEBAUTHN_RP_ORIGINS": "https://example.com"}, nil, "WEBAUTHN_RP_ID is not"},
		{"rp id without jwt secret", map[string]string{"WEBAUTHN_RP_ID": "example.com"}, strPtr(""), "requires JWT_SECRET"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredTestEnv(t)
			clearWebAuthnEnv(t)
			if tc.jwt != nil {
				t.Setenv("JWT_SECRET", *tc.jwt)
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := Load("")
			if err == nil {
				t.Fatalf("Load succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestWebAuthnSubdomainOriginAccepted(t *testing.T) {
	setRequiredTestEnv(t)
	clearWebAuthnEnv(t)
	t.Setenv("WEBAUTHN_RP_ID", "example.com")
	t.Setenv("WEBAUTHN_RP_ORIGINS", "https://app.example.com, https://example.com:8443")
	t.Setenv("WEBAUTHN_CHALLENGE_TTL", "90s")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.WebAuthnRPOrigins) != 2 || cfg.WebAuthnChallengeTTL != 90*time.Second {
		t.Fatalf("origins=%v ttl=%v", cfg.WebAuthnRPOrigins, cfg.WebAuthnChallengeTTL)
	}
}

func strPtr(s string) *string { return &s }
