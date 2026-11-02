# Development setup

## Supported tools

- Rust stable with `rust-toolchain.toml`
- Go 1.26.10
- Node.js 20 and pnpm 12.15.0
- Docker Compose v2 or newer

The current target is local development on an Ubuntu laptop; cloud hosting is
not required. The dashboard, API, SMTP listener, and PostgreSQL port should
remain bound to loopback. The development runner rejects a non-loopback API
address. External SMTP delivery is disabled by default.

Copy `.env.example` to `.env`, replace the local password in both
`POSTGRES_PASSWORD` and `DATABASE_URL`, and start PostgreSQL. Alternatively,
`./scripts/bootstrap-dev.sh` generates a matching local password and URL.

```sh
docker compose up -d postgres
make migrate-up
```

`make migrate-up` loads `DATABASE_URL` from `.env`, verifies a live connection
identifies the local `smtp_platform` database as `smtp_dev`, and refuses any
other target. It does not use `TEST_DATABASE_URL` and never runs migrations
against the test database.

For the first run on a new checkout, use the bootstrap script:

```sh
./scripts/bootstrap-dev.sh
```

Bootstrap creates `.env` with a generated local database password when needed,
installs locked frontend dependencies, starts PostgreSQL, applies migrations,
and builds all workspaces. It is safe to rerun after pulling schema or
dependency changes.

For normal development starts after bootstrap, use:

```sh
./scripts/run-dev.sh
```

The normal runner starts PostgreSQL and launches the Go API, Next.js
dashboard, and SMTP ingress without rerunning migrations or installing
dependencies. It stops application processes on
`Ctrl-C` and leaves PostgreSQL running. Use `make dev-down` to stop it.

Outbound delivery does not start by default. For local testing, the development
runner starts Mailpit when `--worker` is used with the default local Mailpit
configuration. Mailpit's SMTP listener is `127.0.0.1:1025` and its inbox is
`http://127.0.0.1:8025`; it requires no authentication, TLS, real domain, or
public IP.

The `.env.example` relay host, port, sender, and enabled delivery setting are
local Mailpit defaults. Delivery remains opt-in at process startup; the
worker is started only when `--worker` is supplied. Keep
`CONTROL_PLANE_DEV_MODE=true` in the local `.env` only for local testing.
The unauthenticated plaintext option is accepted only for
`APP_ENVIRONMENT=development` with host `127.0.0.1` and port `1025`. The
development identity adapter remains disabled in production. Start the API
and real delivery worker with:

```sh
./scripts/run-dev.sh --worker
```

Submit through the email API (this header uses the explicitly enabled local
development identity):

```sh
curl --fail-with-body --silent --show-error \
  -X POST http://127.0.0.1:8080/v1/emails/send \
  -H 'Content-Type: application/json' \
  -H 'X-Dev-Subject: mailpit-local-test' \
  -H 'Idempotency-Key: mailpit-local-20261031-01' \
  --data '{"from":"smtp-test@example.test","to":["recipient@example.test"],"subject":"Mailpit local delivery check","text":"Captured by local Mailpit.","html":"<p>Captured by local Mailpit.</p>","attachments":[]}'
```

The `202` response means only that the message entered PostgreSQL's durable
queue. Use a new `Idempotency-Key` value for each separate message. The real
Rust delivery worker records recipient-level `accepted_by_remote` only after
Mailpit returns a successful final SMTP response; this does not assert inbox
placement. Read the persisted status using the returned `id`:

```sh
curl --fail-with-body --silent --show-error \
  http://127.0.0.1:8080/v1/emails/<id> \
  -H 'X-Dev-Subject: mailpit-local-test'
```

Use `/v1/emails/<id>/recipients` for recipient states and
`/v1/emails/<id>/events` for SMTP attempt history. View the captured sender,
recipient, subject, body, and attachment in the Mailpit UI. Do not configure
the Mailpit endpoint in production.

Open the dashboard at `http://127.0.0.1:3000`; the API is at
`http://127.0.0.1:8080`, and local SMTP listens on `127.0.0.1:2525`. These
addresses are for this laptop only, not LAN or public access.

`NEXT_PUBLIC_BRAND_NAME` sets the deployment-level dashboard label and page
metadata; the default is `SMTP Platform`. It is a public build-time display
value, not a secret or tenant-level branding feature. Changing it for a
production deployment requires rebuilding the dashboard.

The dashboard sends API requests through a same-origin Next.js rewrite.
`API_URL` sets the backend origin used by the dashboard server and defaults to
`http://127.0.0.1:8080`; set it to the private API origin when running the
dashboard and API on separate hosts. Do not expose credentials in a
`NEXT_PUBLIC_*` variable.

The generated `.env` keeps `CONTROL_PLANE_DEV_MODE=false` by default. To use
the local dashboard and development principal, set it to `true` before
starting the runner. This enables the `X-Dev-Subject` adapter only for local
development for non-mailbox control-plane routes; it cannot authorize
PostgreSQL mailbox reads. Never copy this setting into a deployment environment.
For durable mailbox access, paste a user-bound API key in the dashboard. Its
send form requires `delivery:write`; create or bootstrap keys only for an
active tenant member and grant the narrowest needed scopes.

To run the complete local delivery acceptance test after bootstrap, execute
`./scripts/verify-mailpit.py`. It starts Mailpit if needed and verifies
authorization, durable enqueue, actual SMTP capture, and persisted delivery
status against the local PostgreSQL database. See the [testing guide](../testing.md)
for its database safety requirements.

Dashboard domain registration and TXT verification use PostgreSQL for durable
accounts; the local development principal uses process-local state. Usage
counters remain process-local. Message submissions are persisted to the queue.
The default development runner does not process outbound messages. Durable
submissions require a verified sender domain.

Before deploying, run the production-safe build and configuration checks:

```sh
export DATABASE_URL='postgres://...'
export CONTROL_PLANE_DEV_MODE=false
./scripts/deploy-preflight.sh --production-env
```

This preflight does not deploy to a cloud provider because no provider or
production runtime target is configured in this repository. It rejects the
development identity adapter, requires a database URL, checks external
delivery allowlisting, runs the full checks, and builds release artifacts.

Run `make check` for the application checks. Use `pnpm dev:dashboard` and
`go run ./smtp-api/cmd/api` for local application development.

Run the SMTP prototype locally with:

```sh
cargo run -p smtp-ingress
```

It binds only to `127.0.0.1:2525` by default and is not a production mail
service. Its protocol tests run with `cargo test -p smtp-ingress`.

Direct-to-MX delivery (not required for local Mailpit tests) still requires
`SMTP_DELIVERY_ENABLED=true`, a comma-separated exact-domain
`SMTP_DELIVERY_ALLOWLIST`, and the configured DKIM key directory. Queue
integration tests are destructive and require an explicitly isolated
database:

```sh
export TEST_DATABASE_URL='postgres://smtp_dev:local-password@localhost:5432/smtp_platform_test?sslmode=disable'
make test-queue
```

Inspect queue state with `psql`; do not point `TEST_DATABASE_URL` at a database
containing non-test data. The queue retains test rows until explicitly cleaned
up.

`.env` is local-only and must never contain production credentials.

Inbound reception is not enabled by the default binary. To enable it in an
application, construct `PostgresInboundStore` with an isolated
`DATABASE_URL` and pass it as `Config.inbound`. The database must contain a
verified domain and active mailbox record before SMTP recipients will be
accepted. The listener remains bound to loopback unless `bind_addr` is
explicitly changed by the operator.

Milestone 6 domain checks use the system resolver with a three-second timeout
and a fifteen-minute result cache. `CONTROL_PLANE_DEV_MODE=true` remains
development-only. The current quota is 1,000 message submissions per tenant
per one-hour window and a 10 MiB maximum message size; it is single-process
until the control-plane store is moved to PostgreSQL.

The control-plane API requires `DATABASE_URL` and a successful PostgreSQL
connection at startup. Existing development-only domain and usage operations
retain their documented development behavior. Mailbox list/message reads use
the durable PostgreSQL repository and require a user-bound API key. After
applying migrations, provision an initial key for an existing tenant member using the
[API bootstrap instructions](../api/README.md).

Other development-only API routes can still be exercised with the
development identity adapter:

```sh
export CONTROL_PLANE_DEV_MODE=true
export APP_ENVIRONMENT=development
go run ./smtp-api/cmd/api
curl -H 'X-Dev-Subject: alice' http://localhost:8080/v1/me
```

This adapter is not authentication for production and cannot authorize
PostgreSQL mailbox reads. Domains begin in `pending_verification`. Migrations,
including the user binding required by durable API keys, are applied by the
normal `make migrate-up` command. Remote production PostgreSQL connections
must use TLS; the local Compose configuration is loopback-only and may use
`sslmode=disable`.
