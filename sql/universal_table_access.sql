-- Universal Table Access Functions (PostgREST-like emulation)
-- These functions provide generic CRUD operations for ANY table in the database.
-- They mimic PostgREST behavior but accept parameters as a single JSONB object.
--
-- DEFAULT SCHEMA: 'api' (if not specified in params)
--
-- SECURITY: All four functions validate _schema and _table against a strict
-- whitelist pattern ([a-z_][a-z0-9_]*) before building dynamic SQL. format()'s
-- %I specifier also escapes identifiers safely, so this is defense in depth
-- — the goal is to fail fast with a clear error rather than bubble up a
-- cryptic "invalid identifier" message from PostgreSQL, and to keep the
-- surface area limited to plain lowercase names. Schemas like pg_catalog
-- and information_schema are reachable only by callers who can EXECUTE
-- these functions, so the validation pattern is the first line of guard.

-- We assume 'api' schema exists (created by main schema.sql conventions usually)
CREATE SCHEMA IF NOT EXISTS api;

-- =============================================================================
-- Helper: api._validate_identifier
-- Description: Raises an exception if the supplied string is not a safe
--              unquoted PostgreSQL identifier. Used by all universal_*
--              functions to validate _schema and _table before dynamic SQL.
-- =============================================================================
CREATE OR REPLACE FUNCTION api._validate_identifier(_name text, _role text)
RETURNS void
LANGUAGE plpgsql
IMMUTABLE
AS $fn$
BEGIN
	IF _name IS NULL OR _name !~ '^[a-z_][a-z0-9_]*$' THEN
		RAISE EXCEPTION 'Invalid %: % (must match [a-z_][a-z0-9_]*)', _role, _name;
	END IF;
END;
$fn$;

COMMENT ON FUNCTION api._validate_identifier(text, text) IS 'Internal helper. Raises if the identifier is not a safe unquoted PostgreSQL name ([a-z_][a-z0-9_]*). Note: this validates *shape* only — it does NOT restrict which schemas/tables may be targeted. Access control still relies on the calling role''s privileges, just like direct SQL.';

-- =============================================================================
-- 1. READ (GET)
-- =============================================================================
CREATE OR REPLACE FUNCTION api.universal_read(_params jsonb)
RETURNS json AS $$
DECLARE
	_schema text;
	_table  text;
	_cols   text;
	_cols_ok boolean;
	_limit  int;
	_offset int;
	_max_rows int;
	_order  text;
	_filters jsonb;
	_where  text := 'TRUE';
	_key    text;
	_val    text;
	_query  text;
	_result json;
BEGIN
	-- Extract parameters
	_schema := COALESCE(_params->>'schema', 'api');
	_table  := _params->>'table';
	IF _table IS NULL THEN
		RAISE EXCEPTION 'Parameter "table" is required.';
	END IF;
	PERFORM api._validate_identifier(_schema, 'schema');
	PERFORM api._validate_identifier(_table, 'table');

	_cols   := COALESCE(_params->>'select', '*');
	_limit  := COALESCE((_params->>'limit')::int, 10);
	_offset := COALESCE((_params->>'offset')::int, 0);

	-- Bound the result size: without a cap one call can make the server
	-- build an arbitrarily large JSON document in memory. The maximum can be
	-- raised per database or role with
	--   ALTER DATABASE … SET app.universal_read_max_rows = '5000';
	_max_rows := COALESCE(NULLIF(current_setting('app.universal_read_max_rows', true), '')::int, 1000);
	IF _limit < 1 OR _limit > _max_rows THEN
		RAISE EXCEPTION 'Invalid "limit": % (must be between 1 and %)', _limit, _max_rows;
	END IF;
	IF _offset < 0 THEN
		RAISE EXCEPTION 'Invalid "offset": % (must be >= 0)', _offset;
	END IF;
	_order  := _params->>'order';
	_filters := COALESCE(_params->'filters', '{}'::jsonb);

	-- Security: Validate _cols (prevent SQL Injection). Each comma-separated
	-- item must be either * or a plain column name, and is re-emitted with
	-- quote_ident. A character-class check on the whole string is not enough:
	-- it still admits keywords, e.g. "* from other.t union all select *".
	SELECT string_agg(
		CASE
			WHEN btrim(item) = '*' THEN '*'
			WHEN btrim(item) ~* '^[a-z_][a-z0-9_]*$' THEN quote_ident(lower(btrim(item)))
			ELSE NULL
		END, ', ' ORDER BY ord),
		bool_and(btrim(item) = '*' OR btrim(item) ~* '^[a-z_][a-z0-9_]*$')
	INTO _cols, _cols_ok
	FROM unnest(string_to_array(_cols, ',')) WITH ORDINALITY AS u(item, ord);
	IF _cols IS NULL OR NOT _cols_ok THEN
		RAISE EXCEPTION 'Invalid "select" parameter (expected * or comma-separated column names)';
	END IF;

	-- Security: Validate _order (prevent SQL Injection).
	-- Whitelist pattern: comma-separated identifiers, each optionally followed
	-- by ASC or DESC. Rejects subqueries, semicolons, parentheses, and any
	-- other SQL keywords.
	IF _order IS NOT NULL THEN
		IF _order !~* '^\s*[a-z_][a-z0-9_]*(\s+(ASC|DESC))?\s*(,\s*[a-z_][a-z0-9_]*(\s+(ASC|DESC))?\s*)*$' THEN
			RAISE EXCEPTION 'Invalid "order" parameter: % (expected comma-separated column names with optional ASC/DESC)', _order;
		END IF;
	END IF;

	-- Build WHERE clause
	FOR _key, _val IN
		SELECT * FROM jsonb_each_text(_filters)
	LOOP
		-- Note: This only supports equality checks. Safe due to %I and %L.
		-- A JSON null filters on IS NULL ("col = NULL" never matches a row).
		_where := _where || CASE
			WHEN _val IS NULL THEN format(' AND %I IS NULL', _key)
			ELSE format(' AND %I = %L', _key, _val)
		END;
	END LOOP;

	-- Construct the query
	_query := format('SELECT COALESCE(json_agg(t), ''[]'') FROM (SELECT %s FROM %I.%I WHERE %s', _cols, _schema, _table, _where);

	IF _order IS NOT NULL THEN
		-- Note: %s is used because _order acts as a clause, but we validated it above.
		_query := _query || format(' ORDER BY %s', _order);
	END IF;

	_query := _query || format(' LIMIT %L OFFSET %L) t', _limit, _offset);

	EXECUTE _query INTO _result;

	RETURN _result;
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION api.universal_read(jsonb) IS 'Generic Read function.
--- PARAMS ---
{
  "schema": {"type": "string", "description": "Schema name", "default": "api"},
  "table": {"type": "string", "description": "Table name (required)"},
  "select": {"type": "string", "description": "* or comma-separated column names", "default": "*"},
  "limit": {"type": "integer", "description": "Maximum rows; upper bound is app.universal_read_max_rows (1000 unless changed)", "minimum": 1, "default": 10},
  "offset": {"type": "integer", "minimum": 0, "default": 0},
  "order": {"type": "string", "description": "Comma-separated columns with optional ASC/DESC, e.g. id DESC"},
  "filters": {"type": "object", "description": "Column/value equality filters, e.g. {\"id\": 1}; null means IS NULL"}
}';


-- =============================================================================
-- 2. CREATE (POST)
-- =============================================================================
-- Returns a single object. If strict PostgREST emulation is desired, should return array.
--
-- Columns are derived from the JSON object's keys; types come from the catalog
-- so that columns omitted from the payload (serial PK, created_at, ...) get
-- their DEFAULT values instead of being overwritten with NULL. The CTE is
-- required because INSERT ... SELECT cannot name the target table in RETURNING
-- to build a whole-row value (missing FROM-clause entry).
CREATE OR REPLACE FUNCTION api.universal_create(_params jsonb)
RETURNS json AS $$
DECLARE
	_schema text;
	_table  text;
	_data   jsonb;
	_columns text;
	_typed   text;
	_result  json;
BEGIN
	_schema := COALESCE(_params->>'schema', 'api');
	_table  := _params->>'table';
	_data   := _params->'data';

	IF _table IS NULL OR _data IS NULL THEN
		RAISE EXCEPTION 'Parameters "table" and "data" are required.';
	END IF;
	PERFORM api._validate_identifier(_schema, 'schema');
	PERFORM api._validate_identifier(_table, 'table');

	SELECT
		string_agg(quote_ident(a.attname), ', '),
		string_agg(format('%I %s', a.attname, format_type(a.atttypid, a.atttypmod)), ', ')
	INTO _columns, _typed
	FROM pg_attribute a
	JOIN pg_class c   ON c.oid = a.attrelid
	JOIN pg_namespace n ON n.oid = c.relnamespace
	WHERE n.nspname = _schema AND c.relname = _table
	  AND a.attnum > 0 AND NOT a.attisdropped
	  AND a.attname IN (SELECT jsonb_object_keys(_data));

	IF _columns IS NULL THEN
		RAISE EXCEPTION 'No matching columns for insert';
	END IF;

	EXECUTE format(
		'WITH ins AS (
			INSERT INTO %I.%I (%s)
			SELECT %s FROM jsonb_to_record($1) AS t(%s)
			RETURNING *
		) SELECT row_to_json(ins)::json FROM ins',
		_schema, _table, _columns, _columns, _typed
	) USING _data INTO _result;

	RETURN _result;
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION api.universal_create(jsonb) IS 'Generic Create function.
--- PARAMS ---
{
  "schema": {"type": "string", "description": "Schema name", "default": "api"},
  "table": {"type": "string", "description": "Table name (required)"},
  "data": {"type": "object", "description": "Column/value pairs to insert (required)"}
}';


-- =============================================================================
-- 3. UPDATE (PATCH)
-- =============================================================================
CREATE OR REPLACE FUNCTION api.universal_update(_params jsonb)
RETURNS json AS $$
DECLARE
	_schema text;
	_table  text;
	_data   jsonb;
	_filters jsonb;
	_where  text := 'TRUE';
	_set_clause text;
	_key    text;
	_val    text;
	_result json;
BEGIN
	_schema := COALESCE(_params->>'schema', 'api');
	_table  := _params->>'table';
	_data   := _params->'data';
	_filters := COALESCE(_params->'filters', '{}'::jsonb);

	IF _table IS NULL OR _data IS NULL THEN
		RAISE EXCEPTION 'Parameters "table" and "data" are required.';
	END IF;
	PERFORM api._validate_identifier(_schema, 'schema');
	PERFORM api._validate_identifier(_table, 'table');

	-- Build SET clause
	SELECT string_agg(format('%I = %L', key, value), ', ')
	INTO _set_clause
	FROM jsonb_each_text(_data);

	IF _set_clause IS NULL THEN
		RAISE EXCEPTION 'No data provided for update';
	END IF;

	-- Refuse to touch every row by accident: a missing or empty "filters"
	-- object would otherwise turn into WHERE TRUE. Pass "all": true to
	-- operate on the whole table deliberately.
	IF (jsonb_typeof(_filters) <> 'object' OR _filters = '{}'::jsonb)
		AND COALESCE((_params->>'all')::boolean, false) IS NOT TRUE THEN
		RAISE EXCEPTION 'Parameter "filters" must be a non-empty object (or set "all": true to affect every row).';
	END IF;

	-- Build WHERE clause
	FOR _key, _val IN
		SELECT * FROM jsonb_each_text(_filters)
	LOOP
		-- A JSON null filters on IS NULL ("col = NULL" never matches a row).
		_where := _where || CASE
			WHEN _val IS NULL THEN format(' AND %I IS NULL', _key)
			ELSE format(' AND %I = %L', _key, _val)
		END;
	END LOOP;

	-- Use CTE to handle multiple updated rows and return them as a JSON array
	EXECUTE format(
		'WITH rows AS (UPDATE %I.%I SET %s WHERE %s RETURNING *) SELECT COALESCE(json_agg(rows), ''[]''::json) FROM rows',
		_schema, _table, _set_clause, _where
	) INTO _result;

	RETURN _result;
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION api.universal_update(jsonb) IS 'Generic Update function.
--- PARAMS ---
{
  "schema": {"type": "string", "description": "Schema name", "default": "api"},
  "table": {"type": "string", "description": "Table name (required)"},
  "data": {"type": "object", "description": "Column/value pairs to set (required)"},
  "filters": {"type": "object", "description": "Column/value equality filters, e.g. {\"id\": 1}; null means IS NULL"},
  "all": {"type": "boolean", "description": "Must be true to update every row when filters is empty", "default": false}
}';


-- =============================================================================
-- 4. DELETE
-- =============================================================================
CREATE OR REPLACE FUNCTION api.universal_delete(_params jsonb)
RETURNS json AS $$
DECLARE
	_schema text;
	_table  text;
	_filters jsonb;
	_where  text := 'TRUE';
	_key    text;
	_val    text;
	_result json;
BEGIN
	_schema := COALESCE(_params->>'schema', 'api');
	_table  := _params->>'table';
	_filters := COALESCE(_params->'filters', '{}'::jsonb);

	IF _table IS NULL THEN
		RAISE EXCEPTION 'Parameter "table" is required.';
	END IF;
	PERFORM api._validate_identifier(_schema, 'schema');
	PERFORM api._validate_identifier(_table, 'table');

	-- Refuse to touch every row by accident: a missing or empty "filters"
	-- object would otherwise turn into WHERE TRUE. Pass "all": true to
	-- operate on the whole table deliberately.
	IF (jsonb_typeof(_filters) <> 'object' OR _filters = '{}'::jsonb)
		AND COALESCE((_params->>'all')::boolean, false) IS NOT TRUE THEN
		RAISE EXCEPTION 'Parameter "filters" must be a non-empty object (or set "all": true to affect every row).';
	END IF;

	-- Build WHERE clause
	FOR _key, _val IN
		SELECT * FROM jsonb_each_text(_filters)
	LOOP
		-- A JSON null filters on IS NULL ("col = NULL" never matches a row).
		_where := _where || CASE
			WHEN _val IS NULL THEN format(' AND %I IS NULL', _key)
			ELSE format(' AND %I = %L', _key, _val)
		END;
	END LOOP;

	-- Use CTE to handle multiple deleted rows and return them as a JSON array
	EXECUTE format(
		'WITH rows AS (DELETE FROM %I.%I WHERE %s RETURNING *) SELECT COALESCE(json_agg(rows), ''[]''::json) FROM rows',
		_schema, _table, _where
	) INTO _result;

	RETURN _result;
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION api.universal_delete(jsonb) IS 'Generic Delete function.
--- PARAMS ---
{
  "schema": {"type": "string", "description": "Schema name", "default": "api"},
  "table": {"type": "string", "description": "Table name (required)"},
  "filters": {"type": "object", "description": "Column/value equality filters, e.g. {\"id\": 1}; null means IS NULL"},
  "all": {"type": "boolean", "description": "Must be true to delete every row when filters is empty", "default": false}
}';
