# OpenVaultDB MVP Threat Model

Status: MVP (2026-07-09). This is a lightweight threat model for the current local-dev server.
Hosting is explicitly out of scope; production hardening is roadmap.

---

## Network exposure

OpenVaultDB binds to `127.0.0.1:6832` by default. Only processes on the local machine can
reach it. Override with `ovdb serve --addr <host:port>`; binding to `0.0.0.0` or a public
interface exposes the API to the network with **no authentication** — do not do this on a
machine reachable from untrusted networks.

There is no TLS in MVP. Binding to a non-loopback address transmits data in plaintext.

## Authentication and authorisation

There is **no auth**. Any local process that can reach the bound address can read and write all
databases. This is intentional for local-dev use. OpenVaultDB is not production-hosting ready.

Future: bearer token auth per-server and per-database ACLs (see roadmap). Until then, rely on
OS-level process isolation and the loopback default.

## Path traversal

The server validates all key path segments and database IDs before touching the filesystem or
engine.

- **Database IDs** must match `^[a-zA-Z0-9][a-zA-Z0-9_-]*$` (enforced in manifest validation at
  load time). IDs used in URL routing are checked against this same constraint; an unknown ID
  returns 404, never a filesystem probe.
- **Key segments** (collection names and record IDs) are percent-decoded individually, then
  checked (`core.ValidateSegment`): empty string, `.`, `..`, control characters, and any `.`/`..`
  component between decoded `/` or `\` separators are rejected with HTTP 400 `invalid_key`.
  This applies to record URLs (all methods), batch keys, query collection/parent and TugQL
  collection names. File-backed drivers (dalgo2ingitdb) *do* join key components into
  filesystem paths, so an escaped id like `%2E%2E%2F%2E%2E%2Fsecrets%2F%24records%2Fs1` once
  escaped its collection and bypassed per-collection capability scoping; the boundary check is
  defense in depth alongside the driver fix.
- **Capability scope** is checked on the root collection of the same parsed key the driver
  receives (for queries: the parent key's root collection). A collection that can be written in
  more than one way (a SQLite manifest key that is a quoted SQL identifier, and its public name)
  has one canonical name. On the key routes (`/records`, `/read?key=`, `/batch`) a grant scoped
  to any spelling holds for a key written with any of them, and the adapter is given the
  canonical name; the routes that give the adapter or the coordinator the collection as
  written (`/query`, `/tugql`, the protected `PATCH`, `/access/evaluate`, `/access/evidence`)
  take the canonical name only, and refuse any other spelling as a collection the database
  does not declare. A nested key on `ingitdb` or `firestore` is a subcollection of the parent record in
  every adapter call (Get, Set, Insert, Update, Delete), so the root collection is the one the
  key is written under.
- **Names that reach SQL text** are a separate rule: `ValidateSegment` accepts quotes, spaces and
  semicolons, which is harmless for a path but not for an adapter that writes a name into a
  statement. On `sqlite`, `postgres` and `mysql` a key read or write is therefore 404 `not_found`
  unless every collection of the key is declared in the manifest, and on every engine a field name
  in a write body must pass `core.ValidateFieldName` (400 `bad_request`); both refusals happen
  before the adapter is called. On `sqlite` the adapter also quotes every name it writes, so a
  declared name with a space or a hyphen reads and writes its own table; on `postgres` and
  `mysql` it accepts a plain ASCII name only. The refusals above do not depend on that. See
  "PostgreSQL engine" below.
- **Storage paths** in manifests are resolved relative to the manifest file's directory;
  absolute paths in the manifest are accepted. The server does not sanitise manifest paths
  (manifests are operator-controlled, not user-supplied).

IDs may legitimately contain an escaped `/` (e.g. `foo%2Fbar`); only relative components are
rejected, so drivers must still treat IDs as untrusted when building paths.

## Accidental data exposure

**Binding to 0.0.0.0 / a public interface.** If `--addr` is overridden to a routable address,
all data in all mounted databases is readable and writable with no credentials. The manifest
lists every database. The inferred-schema endpoint (`GET /v1/databases/{db}/inferred-schema`)
additionally leaks observed field names and types from all partial/schemaless writes.

**Inferred schema endpoint.** For partial and schemaless databases the inferred catalogue
records field names, types, first/last seen timestamps, and sample counts derived from written
records. If the server is exposed to untrusted clients this endpoint reveals the shape of the
data even without access to the records themselves.

**Git push publishing data.** The inGitDB engine can be configured to push commits to a git
remote (`storage.ingitdb.push: sync|async`). If that remote is a public repository, all record
data (stored as plaintext YAML files) becomes publicly readable. Push is opt-in per manifest and
defaults to `none` — this is a user decision, not something OpenVaultDB does automatically.
Before enabling push, ensure the remote is private or the data is suitable for public exposure.

## Secrets in manifests

Manifest files have no credential fields by design. The `storage.ingitdb` block accepts
`push`, `remote`, and `branch` — none of which take tokens or passwords. Git remotes use
ambient credentials (SSH keys, git credential helpers, `~/.netrc`, etc.). **Do not embed
authentication tokens in git remote URLs** (e.g. `https://token@github.com/...`) — that would
store the token on disk in plaintext as part of the manifest.

## inGitDB-specific risks

- **Plaintext records on disk.** inGitDB stores each record as a YAML file in a directory tree.
  There is no encryption at rest. Anyone with read access to the data directory can read all
  records. Protect the directory with OS-level permissions if the data is sensitive.
- **Full git history.** Because each write batch is a git commit, deleted records remain
  recoverable from git history (`git log`, `git show`, `git fsck`). Deleting a record via the
  API removes the file but does not rewrite history. Treat the git repo as containing a
  permanent log of all writes.
- **Non-atomicity of batches on mid-batch IO failure.** The server runs a pre-flight validation
  pass over the full batch before writing (checking insert conflicts, update targets, schema
  constraints) and then applies all ops inside one `RunReadwriteTransaction`. For inGitDB this
  maps to one git commit; if an IO error occurs after some files are written but before the
  commit completes, the partial state may be present on disk as uncommitted changes.
  This window is narrow (errors here are OS-level IO failures, not logic errors — pre-flight
  catches those), but it is not zero. The integrity implication: a partial write will show up as
  dirty working tree in the git repo. Recovery: inspect `git status`, resolve the partial state
  manually, and restart the server. This is a known MVP limitation.

## What is not production-ready

| Capability             | MVP status                                      |
|------------------------|-------------------------------------------------|
| TLS                    | Not implemented                                 |
| Authentication         | Not implemented                                 |
| Per-database ACLs      | Not implemented                                 |
| Rate limiting          | Not implemented                                 |
| Audit log              | Not implemented                                 |
| Multi-tenant isolation | Not implemented                                 |
| Hosting / public API   | Out of scope (local-dev only)                   |

## Future auth needs

When OpenVaultDB is extended to support remote hosting or multi-user scenarios, the following
will be needed:

- **Bearer token auth** on all HTTP endpoints (per-server or per-database).
- **Per-database ACLs**: read-only vs read-write grants, scoped to specific collections.
- **TLS** (terminate at the server or at a reverse proxy).
- **Multi-tenant isolation**: database IDs must be scoped to a tenant; cross-tenant key path
  access must be blocked at the routing layer, not relied on by engine-level path validation.
- **Rate limiting** per client or per database to prevent local DoS.
- **Audit log**: structured log of all writes, accessible for compliance.


## Token Admin + Revocation (2026-07-09 update)

`POST/GET/DELETE /v1/tokens` — owner-token-authorized admin API for creating
and revoking scoped application tokens without the consent flow. Revocation
takes effect immediately in memory and is persisted to the auth-store file
(`--auth-store`, mode 0600). Revoked grants are kept in the file with a
`revokedAt` timestamp for the audit trail — they are never used for
authentication. Token hashes are the only credential in the file; the raw
token secret appears only in the `POST /v1/tokens` response and is never
stored. Non-owner callers (app tokens or unauthenticated) get 403/401.

Server-level grants (empty `databaseId`) exist for the `databases:create`
capability (runtime provisioning via `POST /v1/databases` under
`--data-dir`). A server-level grant with records capabilities grants data
access to ALL databases — minting one is an explicit owner decision; the
recommended pattern is a provisioning token carrying `databases:create` only,
with each app receiving a token scoped to just its own created database
(minted automatically on create).

## Auth MVP (2026-07-09 update)

`ovdb serve --auth` adds the first authentication layer (still NOT
production-hosting ready — no TLS, no rate limits, no audit log):

- Owner bearer token (env/flag/generated) for full and admin access;
  compared in constant time; never persisted.
- App tokens via consent → one-time code (5 min) → opaque bearer token (1 h).
  Grants persist with SHA-256 token hashes only (`--auth-store`, mode 0600),
  so the grants file never contains usable credentials.
- The consent page approves without signing anyone in, so it is served only when
  the embedding program states a loopback listen address, and never for a request
  that is visibly forwarded. A reverse proxy that adds no forwarding header
  cannot be detected, whether it sends a loopback `Host` of its own or keeps the
  `Host` of the client, who can send `localhost`: do not enable the page behind
  a proxy.
- An approval that another origin made the browser send is refused, and a code of
  the page is exchanged at `/token` only on a loopback `Host`, so that a site
  which rebinds its DNS name to this machine cannot redeem it. Names under
  `.localhost` count as loopback: nobody can register one (RFC 6761). Codes and tokens
  issued in another way do not have this rule.
- Capabilities follow the spec taxonomy with optional collection scoping;
  a collection-scoped grant is checked against every collection a TugQL
  document reads (the root, each join, each subquery), and the request is a
  `403` if any is outside the grant; collection-scoped grants cannot
  enumerate databases; `/v1/status` redacts the
  database list for non-owners.
- Remaining gaps for hosted use: no user identity (OIDC/passkeys per spec),
  no refresh/rotation, tokens transit in clear without TLS termination in front.


## PostgreSQL engine (2026-07-09)

The Postgres DSN carries credentials and is read from the environment variable
named by `storage.postgres.dsn_env` (default `OVDB_POSTGRES_DSN`) — never from
the manifest. The manifest check accepts only a variable name there (ASCII letters,
digits and underscores), so a connection string written in its place is refused
without being repeated. A manifest that the YAML decoder cannot read is reported by
the line and the kind of each mistake, by the fixed message of the YAML scanner or
parser, or by one fixed sentence (a manifest with no document in it is reported as empty),
and never by the text of the document. A manifest that the decoder cannot decode is
reported in the same way, never by a panic. Use `sslmode=require` (or stronger) for non-local servers; the
DSN, and thus the password, is visible to anything that can read the ovdb
process environment. ovdb opens exactly one connection pool per mounted
Postgres database. Record *values* travel as statement parameters. The
adapter (`dalgo2sql`) writes collection and field *names* into the statement
text of key reads and writes and, with no reviewed quoting for PostgreSQL yet,
accepts only a plain ASCII name (ASCII letters, digits and underscores, not
starting with a digit) for a collection, a field and a primary key, refusing any
other before it sends a statement. ovdb does not rely on
the adapter: before it calls the adapter, a key read or write is refused with 404
`not_found` unless the key's collection is one the mount declared in the
manifest's `schemas` when it opened (names match exactly, including case) and
the key has no parent (a SQL mount has no subcollections), and with 400
`bad_request` unless every field name that can become a column (the body's
top-level keys, an update's `fieldName` and the first segment of its
`fieldPath`, and the later segments too on a SQL engine) passes
`core.ValidateFieldName`. `core.ValidateSegment` is not enough on
its own: it is a path-safety rule and accepts quotes, spaces and semicolons.
A write that names nothing to change (an update with no operation, a set of no
field for a record that exists) is refused with 400 `bad_request` as well.
Structured queries (`/query`, `/tugql`) are available on this engine only in
preview: the environment of the server must hold `OVDB_PREVIEW_POSTGRES_QUERIES=1`
when the mount opens (read once; any other value, or none, leaves the mount
answering 501 `query_unsupported` as before, and no statement is sent to the
server for a query). With the switch on, the adapter compiles a query with its
typed PostgreSQL dialect: every value is a bound parameter and every name is
quoted, and ovdb still refuses, before the adapter, a field name outside the
plain-name rule, a collection the manifest does not declare, a field that no
column of a declared collection of a strict mount has (a name that a column of the
query carries as its alias is read as the alias only in HAVING and ORDER BY,
outside an aggregate, as the compiler reads it), a source qualifier that no source
of the query has, and a source alias longer than the 63 bytes of a name in
PostgreSQL (400 `invalid_tugql`, nothing logged). A manifest that declares a collection or a
field name that PostgreSQL cannot keep whole (a name over 63 bytes, or one that is not a plain
ASCII identifier) is refused when it is loaded, before any connection is made, so a name that
long reaches the server only in a request. Every route that takes a name from the request
refuses, before any statement is sent, a collection, a field of a write or a key path longer
than those 63 bytes
(PostgreSQL would cut it and address the table or column named by its first 63), and so is a
field of a query wherever the query or the document is handed to the mount: a collection is
400 `invalid_key`, a field of a write 400 `bad_request` and a field of a query 400
`invalid_tugql`; the human page of a collection answers 404 for a name the database does not
declare, one over 63 bytes included, and sends no statement. A document the server evaluates itself (a join across databases, a document
with a subquery) hands each mount a plain scan, so a field of 64 bytes there is not looked at
for its length: the field list of each source is read from the catalog (one statement a
source), and the name, which no column has, is an unknown field, or a null inside a scalar
subquery of one source. It is never written into a statement. The mount states
that names are folded to lower case. What the adapter says on this path never
reaches a response or a log: `dal.ErrNotSupported` and an unknown dialect are
422 `query_unsupported` with a fixed message; a value or a name the server
refuses by a SQLSTATE read by type (class 22, 42883, 42804, 42703, 42P18, which a
caller's mistake can cause) is a 400 `invalid_tugql` with a fixed message and
nothing logged, so no caller can fill the log with them; a refusal that DALgo
itself raises above the adapter, in its planner or in the join it evaluates when
the adapter declines one, keeps its type, rebuilt from its category, path and
message, so a bound of that join is a 422 `query_budget_exceeded` and a document
it cannot run a 400 (a message that reports a read that failed is not kept); and
any other failure of the server, a read transaction that cannot begin or commit
and the field list of a collection included, is a 500 whose log line names the
step and the collection and holds no text of the driver. The one failure of the server
that is not a 500 is a connection that cannot be made or that failed while the request
ran: it is a 503 `database_unavailable` on every route that reads or writes the mount,
with one fixed message, and one `ERROR` log line that names the mount by its ID and holds
the adapter's fixed sentence for the failure and nothing of the connection string (no
host, port, database name, user or password). A read of one collection whose result is
larger than the 8 MiB response buffer is a 422 `query_budget_exceeded` with a hint to
narrow or page the read, and is not logged as an error; the body of `POST /query` is read
up to 1 MiB, as the TugQL endpoints read theirs. A join of the mount's
own database reaches the adapter without the database its sources name, which
the source guard has checked is the mount's own. Access control on a PostgreSQL
mount stays refused when the manifest is mounted. The switch is removed after
the security review of the whole path. MySQL has no dialect and stays refused.


## CORS (2026-07-09)

`ovdb serve --cors <origin>` injects CORS headers for browser clients.

**`--cors '*'` (wildcard) is a foot-gun.** With wildcard CORS and auth disabled
(`--auth` off, the default) on a non-loopback address, any browser tab on the
internet can read and write all mounted databases without any credential.  The
server prints a startup warning when it detects this combination, but does not
refuse to start — operator intent is respected.

Recommended patterns:

- Local dev: `--cors http://localhost:4200` (explicit port; auth optional)
- Hosted: `--cors https://sneat.app --auth` (exact origin + bearer tokens)
- Never: `--cors '*'` on a public address without `--auth`

`Access-Control-Allow-Credentials` is never set; the CORS layer never weakens
auth on actual (non-preflight) requests — a 401 or 403 will carry the ACAO
header so the browser can read the error body, but the request is rejected.


## MySQL engine (2026-07-09)

Same posture as the PostgreSQL engine: the DSN carries credentials and is read
from the environment variable named by `storage.mysql.dsn_env` (default
`OVDB_MYSQL_DSN`), never from the manifest. Prefer a TLS-enabled DSN
(`tls=true` or a custom TLS config) for non-local servers. The same limits
apply as for PostgreSQL: values are bound as parameters, `dalgo2sql` writes
collection, field and primary-key names into the statement text and accepts only
a plain ASCII name there, and ovdb refuses an undeclared collection (404), a field name that is not
plain (400) and a write that names nothing to change (400) before the adapter is
called, and answers structured queries with 501 `query_unsupported`.


## GitHub-backed inGitDB (2026-07-09)

The GitHub access token is a credential and is read from the environment
variable named by `storage.ingitdb.github.token_env` (default
`OVDB_GITHUB_TOKEN`), never from the manifest. The manifest check accepts only a variable
name there (ASCII letters, digits and underscores), and no error repeats a name
the manifest gives for it. Scope the token to
`contents:write` on the single target repo (a fine-grained PAT or a GitHub App
installation token) — a broadly-scoped classic PAT would let a compromised
ovdb write to every repo the token can reach. Data written to the repo is
plaintext and, if the repo is public or later made public, world-readable
(same consideration as any inGitDB repo). Each write batch is one commit, so
the full history — including deleted records — is retained and pushed to
GitHub.
