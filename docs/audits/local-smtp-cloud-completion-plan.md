# Local SMTP cloud completion plan

**Audit date:** 2026-11-02
**Branch:** `local-smtp-cloud-completion-2026-11-02`
**Audit basis:** committed source at `cae480e`, executable entry points,
migrations, configuration, tests, and existing documentation. The original
`main` worktree has an active merge and uncommitted changes; this isolated
worktree intentionally starts at committed `HEAD` and does not include them.
Documentation was treated as a lead, not as implementation evidence.

## Verified runtime facts

- `scripts/run-dev.sh --worker` starts PostgreSQL, the Go API, mailbox service,
  dashboard, SMTP ingress, and `cargo run -p mail-delivery --bin
  mail-delivery`. `smtp-delivery/src/main.rs` constructs `SmtpProcessor` and
  `DeliveryWorker`; this is the real SMTP delivery path.
- For the exact loopback Mailpit settings in development, the runner starts
  Mailpit on `127.0.0.1:1025` and its UI on `127.0.0.1:8025`. It checks port
  readiness, not Mailpit's message API or delivery-worker readiness at startup.
- The API accepts durable, idempotent submissions through
  `POST /v1/submissions`, stores raw message/envelope and queue work in one
  PostgreSQL transaction (`submission.go`,
  `submissions_postgres.go`), and reports queue state and attempt history.
  The new `/v1/emails/send` alias accepts HTML, Reply-To, and bounded
  base64 attachments, builds MIME, and keeps BCC in the SMTP envelope.
- The configured server-side transport is recorded on enqueue. The Rust
  delivery configuration supports restricted local Mailpit, authenticated
  STARTTLS/implicit-TLS relays with explicit TLS modes on arbitrary ports
  (legacy 587/465 inference remains), and direct MX. Arbitrary caller-selected
  SMTP endpoints are not accepted. The authenticated provider-test API
  performs a bounded connection/TLS/authentication probe without sending a
  message; named `SMTP_PROVIDER` profiles remain unimplemented.
- Authenticated relay modes now explicitly distinguish required STARTTLS
  from implicit TLS, allow operator-selected nonstandard ports only with an
  explicit mode, reject plaintext auth, and expose only a sanitized mode to
  the dashboard. Deterministic SMTP tests cover connection refusal, missing
  and rejected STARTTLS, implicit-TLS handshake initiation, per-recipient 4xx
  and 5xx rejection, final 4xx/5xx, partial recipient acceptance, and
  ambiguous post-DATA disconnects.
- The HTTP API registers legacy `/v1/submissions` routes and the new
  `/v1/emails`, `/v1/emails/send`, `/v1/emails/{id}`,
  `/v1/emails/{id}/events`, and `/v1/emails/{id}/recipients` routes.
  Provider test operation is still absent.
- `scripts/verify-mailpit.py` starts Mailpit and the application services it
  needs, but requires a healthy loopback Compose PostgreSQL service and the
  migrated `smtp_platform` database. On 2026-11-02 it passed the full local
  HTTP-to-Mailpit flow; on 2026-11-03 it additionally verified the
  `/v1/emails/send` route, exact text/HTML message content, attachment metadata
  and SHA-256 integrity, persisted `accepted_by_remote`, and API status,
  recipient, and attempt reads.
- On 2026-11-02, `scripts/run-dev.sh --worker` also started the complete local
  stack. API readiness, dashboard HTTP, Mailpit API, and mailbox-service HTTP
  checks passed; the application services were stopped afterward, leaving the
  disposable PostgreSQL container running.
- `smtp-queue/src/main.rs` constructs a deterministic `TestProcessor`, but
  `smtp-queue/Cargo.toml` sets `autobins = false` and declares no binary
  target. It is not the worker launched by the local runner. Keep deterministic
  processors confined to tests and do not add this file as a runtime target.
- The Go API uses local-development identity only when explicitly configured;
  submission still requires `delivery:write`, an idempotency key, configured
  delivery, and verified sender-domain authorization for durable principals.
  Recipient suppression is checked before transactional enqueue.
- Fresh bootstrap initially failed because mailbox and control-plane migrations
  both used versions 000038/000039. With the user's approval, the mailbox
  retention/tombstone migrations are now versioned 000043/000044; obsolete
  00003800/00003900 duplicates were removed. All 44 migrations were applied
  successfully to a fresh isolated database and the local app database.

## Completion register

`NOT STARTED`, `IMPLEMENTING`, `IMPLEMENTED`, `TESTED`, `VERIFIED`, and
`BLOCKED` are distinct states. A requirement advances only when evidence for
that requirement exists. A build alone does not establish end-to-end behavior.

| Capability | Current implementation and locations | State | Remaining work, dependencies, and acceptance evidence |
|---|---|---|---|
| Local API-to-queue delivery path | `smtp-api/internal/controlplane/submission.go`; `submissions_postgres.go`; queue migrations; `smtp-delivery/src/main.rs`; `scripts/run-dev.sh` | VERIFIED (Mailpit E2E, 2026-11-03) | `/v1/emails/send` was transactionally queued; the real `SmtpProcessor` delivered text, HTML, and an attachment to Mailpit; attachment SHA-256 matched; remote acceptance and API-visible status were persisted. |
| Sending API shape | `/v1/submissions` and `/v1/emails/*` handlers in `submission.go`, `routes.go`, and `submission_activity.go` | VERIFIED for local Mailpit path | Legacy routes remain; `202`, idempotency replay/conflict, tenant isolation, MIME content/attachment integrity, status, recipients, and attempt reads were exercised against PostgreSQL. |
| MIME generation and payload validation | `submission.go` creates bounded multipart/alternative and multipart/mixed MIME; `smtp-core/src/message/mime.rs` parses canonical MIME | VERIFIED (unit tests and Mailpit text/HTML/attachment E2E) | Add broader SMTP interoperability coverage. |
| Delivery state and recipient results | Queue/delivery schema under `smtp-storage/postgres`; `/v1/submissions` and `/v1/emails/*` handlers | VERIFIED for submitted-message path | Persisted status, recipient result, and attempt history were read after SMTP acceptance. Extend coverage to broader event sources and retry/failure classes. |
| Global PostgreSQL migration validation | `smtp-storage/postgres/*`; `scripts/stage-migrations.sh`; `scripts/validate-migrations.sh` | VERIFIED (44 migrations applied) | Preserve unique migration versions and never rewrite applied history; validate future schema changes using disposable PostgreSQL. |
| Delivery transport/provider selection | `smtp-delivery/src/outbound/config.rs`, `client.rs`; Go `smtpRelayReady`, `submissionDeliveryMode`, and `smtp_provider_probe.go` | VERIFIED (trusted fake TLS/AUTH test and Mailpit API probe, 2026-11-03) | Generic relay configuration is tested without caller-selected transport. Provider test requires `delivery:write`, is rate-limited, performs bounded TLS/auth/NOOP, returns sanitized outcomes, and never sends mail. Mailpit E2E proves the authenticated endpoint reaches the configured local server before the separate real-delivery test; named provider presets remain absent. |
| Real worker lifecycle | `smtp-delivery/src/main.rs`; `smtp-delivery/src/outbound/worker.rs`; `scripts/run-dev.sh` | TESTED (real worker started and processed the E2E message) | Exercise process restart/lease recovery and graceful drain end-to-end. Do not expose the unconfigured queue test processor as a binary. |
| Local services and bootstrap | `scripts/bootstrap-dev.sh`, `scripts/run-dev.sh`, `compose.yaml`, `.env.example`, Makefile | TESTED (bootstrap/build, verifier, and `run-dev.sh --worker` startup with service readiness) | Cover Ctrl-C cleanup, port conflicts, and dedicated worker/provider readiness diagnostics. |
| Mailpit proof | `scripts/verify-mailpit.py`; runner Mailpit launch path | VERIFIED (all 12 verification stages passed, including SHA-256 attachment integrity) | Add broader provider-failure assertions; external-provider credentials remain optional and absent from CI. |
| Brevo/Gmail/generic SMTP | Shared SMTP client and relay config in `smtp-delivery` | PARTIAL (authenticated SMTP relay path, no named provider contract) | Validate STARTTLS/implicit TLS and auth against controllable fake SMTP server; add opt-in credential tests only when user-supplied secrets exist. Never require secrets in CI. |
| Direct-MX delivery | `smtp-delivery/src/outbound/{client,dns,processor}.rs` | IMPLEMENTED (allowlisted mode) | Preserve as opt-in; add/verify DNS and destination failure test matrix, no fallback to relay, and document local limitations. |
| SMTP ingress and inbound mailbox flow | `smtp-session/src/inbound`; inbound storage/service migrations and tests | IMPLEMENTED (bounded opt-in reception per phase docs/source) | Run PostgreSQL end-to-end and test routing/fan-out, scanner outage policy, Received/authentication results, replay and tenant isolation. |
| SPF/DKIM/DMARC | `smtp-delivery/src/dkim.rs`, `smtp-delivery/src/dmarc`; inbound auth modules and domain checks | PARTIAL (signing/verification primitives; managed domain lifecycle not established as complete) | Verify DNS prerequisites and RFC fixtures; implement missing management and failure handling only against executable gaps. External DNS/auth cannot be declared operational from local tests. |
| Mailbox storage and management | `smtp-core/src/mailbox`; `mailbox-service`; `/v1/mailboxes*` handlers; PostgreSQL mailbox migrations | IMPLEMENTED (mailbox API/storage slice) | Test folders, flags, search, attachments, quotas, inbound/Sent projection and tenant authorization end-to-end. |
| IMAP and POP3 scope | `smtp-imap`; `smtp-pop3` fixtures | PARTIAL (IMAP protocol service slice); POP3 NOT STARTED as a service | Validate actual account authentication and independent-client commands; keep POP3 explicitly excluded and no placeholder auth exposed. |
| Dashboard integration | `smtp-dashboard/src/features/control-plane`; API proxy and views | TESTED (provider control wired; dashboard lint/typecheck/build passed, 2026-11-03) | Send view invokes the real SMTP probe and distinguishes connection/authentication success from delivery. Removed the stale banner claiming the worker simulated delivery. Complete mailbox message content and attachment UX; remove unsupported controls. |
| API docs/examples | `docs/api/openapi.yaml`, `docs/api/README.md` | PARTIAL (routes and MIME request documented) | Add runnable JavaScript/Node/Python/Go examples and provider configuration examples; validate generated contract consistency. |
| Durable attachments and storage | `smtp-api/internal/controlplane/submission.go`; `smtp-core/src/attachments/store.rs`; mailbox inline PostgreSQL content | PARTIAL (bounded HTTP attachment MIME path implemented and unit-tested; no object-store E2E) | Add attachment capture to Mailpit E2E; document PostgreSQL size ceiling and implement/test durable local or S3-compatible storage, cleanup and restore. |
| Bounces, suppressions, webhooks | Go routes and PostgreSQL repositories; queue outcome events | PARTIAL (suppression and event capabilities exist in source) | Verify race-safe suppression, provider-sourced feedback, signed webhook retry/dead-letter/replay; do not fabricate provider signals. |
| Operations, health, backup, metrics | `scripts/*`, `docs/operations.md`, service health/metrics modules | PARTIAL | Add or verify worker/provider readiness, structured failure evidence, recovery/backup procedures and local outage tests. External hosting readiness stays blocked until a target exists. |
| Security and local identity boundary | Go principal/auth middleware, configuration, local runner | IMPLEMENTED (development profile and tenant-scoped API-key paths) | Ensure dev identity and unauthenticated Mailpit are loopback/development-only; tests must reject unsafe binds, production dev mode, and caller-supplied transport configuration. |

## Implementation order and current progress

1. **M0 — Audit and evidence baseline:** complete.
2. **M1 — API MIME completion and versioned alias:** implemented and tested;
   local delivery path verified.
3. **M2 — Message status and recipient APIs:** implemented and exercised
   against PostgreSQL in the Mailpit end-to-end test. Provider test API remains
   unimplemented.
4. **M3 — Local orchestration acceptance:** Mailpit API-to-SMTP flow verified;
   process restart, lease recovery, full runner lifecycle, and broader provider
   failure coverage remain.
5. **M4 — Dashboard and developer docs:** dashboard consumes the implemented
   APIs; targeted dashboard checks passed earlier in this work. Documentation
   now reflects the verified runtime behavior.
6. **M5 — Remaining inbound, mailbox, deliverability, storage, lifecycle and
   operational gaps:** still in progress; this completion plan does not claim
   the full local-first or production platform scope is complete.

## M1 verification gates

- Unit tests reject malformed recipients, header injection, invalid base64
  attachment payloads, over-limit requests, unsafe filenames/content types, and
  excessive recipient or attachment counts.
- MIME tests parse generated messages and prove multipart/alternative and
  multipart/mixed structure, Unicode subject round-trip, content integrity,
  Reply-To, and absence of BCC from every RFC 5322 header.
- API tests prove `/v1/emails/send` uses the same auth and idempotent durable
  enqueue semantics as `/v1/submissions`, returns `202` only after commit, and
  returns explicit errors when delivery/DB is unavailable.
- Rust worker tests continue to validate the stored canonical raw bytes and
  retain actual SMTP remote-acceptance semantics.

## External prerequisites

- Brevo/Gmail delivery requires user-provided account credentials, suitable
  sender/domain authorization, and provider access; no credentials are stored
  in this plan or required by CI.
- Real external DNS, public-domain deliverability, provider reputation, and
  deployment/DR acceptance cannot be verified in this local checkout.
- Optional scanner and object-storage integrations require their local
  services/configuration before those runtime paths can be marked verified.
