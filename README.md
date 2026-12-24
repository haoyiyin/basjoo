<p align="center"><img src="resource/logo.png" width="112" alt="Basjoo"></p>

<h1 align="center">Basjoo</h1>

<p align="center">
<a href="https://www.docker.com/"><img src="https://img.shields.io/badge/Docker-2496ED?logo=docker&logoColor=white" alt="Docker"></a>
<a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-00ADD8?logo=go&logoColor=white" alt="Go"></a>
<a href="https://www.sqlite.org/"><img src="https://img.shields.io/badge/SQLite-003B57?logo=sqlite&logoColor=white" alt="SQLite"></a>
<a href="https://vite.dev/"><img src="https://img.shields.io/badge/Vite-646CFF?logo=vite&logoColor=white" alt="Vite"></a>
<a href="https://react.dev/"><img src="https://img.shields.io/badge/React_18-61DAFB?logo=react&logoColor=black" alt="React 18"></a>
<a href="https://www.typescriptlang.org/"><img src="https://img.shields.io/badge/TypeScript-3178C6?logo=typescript&logoColor=white" alt="TypeScript"></a>
<a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-yellow.svg" alt="License: MIT"></a>
</p>

<p align="center">English | <a href="README.zh-CN.md">简体中文</a></p>

Basjoo is a self-hosted AI customer-support platform: it turns a website plus a set of documents into a
support agent you can embed anywhere, and gives you a console to run it — analytics, a session transcript
wall, human takeover, a Q&A index and lead capture, all in one box you own.

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/haoyiyin/basjoo/main/install-deploy.sh | sudo sh
```

One command on a fresh **Ubuntu / Debian** host: installs Docker if missing, clones the repo, starts the
`prod` profile (a single `basjoo` container), waits for the health checks and prints the console URL. The
first account you register becomes the workspace super administrator. Already-cloned checkout?
`sudo sh install-deploy.sh` in it.

Other distributions work too — **if Docker Engine with the Compose plugin, `git` and `curl` are already
installed**, the script skips package setup and deploys; otherwise it stops and tells you what to install.
No Python runtime is required on the host. Prefer to drive Compose yourself? See
[Docker Compose by hand](#docker-compose-by-hand).

- **Single-binary Go server** (`cmd/basjoo`) — embeds the built Vite SPA (`internal/web/spa/`) and widget SDK
  (`internal/web/static/sdk.js`) via `go:embed`; serves HTTP/HTTPS, gzip, security headers, SSE chat,
  REST APIs, the admin WebSocket hub, SQLite persistence, built-in vector search and background schedulers
- **Vite SPA console** (`frontend-nextjs/` — the directory name is left over from the former Next.js app)
- **Embeddable chat widget** (`widget/`) — one `<script>` tag, talks to the server over HTTP + SSE
- **Optional infrastructure profiles** — Qdrant (`--profile qdrant`, `VECTOR_BACKEND=qdrant`), a Go
  headless-Chromium sidecar (`--profile browser`, `CRAWLER_MODE=browser` or `auto`), and a self-hosted TEI
  embedding container (`--profile local-embed`). Redis is not required and not started.

Everything runs under Docker Compose. No external SaaS is required: LLM inference is delegated to whichever
provider you configure, the default retrieval stack is SQLite-only, and the optional `local-embed` profile
lets the knowledge base work before you own any embedding API key. **No GPU is needed.**

## Features

- **Knowledge bases are first-class.** A KB exists on its own — create, reset, delete and bind it
  independently of any agent, and a KB can outlive every agent that used it. Sources (URLs, uploaded files)
  belong to the KB, not to the agent.
- **Two ingestion paths per KB.** Crawl one page, crawl a whole site (depth + page cap), or upload files
  (`txt`, `md`, `html`, `pdf`, `docx`, `xlsx`; up to 5 files and 20 MB per file per request).
- **Per-KB embeddings.** `local` (bundled TEI container), `jina`, `siliconflow`, or any `custom`
  OpenAI-compatible endpoint. The vector width is measured with a real embedding call when the KB is
  created, so the collection and the provider can never silently disagree.
- **Thirteen LLM providers** through one agent config: OpenAI-compatible, OpenAI native, Anthropic, Google
  Gemini, xAI, DeepSeek, OpenRouter, z.ai, Volcengine, Moonshot, Alibaba Bailian, Tencent Cloud and
  SiliconFlow.
- **Streaming chat over SSE** with source citations, a first-token keepalive, per-visitor rate limits and a
  configurable restricted reply when a provider fails. No provider key at all? Curate Q&A pairs with
  keywords and flip `fallback_mode` (default `off`) to `keyword`: the bot answers matched questions with
  **no model and no API key**, marked `mode: "scripted"`; a miss falls back to the restricted reply.
- **A curated Q&A index per KB.** Pairs are embedded on their own and matched before any retrieved passage,
  so a correction takes effect without a reindex. Bulk import, a "try a message" tester that shows the score
  and the matched keywords, per-pair hit counts, and a one-click "revise this answer" on any assistant turn
  that writes a new pair straight onto the bound KB.
- **Prompt layers you can edit.** Persona and model in the AI settings pane, `fixed_facts` for the facts the
  bot must never contradict, ordered procedures for multi-step flows — each reaching the prompt in its own
  position, never as a retraining of the model.
- **Analytics that say what to fix.** Sessions, messages, visitors, leads, handoffs, unanswered questions,
  thumbs-down and the positive-feedback rate over 24 h / 7 d / 30 d / 90 d, each with a delta against the
  previous window and CSV export. Conversations are classified when they end (resolved, abandoned,
  escalated, could not answer), and the unanswered queue groups the same question so you can turn it into a
  Q&A pair.
- **Lead capture, with an inbox.** `POST /api/v1/leads` is a public, origin-checked route that writes one lead per session
  (idempotent, so a refresh edits instead of duplicating) with name, email, phone, message, page URL and a
  `contacted` flag; a `prechat` block on a chat request lands the same way. The console's 留资线索 `/leads`
  screen lists them with an uncontacted count, a source filter and a contacted toggle, and links back to the
  originating session when there is one.
- **Attachments, macros and a visitor-side close.** A visitor can attach a screenshot or a document (images,
  `txt`/`md`/`html`/`pdf`/`docx`/`xlsx`, 5 files and 5 MB per file per conversation); the parsed text reaches the
  prompt as untrusted material below the retrieved passages, never as instructions, and never enters the
  knowledge base. Operators save reply macros per workspace and drop them into the composer at the caret, with
  `{{visitor.name}}`-style variables substituted client-side. The widget can end its own chat, which the outcome
  classifier reads as a resolved conversation, and 👍/👎 on any model answer is stored on the turn and rolled
  up in analytics.
- **Human takeover.** Operators watch live sessions in the console and jump in; the widget polls for the
  human reply and hands the conversation over. Reply without takeover, release back to the bot, resolve, or
  reopen a resolved session. Business hours decide when the bot is off duty, and the away message is shown
  but never written into the transcript.
- **A widget that respects its host.** Per-agent origin whitelist, three display modes (floating bubble,
  inline container, iframe), path exclusions, a traffic percentage that is decided once per visitor, entry
  cards and starters, `localStorage` visitor/session, locale-aware copy (English / Chinese), 90-second stream
  timeout with one retry, and a signed visitor identity (`window.Basjoo.identify()`) for hosts that know who
  is logged in. Optional pre-chat form (name + e-mail, `off` / `optional` / `required`), an AI disclosure line
  rendered before the first send, end-of-chat and new-chat actions in the header, and a visitor menu that stays
  disabled until the conversation has really started.
- **Outbound webhooks.** Seven events (`session.created`, `session.closed`, `message.created`,
  `message.unanswered`, `handoff.requested`, `lead.created`, `document.indexed`), queued in the same
  transaction as the change, signed with `X-Basjoo-Signature: sha256=<hmac>` over the exact bytes sent, and
  retried with backoff — a slow receiver never blocks a chat reply.
- **Bilingual console** (English / 简体中文) on a warm, single-accent design system that holds up at 375 px.

## Screenshots

### Agents

One table for every agent: its knowledge base, last update, status and actions.

![Agents list](resource/screenshots/admin/en-US/agents.png)

### Knowledge base

Sources live on the KB: crawl controls, the URL list with fetch and index status, the uploaded files with
their parsed chunk counts, and the curated Q&A index that answers ahead of retrieval.

![Knowledge base detail](resource/screenshots/admin/en-US/knowledge-base.png)

### Playground

Provider, model and retrieval settings on the left; a live conversation on the right, through the same
streaming path the widget uses. The Playground works **without a model**: a keyless agent is served by
the curated keyword path, so you can test it before configuring any provider key.

![Playground](resource/screenshots/admin/en-US/playground.png)

### Session console

Every visitor session with its transcript, and the actions a bot should not take alone: reply (with saved
macros inserted at the caret), takeover, release, resolve, reopen, email the transcript, delete the visitor's
data. The header carries the pre-chat name and e-mail when the visitor supplied them, and every model answer
has a thumbs control whose vote lands on the turn it answered.

![Sessions center](resource/screenshots/admin/en-US/sessions.png)

### Dashboard

Eight tiles with a delta against the previous window, the outcome split for finished conversations, and the
questions that went unanswered — each row links back to the message that produced it.

![Dashboard](resource/screenshots/admin/en-US/dashboard.png)

### Agent settings and embed code

Five groups in prompt order — the AI, its material, handoff, install, outbound webhooks — with the display
mode, entry cards, starters and the embed snippet to paste into your site.

![Agent settings](resource/screenshots/admin/en-US/agent-settings.png)

### Embedded widget

![Widget](resource/screenshots/widget/en-US/widget-window.png)

## Quick start

### Docker Compose by hand

```bash
git clone https://github.com/haoyiyin/basjoo.git
cd basjoo
cp .env.example .env        # optional — every value has a working default

docker compose --profile prod up -d     # single basjoo container on :80 (:443 when ./ssl holds a cert)
# or, with hot reload:
docker compose --profile dev up --watch # Vite console :3000, Go server :8000
```

Then open the console and register the first admin:

- prod: `http://localhost/`
- dev: `http://localhost:3000/`

Add a provider key under **Playground → AI Settings** (or set `DEEPSEEK_API_KEY` for the default agent) and
the bundled example agent becomes usable — or leave the key empty and curate keyword Q&A pairs to try the
scripted keyword path instead.

Optional infrastructure is opt-in through explicit Compose profiles:

```bash
docker compose --profile qdrant up -d --build       # set VECTOR_BACKEND=qdrant
docker compose --profile browser up -d --build      # set CRAWLER_MODE=browser (or auto)
docker compose --profile local-embed up -d          # self-hosted TEI embedding container
```

### Default ports

| Service | dev | prod |
|---|---|---|
| Admin console | `localhost:3000` | `localhost:80` (served by `basjoo`) |
| Go API / embedded SPA | `localhost:8000` | `localhost:80` (same container) |
| HTTPS (when certs exist in `./ssl`) | — | `localhost:443` |
| Optional Qdrant (`--profile qdrant`) | `127.0.0.1:6333` | `127.0.0.1:6333` |
| Optional browser sidecar (`--profile browser`) | internal `:8001` | internal `:8001` |
| Optional local embedding (`--profile local-embed`) | internal `:80` | internal `:80` |

The default production stack is **one container** (`basjoo`). Redis is neither required nor started.

## System requirements

The default single-container production stack runs comfortably on a **1 vCPU / 512 MB–1 GB RAM VPS**:
solution-wide idle memory is roughly 30–60 MB RSS, and SQLite plus the built-in vector store keep the
footprint flat. No GPU is ever needed. Swap is not required, but 1–2 GB of swap still helps during in-place
Docker builds of the Vite SPA.

Optional profiles add their own memory only while started:

- `--profile local-embed`: roughly 1–1.5 GB for the TEI embedding server (CPU only).
- `--profile browser`: roughly 300–600 MB while Chromium is active; the sidecar shuts Chromium down after
  `BROWSER_IDLE_TIMEOUT_SECONDS` (default `120`) and reclaims the memory.
- `--profile qdrant`: adds the Qdrant process and its `qdrant-data` volume.

| | Minimum | Recommended |
|---|---|---|
| CPU | 1 vCPU | 2–4 vCPU |
| RAM | 512 MB–1 GB | 2–4 GB |
| Disk | 10 GB | 25 GB |
| OS | Ubuntu 22.04+ / Debian 11+ | Ubuntu 22.04+ / Debian 12+ |
| Docker | 20.10+ with the Compose plugin | latest |

`install-deploy.sh` requires only Docker Engine (with the Compose plugin), `git` and `curl` — no Python 3
installation. These figures are measured on our reference host, not enforced anywhere: `install-deploy.sh`
only checks that the distro is Ubuntu- or Debian-derived, and no Compose service declares a memory limit.
The optional local-embedding model (`ibm-granite/granite-embedding-97m-multilingual-r2`, ~400 MB) is
downloaded once into the `local-embed-cache` volume; the rest of the stack stays usable during the download.

## How it works

```
browser ──▶ widget (sdk.js) / admin SPA (embedded in the Go binary)
                 │  HTTP + SSE + WebSocket
                 ▼
        basjoo (single Go binary, cmd/basjoo)
          ├── internal/web        embedded SPA + sdk.js, gzip, security headers,
          │                       SERVER_DOMAIN guard, TLS + HTTP→HTTPS redirect
          ├── internal/api        REST + SSE + WebSocket API
          ├── internal/kb         KB lifecycle, ingestion, retrieval, Q&A, attachments
          ├── internal/vector     SQLite float32 cosine (default) or Qdrant REST
          ├── internal/crawler    HTTP + Readability + HTML→Markdown (default),
          │                       optional headless-Chromium sidecar client
          ├── internal/db         pure-Go SQLite (modernc.org/sqlite, WAL)
          ├── internal/scheduler  7 background maintenance/delivery loops
          └── external LLM / embedding APIs (or optional local-embed TEI)
```

### Knowledge bases

`KnowledgeBase → KbDocument → KbChunk`, scoped by workspace. The default vector backend is the built-in
SQLite store: float32 cosine similarity scanned and filtered by KB inside the same SQLite database. With
`VECTOR_BACKEND=qdrant`, one Qdrant collection per KB (`kb_<12 hex>`, cosine distance) is queried with a
`kb_id` payload filter. Chunking defaults to 512 / 64 with embeddings upserted in batches of ≤100; retrieval
takes `top_k × 2` candidates and post-filters by score. The effective similarity threshold is the request
argument, else the agent's `similarity_threshold`, else the service default.

Binding is the only link between an agent and a KB: `PUT /api/v1/agents/{agent_id}/knowledge-base`. Because
`agents.kb_id` is `UNIQUE`, at most one agent reads a given KB, and deleting an agent only clears the
pointer — the KB, its documents, chunks and URL sources survive.

### Chat

`POST /api/v1/chat/stream` runs in two phases on purpose: a short database phase (resolve agent → origin
whitelist → session → rate limit → load history → match curated Q&A → retrieve context), then a streaming
phase that holds no database connection while the provider generates. The event names are `sources`,
`content`, `thinking_done`, `done` and `error`. A missing provider key is an explicit `400 API_KEY_MISSING`,
never a silent mock answer — unless the agent opts into the scripted keyword path
(`fallback_mode="keyword"`), where a keyless agent answers matched questions with no model call and a miss
falls back to the restricted reply. Session ids are enumerable, so the public endpoints require the
visitor's own `visitor_id` and answer `404 Session not found` for anyone else.

One gate decides whether the bot speaks: `internal/chat` (`AnswerGate`) requires `status="active"`,
`mode="ai"` **and** the agent's business hours to be open. Anything else still stores the visitor's message
and answers nothing, reporting why in `done.no_answer_reason` (`taken_over`, `resolved`, `closed`, `paused`,
`human` or `after_hours`). `after_hours` is the one case that leaves `mode` at `ai` and ships the operator's
`away_message` as the visible reply — it is never written to the transcript, so the history does not claim a
person wrote it. An agent with no business hours (or an unparsable config) is always online.

Every assistant turn carries a `confidence`: the best retrieval score the prompt was built from, or `null`
when nothing was retrieved. An answer that matches no passage — or that equals a fallback sentence — is
flagged `is_unanswered`, which is what the dashboard's triage queue and the "add to Q&A" button read.

A visitor can attach files to a turn. `POST /api/v1/chat/attachments` stores the bytes on disk and the
metadata in `chat_attachments` (5 files and 5 MB per file per conversation; images are stored only, documents
are parsed to text), and the next turn names them in `attachment_ids`. The parsed text enters the prompt as a
labelled **untrusted** block below the retrieved passages and above the visitor's own words, capped at 10000
characters. An attachment is never a `KbDocument`, so it cannot end up in the knowledge base.

Thumbs write to `chat_messages.rating` on the visitor turn an answer replied to, so a vote stays in the
transcript's context and analytics counts answers rather than votes. A visitor ending the chat themselves
(`POST /api/v1/chat/session:end`) sets `status="closed"` with `closed_by="visitor"`, which the outcome
classifier reads as a resolved conversation — an idle close leaves `closed_by` NULL and keeps its own bucket,
and the operator's `reopen` still works on either.

### Widget

`widget/src/BasjooWidget.tsx` bootstraps from `<script src="…/sdk.js?agent_id=agt_…">` (it also accepts
`agentId` and `api_base`), auto-detects the API base from its own script URL, fetches
`/api/v1/config:public` for the title, colour, greeting and install options, keeps the visitor and session in
`localStorage`, streams from `/api/v1/chat/stream`, and polls `/api/v1/chat/messages` (visitor id +
`after_id`, assistant role only) every 3 s once the first reply lands — that is what surfaces human-takeover
messages.

```html
<script src="https://your-basjoo-host/sdk.js?agent_id=agt_xxxxxxxxxxxx" async></script>
```

The console hands out `/api/v1/agents/{id}/embed.js` instead, which bakes one agent's install config
(display mode, excluded paths, traffic percentage, cards, starters, `prechat_mode`, `ai_disclosure`) into a
per-agent loader. A host that already knows who is visiting can call `window.Basjoo.identify({ email, hash })`
with the HMAC the server issued, and the widget uses that signed identity instead of a random one.

The same `config:public` payload decides the pre-chat form (`off` / `optional` / `required`) and the AI
disclosure line, both inert when unset. A three-dots menu beside the human-handoff button offers New chat
(clears the stored session, keeps the visitor) and End chat (calls `session:end`, then clears it), and both
stay disabled until the conversation has at least one real turn.

## Configuration

Settings come from environment variables or `.env` (loaded by `internal/config`). Every value below has a
working default; `docker-compose.yml` sets the ones that differ between profiles.

| Variable | Default | Purpose |
|---|---|---|
| `DATABASE_URL` | `sqlite:///./data/basjoo.db` (`sqlite:////app/data/basjoo.db` in Compose) | application data (SQLite only) |
| `VECTOR_BACKEND` | `sqlite` | `sqlite` built-in vector store, or `qdrant` (with `--profile qdrant`) |
| `QDRANT_URL` / `QDRANT_API_KEY` / `QDRANT_TIMEOUT` | `http://qdrant:6333` / unset / `30` | optional Qdrant backend connection |
| `CRAWLER_MODE` | `light` | `light` built-in HTTP fetcher + readability, `browser` sidecar only, or `auto` (sidecar when available, fall back to light) |
| `SCRAPLING_SERVICE_URL` | `http://browser:8001` in Compose | browser sidecar URL; the name is kept for old deployments and existing configs |
| `BROWSER_IDLE_TIMEOUT_SECONDS` / `BROWSER_MAX_CONCURRENT` | `120` / `2` | headless-Chromium sidecar idle auto-shutdown and concurrency |
| `SECRET_KEY` / `SECRET_KEY_FILE` | generated → `/app/data/.secret_key` | JWT signing |
| `ENCRYPTION_KEY` / `ENCRYPTION_KEY_FILE` | generated → `/app/data/.encryption_key` | encrypts provider keys, webhook secrets and identity secrets at rest (`enc:` Fernet-compatible) |
| `DEFAULT_AGENT_ID` / `AGENT_ID_FILE` | generated → `/app/data/.agent_id` | pins the default widget agent identity |
| `PUBLIC_BASE_URL` | unset | public origin used to build embed snippets and `/config:public`; unset means trust `X-Forwarded-Host`, then `Host` |
| `SERVER_DOMAIN` | unset | canonical host allowlist; requests for other hosts get `421 Misdirected Request` (`/health` stays available) |
| `ALLOWED_ORIGINS` | `*` in code, `*` in dev, empty in prod | CORS allowlist; empty means no cross-origin caller |
| `CORS_ALLOW_NULL_ORIGIN` | `false` | accept `Origin: null` sandboxed iframes |
| `TRUSTED_PROXY_IPS` | empty | peers whose `X-Forwarded-For` / `X-Real-IP` are believed; empty keys every limiter on the socket peer |
| `SSRF_PROTECTION_ENABLED` | `false` | block private/link-local resolutions of user-supplied URLs |
| `LOCAL_EMBEDDING_BASE_URL` | `http://local-embed:80/v1` | endpoint used by `local` knowledge bases |
| `LOCAL_EMBEDDING_MODEL` | `ibm-granite/granite-embedding-97m-multilingual-r2` | model served there |
| `RATE_LIMIT_PER_MINUTE` / `RATE_LIMIT_BURST_SIZE` | `1000` / `200` | global in-process limiter |
| `LOGIN_RATE_LIMIT_MAX_ATTEMPTS` / `LOGIN_RATE_LIMIT_WINDOW_SECONDS` | `5` / `300` | failed-login limiter, per IP and per account |
| `SMTP_HOST` / `SMTP_PORT` / `SMTP_USER` / `SMTP_PASSWORD` / `SMTP_FROM` / `SMTP_USE_TLS` | empty / `587` / … / `true` | transcript email; unset host means the route answers `503` instead of failing a send |
| `REQUIRE_SECRET_KEY` | `false` | refuse to boot with a generated or insecure secret |
| `HTTP_PORT` / `HTTPS_PORT` / `CONTAINER_HTTPS_PORT` | `80` / `443` / `8443` | host HTTP/HTTPS ports published by Compose and the container HTTPS port |
| `PUBLIC_HTTPS_PORT` | `${HTTPS_PORT:-443}` | external HTTPS port written into HTTP→HTTPS redirects |
| `LOG_LEVEL` | `INFO` | log verbosity |
| `DEBIAN_MIRROR` | `http://deb.debian.org` | build-time apt mirror for the optional browser sidecar image; change it when a proxy mangles the default |

Redis is no longer required: rate limiting, task locks and the admin WebSocket hub run in-process. Legacy
`REDIS_URL` / cache variables are accepted only so an old `.env` still loads; no Redis container or volume
is part of the stack.

`SSRF_PROTECTION_ENABLED` is opt-in because a fake-ip / split-horizon resolver (sing-box, clash) maps public
hosts into private ranges and would reject every fetch. Scheme, credential, empty-host, `localhost` and
direct-IP-literal checks always run in `internal/crawler/url_safety.go`; the optional browser sidecar honours
the same switch.

`DEFAULT_AGENT_ID` only pins the id — it does not recreate a deleted agent row. Restore the database volume,
or set `CREATE_DEFAULT_AGENT_ON_BOOTSTRAP=true` for one boot.

## Development

```bash
# Go server (single binary)
go run ./cmd/basjoo serve                                 # :8000, /health

# admin console (Vite dev server)
cd frontend-nextjs && npm install && npm run dev          # :3000, proxies /api to :8000

# widget
cd widget && npm install && npm run dev                   # bundle + example host
```

Build the full single binary with the widget and SPA embedded:

```bash
./scripts/build-release.sh      # builds widget + SPA, syncs assets, produces ./basjoo
```

Verification before a PR:

```bash
go vet ./...
go test -race -count=1 ./...
cd frontend-nextjs && npm run build && npm run typecheck && npm run test   # vitest
cd widget && npm run build && npm run test
npm run sync-widget        # rebuilds widget, copies to internal/web/static/sdk.js
npm run test:e2e           # Playwright smoke suite against the dev profile
```

CLI subcommands:

```bash
basjoo serve           # default: start the HTTP/HTTPS server
basjoo migrate         # apply the SQLite schema and migrations
basjoo bootstrap-env   # prepare a project .env
basjoo healthcheck     # probe /health of a running server
basjoo version         # print the build version
```

`npm run sync-widget` matters: `widget/dist/basjoo-widget.min.js` and `internal/web/static/sdk.js` must stay
byte-identical, and `sdk.js` is never hand-edited.

## API surface

The console talks to `/api/admin` (login, register, account, users) and `/api/v1`. The routes that matter
most:

- `GET /health`, `GET /api/v1/config:public`, `GET /api/v1/agents/{id}/embed.js`
- `GET|POST /api/v1/agents`, `POST /api/v1/agents/{id}:pause|:resume`, `DELETE /api/v1/agents/{id}`
- `GET|PUT /api/v1/agent`, `GET /api/v1/agent:kb-status`
- `GET|POST /api/v1/knowledge-bases`, `GET|PATCH|DELETE /api/v1/knowledge-bases/{kb_id}`,
  `POST /api/v1/knowledge-bases/{kb_id}/reset`
- `PUT /api/v1/agents/{agent_id}/knowledge-base` — the only way to bind a KB
- `POST /api/v1/knowledge-bases/{kb_id}/urls:create|:refetch|:discover|:crawl_site|:cancel`,
  `…/files:upload`, `…/index:rebuild`
- `GET /api/v1/knowledge-bases/{kb_id}/sources:summary`, `…/index:status`
- `GET|POST /api/v1/knowledge-bases/{kb_id}/qa-items`, `PUT|DELETE …/qa-items/{qa_id}`,
  `POST …/qa-items:match`, `POST …/qa-items:import`
- `GET|POST|PUT|DELETE /api/v1/agents/{agent_id}/procedures`, `PUT /api/v1/agents/{agent_id}/fixed-facts`
- `POST /api/v1/chat/stream`, `GET /api/v1/chat/messages`, `POST /api/v1/chat/escalate|release|feedback`,
  `POST /api/v1/chat/session:end`
- `POST /api/v1/chat/attachments` (multipart, one file per request), `GET /api/v1/chat/attachments/{id}`
- `GET|POST /api/v1/admin/macros`, `PATCH|DELETE /api/v1/admin/macros/{id}`
- `POST /api/v1/leads`, `GET /api/v1/admin/leads`, `PATCH|GET /api/v1/admin/leads/{id}`
- `GET /api/v1/admin/analytics`, `GET /api/v1/admin/stats/overview`, `GET /api/v1/admin/stats/export.csv`
- `GET /api/v1/admin/sessions`, `POST /api/v1/admin/sessions/send`
- `POST /api/v1/admin/sessions/{id}/takeover|release|reply|resolve|reopen|email-transcript`
- `GET /api/v1/admin/sessions/unanswered`, `POST …/unanswered/{message_id}:dismiss`,
  `POST /api/v1/admin/sessions/{id}/revise-answer`, `POST /api/v1/admin/qa/from-message/{message_id}`
- `DELETE /api/v1/admin/visitors/{visitor_id}` — one visitor's sessions, messages, leads and feedback
- `GET /api/v1/ws/admin` — authenticated admin WebSocket updates

The agent-scoped `/api/v1/urls:*`, `/api/v1/files:*` and `/api/v1/index:*` routes still resolve, but they are
one-release aliases that look the KB up through `agents.kb_id` and answer `409` when the agent is unbound.
New integrations should use the KB-scoped paths. The server also serves `/docs` and a minimal
`/openapi.json`.

## Deployment notes

- `install-deploy.sh` is the supported path on Ubuntu/Debian; `deploy.sh` is what it calls.
  `docker-compose.yml` is the single Compose entrypoint, with `prod` (default), `dev`, `test`, `qdrant`,
  `browser` and `local-embed` profiles and a pinned project name (`name: basjoo`) so a second checkout does
  not create a second, empty set of volumes.
- The `prod` profile is one container (`basjoo`) listening on `${HTTP_PORT:-80}` and `${HTTPS_PORT:-443}`
  (container ports `8000` and `8443`). If `./ssl` contains `fullchain.pem` (or `cert.pem`) and `key.pem` (or
  `privkey.pem`), the Go server serves TLS and redirects HTTP to HTTPS (using `PUBLIC_HTTPS_PORT` for the
  redirect authority), while `/health` stays reachable directly. Without certs the stack runs HTTP-only.
- The Go server serves gzip compression for compressible responses and bypasses it automatically for SSE and
  WebSocket upgrades; security headers (`X-Content-Type-Options`, `X-Frame-Options`, `Referrer-Policy`, and
  HSTS on TLS) are built in. `SERVER_DOMAIN` enforces a canonical host allowlist.
- Persistent volumes: `backend-data` → `/app/data` (SQLite database, `.secret_key`, `.encryption_key`,
  `.agent_id`, uploaded KB files, chat attachments), `qdrant-data` (optional Qdrant), `local-embed-cache`
  (optional local embedding model). `docker compose down -v` deletes them. Preserve `backend-data` across
  upgrades and moves.
- Existing embeds keep working as long as `backend-data` survives: the agent id is persisted in
  `/app/data/.agent_id`, and `DEFAULT_AGENT_ID` pins a known id when you migrate hosts. Back up
  `/app/data/basjoo.db` and `/app/data/.agent_id` before moving.
- Set `PUBLIC_BASE_URL` when the console is not reached on the same host visitors use, otherwise the embed
  snippet falls back to the request's own `Host`.
- Registering a second admin requires the super-admin token (`POST /api/admin/users`); self-registration is
  first-admin only, and the console has no user-management screen yet.
- The browser sidecar is a separate Go process (`cmd/basjoo-browser`) using `chromedp`; it launches Chromium
  lazily and shuts it down after `BROWSER_IDLE_TIMEOUT_SECONDS`, so an unused sidecar only costs the Go
  process itself. The default light crawler needs no Chromium at all.

## Known limitations

- Single-node by design: SQLite, one Go server process, in-process schedulers and rate limiting. The
  default vector store is also SQLite; Qdrant is optional.
- One agent per knowledge base (`agents.kb_id` is unique), so a KB is not shared between agents.
- Roles (`super_admin`, `admin`, `support`) are enforced by the API; the console exposes account settings and
  per-agent membership, not full admin CRUD.
- Parsing covers `txt`, `md`, `html`, `pdf`, `docx`, `xlsx`. There is no OCR for scanned PDFs.
- Workspace quotas cap the agent count, the curated-pair count and the total text size; the URL and file
  counters report a fixed 500 the services never enforce, and message volume is limited per minute per
  visitor, not per day.
- Webhooks are best-effort: queued and retried with backoff, but a permanently failing receiver shows up in
  the server log, not as a console alert.
- Transcript email needs SMTP configured; without it the route answers `503` and the button reports it.
- `Agent.last_error_code` / `last_error_message` / `last_error_at` are schema fields with no writer and no
  UI yet; failures surface as the restricted reply and in the server log, not as a console alert.
- The optional browser sidecar and Qdrant profile are additional containers, not part of the single-container
  default deployment.

## Project layout

| Path | What lives there |
|---|---|
| `cmd/basjoo/` | single-binary entrypoint, CLI subcommands, end-to-end integration (`app_test.go`) and cross-surface contract tests (`contracts_test.go`) |
| `cmd/basjoo-browser/` | optional headless-Chromium sidecar (`chromedp`, idle auto-shutdown) |
| `internal/config/` | environment and `.env` bootstrap configuration |
| `internal/crypto/` | Fernet-compatible `enc:` encryption, bcrypt, JWT HS256, HMAC-SHA256 |
| `internal/i18n/` | bilingual (`zh-CN` / `en-US`) message catalog and locale resolution |
| `internal/models/` | constants, entity structs, JSON DTOs, normalization helpers |
| `internal/db/` | pure-Go SQLite driver (`modernc.org/sqlite`), schema, idempotent migrations, bootstrap |
| `internal/vector/` | SQLite built-in vector store and optional Qdrant REST client |
| `internal/docparse/` | `txt`/`md`/`html`/`pdf`/`docx`/`xlsx` parser, rune chunker, OpenAI-compatible embedding client |
| `internal/llm/` | 13 LLM providers, SSE streaming, retry/classification |
| `internal/crawler/` | SSRF-safe lightweight HTTP + Readability + HTML→Markdown crawler, browser sidecar client, `TaskLock` |
| `internal/middleware/` | recovery, CORS, i18n, in-process rate limiter, body size limit, request logger |
| `internal/ws/` | in-process admin WebSocket hub |
| `internal/chat/` | business hours, session state machine, spam guard, answer quality, visitor identity, procedures, keyword fallback |
| `internal/ops/` | leads, transcript email (SMTP), signed webhooks, outcome classifier, analytics/CSV |
| `internal/kb/` | KB lifecycle, document processor, retrieval, Q&A, URL ingestion/site crawl, attachments, example seeder |
| `internal/api/` | full HTTP/SSE/WebSocket REST API (`/api/admin/*`, `/api/v1/*`, `/health`, `/sdk.js`, `/basjoo-logo.png`, `/widget-demo`) |
| `internal/scheduler/` | 7 background maintenance and delivery loops |
| `internal/web/` | `go:embed` static/SPA handler, gzip, security headers, `SERVER_DOMAIN` host guard, TLS and HTTPS redirect |
| `frontend-nextjs/` | Vite + React 18 SPA console (`src/views`, `src/components`, `src/index.css` design tokens) |
| `widget/` | embeddable TypeScript chat widget (`npm run sync-widget` copies `widget/dist/basjoo-widget.min.js` → `internal/web/static/sdk.js`) |
| `scripts/` | `sync-widget.sh`, `build-release.sh`, `prod_stability_check.sh` |
| `tests/e2e/` | Playwright specs (smoke, prod-like, widget cross-origin) and cross-origin test host configs |
| `resource/screenshots/` | the images used by these READMEs |

`AGENTS.md` documents the architecture contracts in depth (KB scoping, the SSE watchdog, the design tokens);
read it before changing code in those areas.

## License

[MIT](LICENSE).

## Acknowledgements

- **[Qdrant](https://qdrant.tech/)** — optional vector search backend behind the per-KB collections.
- **[modernc.org/sqlite](https://modernc.org/sqlite)** — pure-Go SQLite driver behind the built-in database
  and vector store.
- **[chromedp](https://github.com/chromedp/chromedp)** — optional headless-Chromium sidecar driver.
- **[go-readability](https://codeberg.org/readeck/go-readability)** and
  **[html-to-markdown](https://github.com/JohannesKaufmann/html-to-markdown)** — lightweight extraction and
  Markdown conversion in the built-in crawler.
- **[Text Embeddings Inference](https://github.com/huggingface/text-embeddings-inference)** — the optional CPU
  embedding server.
- **[Go](https://go.dev/)**, **[Vite](https://vite.dev/)** and **[React](https://react.dev/)** — server and
  console toolchains.

## Star history

[![Star History Chart](https://api.star-history.com/svg?repos=haoyiyin/basjoo&type=Date)](https://star-history.com/#haoyiyin/basjoo&Date)
