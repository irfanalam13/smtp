# SMTP storage assets

This directory owns the PostgreSQL schema migration history. Migration files
are grouped by the feature that introduced them under `postgres/`; their
numeric prefixes remain the single global migration order. Applied migrations
are immutable. Add new schema changes as the next numbered up/down pair in the
matching feature folder.

Migration numbers must be unique across every feature folder, not merely within
one folder. Before adding a migration, inspect all `postgres/**` prefixes and
run `./scripts/validate-migrations.sh` against a disposable database. Resolve
number collisions before the migration is released; never rename or rewrite a
migration that has been applied in a shared environment. The current mailbox
retention and tombstone migrations use versions `000043` and `000044`.

The `migrate` CLI expects a flat directory. `scripts/stage-migrations.sh`
collects the feature folders into a temporary flat directory for `make
migrate-up`, `make migrate-down`, and `make migrate-validate`.

## Feature folders

- `postgres/platform/`: platform metadata.
- `postgres/queue/`: durable queue schema and compatibility changes.
- `postgres/control_plane/`: tenants, domains, API keys, and identity metadata.
- `postgres/inbound/`: inbound mail routing, rate limits, and authentication
  results, including DMARC report ingestion.
- `postgres/mailbox/`: mailbox storage, search, workflows, sync, and
  idempotency.
- `postgres/smtp_auth/`: SMTP credentials and submission policy.
- `postgres/message/`: shared canonical message metadata.
- `postgres/delivery/`: outbound recipient delivery state.
