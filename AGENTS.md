# AGENTS.md

## Scope
This is the primary reference for AI coding agents (Pi, Claude, Cursor, Aider, etc.) working on the Basjoo repository. **Always read this file, CLAUDE.md, and relevant sections of README.md before starting any task.**

## Project overview
Go single-binary, Docker-oriented AI customer support platform:
- **Single-binary Go server** (`cmd/basjoo`) with embedded Vite SPA (`internal/web/spa/`) and widget SDK (`internal/web/static/sdk.js`), HTTP/HTTPS serving, gzip, security headers, optional `SERVER_DOMAIN` host guard, TLS + HTTP→HTTPS redirect, SQLite persistence, built-in vector search, in-process rate limiting/task locks/WebSocket hub, lightweight crawler and 7 background schedulers.
- Vite SPA admin dashboard in `frontend-nextjs/` (React 18 + react-router 7; the directory name is a leftover from the former Next.js app).
- Embeddable TypeScript widget in `widget/` (localStorage sessions, SSE, human takeover).
- Optional infrastructure via Compose profiles: Qdrant (`VECTOR_BACKEND=qdrant`), Go headless-Chromium sidecar (`cmd/basjoo-browser`, `CRAWLER_MODE=browser|auto`), self-hosted TEI embeddings (`local-embed`). **Redis is not required and not started.**
- Persistence is **SQLite only** (`modernc.org/sqlite`, pure Go, WAL). There is no PostgreSQL anywhere in the stack.
- All LLM calls go to external providers; embeddings go through a per-KB provider (`local` / Jina / SiliconFlow / OpenAI-compatible custom).

## Repository layout
- `cmd/basjoo/` — single-binary entrypoint, CLI subcommands (`serve`, `migrate`, `bootstrap-env`, `healthcheck`, `version`), end-to-end integration tests (`app_test.go`), cross-surface contract tests (`contracts_test.go`).
- `cmd/basjoo-browser/` — optional headless-Chromium sidecar (`chromedp`, lazy launch, idle auto-shutdown).
- `internal/config/` — environment and `.env` bootstrap configuration.
- `internal/crypto/` — Fernet-compatible `enc:` encryption, bcrypt, JWT HS256, HMAC-SHA256.
- `internal/i18n/` — bilingual (`zh-CN` / `en-US`) message catalog and locale resolution.
- `internal/models/` — constants, entity structs, JSON DTOs, normalization helpers.
- `internal/db/` — pure-Go SQLite driver (`modernc.org/sqlite`), schema, idempotent migrations, bootstrap.
- `internal/vector/` — SQLite built-in vector store + optional Qdrant REST client.
- `internal/docparse/` — `txt`/`md`/`html`/`pdf`/`docx`/`xlsx` parser, rune chunker, OpenAI-compatible embedding client.
- `internal/llm/` — 13 LLM providers + SSE streaming + retry/classification.
- `internal/crawler/` — SSRF-safe lightweight HTTP + Readability + HTML→Markdown crawler, optional browser sidecar client, `TaskLock`.
- `internal/middleware/` — recovery, CORS, i18n, in-process rate limiter, body size limit, request logger, client IP.
- `internal/ws/` — in-process admin WebSocket hub (`github.com/coder/websocket`).
- `internal/chat/` — business hours, session state machine, spam guard, answer quality, visitor identity, procedures, keyword fallback.
- `internal/ops/` — leads, transcript email (SMTP), signed webhooks, outcome classifier, analytics/CSV.
- `internal/kb/` — KB lifecycle, document processor, retrieval, Q&A, URL ingestion/site crawl, attachments, example seeder.
- `internal/api/` — full HTTP/SSE/WebSocket REST API (`/api/admin/*`, `/api/v1/*`, `/health`, `/sdk.js`, `/basjoo-logo.png`, `/widget-demo`).
- `internal/scheduler/` — 7 background maintenance/delivery loops.
- `internal/web/` — `go:embed` static/SPA handler, gzip, security headers, `SERVER_DOMAIN` host guard, TLS & HTTPS redirect.
- `frontend-nextjs/` — Vite SPA: `src/App.tsx` (routes), `src/views/`, `src/components/`, `src/hooks/`, `src/services/api.ts`.
- `widget/` — `src/BasjooWidget.tsx`, esbuild bundles, `example/`.
- `scripts/` — `sync-widget.sh`, `build-release.sh`, `prod_stability_check.sh`.
- `tests/e2e/` — Playwright specs and cross-origin host configs (root-level, not inside the frontend).

## Required tools and setup
- Dev stack: `docker compose --profile dev up --watch`.
- Go local: `go run ./cmd/basjoo serve` (from repo root), or `./scripts/build-release.sh` for the full embedded single binary.
- Frontend: `cd frontend-nextjs && npm install`.
- Widget: `cd widget && npm install`.
- Environment: documented in `.env.example`; `SECRET_KEY`, `ENCRYPTION_KEY`, `DEFAULT_AGENT_ID` auto-persisted to `/app/data/` (preserve the volume in prod). Never commit secrets.
- `docker-compose.yml` pins `name: basjoo`. Do not remove it and do not add `name:` to a volume: volumes are prefixed with the project name, so without the pin a second checkout (a worktree, a tarball) starts on `basjoo-ui_backend-data` — an empty database that looks like every admin account was lost. Use `-p` only for a deliberately separate stack. Keep the `backend-data` volume name.

## Development commands
- Go server: `go run ./cmd/basjoo serve` (listens on `:8000`, `/health`).
- Release single binary: `./scripts/build-release.sh` (builds widget + SPA, syncs embedded assets, builds `./basjoo`).
- Go verify: `go vet ./...` and `go test -race -count=1 ./...`.
  - Targeted: `go test ./internal/api/`, `go test ./internal/kb/`, `go test ./cmd/basjoo/...`; single test `go test ./internal/api/ -run TestName`.
- Frontend dev: `cd frontend-nextjs && npm run dev` (Vite on `:3000`, proxies `/api`, `/sdk.js`, `/widget-demo`, `/basjoo-logo.png`, `/health` to `BACKEND_PROXY_TARGET`).
- Frontend verify: `cd frontend-nextjs && npm run build && npm run typecheck && npm run test`.
  - `npm run build` already runs `tsc --noEmit`. There is **no** `npm run lint` and **no** `npm run start` in this package.
- Widget dev: `cd widget && npm run dev`.
- Widget build (typecheck + ESM + IIFE bundles): `cd widget && npm run build`; tests `npm run test`.
- Sync widget bundle into Go static assets: `npm run sync-widget` (root; copies `widget/dist/basjoo-widget.min.js` → `internal/web/static/sdk.js`).
- E2E (smoke, dev env): `npm run test:e2e` (auto-starts `docker compose --profile dev`).
- E2E (prod-like): `npm run test:e2e:prod` (requires `docker compose --profile prod up -d` first).
- E2E (all): `npm run test:e2e:all`. E2E (widget cross-origin): `npm run test:e2e:widget`.
- Docker rebuild: `docker compose --profile prod up -d --build` (or `--profile dev up -d --build <service>`).
- Optional profiles: `docker compose --profile qdrant up -d --build`, `docker compose --profile browser up -d --build`, `docker compose --profile local-embed up -d`, `docker compose --profile test up -d`.
- Health: `curl http://localhost:8000/health` (or `http://localhost/health` in prod).

## Must-follow conventions
- **Structure**: Go business logic in `internal/<domain>/`; thin HTTP handlers in `internal/api/`. Models/constants in `internal/models/`. Frontend views in `src/views/`, shared components in `src/components/`, hooks in `src/hooks/`. Widget self-contained in `widget/src/`.
- **Style**: Go — `gofmt`, idiomatic Go, exported types/functions with clear names, wrapped errors (`fmt.Errorf("...: %w", err)`), context propagation. TypeScript/React — **tabs** (every file in `src/` uses tabs; there is no prettier/editorconfig, so the existing code is the style), PascalCase for components/views, `use*` hooks. Explicit TS types; no `any`.
- **Commits**: Conventional (`feat:`, `fix:`, `docs:`), scoped, imperative. PRs require summary, test commands+output, UI screenshots, migration notes.
- **Security**: Route all URLs through `internal/crawler/url_safety.go` (SSRF + DNS cache). SSRF is a switch (`SSRF_PROTECTION_ENABLED`, default **off** — a fake-ip/ULA proxy resolver makes the DNS-range rule reject every real site); enabling it turns on the private/link-local/metadata block. Scheme, credential, empty-host, `localhost` and direct-IP-literal checks always run, and the optional browser sidecar (`cmd/basjoo-browser`) mirrors the same split and validates the URL plus every redirect. Widget origin whitelists enforced. Handle CORS/rate-limit via shared middleware helpers.
  - **Client IP**: `get_request_client_ip()` believes `X-Forwarded-For` / `X-Real-IP` **only** when the socket peer is in `TRUSTED_PROXY_IPS` (comma-separated IPs/CIDRs; empty = trust nothing) and walks the chain from the right. Those headers are client-supplied, so trusting them unconditionally lets anyone rotate their way past a per-IP limit. The Go server serves directly by default, so `docker-compose.yml` leaves it empty; set it to the proxy addresses/CIDRs only when a reverse proxy is in front, and leave it empty when directly exposed.
  - **Login limit**: the check is read-only and only *failures* are recorded, against `login:ip:<ip>` **and** `login:acct:<sha256(email)>`. Charging the check itself locked operators out after five successful logins, and an IP key alone let a rotating client grind one account. Wrong email and wrong password return one generic 401 sentence — distinguishing them is an account-existence oracle.

## Architecture boundaries
- `cmd/basjoo/app.go` (`BuildApp`) owns application wiring: DB, crypto, vector store, crawler, KB services, API server, WebSocket hub, scheduler manager and the `internal/web` handler. `cmd/basjoo/main.go` owns CLI commands and the HTTP/HTTPS listener lifecycle.
- `internal/web` embeds `spa/` and `static/` with `go:embed`, serves static assets and SPA fallback, and applies gzip (auto-bypassed for SSE/WebSocket), security headers, `SERVER_DOMAIN` host guard, TLS and HTTP→HTTPS redirect. There is no standalone reverse-proxy container.
- KB stack (`internal/kb`, `internal/vector`, `internal/docparse`):
  - A `KnowledgeBase` exists on its own (`KnowledgeBase` → `KbDocument` → `KbChunk`), scoped by `workspace_id`. It is **not** derived from an agent: `agents.kb_id` is a nullable UNIQUE pointer, so at most one agent uses a KB and a KB can outlive every agent. Create/reset/delete live on `/api/v1/knowledge-bases` (`internal/api/kb_routes.go`).
  - Binding is the only link: `PUT /api/v1/agents/{agent_id}/knowledge-base {"kb_id": ...|null}`. Deleting an agent (soft delete) clears `agents.kb_id` in the same transaction — the KB, its documents, its chunks, **and its `URLSource` rows** survive and can be bound to another agent. Never add a "the agent's KB" accessor; go through the binding. Soft-deleted agent purge must not delete `URLSource` (the table is keyed by `kb_id`, not `agent_id`).
  - `URLSource` belongs to the KB (`kb_id` FK, unique `(kb_id, normalized_url)`). There is no `url_sources.agent_id`. `KbDocument.source_agent_id` is optional provenance only.
  - Default vector backend is the built-in SQLite float32 cosine store (`VECTOR_BACKEND=sqlite`), filtered by KB inside SQLite. Optional Qdrant (`VECTOR_BACKEND=qdrant`) uses one collection per KB (`kb_<12 hex chars>`, Cosine distance), filtered by `workspace_id` only. `Tenant` still exists as a table but **no KB request path reads it** — do not reintroduce tenant-derived isolation.
  - `knowledge_bases.embedding_dimension` is measured by probe (one real embedding call) when the KB is created, so the store and the provider always agree; on mismatch the vector store raises instead of silently writing wrong-size vectors.
  - Each KB owns its embedding config (`embedding_provider`, `embedding_model`, `embedding_base_url`, encrypted key). Retrieval and ingestion read the key from the **KB**, never from the agent.
  - Chunking defaults: `chunk_size=512`, `chunk_overlap=64`; embeddings upserted in batches of ≤100.
  - Retrieval: query embed → vector search top `top_k * 2` → post-filter by score → cap at `top_k`. Effective threshold = explicit arg > `agent.similarity_threshold` > service default `0.6`. Agent default is `0.01` (`DEFAULT_AGENT_SIMILARITY_THRESHOLD`); the settings slider maps `0–100` → `0.00–0.100` (×1000).
- Task concurrency is guarded by a shared `TaskLock` (`internal/crawler/task_lock.go`, `TaskType` enum). URL/index/crawl locks are keyed by **`kb_id`** (the parameter inside `task_lock.go` may still be named `agent_id` — pass the KB id as the owner key).
- Widget auto-detects `apiBase` from `<script src>`; persists visitor/session in localStorage; polls `/api/v1/chat/messages` every 3s for human-takeover messages.

## Chat request flow (`POST /api/v1/chat/stream`)
Two phases on purpose — never hold a DB connection while the LLM streams:
1. Short-lived DB phase: resolve agent → widget origin whitelist → get/create `ChatSession` → if `taken_over`, persist the message and finish → per-minute rate limit (returns `restricted_reply`; keyed on the session when `session_id` is sent, otherwise on the visitor identity — `visitor_id`, else `visitor_ip` — because omitting `session_id` mints a fresh session per request) → **the #19/#66 key gate: a keyless agent with no keyword opt-in and no authenticated preview turn is rejected with HTTP 400 `detail="Agent has no LLM API key configured"` (SSE code `API_KEY_MISSING`; never set `use_mock_llm=True`); with a keyword opt-in or an authenticated preview turn the gate instead builds `scripted_context` and the short-circuit below serves the turn** → load history → KB retrieval → build messages. DB phase closes here.
2. No DB connection: emit `sources`, stream `content` deltas (plus `thinking_done` when the provider supports it), then `done` with `message_id`/`session_id`/`usage`/`taken_over`. LLM failure falls back to `agent.restricted_reply`. Hard cap 300s. `get_llm_service` returns `MockLLMService` **only** when `use_mock=True` (tests). Missing key + `use_mock=False` raises `ValueError("api_key required")`.

**The provider read runs in its own task; the idle watchdog (`asyncio.wait`-equivalent, never cancels the awaited read on timeout) only emits `: keepalive` + `thinking` and then awaits the SAME task again.** Cancelling the awaited stream on timeout ends the provider generator: the loop breaks with no content and the user silently gets the restricted fallback ~15s in. Constants `STREAM_FIRST_TOKEN_TIMEOUT_SECONDS` / `STREAM_MAX_DURATION_SECONDS` are module-level so tests can patch them. Only a client disconnect may cancel the pending read.

SSE event names are `sources`, `content`, `thinking_done`, `done`, `error`. Anything else is a bug — the widget parser ignores unknown events.

`done.mode` and `ChatResponse.mode` are `ai | human | scripted | rate_limited`. `rate_limited` means the turn was **refused** by the per-minute limit and `reply` is the refusal copy, not an answer — both transports must carry it, and a client that only reads `reply` will render a refusal as a normal bot message.

**One message-length number.** `models.MaxMessageLength` caps at 1000. The widget (`MAX_MESSAGE_LENGTH`) and the console (`frontend-nextjs/src/lib/limits.ts`) must read the same value; advertising 2000 while the server rejects at 1000 is how a 1200-char message became a generic "Send failed". `cmd/basjoo/contracts_test.go` pins all three.

**A second answer source, with no model call (`agent.fallback_mode`, #60).** Two values decide who answers once the primary model cannot: `off` (the default — today's behaviour, `restricted_reply` at the provider-failure sites, and the key gate stays a hard `400 API_KEY_MISSING` when there is no opt-in) and `keyword` (the curated `qa_items` matcher answers with no model and no API key). The `llm` / `llm_then_keyword` values and the #44 `fallback_model` path behind them are retired — the reader is `fallback_mode(agent)` in `internal/api`, and an unknown or NULL value reads as `off`, so an upgrade changes nothing until an operator opts in. A miss is a normal 200 assistant turn carrying `restricted_reply` — never a 429 — and when the keyword path is opted in, the #66 key gate serves it for a keyless agent (or for an authenticated preview turn) instead of raising.

**Matching is stdlib-only.** `internal/chat/keyword.go` touches no provider, no embedding and no vector store: both sides are normalised once (NFKC → lowercase → non-word to space → collapse) and a keyword hits as a whole token or as a ≥2-character substring. `enabled=False` and empty-`keywords` rows never match; the score is 1.0 per matched keyword, ties broken by `hits` desc then `id` asc, so the same message always picks the same pair. `qa_items.keywords` is a JSON list normalised at write time — under 2 characters is rejected with `400 keyword_too_short: <kw>`, capped at 20 keywords × 40 characters — and `POST /api/v1/knowledge-bases/{kb_id}/qa-items:match` is the operator's read-only tester for exactly this path.

**The turn is marked, not disguised.** `mode: "scripted"` + `matched_by: "keyword"` travel on the blocking `ChatResponse` and the SSE `done` event; `mode="scripted"` **and** `matched_by` are persisted on the assistant `chat_messages` row and echoed by `/api/v1/admin/sessions/{id}/messages`; it renders as a note in `Sessions.tsx` and one muted line in the widget (由常见问题自动回答 / Answered from a saved FAQ). A scripted hit bumps `hits` / `last_hit_at` through `QaService.RecordHit`, costs 0 tokens, and still counts as one answered turn. **`matched_by` is the discriminator, not `mode`**: a MISS is also `scripted` but its text is the operator's `restricted_reply` — an apology, not a FAQ answer — so both operator surfaces require a non-NULL `matched_by` before showing the FAQ label. A miss persisted `mode="scripted"` / `matched_by=NULL` is the expected row shape.

**Never embed or call a provider on this path.** The scripted resolver reads from one short DB session (a single `SELECT` over the KB's enabled pairs), and at the #19/#66 key gate it short-circuits the chat preparation **above** Q&A embedding search and KB retrieval — both of which embed the query, which is the one thing this feature exists to survive. There are six serve sites — the key gate (which builds `scripted_context` for a keyless agent with a keyword opt-in or an authenticated preview turn) plus the five provider-failure sites (non-stream exception, non-stream empty answer, stream max-duration, stream exception, stream empty answer) — and they all go through the same resolver and payload builders, so no site can drift or re-implement the check.

**Session identity is enforced on the public surface.** `GET /api/v1/chat/messages` requires the owning `visitor_id` (missing or foreign answers `404 Session not found` — the same shape as an unknown session, so existence is never confirmed); `POST /chat/stream` never adopts a `session_id` whose `visitor_id` differs, it mints a fresh public id instead. Session ids are `sess_<agent>_<12 hex>` and the agent id is public in the embed, so they are enumerable: the widget/SDK must send `visitor_id` on the stream AND on both `chat/messages` calls. Admins use the token-protected `/api/v1/admin/sessions*` surface.

## Visitor chat surfaces (#70–#75)
These surfaces sit on the visitor side of chat. None of them touches the KB stack, and every one is additive — an operator who configures nothing gets the previous behaviour.

- **`ChatAttachment` (`chat_attachments`, #71).** `id` string PK, `session_id` FK `chat_sessions.id` (indexed), `message_id` nullable integer with **no** FK (an upload exists before its turn exists and must survive history cleanup), `kind` (`image` | `document`), `filename`, `mime`, `size_bytes`, `status` (`uploaded` → `parsed` | `failed`), `text_content` (extracted plain text — prompt material only, never returned by an endpoint), `created_at`. Bytes live at `<CHAT_ATTACHMENTS_ROOT or /app/data/chat_attachments>/<session_id>/<id>_<safe filename>`. An attachment is **not** a `KbDocument`: a visitor upload must never reach the knowledge base, the vector store or `sources:summary`.
- **`POST /api/v1/chat/attachments`** (public, multipart, **one file per request**) — query `agent_id`, `visitor_id`, optional `session_id`; the agent must exist and be live, the widget origin whitelist and the #46 signed-identity gate both apply, and a `session_id` owned by somebody else answers the same `404` as an unknown one (a foreign id is never adopted; no `session_id` mints one the way the first chat turn would). Ceilings: 5 files **per conversation**, counted from the rows, so five accepted uploads still refuse the sixth; 5 MB per file; extensions `txt md html pdf docx xlsx` plus `png jpg jpeg`. Every rejection is a readable 4xx naming the rule — an attachment is never dropped silently. `ChatAttachmentPayload` deliberately omits `text_content`, and its `session_id` carries the **public** session id, not the internal row id (the widget sends that value back on its next turn).
- **`GET /api/v1/chat/attachments/{id}`** — visitor-scoped like `/chat/messages`; a missing id and a foreign one answer the same `404 Attachment not found`, so existence is never confirmed.
- **Attachment text in the prompt.** `ChatRequest.attachment_ids` (≤5, `AttachmentMaxFiles`) makes chat preparation load those rows and append each parsed document's text as a **labelled untrusted block** — below the retrieved chunks (it is appended inside the same system message that carries them) and above the visitor's own words, which stay unmodified. Total injected characters are capped (`MaxAttachmentPromptChars` = 10000) and the block says when it truncated. Images are stored only — no OCR this batch, so their `text_content` stays NULL.
- **Visitor deletion** (`internal/kb/attachment_service.go` + `internal/api`) deletes the visitor's attachment rows in the same sweep and removes their directories **after** the commit — a rolled-back deletion must never have already removed bytes for rows that survive. The response carries the attachment counts.
- **`chat_sessions.closed_by` (#75)** — `String(20)`, nullable, **informational only**: `visitor` when the widget's End-chat action closed the row, NULL for an idle-sweep or operator close. It never gates a route: the operator's `/api/v1/admin/sessions/{id}/reopen` still works on a visitor-closed session (back to `status="active"`, `mode="ai"`).
- **`POST /api/v1/chat/session:end`** (public, JSON body `agent_id` + `session_id` + `visitor_id`) — the visitor's counterpart of the operator's `resolve`. Ownership is enforced exactly like `/chat/release`: live agent, signed-identity gate, widget origin whitelist, and the session must belong to this agent **and** this visitor, else `404 Session not found`. It sets `status="closed"` and `closed_by="visitor"` and returns `SessionEndResponse` (`success`, `session_id`, `status`, `closed_by`). Closing twice is a no-op that returns the same receipt.
- **The outcome classifier reads `closed_by`.** A session the visitor closed classifies as `resolved` — a real "we are done" signal — unless the escalated branch already matched (escalation precedence is unchanged), and it stays distinct from an idle-sweep `closed`, which keeps its own bucket. `SessionSnapshot` carries `closed_by`, plumbed from the row in `snapshot_from_rows`; the classifier stays deterministic and model-free.
- **Thumbs (#70).** `POST /api/v1/chat/feedback?session_id=&message_id=&visitor_id=` with body `{value: 1 | -1 | 0}`, where 0 clears. Only an `assistant` row is ratable (`409` otherwise) and a foreign session is the usual `404`, but the vote is **written** to `chat_messages.rating` on the visitor turn that answer replied to (the nearest preceding `user` row), so it sits in the transcript's own context and the analytics rollup counts answers rather than votes. Idempotent by assignment: voting again overwrites, never accumulates.
- **Prechat + disclosure (#73).** `agents.prechat_mode` (`off` — the default, `optional`, `required`) and `agents.ai_disclosure` (free text, in the operator's own language, returned verbatim) round-trip through the agent config and are served on `/api/v1/config:public`. The prechat answers land on `chat_sessions.contact_name` / `contact_email` plus one lead row and are **never** put in `messages` or the assembled prompt — chat/isolation tests assert that on the message array. `internal/chat/procedure.go` reports the `form` channel action available for any `prechat_mode` other than `off`.
- **`ReplyMacro` (`reply_macros`, #74).** `id` string PK, `workspace_id` FK `workspaces.id` (indexed), `name` (≤200), `body` `Text` (≤2500 **characters** — the caps live in `internal/api` and are a 422 before the handler body runs), `created_by` FK `admin_users.id` nullable (a deleted author does not take the macro with it), `created_at` / `updated_at`. **Workspace-scoped, not agent-scoped**: the same house-keeping answers serve every agent the workspace runs. Every read and write filters on the caller's workspace in the query itself, so a macro from another workspace answers the exact same `404 Macro not found` as a missing id — no existence leak.
- **Macro routes** — `GET|POST /api/v1/admin/macros` and `PATCH|DELETE /api/v1/admin/macros/{id}`, guarded by `require_chat_operator` like the sibling admin routers. `GET` returns `{items, total}` over the caller's workspace, alphabetical, so the console's header cannot disagree with the rows it renders. Variable substitution is **client-side** in the console, never on the server: `{{visitor.name}}`, `{{visitor.email}}`, `{{operator.name}}`, `{{session.id}}`, and `{{x | fallback}}` for a default. An unresolved variable is inserted literally, braces included, so the operator can see what did not resolve.

## When changing areas
- **New LLM provider**: extend `internal/llm/llm.go` (`provider_type` branch), update the `Agent` model/config, expose it in `frontend-nextjs/src/components/AISettingsForm.tsx`.
- **New knowledge source type**: extend the shared ingestion path (`internal/kb/doc_processor.go` + `internal/docparse/parser.go`) and surface it on the **KB-scoped** routes in `internal/api/kb_routes.go` (`/knowledge-bases/{kb_id}/urls:*`, `/files:*`, `/index:*`, `/sources:summary`). Unbound KBs are first-class. The `/api/v1/urls:*` / `/files:*` / `/index:*?agent_id=` handlers in `internal/api/kb_routes.go` are one-release aliases that resolve the bound KB and delegate; do not add new logic there.
- **UI change**: update `src/views/` or `src/components/`; add i18n strings in `src/locales/{zh-CN,en-US}/`; verify responsiveness (admin SPA 375px: no horizontal overflow, tap targets ≥44px). Widget is a separate app — do not restyle it as a side effect of admin work.
- **KB create/bind UX**: KBs are created and bound **outside** the agent. Home card (`AgentPanel`): bound `kb_id` → `/knowledge-bases/${kb_id}` (source management); unbound → `/knowledge-bases?bindAgent=`. The agent list still offers bind / create / skip. Agent sidebar group `navigation.knowledge` (网站管理 / 文件上传) is gone — sources live on the KB page (`KnowledgeBaseDetail` composes `URLManagement` + `FileUploadManagement` with `kbId` from `useParams`). `KBSetupWizard` no longer exists. `Agent.agent_type` and `Agent.channel_mode` are gone; create-agent is name + optional description only.
- **KB status is derived**: `GET /api/v1/agent:kb-status?agent_id=` computes `kb_setup_completed` from the binding plus `KnowledgeBase.status`. `Agent.kb_setup_completed` is a dead column; never read it, and don't put the flag back on the `/api/v1/agent` payload.
- **Chat streaming issues**: inspect SSE in `internal/api/chat_stream.go`, `internal/api/chat.go`, the widget parser, and middleware/error paths.
- **Scripted / FAQ answers (#60)**: the matcher is `internal/chat/keyword.go`; the six serve sites — the #19/#66 key gate inside chat preparation plus the five provider-failure sites — all go through the scripted resolver + turn payload builders in `internal/api`. A new site must call those, never re-read `fallback_mode` itself, and must keep the path free of embedding and provider calls.
- **Indexing/retrieval problems**: check `internal/kb/retrieval.go`, `internal/vector/store.go` (SQLite/Qdrant), threshold, `is_indexed` on `URLSource`, and `sources:summary` / `index:status`.
- **Large exploration/analysis**: use `rg`/search and read targeted ranges rather than dumping whole files (`internal/api/chat.go`, `internal/kb/kb_service.go` are large).

## Testing and verification (mandatory before claiming done)
- Go changes: `go vet ./...` and `go test -race -count=1 ./...` (or targeted packages; fixtures create isolated temp SQLite DBs and use fake LLM/embedding providers). Also run `go test ./cmd/basjoo/...` for integration and contract coverage.
- Frontend changes: always `cd frontend-nextjs && npm run build && npm run typecheck && npm run test` (Vitest, `maxWorkers: 1` — several tests mock globals, keep it serial).
- Widget changes: `cd widget && npm run build && npm run test`; sync to Go via `npm run sync-widget`.
- Localization: frontend strings live in `frontend-nextjs/src/locales/{zh-CN,en-US}/*.json`; backend localized messages live in `internal/i18n/i18n.go`. Keep both locales in sync.
- Docker changes: `docker compose --profile prod up -d --build` (or `--profile dev` for dev).
- E2E or widget: the relevant `npm run test:e2e:*`. **Specs must not call the blocking `POST /api/v1/chat` with a live provider**: a first token can take ~60 s and the 30 s per-test default kills the request. Use `POST /api/v1/chat/stream` and read the SSE body (see the specs' shared helper pattern); reserve the blocking call for a mocked provider.
- Widget bundle: `npm run sync-widget` (builds `widget/` then copies `dist/basjoo-widget.min.js` to `internal/web/static/sdk.js`). The two files must stay byte-identical; never edit `sdk.js` by hand.
- Major changes: request code review.
- For bugs: reproduce first, then fix (systematic debugging). For features: plan before writing code.

## Subsystem-specific
### Go / KB / ingestion
- URL pipeline: `POST /knowledge-bases/{kb_id}/urls:create` → `URLSource(kb_id=..., status=pending)` → refetch through `internal/crawler` (or browser sidecar) → content stored → chunk/embed into **that KB** → `is_indexed`. Fetch failure writes `status=failed` + `last_error`; never leave a fetched-and-failed row as `pending` with `last_error IS NULL`.
- Scheduler: recurring refetch of stale `success` rows still requires an agent with `enable_auto_fetch` and a bound `kb_id`. Independent catch-all: every `URLSource` with `status=pending` and `last_fetch_at IS NULL` is fetched (this is what moves the example URL off pending). Do not auto-retry `failed`.
- Example seed (`ExampleSeeder` in `internal/kb/example_seed.go`): login/register only (not `internal/db` startup). Two guards — workspace already has any agent, or a KB named `EXAMPLE_KB_NAME`. After commit, queue URL refetch asynchronously; do not block login.
- Force rebuild vs incremental is controlled by the `force` param on `/knowledge-bases/{kb_id}/index:rebuild` (legacy `/index:rebuild?agent_id=` still aliases).
- File pipeline: `POST /knowledge-bases/{kb_id}/files:upload` writes bytes + a `KbDocument` (status `pending`) → async processor → `internal/docparse` parser (`txt`/`md`/`html`/`pdf`/`docx`/`xlsx`) → chunk → embedding → vector upsert → status `ready`/`error`.
- Limits: ≤5 files per request, 20 MB per file, extensions `txt md html pdf docx xlsx`.
- **Upload filenames are sanitised before the row exists** (`sanitise_upload_filename` in `internal/kb/doc_processor.go`): control chars/NUL stripped, path separators neutralised, Windows device basenames (`CON`, `PRN`, `COM1`…) prefixed with `_`, whitespace collapsed, whole name capped at 200 chars keeping the extension. A name that reduces to nothing is rejected through the per-file `errors[]` channel, never stored unnamed. The DB row, the list API, the download name and the on-disk file must always agree — do not reintroduce a second sanitiser at the disk layer.
- `urls:clear_all` returns `deleted_count` = the number of **URL rows** cleared (same meaning as `files:clear_all`'s document count), plus the `deleted_url_count` / `deleted_doc_count` / `deleted_chunk_count` / `deleted_qdrant_count` / `deleted_files_count` breakdown. Do not re-point `deleted_count` at `counters["docs"]`: a URL that never indexed reports 0 while the list visibly empties.
- `/knowledge-bases/{kb_id}/files:list` reads `KbDocument` (excluding `url_*` rows); `/urls:list` reads `URLSource`.
- **KB endpoints are the live path:** lifecycle + sources both live on `/api/v1/knowledge-bases` (`internal/api/kb_routes.go`). Agent-scoped `/api/v1` `files:*` / `urls:*` / `sources:summary` / `index:*` stay as one-release aliases that resolve the KB through `agents.kb_id` and 409 if unbound.

### Frontend
- Centralized API/SSE client plus the `kbStatus` helper in `src/services/api.ts`.
- Auth state in `src/context/AuthContext.tsx` (localStorage).
- `useAgentKbStatus` hook drives the first-time KB flow.
- **Design system lives in `src/index.css`** — the single source of truth. Tokens (`--text-*`,
  `--space-*`, `--radius-*`, `--weight-*`, `--color-*`, `--shadow-*`) plus the primitive classes
  every view composes: `admin-page`, `page`, `page-header`, `page-title`, `page-actions`,
  `list` / `list-row` / `list-header`, `card`, `stat` / `stat-grid`, `btn*`, `field` / `input` /
  `select` / `switch`, `badge` / `badge-<state>`, `empty`, `sheet`, `mono`. Two contract suites pin
  it: `tests/unit/designTokens.test.ts` (every primitive exists; WCAG contrast computed for BOTH
  themes) and `tests/unit/mobileLayout.test.tsx` (375px: no overflow, ≥44px targets, the mobile
  media-block rules and the ≥1025px ordering). A new class or a token change must keep both green —
  that is the cheapest way to avoid a silent visual regression.
- **Light is the appearance the product actually ships in** (`ThemeProvider` sets `data-theme`;
  light is the default resolve). Check a colour change in light first, dark second.
- **The shell's direction ("C") is warm and single-accent.** The palette is the logo's own yellow
  (`#F9CA02` / `hsl(48 96% 49%)`) as the ONLY saturated colour in the shell, on a warm near-black
  ground (`hsl(30 …)`, not the old blue-grey `hsl(220 …)`); light theme keeps the same warm ground
  and deepens the accent to `hsl(38 92% 26%)` so it clears 4.5:1 as link text. State colours keep
  their own hues (green / orange / red / blue) because they carry meaning, and warning is pushed to
  22° so it can never be mistaken for the brand yellow. Changing a hue means re-running the contrast
  suite — the numbers are asserted by WCAG math, not judged by eye.
- **One signature mark: the accent rail.** "You are here / this is the one you picked" is always a
  3px accent bar on the leading edge — `.list-row::before` on the current row, a sibling layer in
  `AdminLayout` for the active nav item (the nav rows stack at `zIndex: 1`, so the rail must be a
  sibling of the tint, not a child), and the `::after` underline on the active playground tab. Do
  not introduce a second, different "active" treatment. Section headings carry the same accent as a
  3px square via `.card-title::before`; that tick is the only other place the accent decorates.
- Layout rules when adding a view: root `admin-page`, one `page-header` with a single `page-title`,
  actions in `page-actions`, machine strings (ids, model names, counts, quotas) in `mono`. No glass
  surface, no gradient backdrop, no `fontWeight` outside 400/500/600, no literal colour in a `.tsx`.
  Numeric columns (counts, quotas) take `.is-numeric` — right-aligned with tabular figures — because
  they are compared down the column, not read across the row.
- **Nav is five entries, not six**: 首页 `/`, 智能体 `/agents`, 留资线索 `/leads`,
  知识库 `/knowledge-bases`, 账号设置 `/settings/account`. `/sessions` and `/users` are not
  routes and not nav — do not re-add them. #72 added the lead inbox: it spans every agent's
  captured visitors, so it is a workspace door rather than an agent one. `super_admin` sees those
  five at the root; inside an agent scope it sees
  仪表盘 / 调试区 / 会话中心 / 智能体设置 (four — round 6 removed the 知识库 sidebar door), and
  `support` sees only 会话中心.
- **The lead inbox** (`src/views/Leads.tsx`, #72) reads `GET /api/v1/admin/leads`
  (`items` / `total` / `uncontacted`): a source filter, a contacted toggle that PATCHes
  `{contacted}` and re-renders from the response, and a detail panel linking to the originating
  session **only** when `session_id` is set (an offline-form lead has none). The header reads
  `uncontacted` from the payload, never a client-side count.
- **Reply macros in the console (#74)** — the picker lives inside the existing reply composer
  (`data-testid="session-reply-composer"` in `Sessions.tsx`), fetches `GET /api/v1/admin/macros`
  when opened and inserts the substituted body **at the caret** as plain editable text (never a
  pill or a widget). CRUD lives in `AccountSettings.tsx` against `/api/v1/admin/macros*`, with the
  200 / 2500 caps surfaced in the UI. The word is always "macro" — never "canned", "template" or
  "snippet".
- **Prechat + disclosure controls (#73)** live in `AgentSettings.tsx` beside the `fixed_facts`
  field: `prechat_mode` (`off` / `optional` / `required`) and the `ai_disclosure` text, both
  round-tripping through the agent update schema.
- **The session transcript header** shows `contact_name` / `contact_email` when the session carries
  them (the prechat form's answers), so an operator sees who they are talking to.
- **Agent-scoped 知识库 is a route, not a nav entry**: `/agents/:id/knowledge` still resolves (a bound
  agent redirects to that KB's source page, an unbound one renders an inline bind prompt
  `kb-bind-prompt`), and it is what the legacy `/urls` + `/files` paths redirect to. The door is the
  agent dashboard's knowledge row. The bind prompt's primary action opens the bind sheet on
  `/knowledge-bases?bindAgent=<id>`. That query param is a live contract between
  `KnowledgeBaseSetup.tsx` and `KnowledgeBases.tsx` — keep both ends working.
- The agent-dashboard KB row links to the KB source page and carries **no** rebind control (the `swap`
  icon was removed). Every icon-only control takes its accessible name from the locale files plus a
  `title`, never the glyph. Registry: `src/components/Icon.tsx` (`ICON_NAMES`, currently 43). The
  two unbind controls (KB list + agent list) use `unlink` — a split-chain glyph meaning "break the
  binding" — never `close` (a panel ×).
  Destructive **confirm** primaries keep their words. Per #63/#65, the pattern for
  row-level actions is ONE text button per view (the primary action) plus icon
  controls (`btn-icon` with an `aria-label` and a `title` from the locale
  files) for everything else.
- **Rebinding is unbind-then-bind**: detach from either list (the unbind icon beside the bound KB name
  on `/agents`, or beside the bound agent name on `/knowledge-bases`), then use the dashboard's
  `dashboard-kb-bind` (unbound state only). Both icons go through `bindAgentKnowledgeBase(id, null)`.
- **Lists are one system**: `/agents` and `/knowledge-bases` both render `list-header` + `list-row`
  as a shared column grid. Clicking a row opens the record (the name is a link + chevron) while a
  click that originates on a row control — the unbind icon, the row menu — is ignored. Every list has
  an `empty` state with its create action. The header row hides below 768px and rows stack.
- **Agent lifecycle is three states, not two** (`is_active` + `deleted_at`):
  `active` (badge-success, 进行中) · `paused` (`is_active=false`, `deleted_at` NULL → badge-warning, 已停用,
  reversible via `:resume`) · `deleted` (`deleted_at` set → badge-error, 已删除, reversible via `:restore`
  inside a `purge_after` 7-day window). **Only `deleted_at` ends KB ownership**: a paused agent keeps
  `kb_id`, still blocks a competing bind (409) and still blocks KB deletion (409), and still shows as
  `bound_agent`. Every "who owns this KB?" query must filter `Agent.deleted_at.is_(None)` and must not
  look at `is_active` — that predicate was a soft-delete alias before pause existed and reading it
  again lets a paused agent be silently stripped of its KB. The row menu is 停用/启用 + 删除 (never 打开),
  and pause refuses chat (403 `Agent is paused`, SSE code `AGENT_PAUSED`) at both entry points.
- KB rows carry **no unbind and no refresh control**; unbinding happens from the agent side, and every
  panel auto-polls. Clicking a KB's name opens its source page — there is no separate "manage sources"
  action and no inline expand panel.
- **Auto-fetch settings on the KB detail page have no save button**: each control PATCHes
  `updateAgent` on change (inputs debounced, switches immediate) and the card shows an inline
  save state (`playground-status` pattern) with "保存失败" on a failed write. Do not reintroduce a
  save control or an `alert()`.
- Agent creation is the page's primary action: a filled accent button carrying a `+` icon AND the
  action label, in `page-actions`, opening a `sheet` — never an inline form and never an unlabelled
  `+` icon button (an icon-only trigger made the only action on the page its weakest element).
  Escape and backdrop click close it; focus returns to the trigger.
- The agent dashboard (`/agents/:id/dashboard`) shows API status, agent name, user count, session
  count and one status region. It must not render knowledge-base parameters (index size, URL/file
  counts, chunk counts) — those belong to the KB page. Its lower block is a titled section
  (`card-title`, "智能体信息") rendered as a label/value definition list, not a floating block under it.
- Playground: a keyless agent still answers — the server serves the keyword
  path for an authenticated `preview: true` turn, so the send gate is gone and
  the transcript carries a persistent "what is answering" banner (with a door
  to the model settings) instead of a blocking configure-key wall. Two layouts driven by the same 1025px boundary: from 1025px both panes are
  mounted side by side (settings left in the first grid track, 320px floor / 480px ceiling, chat
  right, each its own scroll, plain `region`s labelled by their heading) and the tab strip is
  hidden; at ≤1024px the tab strip is the only layout and exactly one pane is mounted
  (`?tab=settings|chat`, `role=tabpanel`, roving tabindex). CSS owns the switch
  (`@media (max-width: 1024px)` / `(min-width: 1025px)` in `index.css`), and `Playground.tsx` must
  mirror it with its own `useMediaQuery('(max-width: 1024px)')` — not `useIsMobile`, which is the
  768px admin-shell contract. The rail needs the whole 1025px: below it 320px + a sidebar leaves
  the chat pane under 320px wide and its input 54px.
- The desktop playground shell is a two-track **grid** (`grid-template-rows: auto minmax(0, 1fr)`),
  not a flex row, and `.playground-shell` is pinned to `100dvh` minus its padding. A wrapped flex
  line cannot shrink below its items' content height, so the settings form's 841px set the row
  height and pushed the chat composer ~300px below the fold. Both panes need `min-height: 0`;
  the settings pane owns `overflow-y: auto`. Regression check: at any viewport height the composer
  must be inside the first screen with no page scroll.
- The configure-key banner appears ONCE per layout: the settings rail shows it on desktop (the pane
  that owns the field), the chat tab shows it at ≤1024px (the only pane mounted then). Never both
  on desktop. It is an explainer, not a blocker — sending is allowed while it is visible.
- Chat is transparent: `ChatPanel`'s messages node paints no background, so the page surface shows
  through. Bubbles, the composer, the meta chips and the empty-state icon tile keep their own fills.
- Page chrome is transparent everywhere: `.admin-page` is the shared surface and no route adds a
  fill of its own behind it (KB list/detail included). Panels inside may carry `card` surfaces;
  the page must not.
- `ThemeProvider` (in `AppProviders`) applies `data-theme` on `<html>`, which `src/index.css` keys off. Keep it even though `useTheme` itself has no live consumer.

### Widget
- Build produces `dist/basjoo-widget.js` (ESM) and `.min.js` (IIFE); always run `npm run sync-widget` after changes affecting embeds, then commit the regenerated `internal/web/static/sdk.js`.
- Maintains backward compatibility for existing script embeds (agent ID persistence, `?agent_id=` and `?agentId=` query params). Every #70–#75 surface is additive and inert until the operator configures it.
- **Thumbs (#70).** `StreamDoneMeta.message_id` is kept on the assistant message so a vote can name it, and `ChatHistoryMessage.rating` paints the stored vote on reload. The control posts `{value: 1 | -1 | 0}` to `/api/v1/chat/feedback`; clicking the active thumb posts 0 (clear) and clicking the other flips. It is **not** rendered on a `human` or `scripted` turn (the server answers 409 there) nor on a turn with no `message_id`.
- **Attachments (#71).** A paperclip in the input area uploads sequentially — one file per request — to `POST /api/v1/chat/attachments`, showing a filename chip (images get a thumbnail from an object URL, revoked on removal) with a labelled remove control above the composer. Caps are mirrored client-side from the frozen schema (`MAX_ATTACHMENT_FILES` = 5, 5 MB per file) and an over-cap pick gets a localized rejection, never a silent drop. Send is disabled while an upload is in flight and the next turn carries `attachment_ids` (≤5); the chips are consumed by that turn.
- **Prechat + disclosure (#73).** `prechat_mode` and `ai_disclosure` are read from `/api/v1/config:public`. `required` hides the composer until the Name/E-mail form is submitted; `optional` keeps it and offers a skip that does not re-open the form on this page; `off` renders nothing. The first chat turn carries `prechat: {name, email}` and later turns do not. Those answers are **overlay state only** — never `addMessage()` rows — and a reloaded thread never re-gates. A non-empty `ai_disclosure` renders verbatim in the existing `.basjoo-notice` bar before any send; a blank one renders nothing.
- **Visitor menu (#75).** A three-dots control beside the human-handoff button opens New chat / End chat, both disabled until the session has at least one **real** turn (the rendered greeting is not one). New chat clears only the stored `basjoo_session_<agentId>` and keeps the visitor id; End chat posts `{session_id, visitor_id}` to `/api/v1/chat/session:end` and clears the stored session **only after** the route accepts — a refused request leaves the visitor on the existing thread.

## Safety and operational notes
- Persistent volumes (`backend-data` → `/app/data`, optional `qdrant-data`, optional `local-embed-cache`) are critical; `install-deploy.sh` preserves them. There is no Redis volume and no Postgres volume.
- `Origin: null` CORS only when `CORS_ALLOW_NULL_ORIGIN=true`; a missing Origin never gets a wildcard.
- Ask before destructive ops (full DB reset, prod deploy, archive changes without `--yes`).
- Vector store handles, task locks and rate limiters are process-scoped or SQLite-backed; do not assume cross-restart persistence for in-memory caches.
- Background schedulers (started in `cmd/basjoo/app.go`/`internal/scheduler`, skipped in test mode): URL auto-fetch hourly, history cleanup daily at 03:00, session auto-close every 5 min after 30 min idle, soft-deleted agent purge every 24 h (`purge_after = deleted_at + 7 days`), webhook delivery, pending document processing, outcome classifier.
- Local QA note: `docker-compose.qa-override.yml` (untracked) puts app services on the host network because this dev host runs dockerd with `--iptables=false`. Do not use it in production.
- TLS is enabled automatically when readable `fullchain.pem`/`cert.pem` + `key.pem`/`privkey.pem` exist under `./ssl/`; `SERVER_DOMAIN` restricts allowed hosts (other hosts get 421) and `PUBLIC_HTTPS_PORT` feeds redirects.

## Pull request checklist
- Run targeted verification commands and include output.
- Update docs, i18n, schemas, or fixtures when behavior changes.
- Call out risks, migrations, or follow-ups.
- Decide merge/PR/cleanup after implementation.
- If conventions or architecture evolve, update this file, CLAUDE.md, and README.

**This is living documentation. Update when patterns change.**

Last updated: 2026-12-24 (single-binary Go architecture — embedded SPA/widget, built-in SQLite vector store and HTTP/TLS serving, slim Compose profiles, zero-Python deployment, Go test/contract workflow, optional Qdrant/browser/local-embed profiles; frontend design-system and widget #70–#75 contracts retained).
