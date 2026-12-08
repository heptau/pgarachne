# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Dates are the day the corresponding Git tag was created (UTC).

## [Unreleased]

## [3.1.0] - 2026-12-08

### Added

- **Passkey (WebAuthn / FIDO2) login.** A passkey login returns the same `{token, token_type, expires_in}` JWT as `POST /{prefix}/{database}/token`, so everything after login (auth middleware, `SET LOCAL ROLE`, function calls) is unchanged. New endpoints under `/{prefix}/{database}/passkey/`: `register/options` + `register` (enrol; **HTTP Basic credentials only** — a JWT or API token is refused, so a stolen session cannot be turned into permanent access), `login/options` + `login` (unauthenticated, discoverable credentials), `GET credentials` and `DELETE credentials/{credential_id}` (list/remove the caller's own keys; no key material is ever returned). Enabled by setting `WEBAUTHN_RP_ID` (plus optional `WEBAUTHN_RP_DISPLAY_NAME`, `WEBAUTHN_RP_ORIGINS`, `WEBAUTHN_CHALLENGE_TTL`); requires `JWT_SECRET` and the new optional `sql/passkeys.sql` module. Passkeys are bound to a PostgreSQL role that can log in, is not a superuser, has no expired `VALID UNTIL` and is switchable by the service role — checked in SQL on every registration and login. Challenges are stored in PostgreSQL (unlogged table), are single-use and expire; the user handle is random (not derived from the role name) and bound to the role's OID and name, so a renamed or dropped-and-recreated role never inherits passkeys. Unauthenticated passkey routes use their own rate budget (4× `LOGIN_RATE_LIMIT_PER_IP`, charged before any database access), answer identically for missing/unreachable databases and a missing module, and a role may register at most 20 passkeys.
- Session JWTs now carry an informational `amr` claim (`["pwd"]` for HTTP Basic logins, `["hwk"]` for passkeys). Authorisation never depends on it.
- Prometheus counter `pgarachne_passkey_events_total{event,result}`.
- CORS preflight now allows the `DELETE` method (used by `DELETE …/passkey/credentials/{id}`).
- Docs site: the home page `<head>` now carries schema.org JSON-LD for `SoftwareApplication` (name, description, operating systems, MIT licence, download link, repository) and `WebSite`, so search engines recognise PgArachne as a concrete piece of software rather than an article.

### Fixed

- **Security:** the `method` label of `pgarachne_jsonrpc_requests_total` and `pgarachne_file_requests_total` was taken from the request, including requests rejected before authentication. Any client could create an unbounded number of Prometheus series (each kept for the life of the process) by sending ever-new method names, and so exhaust the gateway's memory. Requests rejected before authentication and calls to non-existent functions are now counted as `unknown`, and at most 500 distinct method names are kept as labels (the rest are counted as `other`).
- **Security:** the cache key of Basic-auth (direct credential) connection pools was `username@dbname:HMAC(password)`. Because quoted database names may contain `@`, two different (user, database) pairs with the same password could map to the same key and share one authenticated pool. The key is now an HMAC over the length-prefixed database name, username and password.
- **Security:** `pgarachne.save_idempotency_key` hashed `scope || ':' || key`, so role `a` with key `b:c` and role `a:b` with key `c` reserved the same idempotency slot. The scope is now length-prefixed. Re-apply `sql/schema.sql`; keys reserved before the upgrade are not recognised as duplicates afterwards.
- **Security:** `pgarachne.passkey_delete` matched the role by name only; it now also requires the role's OID to match (like `passkey_list`), so a role that takes over the name of a dropped or renamed role cannot delete the previous identity's passkeys. Re-apply `sql/passkeys.sql`.
- **Security:** `-start` wrote the PID file with `os.WriteFile`, which follows symlinks; with the fallback location `/tmp/pgarachne.pid` (used when there is no user cache directory) another local user could pre-create a symlink and have a file truncated, or plant a PID that `-stop` would then signal. The fallback is now a per-user directory, the file is written to a temporary file and renamed into place, and `-stop` only accepts a regular file owned by the current user.
- **Security:** the JWT Getter tool (`tools/jwt-getter`) rendered the decoded token payload with `innerHTML` without escaping; a quoted database name containing HTML ended up in the `db_name` claim and was executed. The payload is now HTML-escaped first.
- **Security:** `pgarachne.save_idempotency_key(key, scope)` accepted any caller-supplied `scope`, so a role with direct SQL access could reserve (and so block) keys in another role's namespace. The scope must now be the caller's own role or a role it is a member of; otherwise the function raises SQLSTATE `28000`, which the gateway reports like a failed role switch (HTTP 403 / `-32001`). The service role is unaffected, since `SET ROLE` already requires that membership. The function also no longer needs `SELECT` on `pgarachne.requests`: a direct-credential user needs only `INSERT` on it (the docs wrongly said `EXECUTE` on the function, which everyone already has) and cannot read other roles' reserved keys. Re-apply `sql/schema.sql`.
- Docs: `security-roles`, `configuration` (`PID_FILE`) and `metrics` (bounded `method` label) updated in all 10 languages; `llms.txt` now lists the Passkeys page.
- `api.universal_read` (`sql/universal_table_access.sql`) had no upper bound on `limit`, so one call could make PostgreSQL build an arbitrarily large JSON result. `limit` must now be between 1 and 1000 (raise the cap with `ALTER DATABASE … SET app.universal_read_max_rows = '…'`), and a negative `offset` is rejected with a clear error. Re-apply the file if you use these helpers.
- MCP `tools/call` results and SSE `NOTIFY` JSON payloads were decoded into Go `interface{}` and re-encoded, which turned every number into a float64 and silently changed integers above 2^53 (bigint ids, counters). Both are now passed through as raw JSON.

## [3.0.1] - 2026-11-12

### Fixed

- SSE streams were cut off after 60 seconds: the HTTP server's `WriteTimeout` is an absolute deadline for the whole response and nothing lifted it for `/sse`. The stream now sets its own write deadline, pushed forward before every event and heartbeat (10 s per write), so it lives until the client leaves or `SSE_IDLE_TIMEOUT` fires, while a client that stopped reading still cannot block the handler.
- Graceful shutdown with a connected SSE client ran into the 5 s drain deadline (an SSE stream never ends on its own), reported "Server forced to shutdown", skipped closing the SSE listeners and database pools and exited with status 1. SSE clients are now dropped as soon as shutdown starts, and a failed drain no longer skips the rest of the cleanup.
- MCP `resources/list` hid every table in a schema whose name merely starts with `pg` (`pgboss`, `pgmq`, …): the system-schema filter used `LIKE 'pg_%'` with an unescaped underscore, which is a single-character wildcard. Re-apply `sql/mcp_functions.sql`.
- `api.universal_read` / `universal_update` / `universal_delete` (`sql/universal_table_access.sql`): a JSON `null` in `filters` was rendered as `column = NULL`, which never matches, so `{"deleted_at": null}` silently selected no rows. It now filters on `IS NULL`. Re-apply the file if you use these helpers.
- CORS preflight now allows the `MCP-Protocol-Version`, `Mcp-Method` and `Mcp-Name` request headers. They are mandatory on every MCP request, so browser-based MCP clients on another origin could not call `/mcp` at all.
- `/sse` answered HTTP 429 with the raw driver error when a `LISTEN` failed on the database side; it now answers 503 `SSE listener unavailable` (429 is kept for the `SSE_MAX_CLIENTS` cap).
- MCP `tools/list`, `resources/*` and `prompts/*`: a backing SQL function returning SQL `NULL` no longer fails with a driver scan error.
- `pgarachne -start=true` (the `flag=value` spelling) no longer passes the flag on to the background process.

### Changed

- Docs: the vector logo (`pgarachne-logo.svg`) replaces the raster WebP in the home page hero and the README, and is also offered as an SVG favicon (PNG kept as fallback). The WebP stays for `og:image`/`twitter:image`, the PNG for `apple-touch-icon` and the web manifest, since social crawlers and installers do not accept SVG.

## [3.0.0] - 2026-10-10

### Added

- New browser tool **JWT Signer** (`tools/jwt-signer/index.html`, docs page in all 10 languages, hosted at `jwt-signer.pgarachne.com`): signs HS256 JWTs (`db_role`, `db_name`, `iat`, `exp`, optional `iss`/`aud` and extra claims) locally with a `JWT_SECRET` typed in by hand, with no request to PgArachne or the database. Negative lifetimes produce already expired tokens for testing. The secret is never stored (not in `localStorage`, cookies or the URL); a Content Security Policy with `connect-src 'none'` forbids all network access, nothing external is loaded, and the page carries prominent warnings against pasting production secrets into hosted pages.
- `POST /{prefix}/{database}/file` (issue #12): downloads binary files from set-returning PostgreSQL functions returning `(path, content bytea, mime_type, store_only)`. One row is served directly, several rows (or `options.force_zip`) as a streamed ZIP; `options.filename` and `options.compression_level` supported. Same auth, role switching, rate limiting and idempotency as `/jsonrpc`. Responses are forced to `attachment` with `nosniff` and `CSP: sandbox`; paths, media types and filenames are validated; new `FILE_MAX_BYTES` (64 MiB) and `FILE_MAX_ENTRIES` (1000) limits; Prometheus counter `pgarachne_file_requests_total`.
- `capabilities()` entries now carry `kind` (`rpc` or `file`); file functions advertise the `/file` endpoint, get a real `/file` operation in the OpenAPI spec (and no virtual `/rpc/*` path), and are hidden from MCP `tools/list`. Example function `api.export_documents` added to `sql/seed_data.sql`; docs page `file-download.html` (EN, CS).
- Docs site: `architectural-decisions.html` (all 10 languages) gained a "Why PostgreSQL" decision explaining why PgArachne is built exclusively on PostgreSQL (built-in role/`EXECUTE` permission model, Row-Level Security, `jsonb`, transactions, `LISTEN`/`NOTIFY`, catalog introspection, extensions) and why not other databases, including NoSQL stores and a database-agnostic layer.

### Changed

- Tools: the footer of the Explorer, SSE Tester, JWT Getter and JWT Signer now links to the other tools (hosted versions) and to the documentation, next to the existing link to www.pgarachne.com.
- Docs: on the Tools overview (all 10 languages) the whole tool card is now clickable, not just its "Learn more" link. The Explorer, SSE Tester and JWT Getter pages gained a screenshot of the tool and a link to its hosted version (`explorer.pgarachne.com`, `sse-tester.pgarachne.com`, `jwt-getter.pgarachne.com`).
- **Breaking:** JWT login moved from the JSON-RPC method `get_jwt` (credentials in the JSON body) to a dedicated endpoint, `POST /{prefix}/{database}/token`, which takes the PostgreSQL login and password as **HTTP Basic authentication** and returns `{"token", "token_type": "Bearer", "expires_in"}` with `Cache-Control: no-store`. Credentials no longer travel in request bodies, the login uses the same mechanism as every other call, and a reverse proxy can apply stricter limits to logins by URL without reading bodies. The endpoint needs `JWT_SECRET` (404 without it), counts every attempt against `LOGIN_RATE_LIMIT`/`LOGIN_RATE_LIMIT_PER_IP`, verifies credentials with a one-off connection (no per-user pool) and sends no `WWW-Authenticate` header (so browsers show no login dialog). `get_jwt` on `/jsonrpc` now answers 404 / `-32601` with a pointer to the new endpoint. Migrate with `curl -X POST …/token -u login:password`. JWT Getter tool, SSE tester text, README, docs (10 languages) and tests updated.
- Docs: restructured so every page has one role. **Quick Start** is the single tutorial; **JSON-RPC** (renamed from "JSON-RPC & Hello World", URL `/json-rpc/`) is now a reference of the `/jsonrpc` endpoint (request/response format, writing functions, error behaviour, `capabilities`/`get_jwt`, authentication, idempotency, limits). Old URLs `/hello-world-example/` and `/browser-tutorial/` redirect. All 10 languages.
- Fix: a function returning SQL `NULL` (for example a lookup that matched no row) now yields `"result": null` over JSON-RPC and a `null` text block over MCP instead of HTTP 500 / a tool error.
- Docs: the Quick Start page (all 10 languages) is now a step-by-step Hello World: a PostgreSQL function with a parameter called via curl and from a plain HTML page, the same function extended to publish a `NOTIFY` (`"notify": true`) that the page receives over SSE, and a function returning `hello-world.md` that the page shows or downloads via `/file`. Runnable example in `docs-src/static/demo/quickstart/` (`hello_world.sql`, `index.html`). It also fixes missing prerequisites of the old page: the `pgarachne` service role that `sql/schema.sql` grants to must exist first, `DB_SSLMODE=disable` is needed for local non-TLS PostgreSQL, and `PGPASSWORD` supplies the service password.
- `/file` hardening after an independent review: ZIP entry paths now also reject Windows-hostile names (segments ending in a dot or space, `:<>\"|?*`, reserved device names such as `CON`/`NUL`/`COM1`), collisions are detected case-insensitively and between a file and a directory (`a` vs `a/b`), bidi/zero-width/line-separator characters are stripped from download names, and an empty result is rolled back instead of committed (so a retry is not blocked by a consumed idempotency key). Known limit: PostgreSQL rows are buffered whole by the driver, so the real memory bound per request is `FILE_MAX_BYTES` plus the largest single row; keep the number of concurrent downloads in mind.
- Docs: `file-download.html` (all 10 languages) now spells out the full ZIP path rules (Windows-hostile names, case-insensitive and file/directory collisions), download-name sanitising, the rollback on empty results and the real memory bound.
- Docs: `deployment-https.html` (all 10 languages) gains a "Large downloads (`/file`) behind a reverse proxy" section, and its Nginx example now matches the real `/{prefix}/{database}/sse` path (the old `location /sse/` never matched). Discovery note: only functions declared with `RETURNS TABLE` / `OUT` parameters are reported as `kind: "file"`.
- Dependencies: refreshed all Go modules to their latest minor/patch releases (gin-contrib/cors 1.7.9, prometheus/client_golang 1.25.0, validator 10.30.5, go-json 0.11.2, and indirect updates).
- Dependencies: `golang.org/x/net` v0.58.0 → v0.60.0 (with `x/sys`, `x/text`) to fix govulncheck findings GO-2026-6603/6611/6612/6617; CI's `setup-go` now uses `check-latest: true` so fresh Go stdlib security patches (1.26.9) are picked up immediately.
- **Upgrade note:** re-apply `sql/schema.sql` (it is idempotent) to get the new `kind` field in `capabilities()` and the `/file` operation in the OpenAPI spec. The new binary also works against the old schema (verified: JSON-RPC and `/file` calls succeed), but then file functions are not marked `kind: "file"` and, as before, are still listed in `capabilities`, the OpenAPI spec and MCP `tools/list`. Existing JSON-RPC and MCP clients are otherwise unaffected.
- Docs: configuration (`FILE_MAX_BYTES`, `FILE_MAX_ENTRIES`, endpoint list), metrics (`pgarachne_file_requests_total`), error codes (HTTP 413), About/Architecture and Architectural Decisions (URL structure) updated in all 10 languages; README, `config/example.pgarachne.env` and `llms.txt` updated.
- Docs site: the decisions in `architectural-decisions.html` (all 10 languages) are reordered from data layer to protocols — PostgreSQL, PostgreSQL functions, Go, JSON-RPC, SSE, URL structure, MCP, OpenAPI — and renumbered; in-text cross-references updated.
- Docs site: `whats-new.html` (all 10 languages) now lists the `v3.0.0` release (new `/token` login endpoint, `/file` downloads, JWT Signer and tool changes) and the `v2.2.0` release, and the macOS Toolbar page's expected release moved from Q2 2026 to "by the end of 2026" (all 10 languages).

## [2.2.0] - 2026-10-05

### Added

- `JWT_SECRET` is now optional. Without it JWT support is disabled: `get_jwt` returns HTTP 404 / JSON-RPC `-32601`, Bearer values are only checked as long-lived API tokens, and clients authenticate with HTTP Basic credentials or API tokens. When set, the existing checks (minimum 32 bytes, placeholder rejected) still apply. Configuration docs (all 10 languages), README, and `config/example.pgarachne.env` updated accordingly.
- Docs site: `whats-new.html` (all 10 languages) now covers the `v2.0.3` and `v2.1.0` releases, which had gone unlisted since publication.
- Docs site: the navbar's home/support/star/theme/language icon buttons now show a small styled tooltip on hover/focus (a `[data-tooltip]::after` pseudo-element, replacing the plain `title` attribute) describing what each does; the star tooltip now explicitly says it opens GitHub, so the redirect isn't a surprise.
- Docs site: `support-donate.html` (all 10 languages) gained a callout pointing out that starring the project on GitHub — via the header's star icon — costs nothing and still helps.
- Docs site: `support-donate.html` (all 10 languages) now opens with a full-width GitHub Sponsors card (<https://github.com/sponsors/heptau>), styled in GitHub's sponsor pink, ahead of the Buy Me a Coffee card.
- Docs site: `llms-full.txt` — the complete English documentation flattened into one plain-text file for LLM tooling — is generated by Hugo from the page content (`layouts/index.llmsfull.txt`, a custom `llmsfull` output format on the English home page) and promoted to the site root by `make docs`, so it never drifts from the HTML pages. `llms.txt` links to it.
- Docs site: `.well-known/security.txt` gained a `Policy` field pointing at `SECURITY.md`.

### Changed

- **Breaking:** `pgarachne.allowed_schemas()` is removed; access is governed by PostgreSQL privileges alone. It only filtered the `capabilities()` listing — the gateway never enforced it — so it hid callable functions without protecting them. `capabilities()` (and with it MCP `tools/list` and the OpenAPI export) now lists every function with a single `jsonb` argument on which the caller has `EXECUTE` and `USAGE` on its schema (new check — previously a function in a schema the role could not use was listed but not callable). System schemas, `pgarachne` helpers and extension-owned functions are hidden from the listing, and procedures/aggregates are no longer listed. Installs that customised `allowed_schemas()` will see functions from other schemas the caller can use; revoke `EXECUTE`/`USAGE` where that is unwanted. The security docs (all 10 languages) now recommend `ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC` and a dedicated API schema.
- `LOGIN_RATE_LIMIT` / `LOGIN_RATE_LIMIT_PER_IP` now cover every authentication method on every endpoint (JSON-RPC, MCP, SSE, OpenAPI), not just `get_jwt`: failed HTTP Basic attempts count per (IP, username) and per IP, failed Bearer (JWT / API token) attempts per IP. Successful Basic/Bearer requests are not counted. An exhausted budget yields HTTP 429 before the credentials are checked.
- **Breaking:** `pgarachne.save_idempotency_key(text)` is replaced by `save_idempotency_key(key text, scope text DEFAULT NULL)`; keys are namespaced per role. Re-apply `sql/schema.sql` before upgrading the binary (the old signature is dropped). Operators who granted `EXECUTE ON FUNCTION pgarachne.save_idempotency_key(text)` explicitly need to re-grant the new signature (it is granted to `public` by `schema.sql`).
- **Breaking:** `api.universal_update` / `api.universal_delete` (`sql/universal_table_access.sql`) refuse a missing or empty `filters` object, which previously meant `WHERE TRUE` (every row). Pass `"all": true` to affect the whole table deliberately.
- **Breaking:** `api.universal_read` now only accepts `*` or plain column names in `select` (each re-emitted via `quote_ident`); qualified names such as `t.col` are no longer accepted.
- `pgarachne.capabilities()` no longer lists functions taking a `json` (rather than `jsonb`) argument — they were advertised but could never be called.
- JSON-RPC: a call to a non-existent method now carries JSON-RPC code `-32601`, and only PostgreSQL's `undefined_function` / `invalid_schema_name` errors map to HTTP 404 — other "does not exist" errors raised inside a function (missing table, …) are reported as 500 like any other failure.
- `JWT_EXPIRY_HOURS` must be greater than 0 (previously 0 or negative values passed validation and made every `get_jwt` call fail).
- Docs site: the navbar's theme switcher now sits at the far right (after the language switcher), and its button always shows a single half-filled "contrast" icon — matching the pg_dbml site — instead of swapping between monitor/sun/moon icons per mode.
- Docs site: the footer's "Zbyněk Vanžura" is now a link to <https://www.80.cz/>; the stray trailing period after the name is gone.

### Removed

- Docs site: the "🤖 LLM-Friendly Index" card on the home page (all 10 languages). It described the website's own `llms.txt`, not a PgArachne feature, so it didn't belong among the product feature cards; `llms.txt` is still served at the site root and advertised via `<link rel="alternate">` in every page's `<head>`.

### Fixed

- SSE: a listener reconnect (or a slow client being dropped) could deadlock the whole SSE subsystem. The pq event callback and the `run()` loop called `UNLISTEN` while pq's connection loop was blocked handing them notifications, and `dbListener.mu` was held across LISTEN/UNLISTEN round-trips. Dropping a client now only signals it; unregistering happens on the client's own goroutine, and network calls never run under the map mutex. Closing an idle listener no longer holds the hub-wide mutex either.
- SSE: a request racing with the cleanup of the last client on a database could get a spurious 429 "failed to subscribe"; it now retries with a fresh listener.
- Database pools: `GetUserConnection` (Basic auth) and `GetConnection` held a global mutex during the connect/ping round-trip (up to 5 s), so one slow or wrong-password attempt stalled every other request — including cache hits. Pools are now opened and pinged outside the lock.
- Requests without an `Authorization` header are rejected before PgArachne opens a connection pool for the requested database name.
- MCP `tools/call` with the tool name `get_jwt` no longer turns into an unqualified, `search_path`-resolved SQL call.
- MCP `prompts/get`: an argument with a JSON `null` value blanked the whole rendered prompt, and argument values containing `{{other}}` were expanded again by later keys. Templates are now rendered in a single pass; `null` renders as an empty string.
- `pgarachne.capabilities()`: one function comment with malformed JSON after `--- PARAMS ---` broke `capabilities`, MCP `tools/list`, and the OpenAPI export for every role; the parameters now fall back to the default schema.
- `sql/mcp_functions.sql` can be re-applied (`DROP TRIGGER IF EXISTS` before creating `update_prompts_timestamp`).
- API explorer: results that are falsy (`0`, `false`, `""`, `null`) were shown as errors.
- Docs: external JWTs were documented as only "recommending" an `exp` claim; PgArachne has always rejected tokens without one.
- Docs site: `https://www.pgarachne.com/.well-known/security.txt` returned 404 because GitHub Pages runs the published `docs/` directory through Jekyll, which drops dot-directories. An empty `.nojekyll` file is now shipped from `docs-src/static/`, disabling Jekyll processing.

- **Breaking:** Docs site: the "Related Docs"/"See also" section on documentation pages was two inconsistent things — `single.html` appended the same hardcoded five-link list to the bottom of every page regardless of its actual content, while `configuration.html`, `security-roles.html`, and `error-codes.html` (all 10 languages) additionally had their own hand-written, page-relevant "See also" list further up, styled as a plain `<h3>`+`<ul>`. The hardcoded template-wide block is removed; the hand-written per-page lists are renamed to "Related Docs" and now reuse the `.doc-related` card styling the removed block used to have.

### Security

- HTTP Basic credentials were not rate limited at all, so `LOGIN_RATE_LIMIT` could be bypassed by guessing passwords via `Authorization: Basic` on `/jsonrpc`, `/mcp`, `/sse`, or `/openapi.json` instead of `get_jwt`. See the `LOGIN_RATE_LIMIT` change above.
- Idempotency keys were global across roles: any authenticated caller could pre-reserve a predictable key (e.g. an order ID) and make the victim's real request fail with 409. Keys are now namespaced per role, and hashing scope and key together also removes the `to_uuid()` aliasing (`'1'`, `'01'`, `'+1'` and a zero-padded UUID collided).
- `api.universal_read`: the `select` character-class check admitted SQL keywords, so `"* from other_schema.t union all select *"` read any table the caller could see while bypassing the schema/table validation. Each `select` item is now validated and quoted individually.
- API explorer: a crafted `?url=` link silently pointed the explorer — persistently, via localStorage — at an attacker's origin, so the next login sent the user's credentials there. Query-string values are no longer persisted, and an origin the user has not used before requires confirmation.
- `tools/pgarachne-explorer/index.html`: `showResultJSON()` inserted a JSON-RPC result's `JSON.stringify` output into the page via `innerHTML`, on the mistaken assumption (stated in a now-removed comment) that `JSON.stringify` escapes `<`, `>`, and `&`. It does not — a result value containing e.g. `<img src=x onerror=...>` was parsed as real markup and executed. `syntaxHighlight()` now HTML-escapes the stringified JSON before adding its `<span>` highlighting wrappers.

## [2.1.0] - 2026-08-31

### Added

- `sql/schema.sql`/`internal/server/server.go`: `pgarachne.generate_openapi_spec()` now emits one virtual, documentation-only `paths` entry per exposed method (`/{prefix}/{database}/rpc/{method}`), alongside the existing single `/jsonrpc` path — for tooling that expects one operation per path (Swagger UI, Postman, codegen) and can't otherwise represent N method signatures under one JSON-RPC path. These paths are not real HTTP routes; every actual call still goes through `/jsonrpc`, and each virtual operation's description spells out the equivalent JSON-RPC request. The JSON-RPC request/response/error shapes were also pulled out into reusable `components.schemas.JsonRpcRequest`/`JsonRpcResponse`/`JsonRpcError`, referenced via `$ref` from both the real and virtual paths.
- `GET /{prefix}/:database/openapi.yaml` (or `?format=yaml` on either route) returns the same OpenAPI document as YAML, via `github.com/goccy/go-yaml`.

### Changed

- **Breaking:** `GET /{prefix}/:database/openapi.json` now requires the same authentication as `/jsonrpc` (Basic / Bearer JWT / API token) and the returned spec is filtered to only the methods the authenticated role may execute — mirroring how MCP `tools/list` already behaves per role. Previously this endpoint was unauthenticated and always listed every method regardless of caller. This required removing `SECURITY DEFINER` from `pgarachne.generate_openapi_spec()` (it is now `SECURITY INVOKER`, the default): a `SECURITY DEFINER` function forces `current_user` to its owner for its entire execution, including nested calls, which was silently defeating `capabilities()`'s own `has_function_privilege(current_user, ...)` filter. Also fixed `servers[0].url` in the generated spec, which previously concatenated the base URL with the full `/jsonrpc` path even though every `paths` key is already a full absolute path — doubling up the effective URL per OpenAPI 3.1's `server.url + path key` resolution rule; it is now the bare origin.

- **Breaking:** `internal/server/mcp.go`: the MCP endpoint now implements protocol version `2026-07-28` exclusively, replacing `2024-11-05`. This is a hard cutover, not a dual-era rollout — clients still speaking the old `initialize`/`ping` handshake are no longer supported. The new revision is fully stateless: `initialize`/`notifications/initialized` and `ping` are gone, replaced by an unauthenticated `server/discover` method; every request must now carry `params._meta["io.modelcontextprotocol/protocolVersion"]` and `["...clientCapabilities"]`, and the `MCP-Protocol-Version`, `Mcp-Method`, and (for `tools/call`/`resources/read`/`prompts/get`) `Mcp-Name` HTTP headers, which must agree with the request body (`HeaderMismatch`, `-32020`, HTTP 400 on mismatch; `UnsupportedProtocolVersionError`, `-32022`, on an unrecognised version). Every result now carries `resultType: "complete"` and `_meta["io.modelcontextprotocol/serverInfo"]`; `server/discover`, `tools/list`, `resources/list`, `resources/read`, and `prompts/list` additionally carry `ttlMs`/`cacheScope` cache hints. GET and DELETE on the MCP endpoint (used by earlier Streamable HTTP revisions for the SSE stream and session teardown) now return 405. See `AGENTS.md` for the full method/error-model reference.
- **Breaking:** `go.mod`: the `go` directive moved from `1.25.0` to `1.26.0`. This wasn't a deliberate policy bump — routine dependency updates pulled in `github.com/quic-go/quic-go` v0.62.0 (an indirect dependency, via `gin-gonic/gin`'s optional HTTP/3 support), which itself requires `go1.26.0`, and `go mod tidy` raised the module's own floor to match. Building this module now requires a `go1.26.0`+ toolchain.
- `go.mod`/`go.sum`: routine dependency refresh. `github.com/prometheus/client_golang` v1.23.2 → v1.24.1 (and its transitive `prometheus/common` v0.66.1 → v0.71.0, `prometheus/procfs` v0.16.1 → v0.22.0), `quic-go` v0.60.0 → v0.62.0, `go.mongodb.org/mongo-driver/v2` v2.7.0 → v2.8.2, `golang.org/x/{crypto,net,sys,text,arch}` and the remaining transitive deps to their latest releases. The direct dependencies `gin-gonic/gin`, `gin-contrib/cors`, `golang-jwt/jwt/v4`, `joho/godotenv`, and `lib/pq` were already at their latest stable release — no change. `govulncheck` reports one pre-existing advisory (`GO-2026-5932`, the unmaintained `golang.org/x/crypto/openpgp` package) with no fix available; this repo doesn't import that package.
- CI (`.github/workflows/ci.yml`): `setup-go`'s floating minor bumped `'1.25'` → `'1.26'` to track the new `go.mod` floor; the pinned `golangci-lint` version bumped `v2.12.2` → `v2.13.2` (needed to build against a `go1.26.0` target); `codecov/codecov-action` bumped `@v5` → `@v7` (two majors behind — `@v5`/`@v6` were exact pins, not floating, so they never moved on their own; no config changes were required for this repo's usage).

### Security

- CI (`.github/workflows/ci.yml`): three `go/sql-injection` / `js/xss-through-dom` CodeQL alerts (`internal/server/mcp.go`, `internal/server/server.go`, `docs-src/static/assets/script.js`) were dismissed as false positives via the code scanning API — each sink is already guarded by an allowlist validator (`isSafeFunctionName`, `safeSiteUrl`) that CodeQL's taint tracking doesn't model as a barrier.
- Docs (`real-time-notifications.html`, `security-roles.html`) and `AGENTS.md`: documented that the SSE endpoint, unlike JSON-RPC and MCP, does not apply `SET LOCAL ROLE` or any per-channel authorization — all SSE clients for a database share one `LISTEN` connection opened as `DB_USER`, so any authenticated caller can subscribe to any `NOTIFY` channel and see everything published on it, regardless of their role's actual grants. This was previously undocumented behaviour that contradicted the "PgArachne relies entirely on the PostgreSQL permission system" claim on the security page for this one endpoint; no code changed — `LISTEN`/`NOTIFY` channels aren't database objects with their own `GRANT`s to enforce, so operators who need channel-level access control must implement it themselves (e.g. per-role channel naming, or keeping sensitive data out of `NOTIFY` payloads).

### Fixed

- `internal/database/database.go`: direct-credential (`Authorization: Basic`) connection pools were never removed from the `directPools` cache except at process shutdown or when `DIRECT_POOL_LIMIT` was reached, even though each pool's own connections idle out within `ConnMaxIdleTime` (2 min). On a long-running instance, routine password rotation across users eventually filled the cache with long-dead entries and started rejecting *every* new direct-auth credential with "direct connection pool limit reached", regardless of how idle the cached pools actually were. `GetUserConnection` now evicts the least-recently-used pool with zero open connections to make room before failing closed; a pool currently serving a request (`OpenConnections > 0`) is never evicted out from under it.
- `docker-compose.test.yml`/`scripts/run_tests.sh`: the test Postgres container was bound to a fixed host port (`54329`), so `make tests`/`make release` failed outright whenever another local Docker project happened to already hold that port. The container now publishes to a random free port on `127.0.0.1`, and `run_tests.sh` reads back whatever port Docker actually assigned via `docker compose port`.
- `scripts/run_tests.sh`: the Postgres readiness check polled `pg_isready` in a loop and then re-checked it once more standalone; the official `postgres` image restarts once during first-time `initdb`, so that standalone re-check could land in the brief window between the transient setup instance and the real server, failing CI (`Postgres did not become ready in time.`) within ~1.4s. Replaced with `docker compose up -d --wait`, which relies on the existing healthcheck's own interval-based polling instead.
- CI (`.github/workflows/ci.yml`): `actions/checkout@v4`, `actions/setup-go@v5`, and `golangci-lint-action@v7` all still ship a Node.js 20 runtime, which GitHub Actions now runs under a forced Node 24 compatibility shim (deprecation warning on every run). Bumped to `@v7`, `@v7`, and `@v9` respectively, all of which declare `node24` natively.

## [2.0.3] - 2026-08-04

### Security

- `internal/server`: role switching no longer builds SQL text at all. `SET LOCAL ROLE "<role>"` (string-concatenated, with the role name quoted as an identifier) was replaced by `SELECT set_config('role', $1, true)`, the function form of `SET LOCAL`, so the role name travels as a bind parameter. Same transaction-local scope, same server-side privilege check on the target role, no identifier-quoting layer to get wrong. The `SET LOCAL app.api_prefix` statement was converted the same way.
- `internal/server`: static file serving (`STATIC_FILES_PATH`) now resolves every request through an `os.Root` pinned to the configured directory at startup, instead of joining the request path and then checking the result lexically. `os.Root` resolves each path component against the root in the kernel, so a symlink inside the served tree that points elsewhere on disk is refused too — the previous string-based containment check could not see symlinks. Missing 404.html handling also returns a real HTTP 404 now; it was answering 200 because `http.ServeContent` overwrote the status gin had staged.
- Docs site: search result links are rebuilt as `"/" + <path>` from index entries that must start with exactly one slash, replacing the URL-scheme denylist added in 2.0.2. Entries of any other shape are dropped rather than rendered with a neutered `href`, so a corrupted or tampered search index can introduce neither a scheme (`javascript:`, `data:`) nor an authority (`//evil.example`).
- CI: `actions/setup-go` was pinned to the exact patch `1.25.0`, so `govulncheck` was permanently checking the module's own code against a Go standard library build with 23 known, since-patched CVEs (`crypto/tls`, `crypto/x509`, `net`, `net/url`, `net/mail`, `net/textproto`, `os`, `html/template`, `encoding/asn1`, `encoding/pem`) instead of the latest 1.25.x release that actually fixes them. Changed to the floating minor `'1.25'`, which `setup-go` always resolves to the newest available patch.
- `cmd/pgarachne`: the log file was opened with `0644` permissions (world-readable); changed to `0600` (gosec G302).
- `internal/daemon`: the PID directory was created with `0755` permissions (world-readable/executable); changed to `0750` (gosec G301).
- `.golangci.yml`: removed the `legacy` exclusion preset, which was silently suppressing gosec's file/directory permission checks (G301/G302/G307) project-wide — the two issues above had been masked by it. Remaining gosec suppressions are now explicit `//nolint` comments with a stated reason (e.g. `internal/daemon/daemon_unix.go`, for PID-file paths that are operator-, not attacker-, controlled).

### Added

- Docs site: a **Quick Start** page (all 10 languages) that takes a reader from install to a working JSON-RPC endpoint in one pass, without detouring through the full Installation and Configuration references. The homepage's primary call-to-action now points there instead of at Installation.
- Docs site: `llms.txt` is now discoverable rather than just present — linked from the homepage feature grid, the MCP page, the README, and advertised in every page's `<head>` via `<link rel="alternate" type="text/markdown">`, so LLM crawlers find the machine-readable index without being told where to look. The Quick Start page was added to the `llms.txt` index itself.
- Docs site: the MCP security section now documents `MCP_SQL_ERROR_DETAIL`, including the trade-off — raw PostgreSQL error text helps LLM agents self-correct, but exposes schema details to authenticated callers.

### Changed

- `Makefile`/`scripts/prepare_release.sh`: `make release` now does the whole release in one command — `make release VERSION=X.Y.Z` bumps `VERSION`, rolls `CHANGELOG.md`'s `[Unreleased]` section into a dated `[X.Y.Z]` entry, commits and pushes that commit, then builds, tags, and publishes as before. The version bump was previously a manual step before running `make release`. The bump-only step is also available on its own via `make prepare-release VERSION=X.Y.Z`.

### Fixed

- CI: `golangci-lint-action` was pinned to `v2.2`, whose binary is built with Go 1.24 — golangci-lint refuses to run against this module's `go 1.25.0` directive ("the Go language version ... is lower than the targeted Go version"). Bumped to `v2.12.2`.
- `Makefile`: `make lint` could fail with "golangci-lint: No such file or directory" even though `golangci-lint` was installed and on `PATH`, because GNU Make direct-execs simple recipe lines using a PATH snapshot taken before the Makefile's own `export PATH := ...` line takes effect. Joined the lookup check and the actual invocation into one shell invocation so the runtime PATH is used; also added `$(HOME)/go/bin` to the exported `PATH` for `go install`-ed tools.
- Docs site: the mobile menu toggle button remained visible (and clickable, with no visible effect) on wide viewports, because its CSS only hid the sidebar TOC's drawer transform below `900px` while the button itself had no matching breakpoint. At `min-width: 900px`, where the TOC is permanently shown as a sidebar, the same button now shows a home icon and navigates to the homepage instead, so it stays consistently present and functional across breakpoints rather than being hidden.
- Docs site: the custom `404.html` promoted to the GitHub Pages site root referenced its CSS, JS, icons, and nav/language links with paths relative to its original build location (`/en/404.html`), which only resolved correctly for not-found URLs at that exact depth. Since `relativeURLs = true` in Hugo also rewrites any root-relative (`/...`) link in the output back into a page-relative one, the 404 template now builds these links with `absURL`/`absLangURL` so they resolve correctly regardless of the URL depth GitHub Pages serves the page at. The `Makefile`'s `sed`-based path-rewriting hack, which only patched unquoted attributes and left the stylesheet/script `src`/`href` broken in every case, was removed in favor of a plain file copy.
- Docs site: the mobile drawer/sidebar menu (TOC) had no way back to the homepage — closing it was the only option. Added a "Home" entry at the top, and de-duplicated the three copies of this menu template (`single.html`, `list.html`, `index.html`) into one shared partial so the fix (and future ones) can't drift out of sync between them again.
- `sql/universal_table_access.sql`: `api.universal_create` was broken on PostgreSQL 16 — `json_populate_record` has no `jsonb` variant, `RETURNING row_to_json(*)` is invalid, and `INSERT ... SELECT *` overwrote serial-PK columns with NULL (column defaults never applied). The function now derives the column list from the JSON keys and the column types from the catalog, so columns omitted from the payload (serial PK, `created_at`, …) receive their `DEFAULT` values.

## [2.0.2] - 2026-07-02

### Security

- `internal/database`: the in-memory direct-auth connection-pool cache key was derived from a plain `sha256(password)`; switched to HMAC-SHA256 with a process-lifetime random key so the digest can no longer be attacked offline (e.g. via a rainbow table) if it ever leaked through a log or crash dump.
- `internal/server`: hardened static file serving (used when `STATIC_FILES_PATH` is set) with an explicit containment check verifying the resolved path can never escape the configured static root, on top of the existing `filepath.Clean`-based traversal defense.
- `tools/test-sse`: the "Verified (…)" status text was built from the login username without HTML-escaping it first, letting a user inject markup into their own browser session (self-XSS) via a crafted username. Now escaped like the rest of the page's user-supplied text.
- Docs site: the search result link `href` is now checked against a URL-scheme allowlist before being written into the DOM, so a compromised or corrupted search index can no longer smuggle a `javascript:`/`data:` URL into a clickable link.
- `.github/workflows/ci.yml`: added an explicit `permissions: contents: read` block, following the principle of least privilege for the workflow's `GITHUB_TOKEN`.

### Added

- Docs site: translated into Polish, Ukrainian, and Greek (10 languages total). The language switcher is now sorted alphabetically by English language name (Czech, English, French, German, Greek, Italian, Polish, Portuguese, Spanish, Ukrainian).

### Changed

- Upgraded all Go dependencies to their latest versions, most notably `gin-gonic/gin` v1.11.0 → v1.12.0, `lib/pq` v1.10.9 → v1.12.3, `gin-contrib/cors` v1.7.6 → v1.7.7, and the transitive `quic-go` v0.59.1 → v0.60.0. `gin` v1.12.0 requires Go 1.25, so the module's `go` directive and the CI `setup-go` version were both bumped from 1.24.6 to 1.25.0 to match. No functional changes; full test suite (including integration tests) and `govulncheck` pass unchanged.

### Fixed

- Docs site: `assets/script.js` was missing the cache-busting query parameter already used on `assets/style.css`, so browsers/CDNs could keep serving a stale cached copy of the script after a deploy (e.g. from before the theme/language switcher existed), making the navbar buttons appear broken until the cache expired.
- Docs site: synced the Czech translation with content added to the English source since it was first translated — a second SSE authentication example (`real-time-notifications.html`), the `JWT_SECRET` minimum-length requirement (`configuration.html`), and missing detail in the JWT Getter and SSE Tester tool pages.
- Docs site: synced Spanish, German, French, Italian, and Portuguese translations with the English source, which had drifted significantly out of date. Most notably, `idempotency-cleanup.html` was entirely missing (404) in all five languages; `metrics.html`, `configuration.html`, `architectural-decisions.html`, and `security-roles.html` were each missing whole sections (e.g. the "Quick Validation Checklist", "Key differences from token-based methods", and "See also" blocks, and three newer `pgarachne_sse_*` Prometheus metrics) in every one of the five. Also fixed a broken `#direct-credentials` anchor link from `hello-world-example.html` to `security-roles.html` in the Spanish and French translations.

## [2.0.1] - 2026-07-01

### Security

- Upgraded the transitive `github.com/quic-go/quic-go` dependency (pulled in via `gin-gonic/gin`) from v0.57.0 to v0.59.1, fixing an HTTP/3 QPACK trailer expansion memory-exhaustion vulnerability (GHSA advisory, similar to CVE-2025-64702) that could let a malicious peer trigger excessive memory allocation on both server and client.

### Added

- Split `make release` into `make release-local` (test, build, and verify all release artifacts — no git, no push) and `make release` (runs `release-local`, then tags, pushes, creates the GitHub release from `dist/RELEASE_NOTES.md` and the built archives, and updates the `heptau/tap` Homebrew formula/cask via the GitHub API). See `scripts/publish_release.sh`.
- Docs site: manual light/dark/auto theme switcher (icon button, persisted in `localStorage`, overrides `prefers-color-scheme`) and an icon-only language switcher with per-language flags, replacing the old text "Language" button.
- Docs site: heart (Support) and star (GitHub) icon links in the navbar, next to the theme/language switcher.
- Docs site: `BreadcrumbList` JSON-LD and a visually-hidden `<h1>` on every documentation page.
- Docs site: expanded `llms.txt` with a full, linked list of documentation pages (was a two-line summary).

### Changed

- Docs site: removed the top navbar text links (Features/Installation/MCP/Architecture/Support); the menu button (hamburger) is now always visible and gives access to the same pages via the existing category list. The freed space widens the search input, which also gained a magnifying-glass icon and shorter placeholders in all 7 languages.
- Docs site: the QR-code script (`qrcodejs`) now only loads on the page that uses it (Support the Development), deferred, instead of on every page in every locale.

### Fixed

- Docs site: JSON-LD structured data (and the inline search index) was double-encoded because the templates used `safeHTML` instead of `safeJS` inside `<script>` tags, producing an escaped JSON string instead of a valid JSON object on every page, in every locale. Structured data now validates correctly.

## [2.0.0] - 2026-07-01

### Removed

- **Breaking:** Removed the legacy `POST /api/:database` and `GET /sse/:database` routes (and their `307 Temporary Redirect` to `/{prefix}/:database/...`), kept since the API prefix became configurable in 1.3.0. Update clients to call `/{prefix}/:database/jsonrpc` and `/{prefix}/:database/sse` directly (prefix defaults to `db`).
- **Breaking:** Removed the deprecated JSON-RPC `login` method alias. Use `get_jwt`, which has been the recommended name since 1.3.0.

### Security

- **Breaking:** `DB_SSLMODE` now defaults to `require` instead of `disable`. Set it explicitly to `disable` for local development against a non-TLS PostgreSQL.
- **Breaking:** `ALLOWED_ORIGINS` no longer defaults to `*`. Unset means cross-origin browser requests are disabled; set `*` explicitly to allow any origin.
- **Breaking:** `JWT_SECRET` must now be at least 32 bytes; the placeholder value from the example config is rejected at startup. Generate one with `openssl rand -hex 32`.
- Added `LOGIN_RATE_LIMIT_PER_IP` (default: 5× `LOGIN_RATE_LIMIT`) to throttle login attempts per client IP across all usernames, closing a credential-spraying/enumeration gap in the previous per-(IP, username) limiter.
- MCP tool/resource errors no longer leak raw PostgreSQL error text (table/constraint names, `RAISE` messages) by default; opt back in with `MCP_SQL_ERROR_DETAIL=true` if you rely on detailed errors for LLM self-correction.
- `DIRECT_POOL_LIMIT` makes the previously hardcoded direct-auth connection pool cap (1000) configurable.

### Fixed

- Fixed a stuck `sseHub.Shutdown`: it waited on a channel that `Close()` closes synchronously, so it never actually confirmed the per-database listener goroutines had exited. Shutdown now waits on the goroutines themselves, bounded by the caller's context.
- Fixed `GetConnection`'s dead-pool recovery path: the read-path cache lookup never re-validated a closed pool, so a dropped PostgreSQL connection could leave the server permanently unable to reconnect for a given database.
- Fixed `scripts/run_sqlfloff.sh`: an unterminated quote on the cleanup line made it fail every run; the hardcoded default input path was also replaced with a required argument.

### Changed

- Extracted the SET LOCAL `app.api_prefix` / idempotency-key check / SET LOCAL ROLE sequence, previously duplicated across the JSON-RPC and MCP handlers, into a single shared helper.
- `defer tx.Rollback()` call sites now ignore the expected `sql.ErrTxDone` after a successful commit instead of discarding all rollback errors silently.

### Added

- JWT support for `JWT_ISSUER`, `JWT_AUDIENCE`, and `JWT_LEEWAY`: issued tokens can now be bound to a specific issuer/audience, with configurable clock-skew tolerance for `exp`/`nbf`/`iat` validation — useful when integrating an external identity provider ("bring your own JWT").
- Two new standalone web tools alongside the PgArachne Explorer: a JWT Getter (`/tools/get-jwt`) for minting a token from credentials, and an SSE Tester (`/tools/test-sse`) for watching `NOTIFY` events live.
- CI now runs `golangci-lint`, `go test -race`, and `govulncheck` on every push and pull request; `make lint` and `make vulncheck` targets added for local use.
- Added unit tests for the login rate limiter, `daemon.isRunning`, SSE frame-writing helpers, and `parseLogLevel`, closing several previously untested code paths.
- Translated the updated configuration reference (new defaults and options above) into all supported languages (cs, de, es, fr, it, pt), in addition to English.
- Added `CHANGELOG.md` and `make release-notes` (extracts the current version's section for use as GitHub release notes during `make release`).

## [1.3.0] - 2026-03-19

### Added

- Full [Model Context Protocol](https://modelcontextprotocol.io) (MCP) support via a new `/{prefix}/{database}/mcp` endpoint, translating `tools/list` and `tools/call` to PostgreSQL function calls using the same authentication and role-switching logic as JSON-RPC.
- Standard MCP methods `resources/list`, `resources/read`, `prompts/list`, `prompts/get`, backed by corresponding SQL functions.
- Configurable API route prefix via `API_PREFIX` (default: `db`), giving routes like `/{prefix}/{database}/jsonrpc` and `/{prefix}/{database}/sse`.
- Automatic `307 Temporary Redirect` from the legacy `/api/:database` and `/sse/:database` paths to the new prefixed routes.
- Optional top-level `idempotencyKey` field on JSON-RPC requests. Stored via `pgarachne.save_idempotency_key()` inside the transaction; duplicates are rejected with HTTP 409 and JSON-RPC error `-32000`.
- `make tests` target running the complete test suite (unit + integration).
- Basic integration tests for the core MCP methods (`resources/*`, `prompts/*`).

### Changed

- **PgArachne Explorer** rebuilt as a modern Progressive Web App: dark/light theme support (`prefers-color-scheme`), full UI/style refresh (CSS variables, card layout), JSON result highlighting, a "Copy" button for responses, password/API-token auth tabs with colored connection status, loading states, and cleaner error handling. Default API path changed from `/api/{database}` to `/{prefix}/{database}/jsonrpc`, with a configurable prefix input and `?url=` query-parameter auto-fill.
- Internal JSON-RPC login method renamed to `get_jwt`; the old `login` name is kept as a deprecated alias with a log warning.
- Documentation reorganized: Explorer moved to `/tools/api-explorer/`, new `/tools/` landing page, new "Architectural Decisions" page, improved 404 handling (root `404.html` for GitHub Pages plus a custom `NoRoute` fallback), enhanced multilingual typography via TypoLima, refactored client-side search rendering (DOM instead of `innerHTML`).
- When `LOG_OUTPUT` points to a file, structured logs go exclusively to the file; the console only shows minimal startup/version info and the log path, with errors on stderr. Duplicate startup log lines were merged into one message.

### Added (docs)

- New `/tools/` section with cards for the API Explorer and a `/tools/macos-toolbar` teaser page.
- `SECURITY.md` with vulnerability reporting guidelines.

### Security

- Added a Subresource Integrity (SRI) hash to the `qrcode.js` CDN script used in documentation.

## [1.2.0] - 2026-03-01

### Security

- Authorization headers are now strictly validated *before* opening a database connection, preventing unauthenticated clients from exhausting the connection pool.
- Prometheus metrics are no longer exposed on the main API router; they now run on a dedicated internal listener (default: `127.0.0.1:9090`), configurable via `METRICS_ENABLED` and `METRICS_LISTEN_ADDR`.
- JSON-RPC and SSE endpoints now validate JWTs/tokens before attempting to connect to PostgreSQL.
- Added `TRUSTED_PROXIES` to explicitly define safe reverse proxies; `X-Forwarded-For` is strictly ignored when unset, preventing client-IP spoofing.
- Raw database error details are no longer leaked to clients on JSON-RPC execution failures.
- Added strict HTTP server timeouts (read header, read, idle) and metrics-write timeouts to mitigate Slowloris-style DoS.
- Hardened `SECURITY DEFINER` functions by forcing a fixed `search_path` (`pg_catalog`).

### Added

- Configurable daemon PID file via `PID_FILE` for `-start`/`-stop`, with safe cross-platform defaults (user cache dir, falling back to the temp dir).
- Official Homebrew tap and a unified GoReleaser-based build pipeline (`brew install heptau/tap/pgarachne`), including auto-generated `Formula/pgarachne.rb` and `Casks/pgarachne-app.rb` for the macOS GUI bundles.

### Changed

- HTTP request logs now go through structured `slog`; console output is quieter when `LOG_OUTPUT` writes to a file.
- Removed legacy packaging targets from the Makefile in favor of a single, `VERSION`-driven `make release`.

### Documentation

- Documentation site rebuilt to static HTML via Hugo (`docs-src/`).
- Added full-text client-side search, "Copy to clipboard" code-block buttons, breadcrumb navigation, quickstart panels, and a custom 404 page.
- New guides: bring-your-own external identity provider (JWT), Nginx proxy hardening for SSE, HTTP status code mapping, and a production validation checklist.
- Added Open Graph tags, Twitter Cards, JSON-LD structured data, and fixed `hreflang` generation for i18n.
- Added `CONTRIBUTING.md` and adopted an English-only comment policy in the core codebase.

## [1.1.0] - 2026-02-07

### Added

- Real-time PostgreSQL `NOTIFY` streaming via a new SSE endpoint: `GET /sse/<database>?channels=chan1,chan2,...`.
- Comprehensive Prometheus metrics across the request lifecycle: HTTP counters/histograms with status breakdown, authentication/login success and failure counters, per-method JSON-RPC counters and histograms (normalized to `schema.function` or `"other"`), and SSE gauges (active clients, active channels, dropped connections).

### Changed

- Unified all JSON-RPC traffic, including login, onto a single `/api/<db>` endpoint; the dedicated `/api/<db>/login` route was removed in favor of a standard JSON-RPC `login` method.
- Removed the older `/api/<db>/<function>` routing style.

### Security

- SSE channel names are normalized and properly quoted, fixing behavior with quoted identifiers.
- Added a configurable `SSE_MAX_CLIENTS` limit, a per-client send buffer with timeout, and enforced client drops on send timeout to protect against slow or malicious clients.
- Listener connections are closed automatically once no active subscriptions remain; on PostgreSQL listener disconnect/reconnect, all SSE clients are forcefully dropped for a clean re-subscription. Idle timeout resets on every heartbeat.

### Testing

- Extended the integration suite for SSE (delivery, quoted channels, max clients, timeouts) and added tests verifying all new Prometheus metrics and the unified `/api/<db>` endpoint.

**Full Changelog**: https://github.com/heptau/pgarachne/compare/v1.0.3...v1.1.0

## [1.0.3] - 2026-02-06

### Security

- JSON-RPC requests now fail if `method` in the request body doesn't match the function in the URL.
- Added a configurable request size limit (`MAX_REQUEST_BYTES`, default 2 MB) with early HTTP 413 responses.
- `add_api_token` restricted to `pgarachne_admin`; `verify_api_token` restricted to `pgarachne`; token verification is now correctly scoped to the target database.
- `pgarachne.capabilities` now lists only functions the current role can `EXECUTE`.
- CORS credentials are disabled when using wildcard origins.
- Configurable login rate limiting with periodic cleanup, plus trusted-proxy support to prevent IP spoofing.

### Added

- Docker-based integration test runner (`./scripts/run_tests.sh`) with new tests for login/JWT, API tokens, capabilities, rate limiting, request size limits, and method mismatches.
- Validation tests for database/function name patterns.
- SSL/TLS configuration options for database connections; connection-string quoting for user/password/dbname values.
- `pgarachne_admin` role is created automatically where possible, with safe fallbacks when privileges are missing.

### Documentation

- Corrected configuration examples (removed `DB_NAME`, added the required `DB_PORT`) and added the required-variable list across all language docs.
- Documented `TRUSTED_PROXIES`, rate-limit caveats, and the request size limit; clarified token-minting requirements.
- Czech documentation switched fully to formal address (vykání).

**Full Changelog**: https://github.com/heptau/pgarachne/compare/v1.0.2...v1.0.3

## [1.0.2] - 2026-01-05

### Security

- Added `db_name` claim validation to JWTs, strictly binding tokens to a specific database and preventing cross-database access with a valid token.
- Secured the universal API implementation and fixed multi-row return value handling.

### Documentation

- Added `manifest.json` for PWA support (Add to Home Screen), `robots.txt`, `sitemap.xml`, canonical URLs, Open Graph tags, and `hreflang` tags linking all 7 language variants.
- Added a Comparison section detailing architectural differences between PgArachne and PostgREST.
- Improved mobile CSS readability/padding and fixed table responsiveness (horizontal scrolling).

**Full Changelog**: https://github.com/heptau/pgarachne/compare/v1.0.1...v1.0.2

## [1.0.1] - 2025-12-29

### Security

- Updated `quic-go` and `golang.org/x/crypto` dependencies to address reported vulnerabilities.

### Documentation

- Improved the root redirect page (`index.html`): retitled from "Redirecting..." to "PgArachne - Documentation", with metadata for correct search-engine indexing.

**Full Changelog**: https://github.com/heptau/pgarachne/compare/v1.0.0...v1.0.1

## [1.0.0] - 2025-12-26

Initial public release. Detailed per-feature release notes are not available for this version; see the [source tree at this tag](https://github.com/heptau/pgarachne/tree/v1.0.0) for the starting feature set (JSON-RPC gateway, PostgreSQL role masquerading, JWT authentication).

[Unreleased]: https://github.com/heptau/pgarachne/compare/v2.0.0...HEAD
[2.0.0]: https://github.com/heptau/pgarachne/compare/v1.3.0...v2.0.0
[1.3.0]: https://github.com/heptau/pgarachne/compare/v1.2.0...v1.3.0
[1.2.0]: https://github.com/heptau/pgarachne/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/heptau/pgarachne/compare/v1.0.3...v1.1.0
[1.0.3]: https://github.com/heptau/pgarachne/compare/v1.0.2...v1.0.3
[1.0.2]: https://github.com/heptau/pgarachne/compare/v1.0.1...v1.0.2
[1.0.1]: https://github.com/heptau/pgarachne/compare/v1.0.0...v1.0.1
[1.0.0]: https://github.com/heptau/pgarachne/releases/tag/v1.0.0
