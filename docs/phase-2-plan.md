# Mandala CRM — Phase 2 Plan (`docs/phase-2-plan.md`)

**Scope:** Mandala Legal & Mandala Consultancy (Australia / multi-office operations, including Sydney)  
**Prerequisites Carried From Phase 1:**
- Containerized Go + PostgreSQL 18 + River transactional outbox + Streamable MCP (`/mcp`) over HTTPS (validated with ChatGPT).
- Tenant isolation enforced via `FORCE ROW LEVEL SECURITY` (`app.current_firm` / `NULLIF(current_setting('app.current_firm', true), '')::uuid`) and `RunInTx` / `RunInTxWithResult`.
- `00003_contacts.sql` + `POST /api/contacts` with `"-"` / `""` sentinel normalization, `preferred_channel` check constraint, and transactional `InsertAuditReceipt` entries.
- Observability baseline (`internal/obs`, `slog` JSON logs, `/healthz`, auth-guarded `/metrics`, `pgxpool` collector, and OpenTelemetry OTLP HTTP spans) with strict **zero-PII** guardrails.

---

## Section 1 — Data Mapping, Access & Governance Readiness

Before bulk ingestion, client self check-in, or external workspace/SMS cutover:
- [ ] **Agentcis Field-to-Schema Mapping:** Map exported Agentcis contact, matter, task, note, and sub-agent fields onto Mandala CRM columns and `legacy_import_records` (keeping raw legacy payloads isolated under RLS).
- [ ] **32-Tab Workflow Workbook Reconciliation:** Document how each active workflow tab maps to queue statuses, matter stages, escalation rules, and ambiguous cases requiring human review or disambiguation (e.g., shared phone numbers).
- [ ] **Client Self Check-In Flow & Privacy Design (In-Office & Online Waiting):**
  - Define low-friction check-in flows for clients arriving at an office (e.g., reception tablet/QR/kiosk) and clients waiting online for an appointment (e.g., virtual waiting room / booking link).
  - Scope check-in captures to minimal required fields (`full_name`, optional booking reference/email/phone or contact match, mode `in_office` vs. `online_waiting`, arrival/check-in timestamp, and optional matter/appointment context) without exposing other clients' records or PII.
  - Ensure any arrival/delay/ready SMS or notification still obeys approval/opt-in/quiet-hours rules and never leaks client PII into logs, metrics, or traces.
- [ ] **Workspace & Read-Only Scope Verification:** Confirm named pilot accounts, MFA enforcement, and least-privilege read-only Gmail / Google Workspace scopes per firm (`firm_id`), with zero raw PII written to logs, metrics, or span attributes.
- [ ] **Australian SMS Channel & Compliance Check:** Confirm sender ID / number rules, opt-in/opt-out handling, quiet hours / compliance notes, and per-message cost estimates for Australian (`+61`) traffic.

---

## Section 2 — Deduplication, Disambiguation & Migration Baseline

Establish deterministic, idempotent data handling before large batch runs or live check-ins:
- [ ] **Sentinel & Normalization Rules:** Ensure `""` and `"-"` values normalize to `NULL` (`nil` in Go), trim whitespace, deduplicate string arrays (`aliases`, `tags`, `interested_services`, `education_degree_levels`), and validate `phone_e164` (`+61...` / E.164) and dates.
- [ ] **Idempotency & Conflict Policy:**
  - Key external imports on `(firm_id, legacy_agentcis_id)` (and `(firm_id, source_system, external_id)` in `legacy_import_records`).
  - Flag potential duplicates, shared-number/email collisions, or ambiguous self check-in matches as `conflict` / `disambiguation_needed` rather than silently overwriting or merging distinct people.
  - Record transactional audit receipts (`InsertAuditReceipt`) for applied imports, check-ins, conflicts, and manual resolutions without storing raw PII in audit metadata.
- [ ] **Dry-Run & Batch Metrics Baseline:** Run a dry-run / staged import on a representative sample and measure batch duration, `created_count`, `updated_or_linked_count`, `conflict_count`, `failed_count`, and `pgxpool` connection usage.

---

## Section 3 — Technical Build (Phase 2 Slices)

### 3.1 Migration & `sqlc` Queries (`00004_phase2_imports_and_checkin.sql`, `db/queries/crm.sql`)
- [ ] Create `db/migrations/00004_phase2_imports_and_checkin.sql` (`-- +goose Up` and `-- +goose Down`) with `FORCE ROW LEVEL SECURITY` on any new import/batch/resolution and client self check-in / waiting-queue tables, plus tenant-scoped lookup indexes on `contacts`.
- [ ] Model check-in mode (`in_office`, `online_waiting`), check-in state (`checked_in`, `in_session`, `completed`, `cancelled`, `needs_disambiguation`), office/location or session reference, linked `contact_id` / `matter_id` (nullable when disambiguation is needed), and timestamps (`checked_in_at`, `called_at`, `completed_at`).
- [ ] Add `sqlc` queries for staging `legacy_import_records`, looking up existing contacts within `firm_id`, creating/updating/listing self check-in entries, recording import/check-in outcomes, and inserting audit receipts; run `sqlc generate`.

### 3.2 Agentcis Ingestion, Check-In & Contact/Matter APIs (`internal/httpapi`)
- [ ] Implement `POST /api/imports/agentcis/contacts` behind `auth.Middleware` using `db.RunInTxWithResult` and `http.MaxBytesReader`.
- [ ] Implement client self check-in endpoints (e.g., `POST /api/checkins` for in-office and online waiting check-in, and `GET /api/checkins` / status transition endpoints for staff/lawyers/consultants) strictly scoped to `firm_id` and `FORCE ROW LEVEL SECURITY`, with token/kiosk/session scoping so unauthenticated or cross-firm access is denied.
- [ ] Add read/search support (e.g., `GET /api/contacts` scoped strictly by RLS) and document all new endpoints in `internal/httpapi/openapi.json`.
- [ ] Ensure all error mappings (`400`, `401`, `403`, `404`, `409`, `500`) never leak SQL details or PII.

### 3.3 Expanded MCP Tools (`internal/mcpserver/server.go`)
- [ ] Add safe MCP tools for contact/matter search, task status updates, and viewing/advancing checked-in `in_office` and `online_waiting` clients while preserving:
  - Firm RLS scoping (`firm_id` from authenticated context only),
  - Restricted-matter enforcement (e.g., `LEG-2026-SEC`),
  - Human approval gates on outbound actions (`submit_for_approval` -> `POST /api/approvals/{id}/approve` -> River outbox).

### 3.4 Read-Only Workspace Context & Live Australian SMS Outbox (`internal/outbox`, `internal/sms`)
- [ ] Wire read-only Gmail/Workspace lookup helpers (scoped to `firm_id`, zero PII in logs/spans/metrics).
- [ ] Validate live Australian SMS (`+61...`) dispatch, webhook receipt reconciliation (`ReconcileReceiptWithObs`), and unknown-state recovery (`ReconcileUnknownMessagesWithObs`) through River workers.

### 3.5 Observability & Zero-PII Verification (`internal/obs`)
- [ ] Add spans and low-cardinality metrics for import batches (`import.agentcis.contacts`), self check-ins (`checkin.create`, `checkin.transition` with mode `in_office` / `online_waiting` and outcome), disambiguation outcomes, and any new MCP tools/endpoints.
- [ ] Verify via unit and integration tests (`go test -race -count=1 ./...`) that `full_name`, `phone_e164`, `email`, `passport_number`, `dob`, `safe_contact_notes`, `custom_fields`, and message bodies never appear in logs, metrics, or trace attributes.

---

## Section 4 — Live Client Validation & Phase 2 Gate

Before expanding pilot usage across assistants, lawyers, and consultants:
- [ ] **In-Office & Online Check-In Walkthrough:** Test both in-office arrival check-in and online appointment waiting check-in end-to-end, confirming staff/MCP queue visibility, disambiguation handling for shared contact details, audit receipts, and zero PII in telemetry.
- [ ] **Multi-Client MCP Check:** Verify ChatGPT and Claude both connect over HTTPS, list tools, respect firm isolation, and surface check-in/disambiguation/approval states clearly.
- [ ] **Australian SMS Live Trial:** Send and reconcile live test SMS messages on an office-owned Australian number (`+61...`), verifying delivery receipts, unknown-state reconciliation, and zero message-body leaks in telemetry.
- [ ] **Pilot Shadow / Controlled Run:** Run a controlled pilot batch with real follow-up and check-in workflows and compare actual handling time and error/escalation rates against the Phase 1 baseline.
- [ ] **Phase 2 Gate Sign-Off:** Record go / hold / adjust decision with legal & operations leads based on accuracy, latency, cost per SMS/API call, and zero-PII audit results.