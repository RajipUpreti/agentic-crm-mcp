# Mandala CRM — Phase 1 Implementation Plan (Weeks 1–2)

## Objective
Stand up the containerized development environment, core PostgreSQL schema with Row-Level Security (RLS), transactional outbox (River), initial MCP actions, and SMS test harness on synthetic data—ready for the Week 2 platform and SMS decision gate.

## 1. Environment & Access Setup
- Confirm ChatGPT Business/Enterprise/Edu and Claude Team workspace plans and assign a publishing/connector owner.
- Provision named pilot accounts with MFA and complete a privacy impact assessment per firm (Mandala Legal & Mandala Consultancy) before any real client data enters the system.
- Request Agentcis test/export access and obtain a written export specification (modules, archived matters, costs, retrieval terms).
- Start with read-only Gmail/Workspace scopes; keep outbound sending and calendar write permissions restricted until approved.

## 2. Baseline & Data Inventory
- Time 20 representative follow-ups (Rajip + engineer + supervising lawyer) to establish the baseline.
- Inventory Agentcis by office, module, and status (including archived matters and application ZIP documents).
- Snapshot the 32-tab Workflow workbook (starting with the 167 populated rows in *Assigned Tasks*) and flag edge cases: shared family numbers, same-name pairs, multi-matter clients, and the four generic column headers.

## 3. Technical Build (Phase 1 Scope)
### Containerized Dev Environment
- `Dockerfile` (multi-stage: `dev` with Go 1.27.4, `templ v0.3.1118`, `sqlc v1.31.1`, `goose v3.30.1`; `prod` on `gcr.io/distroless/static-debian13:nonroot`).
- `docker-compose.yml` running `postgres:18-alpine` (volume at `/var/lib/postgresql`) and the `app` service.
- `db/init/01-roles.sql` creating `mandala_app` (`NOBYPASSRLS`) for runtime queries and `mandala_admin` for migrations.

### Database, RLS & Outbox
- Core tables with stable Mandala IDs and legacy cross-references:
  - `contacts` (aliases, normalised phone, verification source/date, preferred channel, safe-contact rules)
  - `matters` & `matter_parties` (firm, service type, case reference, stage, role/authority, restricted-file flags)
  - `tasks` & `call_events` (reason, owner, next action or waiting state, outcome, caller, timestamp)
  - `evidence_links` (Gmail message ID / Drive file & version, page/passage, reviewer, verified step)
  - `messages` & `approvals` (draft version, bound recipient/number/text/channel/entity, approver, state transitions)
  - `audit_receipts` (actor, record ID, action, timestamp—no raw sensitive bodies)
- Apply `FORCE ROW LEVEL SECURITY` to all tenant/matter tables and route every query through `internal/db/tx.go` (`RunInTx` with `SELECT set_config('app.current_firm', $1, true)`).
- Run River migrations (`river v0.51.1`) and verify transactional job insertion inside the same `pgx.Tx` as domain writes.

### MCP & SMS Test Harness
- Stand up the official Go MCP server (`modelcontextprotocol/go-sdk v1.9.0`) over Streamable HTTP with initial synthetic actions: list queue, record call outcome, prepare callback draft, and submit for approval.
- Test both ChatGPT and Claude with ordinary staff accounts to verify firm isolation, restricted-matter protection, and write behaviour.
- Test both SMS options on an office-owned test number (hosted provider such as Twilio Australia vs. private LAN SMS gateway) to verify sender recognition, delivery receipts, and timeout/`unknown` reconciliation.

## 4. Week 2 Decision Gate (Exit Criteria)
- Matched sample export and Agentcis/workbook inventory completed.
- Working two-assistant demo (ChatGPT + Claude) on synthetic matters showing shared visibility, firm isolation, and exact-text approval.
- SMS channel selected and Australian cost quote reviewed before moving to Phase 2 (Weeks 3–6).