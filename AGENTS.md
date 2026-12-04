# Mandala CRM — Architecture & Engineering Rules

## Core Stack (Pinned Versions)
- **Language:** Go 1.27.4 (single binary at `cmd/mandala` with `serve` and `migrate` subcommands).
- **Database:** PostgreSQL 18 (`postgres:18-alpine`, volume mounted at `/var/lib/postgresql`).
- **Data Access:** `pgx/v5` + `sqlc` (`v1.31.1`) + `goose` (`v3.30.1`). No ORMs.
- **Transactional Outbox / Jobs:** `github.com/riverqueue/river` (`v0.51.1`). Enqueue jobs inside the same `pgx.Tx` as domain writes.
- **MCP Server:** `github.com/modelcontextprotocol/go-sdk` (`v1.9.0`) over Streamable HTTP.
- **UI:** `templ` (`v0.3.1118`) + HTMX.
- **Containers:** Everything runs in Docker (`Dockerfile` with `dev` and `gcr.io/distroless/static-debian13:nonroot` `prod` targets).

## Non-Negotiable Security & Reliability Rules
1. **PostgreSQL RLS:** Never set tenant/user context on `pgxpool` directly. All queries must run inside a `RunInTx` wrapper executing `SELECT set_config('app.current_firm', $1, true)` inside a `pgx.Tx`.
2. **Database Roles:** The app runtime (`DATABASE_URL`) must connect as non-superuser `mandala_app` (`NOBYPASSRLS`). Migrations (`MIGRATION_DATABASE_URL`) run as `mandala_admin`.
3. **Protected Tables:** Apply `FORCE ROW LEVEL SECURITY` to all tenant/matter tables.
4. **Outbox & Logs:** Never store raw client notes or sensitive SMS bodies in River job args or operational logs—pass record IDs and version keys only.
5. **Approvals:** External SMS sends and calendar invitations require explicit bound approval (recipient, number, text, channel, entity, version). Editing a draft invalidates approval.

## Reference Docs
- Phase 1 implementation plan: @docs/phase-1-plan.md