-- =============================================================================
-- PgArachne Schema Definition
-- =============================================================================

-- Create schema for PgArachne internal functionality
CREATE SCHEMA IF NOT EXISTS pgarachne;
COMMENT ON SCHEMA pgarachne IS 'Schema for PgArachne internal functionality (tokens, system functions).';
GRANT USAGE ON SCHEMA pgarachne TO public;

-- Create schema for public API functions
CREATE SCHEMA IF NOT EXISTS api;
COMMENT ON SCHEMA api IS 'Schema for user-defined JSON-RPC functions exposed via PgArachne.';
GRANT USAGE ON SCHEMA api TO public;

-- Extension: pgcrypto (Required for hashing and random generation)
CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- =============================================================================
-- Role: pgarachne_admin
-- Description: Admin role for managing API tokens (minting).
-- =============================================================================
DO $$
BEGIN
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'pgarachne_admin')
	THEN
		BEGIN
			CREATE ROLE pgarachne_admin;
		EXCEPTION
			WHEN insufficient_privilege
			THEN
				RAISE NOTICE 'Skipping CREATE ROLE pgarachne_admin (insufficient privileges).';
		END;
	END IF;

	IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'pgarachne_admin')
		AND EXISTS (SELECT FROM pg_roles WHERE rolname = 'pgarachne')
	THEN
		BEGIN
			GRANT pgarachne_admin TO pgarachne;
		EXCEPTION
			WHEN insufficient_privilege
			THEN
				RAISE NOTICE 'Skipping GRANT pgarachne_admin TO pgarachne (insufficient privileges).';
		END;
	END IF;
END;
$$;


-- =============================================================================
-- Table: pgarachne.api_tokens
-- =============================================================================
CREATE TABLE IF NOT EXISTS pgarachne.api_tokens (
	token_hash TEXT PRIMARY KEY,
	role TEXT NOT NULL,
	description TEXT,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	valid_to TIMESTAMPTZ,

	CONSTRAINT updated_at_check CHECK (updated_at >= created_at),
	CONSTRAINT valid_to_check CHECK (valid_to IS NULL OR valid_to >= updated_at)
);

COMMENT ON TABLE pgarachne.api_tokens IS 'Stores long-lived API tokens for authentication.';


-- Trigger to automatically update updated_at timestamp
CREATE OR REPLACE FUNCTION pgarachne.update_timestamp()
RETURNS TRIGGER AS $$
BEGIN
	NEW.updated_at = NOW();
	RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS update_api_tokens_timestamp ON pgarachne.api_tokens;

CREATE TRIGGER update_api_tokens_timestamp
BEFORE UPDATE ON pgarachne.api_tokens
FOR EACH ROW
EXECUTE FUNCTION pgarachne.update_timestamp();


-- =============================================================================
-- Function: pgarachne.add_api_token
-- Description: Generates a random token, hashes it, and saves it. Returns raw token.
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.add_api_token(
	token_description TEXT,
	target_role TEXT DEFAULT CURRENT_USER,
	token_valid_to TIMESTAMPTZ DEFAULT NULL
)
RETURNS TEXT
LANGUAGE plpgsql
AS $$
DECLARE
	raw_token TEXT;
	hashed_token TEXT;
BEGIN
	IF token_valid_to IS NOT NULL AND token_valid_to <= NOW()
	THEN
		RAISE EXCEPTION 'valid_to must be in the future';
	END IF;

	-- Generate random token (32 bytes hex = 64 chars)
	raw_token := encode(gen_random_bytes(32), 'hex');
	-- Hash it using SHA-256
	hashed_token := encode(digest(raw_token, 'sha256'), 'hex');

	INSERT INTO pgarachne.api_tokens (role, token_hash, description, valid_to)
	VALUES (target_role, hashed_token, token_description, token_valid_to);

	RETURN raw_token;
END;
$$;

COMMENT ON FUNCTION pgarachne.add_api_token(TEXT, TEXT, TIMESTAMPTZ) IS 'Generates a new API token for the specified role.
--- PARAMS ---
{
	"token_description": {"type": "string", "description": "Human readable description"},
	"target_role": {"type": "string", "description": "Database role to impersonate (default: current_user)"},
	"token_valid_to": {"type": "string", "format": "date-time", "description": "Expiration time (optional)"}
}';
-- Restrict token minting to a dedicated admin role only to avoid public minting.
-- Use a separate admin group so the proxy user (DB_USER) does not need to be granted extra privileges.
REVOKE EXECUTE ON FUNCTION pgarachne.add_api_token(TEXT, TEXT, TIMESTAMPTZ) FROM public;
GRANT EXECUTE ON FUNCTION pgarachne.add_api_token(TEXT, TEXT, TIMESTAMPTZ) TO pgarachne_admin;


-- =============================================================================
-- Function: pgarachne.verify_api_token
-- Description: Verifies a raw token and returns the associated role if valid.
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.verify_api_token(input_raw_token TEXT)
RETURNS TEXT
LANGUAGE plpgsql
STABLE
AS $$
DECLARE
	found_role TEXT;
	input_hash TEXT;
BEGIN
	input_hash := encode(digest(input_raw_token, 'sha256'), 'hex');

	-- A role past its VALID UNTIL cannot log in with a password; its tokens
	-- must not outlive it either. NOLOGIN roles are accepted on purpose: a role
	-- reachable only through the gateway is a common, legitimate setup.
	SELECT t.role INTO found_role
	FROM pgarachne.api_tokens t
	JOIN pg_catalog.pg_roles r ON r.rolname = t.role
	WHERE t.token_hash = input_hash
		AND (t.valid_to IS NULL OR t.valid_to > NOW())
		AND (r.rolvaliduntil IS NULL OR r.rolvaliduntil > NOW());

	RETURN found_role;
END;
$$;
REVOKE EXECUTE ON FUNCTION pgarachne.verify_api_token(TEXT) FROM public;
GRANT EXECUTE ON FUNCTION pgarachne.verify_api_token(TEXT) TO pgarachne;


-- pgarachne.allowed_schemas() (v2.1 and earlier) only filtered the
-- capabilities() listing — the gateway never enforced it — so it hid callable
-- functions without protecting them. Access is now governed by PostgreSQL
-- privileges alone (EXECUTE on the function + USAGE on its schema).
DROP FUNCTION IF EXISTS pgarachne.allowed_schemas();


-- =============================================================================
-- Function: pgarachne.api_prefix
-- Description: Returns the URL path prefix used by the running PgArachne
--              instance. PgArachne sets the GUC `app.api_prefix` on every
--              connection, so generated endpoint URLs in capabilities() and
--              generate_openapi_spec() match the actual server route.
--              The GUC may be unset for ad-hoc psql sessions — in that case
--              we fall back to the documented default of 'db' (the value the
--              Go server uses when API_PREFIX is empty).
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.api_prefix()
RETURNS TEXT
LANGUAGE sql
STABLE
AS $$
	SELECT COALESCE(NULLIF(current_setting('app.api_prefix', true), ''), 'db');
$$;

COMMENT ON FUNCTION pgarachne.api_prefix() IS 'Returns the API path prefix (first URL segment) used by the running PgArachne instance.';
GRANT EXECUTE ON FUNCTION pgarachne.api_prefix() TO public;


-- =============================================================================
-- Function: pgarachne.database_url_segment
-- Description: The current database name as the {database} segment of a
--              gateway URL. Plain identifiers are used as they are; any other
--              name (my-db) must be sent as a quoted identifier, with the
--              quotes percent-encoded (%22my-db%22).
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.database_url_segment()
RETURNS TEXT
LANGUAGE sql
STABLE
AS $$
	SELECT CASE
		WHEN current_catalog::text ~ '^[A-Za-z_][A-Za-z0-9_$]*$' THEN current_catalog::text
		ELSE '%22' || replace(replace(replace(current_catalog::text,
			'%', '%25'), '"', '%22%22'), ' ', '%20') || '%22'
	END;
$$;

COMMENT ON FUNCTION pgarachne.database_url_segment() IS 'Returns the current database name in the form used in PgArachne endpoint URLs.';
GRANT EXECUTE ON FUNCTION pgarachne.database_url_segment() TO public;


-- =============================================================================
-- Function: pgarachne.capabilities
-- Description: Introspects database to list available JSON-RPC functions.
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.capabilities(params jsonb DEFAULT '{}'::jsonb)
RETURNS json
LANGUAGE plpgsql
AS $$
DECLARE
	result json;
BEGIN
	WITH api_functions AS (
		SELECT
			n.nspname AS schema_name,
			p.proname AS function_name,
			obj_description(p.oid, 'pg_proc') AS full_comment,
			pg_get_function_arguments(p.oid) as args,
			-- A set-returning function whose result columns include "path" and
			-- "content" follows the file contract served by POST /file (not by
			-- /jsonrpc, whose ::json cast cannot represent a row set).
			(p.proretset AND p.proargmodes IS NOT NULL AND (
				SELECT count(DISTINCT a.name) = 2
				FROM unnest(p.proargnames, p.proargmodes) AS a(name, mode)
				WHERE a.mode IN ('t', 'o') AND a.name IN ('path', 'content')
			)) AS is_file
		FROM pg_proc AS p
		JOIN pg_namespace AS n ON p.pronamespace = n.oid
		-- What is listed is exactly what the calling role may call: PostgreSQL
		-- privileges are the only access control. System schemas, PgArachne's
		-- own helpers (except capabilities) and functions owned by extensions
		-- are left out of the listing as noise; they are not blocked, a role
		-- that has EXECUTE on them can still call them.
		WHERE (n.nspname NOT LIKE 'pg\_%'
				AND n.nspname NOT IN ('information_schema', 'pgarachne')
				OR (n.nspname = 'pgarachne' AND p.proname = 'capabilities'))
			AND NOT EXISTS (
				SELECT FROM pg_depend AS d
				WHERE d.classid = 'pg_proc'::regclass
					AND d.objid = p.oid
					AND d.deptype = 'e')
			AND p.prokind = 'f'
			AND p.pronargs = 1
			-- jsonb only: the gateway calls fn($1::jsonb), and jsonb -> json is
			-- just an assignment cast, so a json-typed function would be
			-- advertised here but fail with "function does not exist".
			AND p.proargtypes[0] = 'jsonb'::regtype
			AND has_function_privilege(current_user, p.oid, 'EXECUTE')
			-- Calling a function also requires USAGE on its schema.
			AND has_schema_privilege(current_user, n.oid, 'USAGE')
	)
	SELECT json_agg(json_build_object(
		'method',
		CASE WHEN af.schema_name || '.' || af.function_name = 'pgarachne.capabilities'
			THEN 'capabilities'
			ELSE af.schema_name || '.' || af.function_name
		END,
		'description', COALESCE(split_part(af.full_comment, E'\n', 1), 'No description'),
		'parameters', json_build_object(
			'type', 'object',
			'properties', COALESCE(
				-- Guarded cast: one function comment with malformed JSON after
				-- the PARAMS marker must not break discovery for every role.
				(SELECT CASE WHEN pg_input_is_valid(m.params_text, 'jsonb') THEN m.params_text::jsonb END
				 FROM (SELECT substring(af.full_comment from '--- PARAMS ---\s*(\{.*\})') AS params_text) AS m),
				jsonb_build_object('params', jsonb_build_object('type', 'object', 'description', 'Arguments'))
			),
			'required', jsonb_build_array()
		),
		'http_method', 'POST',
		'kind', CASE WHEN af.is_file THEN 'file' ELSE 'rpc' END,
        'endpoint', '/' || pgarachne.api_prefix() || '/' || pgarachne.database_url_segment() ||
			CASE WHEN af.is_file THEN '/file' ELSE '/jsonrpc' END
	)) INTO result
	FROM api_functions af;

	RETURN result;
END;
$$;

COMMENT ON FUNCTION pgarachne.capabilities(jsonb) IS 'Returns available JSON-RPC methods (kind "rpc") and file-download methods (kind "file", served by POST /file).';
GRANT EXECUTE ON FUNCTION pgarachne.capabilities(jsonb) TO public;


-- =============================================================================
-- Function: pgarachne.generate_openapi_spec
-- Description: Generates OpenAPI specification.
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.generate_openapi_spec(
   server_url_base TEXT,
   db_name TEXT DEFAULT CURRENT_CATALOG
)
RETURNS JSONB
LANGUAGE plpgsql
SET search_path = pg_catalog
STABLE
AS $$
DECLARE
    methods_array   JSONB;
    method_descriptions JSONB;
    method_paths    JSONB;
    path_template   TEXT;
    methods_list    TEXT;
    rpc_methods     JSONB;
    file_methods    JSONB;
    file_paths      JSONB;
    file_path       TEXT;
BEGIN
    -- Deliberately SECURITY INVOKER (the default — no SECURITY DEFINER
    -- clause above): capabilities() filters by has_function_privilege
    -- (current_user, ...), and current_user only reflects the caller's
    -- authenticated role if this function runs as invoker. A SECURITY
    -- DEFINER function forces current_user to its owner for its entire
    -- execution, including nested calls to capabilities() below — that
    -- would silently defeat the role-based filtering the Go handler
    -- relies on (it does SET LOCAL ROLE before calling this function).
    --
    -- Pull the list of callable methods from the same source that the
    -- capabilities() method uses, so the spec stays in sync with what
    -- is actually executable, and reflects only what the calling role
    -- may call. The first element of the array is the synthetic
    -- "capabilities" entry that lists the database itself.
    methods_array := COALESCE(pgarachne.capabilities()::jsonb, '[]'::jsonb);

    -- Methods of kind "file" are served by POST /file, everything else by
    -- /jsonrpc. They are documented separately below.
    SELECT COALESCE(jsonb_agg(e) FILTER (WHERE e->>'kind' IS DISTINCT FROM 'file'), '[]'::jsonb),
           COALESCE(jsonb_agg(e) FILTER (WHERE e->>'kind' = 'file'), '[]'::jsonb)
    INTO rpc_methods, file_methods
    FROM jsonb_array_elements(methods_array) AS e;

    -- Build the per-method extension block. Each entry carries the
    -- JSON-RPC method name, its first-line description, and the
    -- parameters schema parsed from the function's --- PARAMS ---
    -- comment marker (or a generic placeholder when absent).
    SELECT COALESCE(jsonb_agg(jsonb_build_object(
        'name',        method_entry->>'method',
        'description', COALESCE(method_entry->>'description', 'No description'),
        'parameters',  COALESCE(method_entry->'parameters', '{}'::jsonb)
    )), '[]'::jsonb)
    INTO method_descriptions
    FROM jsonb_array_elements(rpc_methods) AS method_entry;

    -- Aggregate the method names into a comma-separated string for the
    -- human-readable description. Order follows the source order, so
    -- the most "official" methods (capabilities, etc.) appear first.
    SELECT string_agg(method_entry->>'method', ', ' ORDER BY ord)
    INTO methods_list
    FROM jsonb_array_elements(rpc_methods)
    WITH ORDINALITY AS t(method_entry, ord);

    path_template := '/' || pgarachne.api_prefix() || '/' || pgarachne.database_url_segment() || '/jsonrpc';

    -- One native `paths` entry per exposed method, at a virtual
    -- /rpc/{method} address. These paths do not exist as real HTTP
    -- routes — every actual call still goes through the single
    -- /jsonrpc endpoint above — they exist purely so tooling that
    -- expects one operation per path (Swagger UI, Postman, codegen)
    -- can list and describe each method individually. Each operation's
    -- description spells out the real JSON-RPC request needed to
    -- invoke it. Method names may contain dots (api.hello_world),
    -- which need no escaping as either a jsonb object key or an
    -- OpenAPI path segment.
    SELECT COALESCE(jsonb_object_agg(
        '/' || pgarachne.api_prefix() || '/' || pgarachne.database_url_segment() || '/rpc/' || (method_entry->>'method'),
        jsonb_build_object(
            'post', jsonb_build_object(
                'operationId', replace(method_entry->>'method', '.', '_'),
                'summary',     'Call ' || (method_entry->>'method'),
                'description', COALESCE(method_entry->>'description', 'No description') ||
                               E'\n\nThis path is a documentation-only placeholder — there is no real HTTP route at this address. ' ||
                               'To actually call this method, send: POST ' || path_template ||
                               ' with body {"jsonrpc":"2.0","method":"' || (method_entry->>'method') ||
                               '","params":<params matching the schema below>,"id":1}',
                'tags',        jsonb_build_array(
                    CASE WHEN (method_entry->>'method') = 'capabilities'
                        THEN 'pgarachne'
                        ELSE split_part(method_entry->>'method', '.', 1)
                    END
                ),
                'requestBody', jsonb_build_object(
                    'required', true,
                    'content', jsonb_build_object(
                        'application/json', jsonb_build_object(
                            'schema', COALESCE(method_entry->'parameters', jsonb_build_object('type', 'object'))
                        )
                    )
                ),
                'responses', jsonb_build_object(
                    '200', jsonb_build_object(
                        'description', 'Successful call (via /jsonrpc) — result is the function''s JSON return value',
                        'content', jsonb_build_object(
                            'application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcResponse'))
                        )
                    ),
                    '400', jsonb_build_object('description', 'Malformed JSON-RPC request or invalid parameters',
                        'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                    '401', jsonb_build_object('description', 'Missing or invalid Authorization header',
                        'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                    '403', jsonb_build_object('description', 'Authenticated but not permitted to call this method',
                        'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                    '404', jsonb_build_object('description', 'Unknown method',
                        'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                    '409', jsonb_build_object('description', 'Idempotency key has been used before',
                        'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                    '500', jsonb_build_object('description', 'Server-side error while executing the SQL function',
                        'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError'))))
                ),
                'security', jsonb_build_array(jsonb_build_object('BearerAuth', '{}'::jsonb))
            )
        )
    ), '{}'::jsonb)
    INTO method_paths
    FROM jsonb_array_elements(rpc_methods) AS method_entry;

    -- Real POST /file operation, present only when the caller may execute at
    -- least one file function. Responses are binary (a single file in its own
    -- media type, or application/zip); errors are always JSON.
    file_path := '/' || pgarachne.api_prefix() || '/' || pgarachne.database_url_segment() || '/file';
    file_paths := CASE WHEN jsonb_array_length(file_methods) = 0 THEN '{}'::jsonb ELSE
        jsonb_build_object(file_path, jsonb_build_object('post', jsonb_build_object(
            'summary',     'Download a file or ZIP produced by a database function',
            'description', 'The method must return rows (path, content, mime_type, store_only). One row is returned as-is, several rows (or options.force_zip) as a ZIP archive.',
            'tags',        jsonb_build_array('File'),
            'requestBody', jsonb_build_object('required', true, 'content', jsonb_build_object(
                'application/json', jsonb_build_object('schema', jsonb_build_object(
                    'type', 'object',
                    'required', jsonb_build_array('method'),
                    'properties', jsonb_build_object(
                        'method', jsonb_build_object('type', 'string', 'description', 'schema.function returning file rows'),
                        'params', jsonb_build_object('type', 'object', 'description', 'Passed to the function as jsonb.'),
                        'idempotencyKey', jsonb_build_object('type', 'string'),
                        'options', jsonb_build_object('type', 'object', 'properties', jsonb_build_object(
                            'filename', jsonb_build_object('type', 'string'),
                            'force_zip', jsonb_build_object('type', 'boolean', 'default', false),
                            'compression_level', jsonb_build_object('type', 'integer', 'minimum', 0, 'maximum', 9, 'default', 6)
                        ))
                    )
                ))
            )),
            'responses', jsonb_build_object(
                '200', jsonb_build_object('description', 'The file, or a ZIP archive of several files',
                    'content', jsonb_build_object(
                        'application/octet-stream', jsonb_build_object('schema', jsonb_build_object('type', 'string', 'format', 'binary')),
                        'application/zip', jsonb_build_object('schema', jsonb_build_object('type', 'string', 'format', 'binary')))),
                '400', jsonb_build_object('description', 'Invalid request',
                    'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                '401', jsonb_build_object('description', 'Missing or invalid Authorization header',
                    'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                '403', jsonb_build_object('description', 'Not permitted to call this method',
                    'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                '404', jsonb_build_object('description', 'Unknown method, or the function returned no rows',
                    'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                '413', jsonb_build_object('description', 'Response exceeds FILE_MAX_BYTES / FILE_MAX_ENTRIES',
                    'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                '500', jsonb_build_object('description', 'Function failed or returned an invalid file structure',
                    'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError'))))
            ),
            'security', jsonb_build_array(jsonb_build_object('BearerAuth', '{}'::jsonb)),
            'x-pgarachne-methods', (
                SELECT jsonb_agg(jsonb_build_object(
                    'name',        m->>'method',
                    'description', COALESCE(m->>'description', 'No description'),
                    'parameters',  COALESCE(m->'parameters', '{}'::jsonb)))
                FROM jsonb_array_elements(file_methods) AS m)
        )))
    END;

    RETURN jsonb_build_object(
        'openapi', '3.1.0',
        'info', jsonb_build_object(
            'title',       'PgArachne API for ''' || CURRENT_CATALOG || ''' database',
            'summary',     'JSON-RPC gateway for PostgreSQL functions',
            'version',     '1.0.0',
            'description', 'Auto-generated OpenAPI 3.1 spec. Set the JSON-RPC `method` field to one of: ' ||
                            COALESCE(methods_list, '(no methods exposed)')
        ),
        'servers', jsonb_build_array(
            jsonb_build_object(
                -- The bare origin, not origin+/jsonrpc: every `paths` key
                -- below (both /jsonrpc and the per-method /rpc/* entries) is
                -- already a full absolute path, and per OpenAPI 3.1's URL
                -- resolution rule (server.url + path key) the server entry
                -- must therefore be just the origin, or URLs built by
                -- tooling from this spec would double up the path.
                'url',         server_url_base,
                'description', 'PgArachne API base URL'
            )
        ),
        'paths', jsonb_build_object(
            path_template,
            jsonb_build_object(
                'post', jsonb_build_object(
                    'summary',     'Invoke any exposed database function via JSON-RPC',
                    'description', 'All exposed methods: ' || COALESCE(methods_list, '(none)'),
                    'tags',        ARRAY['JSON-RPC'],
                    'requestBody', jsonb_build_object(
                        'required', true,
                        'content', jsonb_build_object(
                            'application/json', jsonb_build_object(
                                'schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcRequest')
                            )
                        )
                    ),
                    'responses', jsonb_build_object(
                        '200', jsonb_build_object(
                            'description', 'Successful JSON-RPC response (result field populated)',
                            'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcResponse')))
                        ),
                        '400', jsonb_build_object('description', 'Malformed JSON-RPC request',
                            'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                        '401', jsonb_build_object('description', 'Missing or invalid Authorization header',
                            'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                        '409', jsonb_build_object('description', 'Idempotency key has been used before',
                            'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                        '429', jsonb_build_object('description', 'Login rate limit exceeded',
                            'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError')))),
                        '500', jsonb_build_object('description', 'Server-side error while executing the SQL function',
                            'content', jsonb_build_object('application/json', jsonb_build_object('schema', jsonb_build_object('$ref', '#/components/schemas/JsonRpcError'))))
                    ),
                    'security', jsonb_build_array(
                        jsonb_build_object('BearerAuth', '{}'::jsonb)
                    ),
                    -- PgArachne-specific extension. OpenAPI 3.1 explicitly
                    -- permits x-* extensions at any level, and we use this
                    -- slot to expose the per-method metadata that the single
                    -- JSON-RPC POST operation cannot convey in the standard
                    -- schema. Tools that understand the extension can render
                    -- a method picker; others ignore it safely.
                    'x-pgarachne-methods', method_descriptions
                )
            )
        ) || method_paths || file_paths,
        'components', jsonb_build_object(
            'schemas', jsonb_build_object(
                'JsonRpcRequest', jsonb_build_object(
                    'type', 'object',
                    'properties', jsonb_build_object(
                        'jsonrpc', jsonb_build_object(
                            'type',    'string',
                            'const',   '2.0',
                            'examples', jsonb_build_array('2.0')
                        ),
                        'method', jsonb_build_object(
                            'type',    'string',
                            'examples', jsonb_build_array('api.hello_world')
                        ),
                        'id', jsonb_build_object(
                            'type',     jsonb_build_array('integer', 'string', 'null'),
                            'examples', jsonb_build_array(1, 'abc', NULL)
                        ),
                        'params', jsonb_build_object(
                            'type',        'object',
                            'description', 'Function arguments, passed through to the SQL function as jsonb.'
                        ),
                        'idempotencyKey', jsonb_build_object(
                            'type',        'string',
                            'description', 'Optional non-standard extension. When present, a previously-seen key returns HTTP 409 Conflict.'
                        )
                    ),
                    'required', jsonb_build_array('jsonrpc', 'method')
                ),
                'JsonRpcResponse', jsonb_build_object(
                    'type', 'object',
                    'properties', jsonb_build_object(
                        'jsonrpc', jsonb_build_object('type', 'string', 'const', '2.0'),
                        'result',  jsonb_build_object('description', 'Function result. Shape depends on the called method.'),
                        'id',      jsonb_build_object('type', jsonb_build_array('integer', 'string', 'null'))
                    )
                ),
                'JsonRpcError', jsonb_build_object(
                    'type', 'object',
                    'properties', jsonb_build_object(
                        'jsonrpc', jsonb_build_object('type', 'string', 'const', '2.0'),
                        'error',   jsonb_build_object(
                            'type', 'object',
                            'properties', jsonb_build_object(
                                'code',    jsonb_build_object('type', 'integer'),
                                'message', jsonb_build_object('type', 'string')
                            ),
                            'required', jsonb_build_array('message')
                        ),
                        'id', jsonb_build_object('type', jsonb_build_array('integer', 'string', 'null'))
                    )
                )
            ),
            'securitySchemes', jsonb_build_object(
                'BearerAuth', jsonb_build_object(
                    'type',        'http',
                    'scheme',      'bearer',
                    'description', 'Accepts a short-lived JWT or a long-lived API token.'
                )
            )
        )
    );
END;
$$;

COMMENT ON FUNCTION pgarachne.generate_openapi_spec(text, text)
    IS 'Build an OpenAPI 3.1 spec for the current database, filtered to the methods the calling role may execute. server_url_base is the public base URL (e.g. https://api.example.com). The second argument is accepted for API symmetry and currently unused; the function always reflects the database it is invoked from. paths includes the real /jsonrpc endpoint plus one virtual /rpc/{method} path per exposed method (documentation only — real calls always go through /jsonrpc).';
GRANT EXECUTE ON FUNCTION pgarachne.generate_openapi_spec(text, text) TO public;

--

CREATE TABLE IF NOT EXISTS pgarachne.requests (
    idempotency_id uuid PRIMARY KEY,
    created_at timestamptz DEFAULT CURRENT_TIMESTAMP
);

-- Index speeds up the periodic cleanup below. Without it, every sweep
-- would do a sequential scan on a table that grows without bound.
CREATE INDEX IF NOT EXISTS requests_created_at_idx
    ON pgarachne.requests (created_at);


CREATE OR REPLACE FUNCTION pgarachne.to_uuid(_text text)
RETURNS uuid
LANGUAGE sql
IMMUTABLE
STRICT
PARALLEL SAFE
AS $fn$

	SELECT
		CASE
			WHEN pg_input_is_valid(_text, 'uuid') THEN _text
			WHEN pg_input_is_valid(_text, 'bigint') THEN lpad(to_hex(CASE WHEN pg_input_is_valid(_text, 'bigint') THEN _text END::bigint), 32, '0')
			ELSE md5(_text)
		END::uuid;

$fn$;

COMMENT ON FUNCTION pgarachne.to_uuid(text) IS 'Smart UUID cast: preserves valid UUIDs, converts BIGINTs to 32-char hex, and uses MD5 hash as fallback for other strings.';
GRANT EXECUTE ON FUNCTION pgarachne.to_uuid(text) TO public;

-- The single-argument signature from v2.1 and earlier shared one key space
-- across all roles, so any authenticated caller could pre-reserve (and so
-- block) another caller's key. Drop it so upgraded installs cannot keep
-- calling the unscoped variant.
DROP FUNCTION IF EXISTS pgarachne.save_idempotency_key(text);

CREATE OR REPLACE FUNCTION pgarachne.save_idempotency_key(_key text, _scope text DEFAULT NULL)
RETURNS boolean
LANGUAGE plpgsql
AS $fn$
DECLARE
   v_scope text := COALESCE(NULLIF(_scope, ''), current_user::text);
   v_rows  bigint;
BEGIN
   IF _key IS NULL THEN
      RETURN FALSE;
   END IF;

   -- The scope is caller-supplied, so it is only accepted when the caller
   -- could act as that role anyway: its own name, or a role it is a member
   -- of. PgArachne's service role passes the role it is about to SET ROLE
   -- to, and that switch already requires membership. Without this check
   -- any role could reserve (and so block) another role's keys.
   IF v_scope <> current_user::text AND NOT EXISTS (
      SELECT 1
      FROM pg_catalog.pg_roles r
      WHERE r.rolname = v_scope
         AND pg_catalog.pg_has_role(current_user, r.oid, 'MEMBER')
   ) THEN
      -- 28000 (invalid_authorization_specification), not 42501, so the
      -- gateway can tell it apart from a missing INSERT privilege.
      RAISE EXCEPTION 'not allowed to use idempotency scope %', v_scope
         USING ERRCODE = '28000';
   END IF;

   -- Keys are namespaced by scope. Hashing scope and key together also
   -- avoids to_uuid()'s aliasing ('1', '01', '+1' and
   -- '00000000-0000-0000-0000-000000000001' would otherwise collide). The
   -- scope is length-prefixed: with a bare "scope:key" concatenation, role
   -- "a" with key "b:c" and role "a:b" with key "c" hash identically.
   -- No conflict target and no RETURNING: both would require SELECT on the
   -- table, and a direct-credential user then needs only INSERT (it cannot
   -- read other roles' reserved keys). The primary key is the only unique
   -- constraint, so "DO NOTHING" without a target means the same thing.
   INSERT INTO pgarachne.requests (idempotency_id)
   VALUES (md5(length(v_scope)::text || ':' || v_scope || ':' || _key)::uuid)
   ON CONFLICT DO NOTHING;
   GET DIAGNOSTICS v_rows = ROW_COUNT;

   RETURN v_rows = 1;
END;
$fn$;

COMMENT ON FUNCTION pgarachne.save_idempotency_key(text, text) IS 'Atomically reserves an idempotency key for the current request, namespaced by _scope (the authenticated role; defaults to current_user). _scope must be current_user or a role current_user is a member of (otherwise SQLSTATE 28000). Returns TRUE on first use, FALSE on a duplicate (caller should reject as a replay). Cleanup is the operator''s responsibility — see pgarachne.cleanup_idempotency_keys().';
GRANT EXECUTE ON FUNCTION pgarachne.save_idempotency_key(text, text) TO public;


-- =============================================================================
-- Function: pgarachne.cleanup_idempotency_keys
-- Description: Removes idempotency keys older than the given retention window.
--              Call this from cron, pg_cron, or any external scheduler. A
--              sensible default is once per hour with a 24h window.
--              Returns the number of rows deleted.
-- =============================================================================
CREATE OR REPLACE FUNCTION pgarachne.cleanup_idempotency_keys(_older_than interval DEFAULT '24 hours')
RETURNS bigint
LANGUAGE SQL
AS $fn$

   WITH deleted AS (
      DELETE FROM pgarachne.requests
      WHERE created_at < NOW() - _older_than
      RETURNING 1
   )
   SELECT COUNT(*)::bigint FROM deleted;

$fn$;

COMMENT ON FUNCTION pgarachne.cleanup_idempotency_keys(interval) IS 'Deletes idempotency keys older than the supplied interval (default 24h). Schedule via pg_cron or an external scheduler. Returns the number of rows removed.';
GRANT EXECUTE ON FUNCTION pgarachne.cleanup_idempotency_keys(interval) TO public;
