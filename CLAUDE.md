# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Repo layout

- `cmd/basjoo/` — the single-binary Go server entrypoint. `main.go` owns CLI subcommands (`serve`,
  `migrate`, `bootstrap-env`, `healthcheck`, `version`); `app.go` wires the full application.
  `app_test.go` holds end-to-end integration tests and `contracts_test.go` pins cross-surface contracts.
- `cmd/basjoo-browser/` — optional headless-Chromium sidecar (`chromedp`, lazy launch, idle auto-shutdown).
- `internal/config/` — environment and `.env` loading/bootstrap.
- `internal/crypto/` — Fernet-compatible `enc:` encryption, bcrypt, JWT HS256, HMAC-SHA256.
- `internal/i18n/` — bilingual (`zh-CN` / `en-US`) backend message catalog and locale resolution.
- `internal/models/` — shared constants, SQLite entity structs, JSON DTOs, normalization.
- `internal/db/` — pure-Go SQLite (`modernc.org/sqlite`), schema, idempotent migrations, bootstrap.
- `internal/vector/` — built-in SQLite float32 cosine store (default) and optional Qdrant REST client.
- `internal/docparse/` — `txt`/`md`/`html`/`pdf`/`docx`/`xlsx` parser, rune chunker, embedding client.
- `internal/llm/` — 13 LLM providers, SSE streaming, retry/error classification.
- `internal/crawler/` — SSRF-safe light HTTP + Readability + HTML→Markdown crawler, browser sidecar
  client, `TaskLock`, and `url_safety.go` (SSRF/DNS rules).
- `internal/middleware/` — recovery, CORS, i18n, in-process rate limiter, body-size limit, logging, client IP.
- `internal/ws/` — in-process admin WebSocket hub.
- `internal/chat/` — business hours, session state machine/answer gate, spam guard, answer quality,
  visitor identity, procedures, keyword fallback.
- `internal/ops/` — leads, transcript email (SMTP), signed webhooks, outcome classifier, analytics/CSV.
- `internal/kb/` — KB lifecycle, document processor, retrieval, Q&A, URL ingestion/site crawl,
  attachments, example seeder.
- `internal/api/` — HTTP/SSE/WebSocket REST API (`/api/admin/*`, `/api/v1/*`, `/health`, static routes).
- `internal/scheduler/` — 7 background maintenance/delivery loops.
- `internal/web/` — `go:embed` static/SPA handler, gzip, security headers, `SERVER_DOMAIN` host guard,
  TLS config and HTTP→HTTPS redirect.
- `frontend-nextjs/` — Vite + React 18 admin SPA (directory name kept for historical compatibility).
- `widget/` — embeddable TypeScript chat widget; `npm run sync-widget` copies
  `widget/dist/basjoo-widget.min.js` → `internal/web/static/sdk.js`.
- `scripts/` — `sync-widget.sh`, `build-release.sh`, `prod_stability_check.sh`.
- `tests/` — Playwright E2E suite and cross-origin host-page configs.
- `docker-compose.yml` — pinned `name: basjoo`, persistent `backend-data` volume, slim profiles.

## Common commands

### Go server

- Run locally: `go run ./cmd/basjoo serve` (listens on `:8000`, `/health`)
- Build the full single binary (widget + SPA + Go embed): `./scripts/build-release.sh`
- Vet: `go vet ./...`
- Test all packages (race detector): `go test -race -count=1 ./...`
- Targeted tests: `go test ./internal/api/`, `go test ./internal/kb/`, `go test ./cmd/basjoo/...`
- Single test: `go test ./internal/api/ -run TestName`
- CLI subcommands: `go run ./cmd/basjoo migrate|bootstrap-env|healthcheck|version`
- Health check: `curl http://localhost:8000/health`

### Docker Compose

- Production (default profile, single `basjoo` container): `docker compose --profile prod up -d --build`
- Development (Go `:8000` + Vite `:3000` + test hosts): `docker compose --profile dev up -d`
- Watch mode: `docker compose --profile dev up --watch`
- Optional Qdrant: `docker compose --profile qdrant up -d --build` (`VECTOR_BACKEND=qdrant`)
- Optional browser sidecar: `docker compose --profile browser up -d --build` (`CRAWLER_MODE=browser|auto`)
- Optional local embeddings: `docker compose --profile local-embed up -d`
- Cross-origin test hosts: `docker compose --profile test up -d`
- Logs: `docker compose logs -f basjoo` (dev: `basjoo-dev frontend-dev`)

### One-command production install (Ubuntu/Debian)

- Blank server: `curl -fsSL https://raw.githubusercontent.com/haoyiyin/basjoo/main/install-deploy.sh | sudo sh`
- Local checkout: `sudo sh install-deploy.sh`
- Requires only Docker Engine + Compose plugin, `git` and `curl` (no Python 3).
- Persistent volumes are preserved (`backend-data`, plus optional `qdrant-data`, `local-embed-cache`).
- `docker-compose.yml` pins `name: basjoo`; do not remove it and do not add `name:` to a volume. Without
  the pin a second checkout creates a second empty `backend-data` volume and looks like every admin account
  was lost. The `backend-data` volume name is part of the upgrade contract; keep it.

### Frontend (`frontend-nextjs/`)

- Install deps: `npm install`
- Dev server: `npm run dev` (Vite on `:3000`, proxies `/api`, `/sdk.js`, `/widget-demo`, `/basjoo-logo.png`,
  `/health` to `BACKEND_PROXY_TARGET`)
- Build: `npm run build` (runs `tsc --noEmit` then Vite build)
- Type-check: `npm run typecheck`
- Tests: `npm run test` (Vitest, `maxWorkers: 1` — keep it serial)

There is no `npm run lint` and no `npm run start` in this package.

### Widget (`widget/`)

- Install deps: `npm install`
- Dev bundle/example server: `npm run dev`
- Build distributables: `npm run build` (typecheck + ESM + minified IIFE)
- Type-check: `npm run typecheck`
- Tests: `npm run test`
- Sync into Go static assets: `npm run sync-widget` (root; rebuilds and copies to
  `internal/web/static/sdk.js`)

### Root-level E2E (Playwright)

- Smoke (dev): `npm run test:e2e` (auto-starts the dev profile)
- Prod-like: `npm run test:e2e:prod` (requires `docker compose --profile prod up -d` first)
- All projects: `npm run test:e2e:all`
- Widget cross-origin: `npm run test:e2e:widget`

## Architecture

### Single-binary server

- `cmd/basjoo/app.go` (`BuildApp`) wires DB, crypto, vector store, crawler, KB services, API server,
  WebSocket hub, scheduler manager and the `internal/web` handler.
- `internal/web` embeds the built SPA (`internal/web/spa/`) and static assets (`internal/web/static/`:
  `sdk.js`, `basjoo-logo.png`, `widget-demo.html`) with `go:embed`. It provides gzip compression
  (auto-bypassed for SSE/WebSocket and small responses), security headers, optional `SERVER_DOMAIN`
  host guard, and optional TLS + HTTP→HTTPS redirect when certs exist under `./ssl/`
  (`fullchain.pem`/`cert.pem` + `key.pem`/`privkey.pem`). There is no standalone reverse-proxy container.
- `internal/config` reads environment variables and `.env`. Secrets (`SECRET_KEY`, `ENCRYPTION_KEY`,
  `DEFAULT_AGENT_ID`) can be generated and persisted under `/app/data/`; `REQUIRE_SECRET_KEY` rejects
  generated/insecure values at boot.
- `internal/db` uses `modernc.org/sqlite` (pure Go, `CGO_ENABLED=0`, WAL mode) and is compatible with
  existing `basjoo.db` schemas and Fernet `enc:` keys. SQLite is the only application database.
- `internal/vector` selects the vector backend: `VECTOR_BACKEND=sqlite` (default) uses the built-in
  SQLite float32 cosine store; `qdrant` uses the optional REST client.
- `internal/crawler` defaults to `CRAWLER_MODE=light`: built-in HTTP fetch + Readability +
  HTML→Markdown, no Chromium needed. `CRAWLER_MODE=browser|auto` can call the optional Go sidecar via
  `SCRAPLING_SERVICE_URL` (default `http://browser:8001`); the sidecar shuts Chromium down after
  `BROWSER_IDLE_TIMEOUT_SECONDS` (default `120`).
- `internal/middleware` provides in-process rate limiting, request body limits, CORS and client-IP
  handling; `internal/ws` provides the admin WebSocket hub — Redis is not required and is not started by
  Compose. Legacy `REDIS_URL` variables are accepted only so old `.env` files still load.

### Knowledge bases, chat and operations

- KB stack (`internal/kb`, `internal/vector`, `internal/docparse`):
  - `KnowledgeBase → KbDocument → KbChunk`, scoped by workspace. A KB exists independently of any agent;
    `agents.kb_id` is a nullable UNIQUE pointer. Binding is the only link via
    `PUT /api/v1/agents/{agent_id}/knowledge-base`; deleting an agent clears the pointer and leaves the KB,
    documents, chunks and `URLSource` rows intact.
  - Sources (URLs, files) belong to the KB. `knowledge_bases.embedding_dimension` is measured with a real
    embedding call at creation time. Chunk defaults are 512 / 64; embeddings upsert in batches of ≤100;
    retrieval takes `top_k × 2`, score-filters, then caps at `top_k`. Effective threshold is explicit arg >
    `agent.similarity_threshold` > service default.
  - `internal/crawler/url_safety.go` centralizes URL/SSRF checks; `SSRF_PROTECTION_ENABLED` defaults to
    `false` (fake-ip/ULA resolvers reject every real fetch), while scheme/credential/empty-host/localhost/
    direct-IP-literal checks always run.
  - `TaskLock` keys URL/index/crawl work by `kb_id`. Legacy agent-scoped `/api/v1/urls:*`, `/files:*`,
    `/index:*` routes remain one-release aliases that resolve through `agents.kb_id` (409 if unbound).
- Chat (`internal/api`, `internal/chat`):
  - `POST /api/v1/chat/stream` splits a short DB phase from a no-DB streaming phase. SSE events are
    `sources`, `content`, `thinking_done`, `done`, `error`. Provider failure falls back to the restricted
    reply unless `fallback_mode="keyword"`; keyless requests use the keyword path or return
    `400 API_KEY_MISSING`.
  - The answer gate (`internal/chat`) requires `status="active"`, `mode="ai"` and open business hours.
    Public session routes enforce the owning `visitor_id` (`404 Session not found` otherwise).
  - Keyword fallback (`internal/chat/keyword.go`) is stdlib-only: normalized whole-token or ≥2-char
    substring matching, capped at 20 keywords × 40 chars; includes `POST …/qa-items:match`. Scripted turns
    carry `mode="scripted"` + `matched_by="keyword"`; misses are `scripted` with `matched_by=NULL`.
  - Attachments stay outside the KB (`internal/kb/attachment_service.go`); parsed text enters the prompt
    as a labelled untrusted block capped at 10000 chars. Visitor-side close (`session:end`) sets
    `closed_by="visitor"`; thumbs write to `chat_messages.rating`; macros are workspace-scoped.
- `internal/ops` owns leads, transcript SMTP email, signed webhooks, outcome classification and analytics/CSV.
- `internal/scheduler` starts 7 loops in non-test mode (URL auto-fetch, history cleanup, session
  auto-close, soft-deleted agent purge, webhook delivery, document processing, outcome classifier).

### Frontend and widget

- `frontend-nextjs/src/App.tsx` holds the react-router 7 route table; views live in `src/views/`, shared
  components in `src/components/`, hooks in `src/hooks/`, and the API/SSE client in `src/services/api.ts`.
- Design system lives in `frontend-nextjs/src/index.css` (tokens + primitives). Contract suites
  `tests/unit/designTokens.test.ts` and `tests/unit/mobileLayout.test.tsx` must stay green. TypeScript/React
  uses tabs, explicit types, no `any`. Key UI conventions: five workspace nav entries (`/`, `/agents`,
  `/leads`, `/knowledge-bases`, `/settings/account`), warm single-accent palette (`#F9CA02`, light is the
  shipped default), 3px accent rail as the one active treatment, no glass/gradients/literal colours in
  `.tsx`, machine strings in `mono`, numeric columns `.is-numeric`, 375px no-overflow and ≥44px tap targets.
- `widget/src/BasjooWidget.tsx` is bundled with esbuild; it auto-detects `apiBase` from its script tag,
  persists visitor/session in `localStorage`, streams chat over SSE, polls `/api/v1/chat/messages` every 3s
  for human-takeover replies, and implements the additive #70–#75 surfaces (thumbs, attachments, prechat +
  disclosure, visitor menu). Never hand-edit `internal/web/static/sdk.js`; always use `npm run sync-widget`.
- Shared event/message details: `POST /api/v1/chat/stream` SSE events are `sources`, `content`,
  `thinking_done`, `done`, `error`; `done.mode` is `ai | human | scripted | rate_limited`.

### Deployment notes

- `Dockerfile` builds the widget + Vite SPA + Go binary in stages and produces a minimal Alpine runtime; the
  default `prod` profile is one container (`basjoo`) on `${HTTP_PORT:-80}` / `${HTTPS_PORT:-443}`
  (container ports `8000` / `8443`; `PUBLIC_HTTPS_PORT=${HTTPS_PORT:-443}` is used for HTTPS redirects).
- Optional profiles: `qdrant`, `browser`, `local-embed`; `test` only runs cross-origin host pages.
- TLS is enabled automatically when readable cert/key files exist under `./ssl/`; `/health` stays available
  for probes. `SERVER_DOMAIN` restricts allowed hosts (other hosts get 421) and is used for canonical redirects.
- Legacy names kept for compatibility: `backend-data` volume (`/app/data`) and `SCRAPLING_SERVICE_URL` env var.
  Do not rename these casually.
- `PUBLIC_BASE_URL` should be set when the console host differs from the visitor host; otherwise embed code
  falls back to request headers.

## Security model

- **SSRF**: all user-supplied URLs go through `internal/crawler/url_safety.go` (DNS checks cached).
  `SSRF_PROTECTION_ENABLED` is a switch (default off because fake-ip/ULA resolvers would reject every real
  fetch). Scheme, embedded credentials, empty host, `localhost` and direct-IP-literal checks always run.
  The optional browser sidecar mirrors the same switch and validates redirects.
- **CORS**: `ALLOWED_ORIGINS` controls allowed origins; `Origin: null` only gets wildcard CORS when
  `CORS_ALLOW_NULL_ORIGIN=true`; a missing `Origin` never gets a wildcard. Early responses (rate-limit/413)
  must go through the shared CORS helper, not ad-hoc headers.
- **Client IP**: `get_request_client_ip()` believes `X-Forwarded-For` / `X-Real-IP` only when the socket
  peer is in `TRUSTED_PROXY_IPS` (empty = trust nothing) and walks the chain from the right. The Go server
  serves directly by default, so Compose leaves it empty unless a reverse proxy is in front.
- **Login limiter**: read-only check; only failures are recorded, against `login:ip:<ip>` and
  `login:acct:<sha256(email)>`. Wrong email and wrong password return one generic 401.
- **Widget origin whitelist** is enforced on public chat routes. `SERVER_DOMAIN` guards hosts. TLS
  certificates and generated key files live under `/app/data` or `./ssl` and must never be committed.

## Testing notes

- Go tests use isolated temporary SQLite databases (`t.TempDir()`), `BASJOO_TEST_MODE=1` where relevant,
  and fake/mock LLM/embedding providers; most tests need no external services. Shared test helpers live in
  package `*_test.go` files (`internal/api`, `internal/kb`, `cmd/basjoo`).
- `cmd/basjoo/contracts_test.go` pins cross-surface contracts: message length 1000 across Go models, widget
  and console; widget palette `#F9CA02` across widget/console theme files; static asset presence. Keep
  these green when touching UI/limits.
- Frontend tests are Vitest serial (`maxWorkers: 1`) because many tests mock globals. Run
  `npm run build && npm run typecheck && npm run test` before claiming frontend work done.
- Localization: frontend strings live in `frontend-nextjs/src/locales/{zh-CN,en-US}/*.json`; backend
  localized messages live in `internal/i18n/i18n.go`. Add matching strings in both locales.
- E2E specs must not call the blocking `POST /api/v1/chat` with a live provider (a first token can take
  ~60s and kill the 30s per-test timeout). Use `POST /api/v1/chat/stream` and read the SSE body; reserve
  blocking calls for mocked providers.
- Docker changes: rebuild via `docker compose --profile prod up -d --build` or the relevant profile.
- For bugs reproduce first; for features plan first. Major changes need code review.

## Environment and configuration

Key variables (all have defaults; Compose sets profile-specific values):

- `DATABASE_URL`, `VECTOR_BACKEND`, `QDRANT_URL`, `QDRANT_API_KEY`, `QDRANT_TIMEOUT`
- `CRAWLER_MODE`, `SCRAPLING_SERVICE_URL`, `BROWSER_IDLE_TIMEOUT_SECONDS`, `BROWSER_MAX_CONCURRENT`,
  `SCRAPING_TIMEOUT_SECONDS`, `SSRF_PROTECTION_ENABLED`
- `SECRET_KEY` / `SECRET_KEY_FILE`, `ENCRYPTION_KEY` / `ENCRYPTION_KEY_FILE`,
  `DEFAULT_AGENT_ID` / `AGENT_ID_FILE`, `REQUIRE_SECRET_KEY`
- `APP_PORT`, `HTTPS_PORT`, `HTTP_PORT`, `CONTAINER_HTTPS_PORT`, `PUBLIC_HTTPS_PORT`, `SSL_DIR`,
  `DATA_DIR`, `SERVER_DOMAIN`, `PUBLIC_BASE_URL`
- `ALLOWED_ORIGINS`, `ALLOWED_METHODS`, `ALLOWED_HEADERS`, `CORS_ALLOW_NULL_ORIGIN`, `TRUSTED_PROXY_IPS`
- `RATE_LIMIT_PER_MINUTE`, `RATE_LIMIT_BURST_SIZE`, `LOGIN_RATE_LIMIT_MAX_ATTEMPTS`,
  `LOGIN_RATE_LIMIT_WINDOW_SECONDS`
- `LOCAL_EMBEDDING_BASE_URL`, `LOCAL_EMBEDDING_MODEL`, `JINA_API_KEY`, `SILICONFLOW_API_KEY`,
  `DEEPSEEK_API_KEY`
- `SMTP_HOST`, `SMTP_PORT`, `SMTP_USER`, `SMTP_PASSWORD`, `SMTP_FROM`, `SMTP_USE_TLS`
- `LOG_LEVEL`, `DEBIAN_MIRROR`

Default dev ports: Console `3000`, Go server `8000`; prod single container `80` (and `443` with certs).
