package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"log/slog"
)

type Config struct {
	DBHost        string
	DBPort        int
	DBUser        string
	DBSSLMode     string
	DBSSLRootCert string
	DBSSLCert     string
	DBSSLKey      string
	// DB connection pool tuning. Zero values are replaced with defaults.
	DBMaxOpenConns    int
	DBMaxIdleConns    int
	DBConnMaxLifetime time.Duration
	DBConnMaxIdleTime time.Duration
	HTTPPort          string
	JWTSecret         string
	JWTExpiryHours    int
	// JWTIssuer, if non-empty, is written into the "iss" claim of issued
	// tokens and required to match exactly on every Parse. Empty means
	// no issuer check.
	JWTIssuer string
	// JWTAudience, if non-empty, is written into the "aud" claim of issued
	// tokens and required to match on every Parse. Empty means no audience
	// check.
	JWTAudience string
	// JWTLeeway is the clock-skew tolerance applied to exp / nbf / iat
	// validation. Zero means use auth.DefaultClockSkew (30s).
	JWTLeeway       time.Duration
	AllowedOrigins  []string
	StaticFilesPath string
	LogLevel        string
	LogOutput       string
	LoginRateLimit  int
	// LoginRateLimitPerIP caps login attempts per client IP regardless of the
	// attempted username, so rotating usernames does not buy a fresh budget
	// (credential spraying / username enumeration). Zero disables the check.
	// Defaults to 5× LoginRateLimit.
	LoginRateLimitPerIP int
	LoginRateWindow     time.Duration
	TrustedProxies      []string
	MaxRequestBytes     int64
	// FileMaxBytes / FileMaxEntries cap the total uncompressed payload and the
	// row count a /file response may contain. The gateway buffers rows from
	// PostgreSQL, so these bound memory per request.
	FileMaxBytes      int64
	FileMaxEntries    int
	MetricsEnabled    bool
	MetricsListenAddr string
	SSEMaxChannels    int
	SSEHeartbeat      time.Duration
	SSEIdleTimeout    time.Duration
	SSEMaxClients     int
	SSEClientBuffer   int
	SSESendTimeout    time.Duration
	// MCPSQLErrorDetail controls whether MCP tool/resource errors include the
	// raw PostgreSQL error message. Detailed errors help LLM agents
	// self-correct, but they can leak schema details (table and constraint
	// names, RAISE text) to any authenticated caller. Default false — generic
	// messages, matching the JSON-RPC endpoint.
	MCPSQLErrorDetail bool
	// DirectPoolLimit caps the number of distinct (user, password, dbname)
	// connection pools created for Basic-Auth direct credentials.
	DirectPoolLimit int
	// APIPrefix is the first path segment for all database endpoints.
	// Defaults to "db", giving routes like /db/:database/jsonrpc and /db/:database/sse.
	// Set to any value that suits the deployment, e.g. "api".
	APIPrefix string

	// WebAuthnRPID enables passkey login when non-empty (it also requires
	// JWT_SECRET: a passkey login ends in the same JWT as POST …/token). It is
	// the WebAuthn Relying Party ID — a bare hostname, e.g. "example.com".
	WebAuthnRPID string
	// WebAuthnRPDisplayName is the human-readable RP name shown by authenticators.
	WebAuthnRPDisplayName string
	// WebAuthnRPOrigins lists the browser origins allowed to run ceremonies
	// (scheme + host [+ port], e.g. "https://app.example.com"). Never derived
	// from request headers.
	WebAuthnRPOrigins []string
	// WebAuthnChallengeTTL is how long a started ceremony stays valid.
	WebAuthnChallengeTTL time.Duration
}

const (
	// minJWTSecretLength is the minimum accepted JWT_SECRET length in bytes.
	// 32 bytes matches the 256-bit output size of HMAC-SHA256.
	minJWTSecretLength = 32
	// jwtSecretPlaceholder is the example value shipped in
	// config/example.pgarachne.env; it must never be used for real signing.
	jwtSecretPlaceholder = "CHANGE_THIS_TO_A_SECURE_SECRET_KEY"
)

// Search paths for configuration
// 1. Explicitly provided path (flag)
// 2. Current directory: ./pgarachne.env
// 3. User config: $XDG_CONFIG_HOME/pgarachne/pgarachne.env (or ~/.config/...)
// 4. System config: /etc/pgarachne/pgarachne.env

func Load(configPath string) (*Config, error) {
	loadedFile := ""

	if configPath != "" {
		// 1. Explicit path
		if err := godotenv.Load(configPath); err != nil {
			return nil, fmt.Errorf("failed to load config file '%s': %w", configPath, err)
		}
		loadedFile = configPath
	} else {
		// Automatic search
		searchPaths := []string{
			"pgarachne.env", // Current dir
		}

		// User Config
		configHome := os.Getenv("XDG_CONFIG_HOME")
		if configHome == "" {
			homeDir, err := os.UserHomeDir()
			if err == nil {
				configHome = filepath.Join(homeDir, ".config")
			}
		}
		if configHome != "" {
			searchPaths = append(searchPaths, filepath.Join(configHome, "pgarachne", "pgarachne.env"))
		}

		// System Config
		searchPaths = append(searchPaths, "/etc/pgarachne/pgarachne.env")

		// Try to load first existing
		for _, path := range searchPaths {
			// Search paths are built from a hardcoded filename, the
			// operator's own XDG_CONFIG_HOME/home dir, and a fixed system
			// path — not from remote or attacker-controlled input.
			if _, err := os.Stat(path); err == nil { //nolint:gosec // G703: operator-controlled config search path
				if err := godotenv.Load(path); err != nil {
					slog.Warn("Found config file but failed to parse it, skipping", "path", path, "error", err)
					continue
				}
				loadedFile = path
				break
			}
		}
	}

	if loadedFile != "" {
		slog.Info("Loaded configuration", "config_file", loadedFile)
	} else {
		slog.Info("No configuration file found in standard locations. Using environment variables only.")
	}

	cfg := &Config{}

	cfg.DBHost = os.Getenv("DB_HOST")
	cfg.DBUser = os.Getenv("DB_USER")
	cfg.HTTPPort = os.Getenv("HTTP_PORT")
	cfg.JWTSecret = os.Getenv("JWT_SECRET")

	// Secure by default: require TLS to PostgreSQL unless the operator
	// explicitly opts out (DB_SSLMODE=disable for local/dev setups).
	cfg.DBSSLMode = os.Getenv("DB_SSLMODE")
	if cfg.DBSSLMode == "" {
		cfg.DBSSLMode = "require"
	}
	if cfg.DBSSLMode == "disable" {
		slog.Warn("DB_SSLMODE=disable — database traffic (including credentials) is unencrypted; use 'require' or 'verify-full' in production")
	}
	cfg.DBSSLRootCert = os.Getenv("DB_SSLROOTCERT")
	cfg.DBSSLCert = os.Getenv("DB_SSLCERT")
	cfg.DBSSLKey = os.Getenv("DB_SSLKEY")

	// Connection pool tuning. The defaults are deliberately conservative:
	// PgArachne typically runs a single instance per database, and an
	// unbounded pool can swamp Postgres with idle connections.
	cfg.DBMaxOpenConns = 25
	if v := os.Getenv("DB_MAX_OPEN_CONNS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid DB_MAX_OPEN_CONNS value: '%s', must be a positive integer", v)
		}
		cfg.DBMaxOpenConns = n
	}
	cfg.DBMaxIdleConns = 5
	if v := os.Getenv("DB_MAX_IDLE_CONNS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid DB_MAX_IDLE_CONNS value: '%s', must be a positive integer", v)
		}
		cfg.DBMaxIdleConns = n
	}
	cfg.DBConnMaxLifetime = 30 * time.Minute
	if v := os.Getenv("DB_CONN_MAX_LIFETIME"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid DB_CONN_MAX_LIFETIME value: '%s', must be a positive duration like 30m", v)
		}
		cfg.DBConnMaxLifetime = d
	}
	cfg.DBConnMaxIdleTime = 5 * time.Minute
	if v := os.Getenv("DB_CONN_MAX_IDLE_TIME"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid DB_CONN_MAX_IDLE_TIME value: '%s', must be a positive duration like 5m", v)
		}
		cfg.DBConnMaxIdleTime = d
	}

	cfg.LogLevel = os.Getenv("LOG_LEVEL")
	if cfg.LogLevel == "" {
		cfg.LogLevel = "INFO"
	}

	cfg.LogOutput = os.Getenv("LOG_OUTPUT")
	if cfg.LogOutput == "" {
		cfg.LogOutput = "stdout"
	}

	cfg.LoginRateLimit = 5
	if limitStr := os.Getenv("LOGIN_RATE_LIMIT"); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil {
			return nil, fmt.Errorf("invalid LOGIN_RATE_LIMIT value: '%s', must be an integer", limitStr)
		}
		if limit < 0 {
			return nil, fmt.Errorf("invalid LOGIN_RATE_LIMIT value: '%s', must be >= 0", limitStr)
		}
		cfg.LoginRateLimit = limit
	}

	cfg.LoginRateLimitPerIP = cfg.LoginRateLimit * 5
	if limitStr := os.Getenv("LOGIN_RATE_LIMIT_PER_IP"); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil {
			return nil, fmt.Errorf("invalid LOGIN_RATE_LIMIT_PER_IP value: '%s', must be an integer", limitStr)
		}
		if limit < 0 {
			return nil, fmt.Errorf("invalid LOGIN_RATE_LIMIT_PER_IP value: '%s', must be >= 0", limitStr)
		}
		cfg.LoginRateLimitPerIP = limit
	}

	cfg.LoginRateWindow = time.Minute
	if windowStr := os.Getenv("LOGIN_RATE_WINDOW"); windowStr != "" {
		window, err := time.ParseDuration(windowStr)
		if err != nil {
			return nil, fmt.Errorf("invalid LOGIN_RATE_WINDOW value: '%s', must be a duration like 1m or 30s", windowStr)
		}
		if window <= 0 {
			return nil, fmt.Errorf("invalid LOGIN_RATE_WINDOW value: '%s', must be > 0", windowStr)
		}
		cfg.LoginRateWindow = window
	}

	trustedProxiesStr := os.Getenv("TRUSTED_PROXIES")
	if trustedProxiesStr != "" {
		parts := strings.Split(trustedProxiesStr, ",")
		cfg.TrustedProxies = make([]string, 0, len(parts))
		for _, part := range parts {
			trimmed := strings.TrimSpace(part)
			if trimmed != "" {
				cfg.TrustedProxies = append(cfg.TrustedProxies, trimmed)
			}
		}
	}

	cfg.MaxRequestBytes = 2 * 1024 * 1024 // 2MB default
	if maxBodyStr := os.Getenv("MAX_REQUEST_BYTES"); maxBodyStr != "" {
		value, err := strconv.ParseInt(maxBodyStr, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid MAX_REQUEST_BYTES value: '%s', must be an integer", maxBodyStr)
		}
		if value <= 0 {
			return nil, fmt.Errorf("invalid MAX_REQUEST_BYTES value: '%s', must be > 0", maxBodyStr)
		}
		cfg.MaxRequestBytes = value
	}

	cfg.FileMaxBytes = 64 * 1024 * 1024 // 64MB default
	if v := os.Getenv("FILE_MAX_BYTES"); v != "" {
		value, err := strconv.ParseInt(v, 10, 64)
		if err != nil || value <= 0 {
			return nil, fmt.Errorf("invalid FILE_MAX_BYTES value: '%s', must be a positive integer", v)
		}
		cfg.FileMaxBytes = value
	}
	cfg.FileMaxEntries = 1000
	if v := os.Getenv("FILE_MAX_ENTRIES"); v != "" {
		value, err := strconv.Atoi(v)
		if err != nil || value <= 0 {
			return nil, fmt.Errorf("invalid FILE_MAX_ENTRIES value: '%s', must be a positive integer", v)
		}
		cfg.FileMaxEntries = value
	}

	cfg.MCPSQLErrorDetail = false
	if v := os.Getenv("MCP_SQL_ERROR_DETAIL"); v != "" {
		detail, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invalid MCP_SQL_ERROR_DETAIL value: '%s', must be true/false", v)
		}
		cfg.MCPSQLErrorDetail = detail
	}

	cfg.DirectPoolLimit = 1000
	if v := os.Getenv("DIRECT_POOL_LIMIT"); v != "" {
		limit, err := strconv.Atoi(v)
		if err != nil || limit <= 0 {
			return nil, fmt.Errorf("invalid DIRECT_POOL_LIMIT value: '%s', must be a positive integer", v)
		}
		cfg.DirectPoolLimit = limit
	}

	cfg.MetricsEnabled = true
	if metricsEnabledStr := os.Getenv("METRICS_ENABLED"); metricsEnabledStr != "" {
		enabled, err := strconv.ParseBool(metricsEnabledStr)
		if err != nil {
			return nil, fmt.Errorf("invalid METRICS_ENABLED value: '%s', must be true/false", metricsEnabledStr)
		}
		cfg.MetricsEnabled = enabled
	}

	cfg.MetricsListenAddr = "127.0.0.1:9090"
	if metricsListenAddr := strings.TrimSpace(os.Getenv("METRICS_LISTEN_ADDR")); metricsListenAddr != "" {
		cfg.MetricsListenAddr = metricsListenAddr
	}

	cfg.SSEMaxChannels = 8
	if maxChannelsStr := os.Getenv("SSE_MAX_CHANNELS"); maxChannelsStr != "" {
		value, err := strconv.Atoi(maxChannelsStr)
		if err != nil {
			return nil, fmt.Errorf("invalid SSE_MAX_CHANNELS value: '%s', must be an integer", maxChannelsStr)
		}
		if value <= 0 {
			return nil, fmt.Errorf("invalid SSE_MAX_CHANNELS value: '%s', must be > 0", maxChannelsStr)
		}
		cfg.SSEMaxChannels = value
	}

	cfg.SSEHeartbeat = 20 * time.Second
	if heartbeatStr := os.Getenv("SSE_HEARTBEAT"); heartbeatStr != "" {
		value, err := time.ParseDuration(heartbeatStr)
		if err != nil {
			return nil, fmt.Errorf("invalid SSE_HEARTBEAT value: '%s', must be a duration like 20s", heartbeatStr)
		}
		if value <= 0 {
			return nil, fmt.Errorf("invalid SSE_HEARTBEAT value: '%s', must be > 0", heartbeatStr)
		}
		cfg.SSEHeartbeat = value
	}

	cfg.SSEIdleTimeout = 90 * time.Second
	if timeoutStr := os.Getenv("SSE_IDLE_TIMEOUT"); timeoutStr != "" {
		value, err := time.ParseDuration(timeoutStr)
		if err != nil {
			return nil, fmt.Errorf("invalid SSE_IDLE_TIMEOUT value: '%s', must be a duration like 90s", timeoutStr)
		}
		if value <= 0 {
			return nil, fmt.Errorf("invalid SSE_IDLE_TIMEOUT value: '%s', must be > 0", timeoutStr)
		}
		cfg.SSEIdleTimeout = value
	}

	cfg.SSEMaxClients = 1000
	if maxClientsStr := os.Getenv("SSE_MAX_CLIENTS"); maxClientsStr != "" {
		value, err := strconv.Atoi(maxClientsStr)
		if err != nil {
			return nil, fmt.Errorf("invalid SSE_MAX_CLIENTS value: '%s', must be an integer", maxClientsStr)
		}
		if value <= 0 {
			return nil, fmt.Errorf("invalid SSE_MAX_CLIENTS value: '%s', must be > 0", maxClientsStr)
		}
		cfg.SSEMaxClients = value
	}

	cfg.SSEClientBuffer = 64
	if bufferStr := os.Getenv("SSE_CLIENT_BUFFER"); bufferStr != "" {
		value, err := strconv.Atoi(bufferStr)
		if err != nil {
			return nil, fmt.Errorf("invalid SSE_CLIENT_BUFFER value: '%s', must be an integer", bufferStr)
		}
		if value <= 0 {
			return nil, fmt.Errorf("invalid SSE_CLIENT_BUFFER value: '%s', must be > 0", bufferStr)
		}
		cfg.SSEClientBuffer = value
	}

	cfg.SSESendTimeout = 2 * time.Second
	if sendTimeoutStr := os.Getenv("SSE_SEND_TIMEOUT"); sendTimeoutStr != "" {
		value, err := time.ParseDuration(sendTimeoutStr)
		if err != nil {
			return nil, fmt.Errorf("invalid SSE_SEND_TIMEOUT value: '%s', must be a duration like 2s", sendTimeoutStr)
		}
		if value <= 0 {
			return nil, fmt.Errorf("invalid SSE_SEND_TIMEOUT value: '%s', must be > 0", sendTimeoutStr)
		}
		cfg.SSESendTimeout = value
	}

	dbPortStr := os.Getenv("DB_PORT")
	if dbPortStr != "" {
		port, err := strconv.Atoi(dbPortStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("invalid DB_PORT value: '%s', must be an integer in range 1-65535", dbPortStr)
		}
		cfg.DBPort = port
	}

	jwtExpiryStr := os.Getenv("JWT_EXPIRY_HOURS")
	if jwtExpiryStr != "" {
		hours, err := strconv.Atoi(jwtExpiryStr)
		if err != nil {
			return nil, fmt.Errorf("invalid JWT_EXPIRY_HOURS value: '%s', must be an integer", jwtExpiryStr)
		}
		if hours <= 0 {
			return nil, fmt.Errorf("invalid JWT_EXPIRY_HOURS value: '%s', must be > 0", jwtExpiryStr)
		}
		cfg.JWTExpiryHours = hours
	} else {
		cfg.JWTExpiryHours = 8 // Default
	}

	cfg.JWTIssuer = os.Getenv("JWT_ISSUER")
	cfg.JWTAudience = os.Getenv("JWT_AUDIENCE")
	if v := os.Getenv("JWT_LEEWAY"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("invalid JWT_LEEWAY value: '%s', must be a non-negative duration like 30s", v)
		}
		cfg.JWTLeeway = d
	}

	if cfg.HTTPPort == "" {
		cfg.HTTPPort = "8080"
	}

	allowedOriginsStr := os.Getenv("ALLOWED_ORIGINS")
	if allowedOriginsStr != "" {
		origins := strings.Split(allowedOriginsStr, ",")
		cfg.AllowedOrigins = make([]string, 0, len(origins))
		for _, origin := range origins {
			trimmedOrigin := strings.TrimSpace(origin)
			if trimmedOrigin != "" {
				cfg.AllowedOrigins = append(cfg.AllowedOrigins, trimmedOrigin)
			}
		}
	}
	// No fallback to "*": an unset ALLOWED_ORIGINS means no cross-origin
	// requests are allowed (same-origin and non-browser clients only).
	// Operators who really want to allow any origin must set ALLOWED_ORIGINS=*
	// explicitly.
	if len(cfg.AllowedOrigins) == 0 {
		slog.Info("ALLOWED_ORIGINS not set — cross-origin browser requests are disabled (same-origin only)")
	}
	for _, origin := range cfg.AllowedOrigins {
		if origin == "*" {
			slog.Warn("ALLOWED_ORIGINS contains '*' — any website may call this API from a browser; list explicit origins in production")
			break
		}
	}

	staticPath := os.Getenv("STATIC_FILES_PATH")
	if staticPath != "" {
		absPath, err := filepath.Abs(staticPath)
		if err != nil {
			return nil, fmt.Errorf("could not resolve absolute path for STATIC_FILES_PATH='%s': %w", staticPath, err)
		}
		// STATIC_FILES_PATH comes from the operator's own configuration.
		info, err := os.Stat(absPath) //nolint:gosec // G703: operator-controlled config path
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("FATAL: The resolved static files path does not exist: %s", absPath)
		}
		if err != nil {
			return nil, fmt.Errorf("FATAL: Error checking static files path: %w", err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("FATAL: The resolved static files path is not a directory: %s", absPath)
		}
		cfg.StaticFilesPath = absPath
	}

	if cfg.DBHost == "" || cfg.DBUser == "" || cfg.DBPort == 0 {
		return nil, fmt.Errorf("missing required database environment variables: DB_HOST, DB_USER, DB_PORT")
	}

	// Go's database/sql silently clamps idle conns to open conns, so an idle
	// value larger than open would be confusing — flag it explicitly.
	if cfg.DBMaxIdleConns > cfg.DBMaxOpenConns {
		return nil, fmt.Errorf("DB_MAX_IDLE_CONNS (%d) must not exceed DB_MAX_OPEN_CONNS (%d)",
			cfg.DBMaxIdleConns, cfg.DBMaxOpenConns)
	}

	// JWT_SECRET is optional. Without it the token endpoint (POST /{prefix}/{database}/token) is
	// disabled and clients authenticate with HTTP Basic credentials or
	// long-lived API tokens only.
	if cfg.JWTSecret == "" {
		slog.Info("JWT_SECRET not set — JWT sessions (POST …/token) are disabled; use HTTP Basic credentials or API tokens")
	} else if cfg.JWTSecret == jwtSecretPlaceholder {
		return nil, fmt.Errorf("JWT_SECRET is still the example placeholder; generate a real secret, e.g. with: openssl rand -hex 32")
	} else if len(cfg.JWTSecret) < minJWTSecretLength {
		// HS256 needs a key with at least 256 bits of entropy; anything shorter
		// is realistically brute-forceable offline from a single captured token.
		return nil, fmt.Errorf("JWT_SECRET is too short (%d bytes); must be at least %d bytes, e.g. generated with: openssl rand -hex 32",
			len(cfg.JWTSecret), minJWTSecretLength)
	}

	if err := validateDBSSLConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateMetricsConfig(cfg); err != nil {
		return nil, err
	}

	cfg.APIPrefix = strings.TrimSpace(os.Getenv("API_PREFIX"))
	if cfg.APIPrefix == "" {
		cfg.APIPrefix = "db"
	}
	if err := validateAPIPrefix(cfg.APIPrefix); err != nil {
		return nil, err
	}

	if err := loadWebAuthnConfig(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

const (
	minWebAuthnChallengeTTL = 30 * time.Second
	maxWebAuthnChallengeTTL = 10 * time.Minute
)

// loadWebAuthnConfig reads and validates the WEBAUTHN_* settings. Passkeys are
// off unless WEBAUTHN_RP_ID is set; a half-configured setup fails at startup
// instead of silently leaving the feature disabled.
func loadWebAuthnConfig(cfg *Config) error {
	cfg.WebAuthnRPID = strings.TrimSpace(os.Getenv("WEBAUTHN_RP_ID"))
	cfg.WebAuthnRPDisplayName = strings.TrimSpace(os.Getenv("WEBAUTHN_RP_DISPLAY_NAME"))
	if cfg.WebAuthnRPDisplayName == "" {
		cfg.WebAuthnRPDisplayName = "PgArachne"
	}
	cfg.WebAuthnChallengeTTL = 2 * time.Minute

	if cfg.WebAuthnRPID == "" {
		for _, k := range []string{"WEBAUTHN_RP_ORIGINS", "WEBAUTHN_CHALLENGE_TTL"} {
			if os.Getenv(k) != "" {
				return fmt.Errorf("%s is set but WEBAUTHN_RP_ID is not; set WEBAUTHN_RP_ID to enable passkeys", k)
			}
		}
		return nil
	}

	if cfg.JWTSecret == "" {
		return fmt.Errorf("WEBAUTHN_RP_ID requires JWT_SECRET: a passkey login issues the same JWT as POST …/token")
	}
	if err := validateRPID(cfg.WebAuthnRPID); err != nil {
		return err
	}

	originsStr := strings.TrimSpace(os.Getenv("WEBAUTHN_RP_ORIGINS"))
	if originsStr == "" {
		cfg.WebAuthnRPOrigins = []string{"https://" + cfg.WebAuthnRPID}
		if isLoopbackHost(cfg.WebAuthnRPID) {
			cfg.WebAuthnRPOrigins = []string{"http://" + cfg.WebAuthnRPID}
		}
	} else {
		for _, o := range strings.Split(originsStr, ",") {
			if o = strings.TrimSpace(o); o != "" {
				cfg.WebAuthnRPOrigins = append(cfg.WebAuthnRPOrigins, o)
			}
		}
	}
	for _, o := range cfg.WebAuthnRPOrigins {
		if err := validateRPOrigin(cfg.WebAuthnRPID, o); err != nil {
			return err
		}
	}

	if v := strings.TrimSpace(os.Getenv("WEBAUTHN_CHALLENGE_TTL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < minWebAuthnChallengeTTL || d > maxWebAuthnChallengeTTL {
			return fmt.Errorf("invalid WEBAUTHN_CHALLENGE_TTL value: '%s', must be a duration between %s and %s",
				v, minWebAuthnChallengeTTL, maxWebAuthnChallengeTTL)
		}
		cfg.WebAuthnChallengeTTL = d
	}
	return nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "[::1]" || host == "::1"
}

// validateRPID requires a bare hostname: no scheme, port, path or whitespace.
func validateRPID(id string) error {
	if strings.ContainsAny(id, "/:@? #\\") || strings.HasPrefix(id, ".") || strings.HasSuffix(id, ".") {
		return fmt.Errorf("invalid WEBAUTHN_RP_ID value: '%s', must be a bare hostname such as example.com (no scheme, port or path)", id)
	}
	if net.ParseIP(id) != nil {
		return fmt.Errorf("invalid WEBAUTHN_RP_ID value: '%s', an IP address cannot be a WebAuthn RP ID", id)
	}
	return nil
}

// validateRPOrigin checks one WEBAUTHN_RP_ORIGINS entry: an https origin (http
// only for loopback), without path/query, whose host equals the RP ID or is a
// subdomain of it — the only origins a browser lets use that RP ID.
func validateRPOrigin(rpID, origin string) error {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("invalid WEBAUTHN_RP_ORIGINS entry: '%s', must be an origin like https://app.example.com", origin)
	}
	host := strings.ToLower(u.Hostname())
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(host) {
			return fmt.Errorf("invalid WEBAUTHN_RP_ORIGINS entry: '%s', http is only allowed for localhost", origin)
		}
	default:
		return fmt.Errorf("invalid WEBAUTHN_RP_ORIGINS entry: '%s', scheme must be https", origin)
	}
	rp := strings.ToLower(rpID)
	if host != rp && !strings.HasSuffix(host, "."+rp) {
		return fmt.Errorf("invalid WEBAUTHN_RP_ORIGINS entry: '%s', host must equal WEBAUTHN_RP_ID (%s) or be one of its subdomains", origin, rpID)
	}
	return nil
}

func validateDBSSLConfig(cfg *Config) error {
	if cfg.DBSSLMode == "" {
		return fmt.Errorf("db sslmode is empty")
	}

	// If any cert path is provided, ensure it exists and is a file.
	for key, path := range map[string]string{
		"DB_SSLROOTCERT": cfg.DBSSLRootCert,
		"DB_SSLCERT":     cfg.DBSSLCert,
		"DB_SSLKEY":      cfg.DBSSLKey,
	} {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			return fmt.Errorf("%s file does not exist: %s", key, path)
		}
		if err != nil {
			return fmt.Errorf("error checking %s file: %w", key, err)
		}
		if info.IsDir() {
			return fmt.Errorf("%s path is a directory, expected file: %s", key, path)
		}
	}

	return nil
}

func validateMetricsConfig(cfg *Config) error {
	if !cfg.MetricsEnabled {
		return nil
	}
	if cfg.MetricsListenAddr == "" {
		return fmt.Errorf("metrics listen address is empty")
	}
	if _, err := net.ResolveTCPAddr("tcp", cfg.MetricsListenAddr); err != nil {
		return fmt.Errorf("invalid METRICS_LISTEN_ADDR value: '%s': %w", cfg.MetricsListenAddr, err)
	}
	return nil
}

// validateAPIPrefix checks that the prefix contains only URL-safe characters:
// letters, digits, hyphens, and underscores. Slashes are intentionally forbidden
// because the prefix occupies exactly one path segment.
func validateAPIPrefix(prefix string) error {
	if prefix == "" {
		return fmt.Errorf("API_PREFIX cannot be empty")
	}
	for _, r := range prefix {
		ok := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_'
		if !ok {
			return fmt.Errorf("invalid API_PREFIX value: '%s', only letters, digits, hyphens and underscores are allowed", prefix)
		}
	}
	return nil
}

// DBSSLParams returns connection parameters for SSL/TLS configuration.
// Values are included only when present to avoid overriding lib defaults.
func (c *Config) DBSSLParams() string {
	parts := []string{}
	if c.DBSSLMode != "" {
		parts = append(parts, "sslmode="+QuoteConninfoValue(c.DBSSLMode))
	}
	if c.DBSSLRootCert != "" {
		parts = append(parts, "sslrootcert="+QuoteConninfoValue(c.DBSSLRootCert))
	}
	if c.DBSSLCert != "" {
		parts = append(parts, "sslcert="+QuoteConninfoValue(c.DBSSLCert))
	}
	if c.DBSSLKey != "" {
		parts = append(parts, "sslkey="+QuoteConninfoValue(c.DBSSLKey))
	}
	return strings.Join(parts, " ")
}
