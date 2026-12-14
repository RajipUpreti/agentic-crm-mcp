# Mandala CRM — Phase 2 Plan (`docs/phase-2-plan.md`)

**Scope:** Mandala Legal & Mandala Consultancy (Australia / multi-office operations, including Sydney)  
**Prerequisites Carried From Phase 1:**
- Containerized Go + PostgreSQL 18 + River transactional outbox + Streamable MCP (`/mcp`) over HTTPS (validated with ChatGPT).
- Tenant isolation enforced via `FORCE ROW LEVEL SECURITY` (`app.current_firm` / `NULLIF(current_setting('app.current_firm', true), '')::uuid`) and `RunInTx` / `RunInTxWithResult`.
- `00003_contacts.sql` + `POST /api/contacts` with `"-"` / `""` sentinel normalization, `preferred_channel` check constraint, and transactional `InsertAuditReceipt` entries.
- Observability baseline (`internal/obs`, `slog` JSON logs, `/healthz`, auth-guarded `/metrics`, `pgxpool` collector, and OpenTelemetry OTLP HTTP spans) with strict **zero-PII** guardrails.

**Status note:** Checked boxes below indicate code or test work present in this repository; they do not imply operational approval. Agentcis export mapping, workbook reconciliation, workspace account/scope verification, Australian SMS compliance and live trials, pilot results, and gate sign-off still require authorized source data, accounts, an office-owned number, and business/legal review. The import endpoint accepts canonical and observed flat/nested Agentcis contact shapes; complete a controlled sample dry-run before any bulk import. The committed Prometheus token file is development-only; non-dev Compose deployments must configure a strong app token and matching secret file.

### Clerk browser/API authentication

- `serve` requires `CLERK_SECRET_KEY`, `DATABASE_URL`, and one exact `ALLOWED_ORIGIN`; missing or invalid values fail startup.
- The backend verifies Clerk session JWT signatures and authorized party, then atomically provisions or resolves the firm and user from verified `ActiveOrganizationID` and `Subject` claims. No static organization-to-firm map is used.
- Clerk organization roles map to internal roles: `org:admin` to `admin`, `org:lawyer` to `lawyer`, `org:member` / `org:staff` to `staff`, `org:consultant` to `consultant`, and `org:kiosk` to `kiosk`. Only `org:lawyer` receives restricted-matter access by default.
- `POST /webhooks/clerk` accepts only Svix-verified Clerk events. Configure `CLERK_WEBHOOK_SIGNING_SECRET`; if unset or invalid, the endpoint fails closed. Organization and user events upsert identities and soft-delete deleted records.
- Organization-admin handlers must wrap handlers with `auth.RequireOrgAdmin` inside Clerk authentication; it requires a verified active organization and exact `org:admin` role. No organization-management routes currently exist.
- Send bearer tokens in `Authorization`; cookie auth is disabled. Public routes remain separate. `/metrics` uses a metrics service token; the SMS receipt callback requires a dedicated `system` service token. Verify provider signatures before exposing SMS callbacks publicly.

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
- [x] **Sentinel & Normalization Rules:** Ensure `""` and `"-"` values normalize to `NULL` (`nil` in Go), trim whitespace, deduplicate string arrays (`aliases`, `tags`, `interested_services`, `education_degree_levels`), and validate `phone_e164` (`+61...` / E.164) and dates.
- [x] **Idempotency & Conflict Policy:**
  - Key contacts on `(firm_id, legacy_agentcis_id)` and raw imports on `(firm_id, source_system, entity_type, legacy_id)`.
  - Flag potential duplicates, shared-number/email collisions, or ambiguous self check-in matches as `conflict` / `disambiguation_needed` rather than silently overwriting or merging distinct people.
  - Record transactional audit receipts (`InsertAuditReceipt`) for applied imports, check-ins, conflicts, and manual resolutions without storing raw PII in audit metadata.
- [x] **Dry-Run & Batch Metrics Baseline:** Run a bounded dry-run on a representative sample and record response counts and `pgxpool` connection usage. Full-export reconciliation remains open.

---

## Section 3 — Technical Build (Phase 2 Slices)

### 3.1 Migration & `sqlc` Queries (`00004_client_checkins.sql`, `00005_phase2_import_batches.sql`, `db/queries/crm.sql`)
- [x] Create tenant-protected import batch and check-in schema with `FORCE ROW LEVEL SECURITY`, plus tenant-scoped contact lookup indexes.
- [x] Model check-in mode (`in_office`, `online_waiting`), state (including `needs_disambiguation`), office/channel context, nullable linked records, and check-in/called/completed timestamps.
- [x] Add `sqlc` queries for staging `legacy_import_records`, looking up existing contacts within `firm_id`, creating/updating/listing check-ins, recording outcomes, and inserting audit receipts; run `sqlc generate`.

### 3.2 Agentcis Ingestion, Check-In & Contact/Matter APIs (`internal/httpapi`)
- [x] Implement `POST /api/imports/agentcis/contacts` behind role-restricted bearer auth using `db.RunInTxWithResult` and `http.MaxBytesReader`.
- [x] Implement in-office and online check-in endpoints with staff and firm-scoped kiosk roles; enforce RLS, hide kiosk record details, and deny cross-firm links.
- [x] Add tenant-scoped contact search at `GET /api/contacts` and document these endpoints in `internal/httpapi/openapi.json`.
- [x] Ensure implemented HTTP and MCP error mappings (`400`, `401`, `403`, `404`, `409`, `500`) never leak SQL details or PII.

### 3.3 Expanded MCP Tools (`internal/mcpserver/server.go`)
- [x] Add safe MCP tools for contact/matter search, task status updates, and viewing/advancing checked-in `in_office` and `online_waiting` clients while preserving:
  - Firm RLS scoping (`firm_id` from authenticated context only),
  - Restricted-matter enforcement (e.g., `LEG-2026-SEC`),
  - Human approval gates on outbound actions (`submit_for_approval` -> `POST /api/approvals/{id}/approve` -> River outbox).

### 3.4 Read-Only Workspace Context & Live Australian SMS Outbox (`internal/outbox`, `internal/sms`)
- [x] Add firm- and actor-bound read-only Gmail metadata search; connector trust metadata and live credentials remain operational gates.
- [ ] Validate live Australian SMS (`+61...`) dispatch, webhook receipt reconciliation (`ReconcileReceiptWithObs`), and unknown-state recovery (`ReconcileUnknownMessagesWithObs`) through River workers.

### 3.5 Observability & Zero-PII Verification (`internal/obs`)
- [x] Add spans and low-cardinality metrics for import batches (`import.agentcis.contacts`), self check-ins (`checkin.create`, `checkin.transition` with mode `in_office` / `online_waiting` and outcome), disambiguation outcomes, and new MCP tools/endpoints.
- [x] Protect `/metrics` with a dedicated `metrics` principal and scrape it using a read-only Compose secret.
- [x] Verify via unit and integration tests (`go test -race -count=1 ./...`) that contact PII and message bodies never appear in logs, metrics, or trace attributes.

---

## Section 4 — Live Client Validation & Phase 2 Gate

Before expanding pilot usage across assistants, lawyers, and consultants:
- [ ] **In-Office & Online Check-In Walkthrough:** Test both in-office arrival check-in and online appointment waiting check-in end-to-end, confirming staff/MCP queue visibility, disambiguation handling for shared contact details, audit receipts, and zero PII in telemetry.
- [ ] **Multi-Client MCP Check:** Verify ChatGPT and Claude both connect over HTTPS, list tools, respect firm isolation, and surface check-in/disambiguation/approval states clearly.
- [ ] **Australian SMS Live Trial:** Send and reconcile live test SMS messages on an office-owned Australian number (`+61...`), verifying delivery receipts, unknown-state reconciliation, and zero message-body leaks in telemetry.
- [ ] **Pilot Shadow / Controlled Run:** Run a controlled pilot batch with real follow-up and check-in workflows and compare actual handling time and error/escalation rates against the Phase 1 baseline.
- [ ] **Phase 2 Gate Sign-Off:** Record go / hold / adjust decision with legal & operations leads based on accuracy, latency, cost per SMS/API call, and zero-PII audit results.

---

## Section 5 — Operational Checklists & Gate Record

### Cache policy

- Do not cache contacts, check-ins, matters, Gmail results, messages, approvals, or other PII-bearing results.
- Cache public connector JWKS keys in process for at most five minutes. The cache is scoped to the configured issuer/JWKS URL, refreshes after expiry or an unknown key ID, and clears on process restart or config change.
- JWKS cache keys and refresh telemetry contain no tenant IDs, tokens, queries, message content, email, or phone. No Gmail query or result cache exists.
- Add future lookup caching only after defining firm-scoped keys, authorization, a short TTL, invalidation ownership, and zero-PII telemetry.

### Read-only Gmail connector contract

- Configure `WORKSPACE_JWKS_URL`, `WORKSPACE_JWT_ISSUER`, and `WORKSPACE_JWT_AUDIENCE`; keep them empty until the connector trust metadata is approved.
- The authenticated connector forwards `X-Workspace-Assertion` and `X-Workspace-Access-Token` to `/mcp`. The signed RS256 assertion must bind `iss`, `aud`, `sub`, `firm_id`, `actor`, `scope`, `iat`, `exp`, and `google_access_token_sha256`; scope must equal `https://www.googleapis.com/auth/gmail.readonly`.
- Assertion lifetime cannot exceed five minutes. `firm_id` and `actor` must match authenticated Mandala principal; token hash must match forwarded Google token.
- `search_workspace_messages` returns message ID, thread ID, sender, subject, and received timestamp only. It never requests or returns snippets or message bodies.
- Do not log connector headers, access tokens, Gmail query text, provider response bodies, or returned metadata. Results remain uncached.
- Actual issuer, audience, JWKS endpoint, claim mapping, OAuth token forwarding, account/MFA approval, and live lookup remain unverified until the external connector is configured and tested.

### Workspace, MFA, privacy, and data inventory

- [ ] Record named pilot accounts, firm assignment, role, MFA enforcement, account owner, and access review date.
- [ ] Approve read-only Gmail scopes and retention rules per firm before enabling a connector; do not grant send or calendar-write scopes.
- [ ] Complete and retain privacy impact assessment for Mandala Legal and Mandala Consultancy before real client data enters CRM.
- [ ] Obtain written Agentcis export specification, approved module/field mapping, archive rules, retention terms, and named data owner.
- [ ] Inventory all 32 Workflow workbook tabs; reconcile 167 populated `Assigned Tasks` rows, four generic headers, shared numbers, same-name pairs, and multi-matter contacts.
- [ ] Inventory archived matters, application ZIP documents, office, module, and status counts without copying client data into logs or this checklist.
- [ ] Time 20 representative follow-ups with Rajip, an engineer, and supervising lawyer; record baseline duration and error/escalation rate.

### Controlled Agentcis dry-run

- [x] Use an authorized, bounded sample only; include empty and `"-"` sentinels, an international E.164 number such as `+44...`, and a multi-line enquiry note.
- [x] Call `POST /api/imports/agentcis/contacts` with `dry_run: true`; never remove `dry_run` for this gate.
- [x] Record only `created_count`, `updated_or_linked_count`, `conflict_count`, `failed_count`, duration, pool health, and trace export health.
- [x] Confirm dry-run wrote no contacts and emitted no raw payload, notes, or PII to `slog`, `/metrics`, or OTLP.
- [ ] Resolve every conflict and failed mapping before requesting approval for any import.
- [x] Keep the full 555-client backup unimported until authorized owners approve a separate controlled import plan.

Latest sample: 3 authorized export records with multi-line notes plus 1 synthetic control. All four returned `would_create`; counts were `created_count=4`, `updated_or_linked_count=0`, `conflict_count=0`, and `failed_count=0`. API health returned 200; pool metrics showed 0 acquired, 2 idle, 2 total, and 8 maximum connections. Tempo returned the test trace. Marker checks found no sample PII in application logs, `/metrics`, or that trace. Dry-run used the development Mandala Legal tenant; firm mapping and collision counts remain unverified for production. The sample is not a full-backup approval.

### Australian SMS provider and reconciliation

- [ ] Confirm legal basis, consent/opt-out state, quiet-hour policy, sender identity, support contact, and approved transactional templates with legal/operations.
- [ ] For branded sender IDs, confirm registration with provider before use. ACMA states branded sender IDs must be registered from 1 July 2026; unregistered IDs may display as `Unverified`.
- [ ] Obtain a current written Australian quote covering outbound segments, inbound messages, number or sender-ID fees, carrier fees, registration, and taxes; record billing currency and quote expiry.
- [ ] Confirm provider supports the office-owned `+61` test number, delivery callbacks, idempotency, and status lookup.
- [ ] Authenticate callbacks with provider signature validation or an approved equivalent; do not expose callback credentials in URLs or logs.
- [ ] Send only synthetic, explicitly approved test text to consenting staff-owned devices; verify receipt, timeout-to-`unknown`, status polling, duplicate prevention, and reconciliation.
- [ ] Compare provider receipt state, CRM message state, audit receipt, and River job ID. Never log recipient number or message body.

References: [ACMA SMS Sender ID Register](https://www.acma.gov.au/sms-sender-id-register), [ACMA branded sender guidance](https://www.acma.gov.au/sending-text-messages-your-business-or-organisation-name), [ACMA spam guidance](https://www.acma.gov.au/avoid-sending-spam), and [Twilio Australia SMS pricing](https://www.twilio.com/en-us/sms/pricing/au). Pricing is provider-published and may be billed in a different currency; obtain a current written quote before the gate.

### Dual-assistant validation and decision record

- [ ] Connect ChatGPT and Claude with ordinary staff accounts over HTTPS and Streamable HTTP `/mcp`; verify tool discovery and firm isolation independently.
- [ ] Validate contact/matter search, task queue and status update, restricted-matter denial, shared-number/same-name disambiguation, and no cross-firm record visibility.
- [ ] Walk through both `in_office` and `online_waiting` check-ins; verify kiosk privacy, staff/MCP queue visibility, state transitions, and audit receipts.
- [ ] Prepare an outbound draft, submit for approval, edit the draft, confirm old approval becomes invalid, then approve and dispatch only a new exact-text/version-bound draft.
- [ ] Verify `go test -race -count=1 ./...`, zero PII in logs/metrics/traces, database pool health, trace export, and SMS reconciliation before the gate.
- [ ] Record actual external assistant, workspace, and live SMS results separately; local MCP tests do not prove external connector or provider readiness.

Gate record:

| Field | Value |
| --- | --- |
| Decision (`GO` / `HOLD` / `ADJUST`) | |
| Decision date and firm(s) | |
| Legal and operations approvers | |
| Dry-run counts and duration | |
| Follow-up baseline and observed result | |
| SMS provider, quote currency, and cost | |
| Pool and trace health | |
| Zero-PII evidence | |
| Open risks, owner, and due date | |

### Local verification commands

Run from the repository root:

```sh
docker compose run --rm --no-deps app sqlc generate
python3 -m json.tool internal/httpapi/openapi.json >/dev/null
git diff --check
docker compose run --rm --no-deps app go test -race -count=1 ./...
docker compose --profile observability up -d
docker compose ps
curl -fsS http://localhost:8080/healthz
```
