# Testing guide

## Standard validation

Run the repository validation before merging:

```sh
make check
```

This checks Rust formatting, Clippy, Rust tests, Go tests, Go vet, dashboard
linting, dashboard type checking, and the dashboard production build.

## Focused checks

```sh
make test-api
make test-delivery
cargo test -p smtp-ingress
```

Use focused checks during iteration and `make check` before handoff.

## PostgreSQL integration tests

Queue integration tests are ignored unless an explicit disposable database is
provided:

```sh
export TEST_DATABASE_URL='postgres://smtp_dev:password@127.0.0.1:5432/smtp_platform_test?sslmode=disable'
make test-queue
```

The tests apply or expect the repository migrations and may leave test rows.
Never use a personal, shared, staging, or production database.

## Mailpit delivery end-to-end

After `./scripts/bootstrap-dev.sh`, run:

```sh
./scripts/verify-mailpit.py
```

The verifier requires the local Compose PostgreSQL service and the migrated
`smtp_platform` database on loopback. It starts Mailpit if needed, provisions
or synchronizes isolated local test fixtures, starts the API, mailbox service,
SMTP ingress, and real Rust delivery worker, then stops the processes it
started. It verifies API authorization/idempotency and tenant isolation,
durable enqueue, Mailpit capture, and persisted status, recipient, and attempt
results. The API-to-Mailpit flow sends text and HTML plus an attachment and
checks the attachment SHA-256 digest reported by Mailpit against the submitted
bytes. It does not require external SMTP credentials. Do not point it at
non-local or non-disposable data.

The Rust delivery tests use local fake SMTP peers to verify connection
refusal, required STARTTLS capability and command rejection, implicit-TLS
handshake initiation, recipient-level temporary/permanent failures, final
4xx/5xx classification, partial recipient acceptance, and ambiguous disconnect
after DATA. No remote SMTP provider is contacted by these tests.

## What is not covered yet

- Production identity-provider provisioning and provider-backed OAuth flows.
- Complete coverage of all Go control-plane PostgreSQL repositories.
- Multi-instance quota correctness.
- Named Brevo/Gmail provider profiles, provider connection testing, and the
  complete fake-SMTP failure matrix.
- Full DKIM conformance/interoperability and tenant-managed key lifecycle.
- Full inbound PostgreSQL end-to-end coverage is opt-in via
  `TEST_DATABASE_URL`; the ignored integration fixture now exercises
  same-tenant primary/alias fan-out, cross-tenant atomic rejection, quota
  rollback, outbox creation, and shared per-domain rate enforcement.
- Load, chaos, backup-restore, and public-network SMTP tests.

These remain release-blocking gaps, not reasons to weaken existing safety
checks. Mailpit acceptance proves the configured local SMTP server accepted a
message; it does not prove inbox placement.
