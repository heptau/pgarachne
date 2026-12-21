-- =============================================================================
-- PgArachne passkeys (WebAuthn) — optional module
--
-- Apply AFTER schema.sql, as the same role that owns the pgarachne schema:
--   psql -d mydb -f sql/passkeys.sql
--
-- Enabled in the gateway only when JWT_SECRET and WEBAUTHN_RP_ID are set.
-- Everything here is internal plumbing for the gateway's /passkey/* endpoints:
-- the tables and functions are reachable by the service role ("pgarachne")
-- only, never by `public`, and never by the roles the gateway impersonates.
-- =============================================================================

-- -----------------------------------------------------------------------------
-- webauthn_users: one random, immutable WebAuthn user handle per PostgreSQL role.
--
-- The handle is deliberately NOT derived from the role name (WebAuthn wants an
-- opaque random value). It is bound to the role's OID *and* name: a role that
-- is renamed, or dropped and re-created under the same name, no longer matches,
-- so its passkeys stop working instead of being inherited by a different
-- identity.
-- -----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS pgarachne.webauthn_users (
	user_handle bytea PRIMARY KEY CHECK (length(user_handle) BETWEEN 16 AND 64),
	role_oid    oid         NOT NULL,
	role_name   name        NOT NULL,
	created_at  timestamptz NOT NULL DEFAULT now(),
	UNIQUE (role_oid, role_name)
);

-- -----------------------------------------------------------------------------
-- webauthn_credentials: registered public keys (several per role).
-- `credential` is the serialized go-webauthn Credential (public key, flags,
-- AAGUID, transports, ...) so library upgrades never need a column migration;
-- sign_count is kept as a column for inspection.
-- -----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS pgarachne.webauthn_credentials (
	credential_id bytea PRIMARY KEY,
	user_handle   bytea       NOT NULL
		REFERENCES pgarachne.webauthn_users (user_handle) ON DELETE CASCADE,
	credential    jsonb       NOT NULL,
	sign_count    bigint      NOT NULL DEFAULT 0,
	device_name   text        CHECK (length(device_name) <= 100),
	created_at    timestamptz NOT NULL DEFAULT now(),
	last_used_at  timestamptz
);
CREATE INDEX IF NOT EXISTS webauthn_credentials_user_handle_idx
	ON pgarachne.webauthn_credentials (user_handle);

-- -----------------------------------------------------------------------------
-- webauthn_challenges: in-flight ceremonies. UNLOGGED — losing them on a crash
-- only means users retry. login/options is unauthenticated, so the table is
-- capped (see passkey_challenge_put) and swept on every write.
-- -----------------------------------------------------------------------------
CREATE UNLOGGED TABLE IF NOT EXISTS pgarachne.webauthn_challenges (
	challenge_id uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
	flow         text        NOT NULL CHECK (flow IN ('register', 'login')),
	role_name    name,
	session_data jsonb       NOT NULL,
	expires_at   timestamptz NOT NULL,
	-- How the caller of register/options proved who they are; register must
	-- present the same proof (see passkey_challenge_take).
	auth_method   text       NOT NULL DEFAULT 'basic'
		CHECK (auth_method IN ('basic', 'enrollment', 'stepup')),
	enrollment_id uuid,
	CHECK (flow <> 'register' OR role_name IS NOT NULL)
);
-- Upgrade path for databases created before enrollment tokens / step-up.
ALTER TABLE pgarachne.webauthn_challenges
	ADD COLUMN IF NOT EXISTS auth_method text NOT NULL DEFAULT 'basic'
		CHECK (auth_method IN ('basic', 'enrollment', 'stepup')),
	ADD COLUMN IF NOT EXISTS enrollment_id uuid;
CREATE INDEX IF NOT EXISTS webauthn_challenges_expires_at_idx
	ON pgarachne.webauthn_challenges (expires_at);

-- -----------------------------------------------------------------------------
-- webauthn_enrollments: one-time registration tokens issued by an administrator
-- (passkey_enrollment_issue). They let a role enrol a passkey without a
-- password: for a first passkey, or for recovery after all were lost. Only the
-- SHA-256 hash of the token is stored. At most one token per role is active.
-- A regular (logged) table: a token must survive a restart until it expires.
-- -----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS pgarachne.webauthn_enrollments (
	enrollment_id   uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
	token_hash      bytea       NOT NULL UNIQUE,
	role_oid        oid         NOT NULL,
	role_name       name        NOT NULL,
	revoke_existing boolean     NOT NULL DEFAULT false,
	created_by      name        NOT NULL DEFAULT session_user,
	created_at      timestamptz NOT NULL DEFAULT now(),
	expires_at      timestamptz NOT NULL,
	UNIQUE (role_oid, role_name)
);

REVOKE ALL ON pgarachne.webauthn_users, pgarachne.webauthn_credentials,
	pgarachne.webauthn_challenges, pgarachne.webauthn_enrollments FROM public;


-- =============================================================================
-- passkey_role_ok(role) -> role oid, or NULL
--
-- The single place that decides whether a role may be reached through a
-- passkey: it must exist, be able to log in, not be a superuser, not have an
-- expired VALID UNTIL (a password login enforces that itself; a passkey login
-- would otherwise bypass it) and be switchable-to by the gateway's service
-- role, so the JWT we issue is guaranteed to work with SET LOCAL ROLE.
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.passkey_role_ok(p_role name)
RETURNS oid
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
DECLARE
	v_oid  oid;
	v_priv text;
BEGIN
	SELECT r.oid INTO v_oid
	FROM pg_catalog.pg_roles r
	WHERE r.rolname = p_role
		AND r.rolcanlogin
		AND NOT r.rolsuper
		AND (r.rolvaliduntil IS NULL OR r.rolvaliduntil > now());
	IF v_oid IS NULL THEN
		RETURN NULL;
	END IF;

	-- PostgreSQL 16 added the SET option to role membership.
	IF current_setting('server_version_num')::int >= 160000 THEN
		v_priv := 'SET';
	ELSE
		v_priv := 'MEMBER';
	END IF;
	IF NOT pg_catalog.pg_has_role(session_user, v_oid, v_priv) THEN
		RETURN NULL;
	END IF;
	RETURN v_oid;
END;
$$;


-- =============================================================================
-- Challenges
-- =============================================================================
-- The signatures changed (auth_method / enrollment_id): drop the old ones so a
-- 5-argument call cannot be ambiguous between two overloads.
DROP FUNCTION IF EXISTS pgarachne.passkey_challenge_put(text, name, jsonb, interval, integer);
CREATE OR REPLACE FUNCTION pgarachne.passkey_challenge_put(
	p_flow          text,
	p_role          name,
	p_session_data  jsonb,
	p_ttl           interval,
	p_max_pending   integer DEFAULT 10000,
	p_auth_method   text    DEFAULT 'basic',
	p_enrollment_id uuid    DEFAULT NULL
)
RETURNS uuid
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
DECLARE
	v_id uuid;
BEGIN
	DELETE FROM pgarachne.webauthn_challenges WHERE expires_at <= now();

	IF (SELECT count(*) FROM pgarachne.webauthn_challenges WHERE flow = p_flow) >= p_max_pending THEN
		RAISE EXCEPTION 'too many pending passkey challenges' USING ERRCODE = '53400';
	END IF;

	INSERT INTO pgarachne.webauthn_challenges
		(flow, role_name, session_data, expires_at, auth_method, enrollment_id)
	VALUES (p_flow, p_role, p_session_data, now() + p_ttl, p_auth_method, p_enrollment_id)
	RETURNING challenge_id INTO v_id;
	RETURN v_id;
END;
$$;

-- Atomically fetch-and-delete: a challenge can be consumed exactly once, and
-- it is gone even when it had expired or the caller's verification then fails.
DROP FUNCTION IF EXISTS pgarachne.passkey_challenge_take(uuid, text);
CREATE FUNCTION pgarachne.passkey_challenge_take(p_id uuid, p_flow text)
RETURNS TABLE (role_name name, session_data jsonb, auth_method text, enrollment_id uuid)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
	WITH taken AS (
		DELETE FROM pgarachne.webauthn_challenges c
		WHERE c.challenge_id = p_id AND c.flow = p_flow
		RETURNING c.role_name, c.session_data, c.expires_at, c.auth_method, c.enrollment_id
	)
	SELECT t.role_name, t.session_data, t.auth_method, t.enrollment_id
	FROM taken t WHERE t.expires_at > now();
$$;


-- =============================================================================
-- Registration
-- =============================================================================

-- Returns the WebAuthn user for a role (creating it with p_new_handle on first
-- use) and its existing credentials as a jsonb array. Raises when the role is
-- not eligible for passkeys.
CREATE OR REPLACE FUNCTION pgarachne.passkey_user_for_role(p_role name, p_new_handle bytea)
RETURNS TABLE (user_handle bytea, credentials jsonb)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
DECLARE
	v_oid    oid;
	v_handle bytea;
BEGIN
	v_oid := pgarachne.passkey_role_ok(p_role);
	IF v_oid IS NULL THEN
		RAISE EXCEPTION 'role is not eligible for passkeys' USING ERRCODE = '42501';
	END IF;

	-- A role dropped and re-created under the same name has a new OID: its old
	-- user (and, by cascade, its credentials) must not carry over.
	DELETE FROM pgarachne.webauthn_users u
	WHERE u.role_name = p_role AND u.role_oid <> v_oid;

	INSERT INTO pgarachne.webauthn_users (user_handle, role_oid, role_name)
	VALUES (p_new_handle, v_oid, p_role)
	ON CONFLICT (role_oid, role_name) DO NOTHING;

	SELECT u.user_handle INTO v_handle
	FROM pgarachne.webauthn_users u
	WHERE u.role_oid = v_oid AND u.role_name = p_role;

	RETURN QUERY
	SELECT v_handle,
		COALESCE((SELECT jsonb_agg(c.credential ORDER BY c.created_at)
			FROM pgarachne.webauthn_credentials c
			WHERE c.user_handle = v_handle), '[]'::jsonb);
END;
$$;

-- p_replace_existing removes the role's other passkeys in the same statement
-- (recovery with an enrollment token issued with revoke_existing).
DROP FUNCTION IF EXISTS pgarachne.passkey_add_credential(name, bytea, bytea, jsonb, bigint, text);
CREATE OR REPLACE FUNCTION pgarachne.passkey_add_credential(
	p_role             name,
	p_user_handle      bytea,
	p_credential_id    bytea,
	p_credential       jsonb,
	p_sign_count       bigint,
	p_device_name      text,
	p_replace_existing boolean DEFAULT false
)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
DECLARE
	v_oid oid;
BEGIN
	v_oid := pgarachne.passkey_role_ok(p_role);
	-- The handle must belong to exactly this role (defence in depth: the gateway
	-- already derived both from the authenticated caller).
	IF v_oid IS NULL OR NOT EXISTS (
		SELECT 1 FROM pgarachne.webauthn_users u
		WHERE u.user_handle = p_user_handle AND u.role_oid = v_oid AND u.role_name = p_role
	) THEN
		RAISE EXCEPTION 'role is not eligible for passkeys' USING ERRCODE = '42501';
	END IF;

	IF p_replace_existing THEN
		DELETE FROM pgarachne.webauthn_credentials c WHERE c.user_handle = p_user_handle;
	END IF;

	-- Keep the per-login credential aggregate small (mirrors maxPasskeysPerRole in Go).
	IF (SELECT count(*) FROM pgarachne.webauthn_credentials c WHERE c.user_handle = p_user_handle) >= 20 THEN
		RAISE EXCEPTION 'too many passkeys for this role' USING ERRCODE = '54000';
	END IF;

	-- A duplicate credential_id raises unique_violation; never overwrite.
	INSERT INTO pgarachne.webauthn_credentials
		(credential_id, user_handle, credential, sign_count, device_name)
	VALUES
		(p_credential_id, p_user_handle, p_credential, p_sign_count, NULLIF(btrim(p_device_name), ''));
END;
$$;


-- =============================================================================
-- Enrollment tokens (registration without a password)
--
-- issue/revoke are for administrators only (pgarachne_admin, like
-- add_api_token); peek/take are used by the gateway. A token is "pke_" + 64 hex
-- characters; only its SHA-256 is stored, so a leaked table cannot be replayed.
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.passkey_enrollment_issue(
	p_role            name,
	p_ttl             interval DEFAULT interval '24 hours',
	p_revoke_existing boolean  DEFAULT false
)
RETURNS text
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
DECLARE
	v_oid   oid;
	v_token text;
BEGIN
	IF p_ttl < interval '5 minutes' OR p_ttl > interval '7 days' THEN
		RAISE EXCEPTION 'ttl must be between 5 minutes and 7 days' USING ERRCODE = '22023';
	END IF;

	-- Same eligibility as passkey_role_ok, minus the SET-membership check:
	-- session_user here is the administrator, not the gateway's service role
	-- (that part is verified when the token is used).
	SELECT r.oid INTO v_oid
	FROM pg_catalog.pg_roles r
	WHERE r.rolname = p_role
		AND r.rolcanlogin
		AND NOT r.rolsuper
		AND (r.rolvaliduntil IS NULL OR r.rolvaliduntil > now());
	IF v_oid IS NULL THEN
		RAISE EXCEPTION 'role is not eligible for passkeys' USING ERRCODE = '42501';
	END IF;

	-- One active token per role; expired ones are swept here too.
	DELETE FROM pgarachne.webauthn_enrollments e
	WHERE e.role_name = p_role OR e.expires_at <= now();

	v_token := 'pke_' || replace(gen_random_uuid()::text || gen_random_uuid()::text, '-', '');
	INSERT INTO pgarachne.webauthn_enrollments
		(token_hash, role_oid, role_name, revoke_existing, expires_at)
	VALUES
		(pg_catalog.sha256(convert_to(v_token, 'UTF8')), v_oid, p_role, p_revoke_existing, now() + p_ttl);
	RETURN v_token;
END;
$$;

CREATE OR REPLACE FUNCTION pgarachne.passkey_enrollment_revoke(p_role name)
RETURNS boolean
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
	WITH gone AS (
		DELETE FROM pgarachne.webauthn_enrollments e WHERE e.role_name = p_role RETURNING 1
	)
	SELECT EXISTS (SELECT 1 FROM gone);
$$;

-- Looks a token up WITHOUT consuming it (register/options). Returns no row for
-- an unknown or expired token, or when the role was renamed / re-created.
CREATE OR REPLACE FUNCTION pgarachne.passkey_enrollment_peek(p_token_hash bytea)
RETURNS TABLE (enrollment_id uuid, role_name name)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
BEGIN
	DELETE FROM pgarachne.webauthn_enrollments e WHERE e.expires_at <= now();
	RETURN QUERY
	SELECT e.enrollment_id, e.role_name
	FROM pgarachne.webauthn_enrollments e
	JOIN pg_catalog.pg_roles r ON r.oid = e.role_oid AND r.rolname = e.role_name
	WHERE e.token_hash = p_token_hash AND e.expires_at > now();
END;
$$;

-- Atomically consumes a token (register): usable exactly once, and gone even
-- if the caller's verification then fails.
CREATE OR REPLACE FUNCTION pgarachne.passkey_enrollment_take(p_enrollment_id uuid, p_token_hash bytea)
RETURNS TABLE (role_name name, revoke_existing boolean)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
	WITH taken AS (
		DELETE FROM pgarachne.webauthn_enrollments e
		WHERE e.enrollment_id = p_enrollment_id AND e.token_hash = p_token_hash
		RETURNING e.role_oid, e.role_name, e.revoke_existing, e.expires_at
	)
	SELECT t.role_name, t.revoke_existing
	FROM taken t
	JOIN pg_catalog.pg_roles r ON r.oid = t.role_oid AND r.rolname = t.role_name
	WHERE t.expires_at > now();
$$;


-- =============================================================================
-- Login
-- =============================================================================

-- Resolves a discoverable-login user handle to its role and credentials.
-- Returns no row unless the role OID *and* name still match and the role is
-- still eligible (see passkey_role_ok).
CREATE OR REPLACE FUNCTION pgarachne.passkey_find_for_login(p_user_handle bytea)
RETURNS TABLE (role_name name, credentials jsonb)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
	SELECT u.role_name,
		(SELECT jsonb_agg(c.credential ORDER BY c.created_at)
			FROM pgarachne.webauthn_credentials c
			WHERE c.user_handle = u.user_handle)
	FROM pgarachne.webauthn_users u
	JOIN pg_catalog.pg_roles r ON r.oid = u.role_oid AND r.rolname = u.role_name
	WHERE u.user_handle = p_user_handle
		AND pgarachne.passkey_role_ok(u.role_name) = u.role_oid
		AND EXISTS (SELECT 1 FROM pgarachne.webauthn_credentials c WHERE c.user_handle = u.user_handle);
$$;

-- Records a successful login. The counter only moves forward: if a concurrent
-- login already stored a higher value the update is skipped and false is
-- returned, so an out-of-order commit cannot weaken clone detection.
DROP FUNCTION IF EXISTS pgarachne.passkey_touch(bytea, jsonb, bigint);
CREATE FUNCTION pgarachne.passkey_touch(
	p_credential_id bytea,
	p_credential    jsonb,
	p_sign_count    bigint
)
RETURNS boolean
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
	WITH upd AS (
		UPDATE pgarachne.webauthn_credentials
		SET credential = p_credential, sign_count = p_sign_count, last_used_at = now()
		WHERE credential_id = p_credential_id AND sign_count <= p_sign_count
		RETURNING 1
	)
	SELECT EXISTS (SELECT 1 FROM upd);
$$;


-- =============================================================================
-- Key management (always scoped to one role; never exposes key material)
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.passkey_list(p_role name)
RETURNS TABLE (credential_id bytea, device_name text, created_at timestamptz, last_used_at timestamptz)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
	SELECT c.credential_id, c.device_name, c.created_at, c.last_used_at
	FROM pgarachne.webauthn_credentials c
	JOIN pgarachne.webauthn_users u ON u.user_handle = c.user_handle
	JOIN pg_catalog.pg_roles r ON r.oid = u.role_oid AND r.rolname = u.role_name
	WHERE u.role_name = p_role
	ORDER BY c.created_at;
$$;

CREATE OR REPLACE FUNCTION pgarachne.passkey_delete(p_role name, p_credential_id bytea)
RETURNS boolean
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, pgarachne
AS $$
	WITH gone AS (
		DELETE FROM pgarachne.webauthn_credentials c
		USING pgarachne.webauthn_users u
		-- Bound to the role's OID as well as its name (like passkey_list): a
		-- role that took over the name of a dropped or renamed one must not
		-- be able to touch the previous identity's passkeys.
		JOIN pg_catalog.pg_roles r ON r.oid = u.role_oid AND r.rolname = u.role_name
		WHERE c.user_handle = u.user_handle
			AND u.role_name = p_role
			AND c.credential_id = p_credential_id
		RETURNING 1
	)
	SELECT EXISTS (SELECT 1 FROM gone);
$$;


-- =============================================================================
-- Privileges: the gateway's service role only, except issuing / revoking
-- enrollment tokens, which is for administrators (pgarachne_admin).
-- =============================================================================
DO $$
DECLARE
	f regprocedure;
BEGIN
	FOR f IN
		SELECT p.oid::regprocedure
		FROM pg_catalog.pg_proc p
		WHERE p.pronamespace = 'pgarachne'::regnamespace
			AND p.proname LIKE 'passkey\_%'
			AND p.proname NOT IN ('passkey_enrollment_issue', 'passkey_enrollment_revoke')
	LOOP
		EXECUTE format('REVOKE EXECUTE ON FUNCTION %s FROM public', f);
		EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO pgarachne', f);
	END LOOP;

	REVOKE EXECUTE ON FUNCTION pgarachne.passkey_enrollment_issue(name, interval, boolean) FROM public;
	REVOKE EXECUTE ON FUNCTION pgarachne.passkey_enrollment_revoke(name) FROM public;
	IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'pgarachne_admin') THEN
		GRANT EXECUTE ON FUNCTION pgarachne.passkey_enrollment_issue(name, interval, boolean) TO pgarachne_admin;
		GRANT EXECUTE ON FUNCTION pgarachne.passkey_enrollment_revoke(name) TO pgarachne_admin;
	END IF;
END
$$;
