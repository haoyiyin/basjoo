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

<p align="center"><a href="README.md">English</a> | 简体中文</p>

Basjoo 是一个可自托管的开源 AI 客服平台：把网站和一批文档变成一个可以嵌到任何页面的客服智能体，并配一套后台来运营它——数据看板、会话记录墙、人工接管、问答索引、留资线索，全都在你自己的一台机器上。

## 安装

```bash
curl -fsSL https://raw.githubusercontent.com/haoyiyin/basjoo/main/install-deploy.sh | sudo sh
```

全新的 **Ubuntu / Debian** 机器上一条命令搞定：缺 Docker 就装、拉代码、起 `prod` profile（单个 `basjoo`
容器）、等健康检查通过、打印后台地址。注册的第一个账号就是工作区超级管理员。已经 clone 过？在仓库里跑
`sudo sh install-deploy.sh`。

**其他发行版也能用**——只要机器上已经有 Docker Engine（带 Compose 插件）、`git`、`curl`，脚本就跳过装包
直接部署；缺东西时会停下并明确告诉你装什么。宿主机不需要 Python 运行时。想自己用 Compose 起？看下面的
「手动 Docker Compose」。

- **单二进制 Go 服务端**（`cmd/basjoo`）——通过 `go:embed` 内置构建好的 Vite 单页后台
  （`internal/web/spa/`）与组件 SDK（`internal/web/static/sdk.js`）；内置 HTTP/HTTPS、gzip、安全响应头、
  SSE 聊天、REST API、管理端 WebSocket 中枢、SQLite 持久化、向量检索与后台定时任务
- **Vite 单页后台**（`frontend-nextjs/`，目录名是上一代 Next.js 版本的遗留）
- **可嵌入聊天组件**（`widget/`）——一个 `<script>` 标签，通过 HTTP + SSE 与服务端通信
- **可选基础设施 profile**——Qdrant（`--profile qdrant`，`VECTOR_BACKEND=qdrant`）、Go 无头 Chromium
  sidecar（`--profile browser`，`CRAWLER_MODE=browser` 或 `auto`），以及自托管 TEI 嵌入容器
  （`--profile local-embed`）。不再需要 Redis，也不会启动 Redis。

整套服务跑在 Docker Compose 里。不依赖任何外部 SaaS：LLM 推理交给你配置的服务商，默认检索栈只用 SQLite；
需要本地嵌入时再用可选的 `local-embed` profile，在没有 Embedding API 密钥之前知识库也能用。**不需要 GPU。**

## 功能

- **知识库是一等公民。** 知识库独立于智能体存在——创建、重置、删除、绑定都在知识库自己身上完成，一个知识库可以比用它的所有智能体活得都久。来源（URL、上传文件）属于知识库，不属于智能体。
- **每个知识库两条入库路径。** 抓单页、整站抓取（可设深度与页数上限），或上传文件（`txt`、`md`、`html`、`pdf`、`docx`、`xlsx`；单次最多 5 个文件、单文件 20 MB）。
- **每个知识库独立配置 Embedding。** `local`（自带 TEI 容器）、`jina`、`siliconflow`，或任意 `custom` OpenAI 兼容端点。创建知识库时会用一次真实 embedding 调用测出向量维度，集合与服务商不可能悄悄不匹配。
- **13 家 LLM 服务商**，同一份智能体配置里切换：OpenAI 兼容、OpenAI 原生、Anthropic、Google Gemini、xAI、DeepSeek、OpenRouter、z.ai、火山引擎、Moonshot、阿里百炼、腾讯云、硅基流动。
- **SSE 流式聊天**，带来源引用、首字保活、按访客限流，以及服务商异常时可配置的兜底回复。没配任何服务商密钥？把关键词整理成问答对，并把 `fallback_mode`（默认 `off`）设为 `keyword`：机器人就能在**不调用任何模型、不需要任何 API 密钥**的情况下回答命中的问题，回复标记为 `mode: "scripted"`；未命中则回落到受限回复。
- **每个知识库一套定制问答索引。** 问答对单独向量化、在任何检索段落之前先匹配，所以改一条答案不需要重建索引。支持批量导入、带分数与命中关键词的「试一句话」测试框、单条命中次数，以及在任意机器人回答上点一下「修正答案」直接把新问答对写回绑定的知识库。
- **可编辑的提示词分层。** 人设与模型在 AI 设置面板里，`fixed_facts` 存机器人绝不能违背的事实，流程按顺序编排多步指引——各自进入提示词的不同位置，不是重新训练模型。
- **能指出该补什么的看板。** 会话、消息、访客、留资、转人工、未答问题、点踩、好评率，覆盖 24 小时 / 7 天 / 30 天 / 90 天，每项都带与上一周期的对比和 CSV 导出。会话结束时自动归类（已解决、未回复即离开、已转人工、没能回答），未答队列按同一问题聚合，一键就能变成问答对。
- **留资，并且有收件箱。** `POST /api/v1/leads` 是公开路由（同样校验来源白名单），按会话写一条线索（幂等，刷新只是编辑同一条），带姓名、邮箱、电话、留言、页面地址和「已联系」标记；聊天请求里带 `prechat` 块也走同一套落库。后台的「留资线索」页（`/leads`）把它们列出来，带未联系计数、来源筛选和「已联系」开关，并在有会话时跳回那条会话。
- **附件、宏回复与访客侧结束聊天。** 访客可以上传截图或文档（图片、`txt`/`md`/`html`/`pdf`/`docx`/`xlsx`，每个会话最多 5 个文件、单文件 5 MB）；解析出的文本以**不可信材料**的形式放在检索结果之下进入提示词，绝不会当成指令，也永远不会进入知识库。运营可为工作空间保存宏回复，在输入框光标处插入，`{{visitor.name}}` 这类变量在浏览器端替换。组件侧可以自己结束会话，归类器会把它读作「已解决」；对任意模型回答的 👍/👎 都会记在那一轮上，并进入看板统计。
- **人工接管。** 运营在后台实时查看会话并接过去；组件侧轮询人工回复并完成交接。可以不接管直接回复、交还机器人、标记已解决，或重新打开已解决的会话。营业时间之外由机器人下班，离线文案会显示但**不会**写进会话记录。
- **不越界的组件。** 按智能体配置来源白名单，三种展示形态（悬浮气泡、内联容器、iframe），可排除路径，可设流量百分比（按访客决定一次，不会来回闪），入口卡片与开场提示，访客与会话存在 `localStorage`，文案随访客语言切换（中文 / 英文），90 秒流式超时并自动重试一次，还支持签名访客身份（`window.Basjoo.identify()`），给知道当前登录用户是谁的宿主站用。可选的开场表单（姓名 + 邮箱，`off` / `optional` / `required`）、首次发送前展示的 AI 声明行、头部的重新开始与结束聊天入口，以及一个在会话真正开始前保持禁用的访客菜单。
- **对外 Webhook。** 七个事件（`session.created`、`session.closed`、`message.created`、`message.unanswered`、`handoff.requested`、`lead.created`、`document.indexed`），与业务变更写在同一事务里入队，用 `X-Basjoo-Signature: sha256=<hmac>` 对实际发送的字节签名，失败退避重试——接收方再慢也不会卡住一次回答。
- **中英双语后台**，暖色单强调色设计系统，375 px 宽度下布局不破。

## 界面截图

### 智能体

一张表看全部智能体：绑定的知识库、更新时间、状态与操作。

![智能体列表](resource/screenshots/admin/zh-CN/agents.png)

### 知识库

来源挂在知识库上：抓取设置、带抓取与索引状态的 URL 列表、上传文件与其解析出的分块数，以及排在检索之前的定制问答索引。

![知识库详情](resource/screenshots/admin/zh-CN/knowledge-base.png)

### 调试区

左边调服务商、模型与检索参数，右边直接对话——走的是和组件完全相同的流式链路。调试区**不配模型也能用**：未配置密钥的智能体由策划好的关键词路径接答，可以先测再配服务商。

![调试区](resource/screenshots/admin/zh-CN/playground.png)

### 会话中心

每个访客会话及完整对话记录，以及不该由机器人单独完成的动作：回复（可在光标处插入已存的宏回复）、接管、交还、标记已解决、重新打开、发送邮件记录、删除该访客的数据。访客填过开场表单时，头部会带姓名与邮箱；每条模型回答都有点赞/点踩。

![会话中心](resource/screenshots/admin/zh-CN/sessions.png)

### 数据看板

八项指标都带与上一周期的对比，外加已完成会话的结果分布，以及没答上来的问题——每一行都能点回产生它的那条消息。

![数据看板](resource/screenshots/admin/zh-CN/dashboard.png)

### 智能体设置与嵌入代码

按提示词顺序分五组——AI 本身、给它的材料、人工接管、放到网站上、告诉其他系统（Webhook），含展示形态、
入口卡片、开场提示，以及要粘到自己站点的嵌入代码。

![智能体设置](resource/screenshots/admin/zh-CN/agent-settings.png)

### 嵌入式组件

![组件](resource/screenshots/widget/zh-CN/widget-window.png)

## 快速开始

### 手动 Docker Compose

```bash
git clone https://github.com/haoyiyin/basjoo.git
cd basjoo
cp .env.example .env        # 可选：所有配置都有可用默认值

docker compose --profile prod up -d     # 单个 basjoo 容器监听 :80（./ssl 里有证书时同时开 :443）
# 或者带热重载的开发环境：
docker compose --profile dev up --watch # Vite 后台 :3000，Go 服务端 :8000
```

然后打开后台注册第一个管理员：

- prod：`http://localhost/`
- dev：`http://localhost:3000/`

到 **调试区 → AI 设置** 填一个服务商密钥（或给默认智能体设 `DEEPSEEK_API_KEY`），自带的示例智能体就能对话了——或者干脆先不填密钥，整理几条关键词问答对，直接体验脚本化关键词路径。

可选基础设施通过显式 Compose profile 开启：

```bash
docker compose --profile qdrant up -d --build       # 并设置 VECTOR_BACKEND=qdrant
docker compose --profile browser up -d --build      # 并设置 CRAWLER_MODE=browser（或 auto）
docker compose --profile local-embed up -d          # 自托管 TEI embedding 容器
```

### 默认端口

| 服务 | dev | prod |
|---|---|---|
| 管理后台 | `localhost:3000` | `localhost:80`（由 `basjoo` 提供） |
| Go API / 内置单页后台 | `localhost:8000` | `localhost:80`（同一容器） |
| HTTPS（`./ssl` 有证书时） | — | `localhost:443` |
| 可选 Qdrant（`--profile qdrant`） | `127.0.0.1:6333` | `127.0.0.1:6333` |
| 可选浏览器 sidecar（`--profile browser`） | 容器网络内 `:8001` | 容器网络内 `:8001` |
| 可选本地嵌入（`--profile local-embed`） | 容器网络内 `:80` | 容器网络内 `:80` |

默认生产栈是**一个容器**（`basjoo`）。不再需要 Redis，也不会启动 Redis。

## 系统要求

默认单容器生产栈在 **1 vCPU / 512 MB–1 GB 内存** 的 VPS 上即可舒适运行：整体空闲常驻约 30–60 MB RSS，
SQLite 加内置向量存储让内存占用保持平稳。永远不需要 GPU。swap 不是必需，但预留 1–2 GB swap 会让原地
构建 Vite 单页后台的 Docker 镜像过程更从容。

可选 profile 只在启动时增加自己的内存：

- `--profile local-embed`：TEI 嵌入服务约 1–1.5 GB（纯 CPU）。
- `--profile browser`：Chromium 活跃时约 300–600 MB；超过 `BROWSER_IDLE_TIMEOUT_SECONDS`（默认 `120`）
  无请求后 sidecar 会关闭 Chromium 并回收内存。
- `--profile qdrant`：增加 Qdrant 进程及其 `qdrant-data` 卷。

| | 最低配置 | 推荐配置 |
|---|---|---|
| CPU | 1 vCPU | 2–4 vCPU |
| 内存 | 512 MB–1 GB | 2–4 GB |
| 磁盘 | 10 GB | 25 GB |
| 操作系统 | Ubuntu 22.04+ / Debian 11+ | Ubuntu 22.04+ / Debian 12+ |
| Docker | 20.10+ 且带 Compose 插件 | 最新版 |

`install-deploy.sh` 只要求 Docker Engine（带 Compose 插件）、`git` 和 `curl`——宿主机不需要安装 Python 3。
这些数字是在我们的参考机器上量的，代码里没有任何地方强制：`install-deploy.sh` 只检查发行版是不是
Ubuntu / Debian 系，compose 也没给任何服务设内存上限。可选的本地嵌入模型
（`ibm-granite/granite-embedding-97m-multilingual-r2`，约 400 MB）首次启动时下载一次并存入
`local-embed-cache` 卷；下载期间其余服务照常可用。

## 工作原理

```
浏览器 ──▶ 组件（sdk.js）/ 管理后台（内置于 Go 二进制）
             │  HTTP + SSE + WebSocket
             ▼
        basjoo（单个 Go 二进制，cmd/basjoo）
          ├── internal/web        内置 SPA + sdk.js、gzip、安全响应头、
          │                       SERVER_DOMAIN 域名守卫、TLS 与 HTTP→HTTPS 跳转
          ├── internal/api        REST + SSE + WebSocket API
          ├── internal/kb         知识库生命周期、入库、检索、问答、附件
          ├── internal/vector     SQLite float32 余弦（默认）或 Qdrant REST
          ├── internal/crawler    HTTP + Readability + HTML→Markdown（默认），
          │                       可选的无头 Chromium sidecar 客户端
          ├── internal/db         纯 Go SQLite（modernc.org/sqlite，WAL）
          ├── internal/scheduler  7 个后台维护 / 投递循环
          └── 外部 LLM / embedding API（或可选的 local-embed TEI）
```

### 知识库

`KnowledgeBase → KbDocument → KbChunk`，按工作区隔离。默认向量后端内置在 SQLite 中：float32 余弦相似度
直接在同一 SQLite 数据库里按知识库过滤并扫描。设置 `VECTOR_BACKEND=qdrant` 时，每个知识库使用一个 Qdrant
集合（`kb_<12 位十六进制>`，余弦距离），检索时带 `kb_id` payload 过滤。切块默认 512 / 64，embedding 每批不
超过 100 条；检索先取 `top_k × 2` 个候选再按分数过滤。生效的相似度阈值依次是：请求参数 → 智能体的
`similarity_threshold` → 服务默认值。

绑定是智能体与知识库之间唯一的联系：`PUT /api/v1/agents/{agent_id}/knowledge-base`。因为 `agents.kb_id`
是 `UNIQUE`，一个知识库最多被一个智能体使用；删除智能体只会清掉这个指针，知识库、文档、分块和 URL 来源都保留。

### 聊天

`POST /api/v1/chat/stream` 刻意分两段：先是短数据库阶段（解析智能体 → 来源白名单 → 会话 → 限流 →
读取历史 → 匹配定制问答 → 检索上下文），随后是**不持有数据库连接**的流式阶段。事件名只有 `sources`、
`content`、`thinking_done`、`done`、`error`。没配服务商密钥会明确返回 `400 API_KEY_MISSING`，绝不用 mock
蒙过去——除非智能体选择了脚本化关键词路径（`fallback_mode="keyword"`）：此时未配密钥的智能体用无模型调用的方式
回答命中的问题，未命中则回落到受限回复。
会话 ID 可枚举，所以公开接口要求调用方带自己的 `visitor_id`，别人的会话一律 `404 Session not found`。

机器人是否开口只由一道闸门决定：`internal/chat`（`AnswerGate`）要求 `status="active"`、
`mode="ai"`，**并且**智能体当前处于营业时间内。其余情况仍会把访客消息存库、但一句都不回，并通过
`done.no_answer_reason` 说明原因（`taken_over`、`resolved`、`closed`、`paused`、`human` 或 `after_hours`）。
`after_hours` 是唯一保持 `mode` 为 `ai` 的情况，同时把运营配置的 `away_message` 作为可见回复下发——
它**不会**写进会话记录，避免历史记录假装是人写的。没配营业时间（或配置无法解析）的智能体永远在线。

每条机器人回复都带一个 `confidence`：构造提示词时用到的最佳检索分数，什么都没检索到时为 `null`。没有命中任何
段落、或内容等于兜底话术的回答会被标记 `is_unanswered`——看板的未答队列和「加入问答」按钮读的就是这个标记。

访客可以给某一轮挂上文件。`POST /api/v1/chat/attachments` 把字节存到磁盘、元数据写进 `chat_attachments`
（每个会话最多 5 个文件、单文件 5 MB；图片只存不解析，文档会解析成文本），下一轮用 `attachment_ids`
把它们带上。解析出的文本作为带标签的**不可信**块进入提示词，位置在检索结果之下、访客原话之上，总字符数上限
10000。附件永远不是 `KbDocument`，因此不可能落入知识库。

点赞/点踩写在机器人回答所回应的那条访客消息的 `chat_messages.rating` 上，所以票数留在会话上下文中，看板统计的是
回答而不是投票。访客自己结束聊天（`POST /api/v1/chat/session:end`）会把会话置为 `status="closed"` 且
`closed_by="visitor"`，归类器把它读作「已解决」——空闲自动关闭会留 `closed_by` 为 NULL 并保留自己的归类，
两种情况下运营的 `reopen` 都照旧可用。

### 组件

`widget/src/BasjooWidget.tsx` 从 `<script src="…/sdk.js?agent_id=agt_…">` 自举（也接受 `agentId` 和
`api_base`），从自身脚本地址推断 API 基址，请求 `/api/v1/config:public` 拿标题、颜色、欢迎语与安装选项，把访客和会话
存在 `localStorage`，从 `/api/v1/chat/stream` 流式接收回复，并在首条回复落地后开始每 3 秒轮询
`/api/v1/chat/messages`（带访客 id 与 `after_id`，只要 assistant 角色）——人工接管的消息就是这样到达的。

```html
<script src="https://your-basjoo-host/sdk.js?agent_id=agt_xxxxxxxxxxxx" async></script>
```

后台下发的其实是 `/api/v1/agents/{id}/embed.js`，它把单个智能体的安装配置（展示形态、排除路径、流量百分比、
入口卡片、开场提示、`prechat_mode`、`ai_disclosure`）烤进一个专属 loader。已经知道当前访客是谁的宿主站，可以
带着服务端签发的 HMAC 调用 `window.Basjoo.identify({ email, hash })`，组件就会用这个签名身份代替随机身份。

同一份 `config:public` 决定开场表单（`off` / `optional` / `required`）与 AI 声明行，未配置时两者都不渲染。
人工按钮旁的三点菜单提供「重新开始」（只清本地会话，保留访客 id）与「结束聊天」（先调 `session:end`，再清本地会话），
会话真正开始前两项都处于禁用状态。

## 配置

配置来自环境变量或 `.env`（由 `internal/config` 读取）。下表每一项都有可用默认值；`docker-compose.yml` 只覆盖
各 profile 之间不同的那几项。

| 变量 | 默认值 | 用途 |
|---|---|---|
| `DATABASE_URL` | `sqlite:///./data/basjoo.db`（Compose 里为 `sqlite:////app/data/basjoo.db`） | 业务数据（只有 SQLite） |
| `VECTOR_BACKEND` | `sqlite` | `sqlite` 内置向量存储，或 `qdrant`（配合 `--profile qdrant`） |
| `QDRANT_URL` / `QDRANT_API_KEY` / `QDRANT_TIMEOUT` | `http://qdrant:6333` / 未设置 / `30` | 可选 Qdrant 后端连接 |
| `CRAWLER_MODE` | `light` | `light` 内置 HTTP 抓取 + readability，`browser` 仅用 sidecar，或 `auto`（有 sidecar 就用，否则回退 light） |
| `SCRAPLING_SERVICE_URL` | Compose 里 `http://browser:8001` | 浏览器 sidecar 地址；保留旧名以兼容既有配置 |
| `BROWSER_IDLE_TIMEOUT_SECONDS` / `BROWSER_MAX_CONCURRENT` | `120` / `2` | 无头 Chromium sidecar 空闲自动关闭与并发上限 |
| `SECRET_KEY` / `SECRET_KEY_FILE` | 自动生成 → `/app/data/.secret_key` | JWT 签名 |
| `ENCRYPTION_KEY` / `ENCRYPTION_KEY_FILE` | 自动生成 → `/app/data/.encryption_key` | 加密存储服务商密钥、Webhook 密钥与身份密钥（兼容 Fernet `enc:`） |
| `DEFAULT_AGENT_ID` / `AGENT_ID_FILE` | 自动生成 → `/app/data/.agent_id` | 固定默认组件智能体身份 |
| `PUBLIC_BASE_URL` | 未设置 | 拼嵌入代码与 `/config:public` 用的公网地址；不设则依次信任 `X-Forwarded-Host`、`Host` |
| `SERVER_DOMAIN` | 未设置 | 规范域名白名单；其他 Host 返回 `421 Misdirected Request`（`/health` 保持可用） |
| `ALLOWED_ORIGINS` | 代码里 `*`，dev 为 `*`，prod 为空 | CORS 白名单；空表示不允许跨域调用 |
| `CORS_ALLOW_NULL_ORIGIN` | `false` | 接受 `Origin: null` 的沙箱 iframe |
| `TRUSTED_PROXY_IPS` | 空 | 可信任 `X-Forwarded-For` / `X-Real-IP` 的对端；为空时所有限流按 socket 对端计数 |
| `SSRF_PROTECTION_ENABLED` | `false` | 拦截用户所填 URL 解析到内网/链路本地地址 |
| `LOCAL_EMBEDDING_BASE_URL` | `http://local-embed:80/v1` | `local` 知识库使用的端点 |
| `LOCAL_EMBEDDING_MODEL` | `ibm-granite/granite-embedding-97m-multilingual-r2` | 该端点上的模型 |
| `RATE_LIMIT_PER_MINUTE` / `RATE_LIMIT_BURST_SIZE` | `1000` / `200` | 进程内全局限流 |
| `LOGIN_RATE_LIMIT_MAX_ATTEMPTS` / `LOGIN_RATE_LIMIT_WINDOW_SECONDS` | `5` / `300` | 登录失败限流，按 IP 与按账号各计一份 |
| `SMTP_HOST` / `SMTP_PORT` / `SMTP_USER` / `SMTP_PASSWORD` / `SMTP_FROM` / `SMTP_USE_TLS` | 空 / `587` / … / `true` | 会话记录邮件；主机为空时该路由返回 `503`，不是发送失败 |
| `REQUIRE_SECRET_KEY` | `false` | 拒绝用自动生成或不安全的密钥启动 |
| `HTTP_PORT` / `HTTPS_PORT` / `CONTAINER_HTTPS_PORT` | `80` / `443` / `8443` | Compose 发布的宿主机 HTTP/HTTPS 端口与容器内 HTTPS 端口 |
| `PUBLIC_HTTPS_PORT` | `${HTTPS_PORT:-443}` | 拼进 HTTP→HTTPS 跳转地址的外部 HTTPS 端口 |
| `LOG_LEVEL` | `INFO` | 日志级别 |
| `DEBIAN_MIRROR` | `http://deb.debian.org` | 可选浏览器 sidecar 镜像构建时的 apt 源；代理会破坏默认源时改它 |

不再需要 Redis：限流、任务锁与管理端 WebSocket 中枢都在进程内完成。旧的 `REDIS_URL` / 缓存变量只为让旧
`.env` 正常加载而保留；栈里没有 Redis 容器也没有 Redis 卷。

`SSRF_PROTECTION_ENABLED` 默认关闭：fake-ip / 分离解析的 DNS（sing-box、clash）会把普通公网站点解析进私有
网段，开着会拒绝所有真实抓取。协议、内嵌凭据、空主机名、`localhost`、直接 IP 字面量这几种检查始终在
`internal/crawler/url_safety.go` 里生效；可选浏览器 sidecar 遵循同一个开关。

`DEFAULT_AGENT_ID` 只固定 id，不会重建被删掉的智能体记录。要么恢复数据卷，要么用
`CREATE_DEFAULT_AGENT_ON_BOOTSTRAP=true` 启动一次。

## 开发

```bash
# Go 服务端（单个二进制）
go run ./cmd/basjoo serve                                 # :8000，/health

# 管理后台（Vite 开发服务器）
cd frontend-nextjs && npm install && npm run dev          # :3000，/api 代理到 :8000

# 组件
cd widget && npm install && npm run dev                   # 打包 + 示例宿主页
```

用内置组件与单页后台构建完整单二进制：

```bash
./scripts/build-release.sh      # 打包组件 + 单页后台，同步资源，产出 ./basjoo
```

提交前必跑：

```bash
go vet ./...
go test -race -count=1 ./...
cd frontend-nextjs && npm run build && npm run typecheck && npm run test   # vitest
cd widget && npm run build && npm run test
npm run sync-widget        # 重新打包组件并复制到 internal/web/static/sdk.js
npm run test:e2e           # 针对 dev profile 的 Playwright smoke
```

CLI 子命令：

```bash
basjoo serve           # 默认：启动 HTTP/HTTPS 服务
basjoo migrate         # 应用 SQLite schema 与迁移
basjoo bootstrap-env   # 准备项目 .env
basjoo healthcheck     # 探测运行中服务的 /health
basjoo version         # 打印构建版本
```

`npm run sync-widget` 不能省：`widget/dist/basjoo-widget.min.js` 与 `internal/web/static/sdk.js` 必须逐字节一致，
`sdk.js` 永远不要手改。

## API 概览

后台使用 `/api/admin`（登录、注册、账号、用户）与 `/api/v1`。最常用的路由：

- `GET /health`、`GET /api/v1/config:public`、`GET /api/v1/agents/{id}/embed.js`
- `GET|POST /api/v1/agents`、`POST /api/v1/agents/{id}:pause|:resume`、`DELETE /api/v1/agents/{id}`
- `GET|PUT /api/v1/agent`、`GET /api/v1/agent:kb-status`
- `GET|POST /api/v1/knowledge-bases`、`GET|PATCH|DELETE /api/v1/knowledge-bases/{kb_id}`、
  `POST /api/v1/knowledge-bases/{kb_id}/reset`
- `PUT /api/v1/agents/{agent_id}/knowledge-base` —— 绑定知识库的唯一入口
- `POST /api/v1/knowledge-bases/{kb_id}/urls:create|:refetch|:discover|:crawl_site|:cancel`、
  `…/files:upload`、`…/index:rebuild`
- `GET /api/v1/knowledge-bases/{kb_id}/sources:summary`、`…/index:status`
- `GET|POST /api/v1/knowledge-bases/{kb_id}/qa-items`、`PUT|DELETE …/qa-items/{qa_id}`、
  `POST …/qa-items:match`、`POST …/qa-items:import`
- `GET|POST|PUT|DELETE /api/v1/agents/{agent_id}/procedures`、`PUT /api/v1/agents/{agent_id}/fixed-facts`
- `POST /api/v1/chat/stream`、`GET /api/v1/chat/messages`、`POST /api/v1/chat/escalate|release|feedback`、
  `POST /api/v1/chat/session:end`
- `POST /api/v1/chat/attachments`（multipart，一次一个文件）、`GET /api/v1/chat/attachments/{id}`
- `GET|POST /api/v1/admin/macros`、`PATCH|DELETE /api/v1/admin/macros/{id}`
- `POST /api/v1/leads`、`GET /api/v1/admin/leads`、`PATCH|GET /api/v1/admin/leads/{id}`
- `GET /api/v1/admin/analytics`、`GET /api/v1/admin/stats/overview`、`GET /api/v1/admin/stats/export.csv`
- `GET /api/v1/admin/sessions`、`POST /api/v1/admin/sessions/send`
- `POST /api/v1/admin/sessions/{id}/takeover|release|reply|resolve|reopen|email-transcript`
- `GET /api/v1/admin/sessions/unanswered`、`POST …/unanswered/{message_id}:dismiss`、
  `POST /api/v1/admin/sessions/{id}/revise-answer`、`POST /api/v1/admin/qa/from-message/{message_id}`
- `DELETE /api/v1/admin/visitors/{visitor_id}` —— 删除某个访客的会话、消息、线索与反馈
- `GET /api/v1/ws/admin` —— 需认证的管理端 WebSocket 更新通道

智能体维度的 `/api/v1/urls:*`、`/api/v1/files:*`、`/api/v1/index:*` 仍然能用，但都是保留一版的别名：它们
通过 `agents.kb_id` 反查知识库，未绑定时返回 `409`。新接入请直接用知识库维度的路径。服务端同时提供 `/docs`
与一份最小 `/openapi.json`。

## 部署说明

- Ubuntu/Debian 上走 `install-deploy.sh`，它内部调用 `deploy.sh`。`docker-compose.yml` 是唯一的 Compose
  入口，分 `prod`（默认）、`dev`、`test`、`qdrant`、`browser`、`local-embed` profile，并固定了项目名
  （`name: basjoo`），所以第二个 checkout 不会造出第二套空数据卷。
- `prod` profile 是单个容器（`basjoo`），监听 `${HTTP_PORT:-80}` 与 `${HTTPS_PORT:-443}`（容器内端口为
  `8000` 与 `8443`）。当 `./ssl` 下存在可读的 `fullchain.pem`（或 `cert.pem`）和 `key.pem`（或
  `privkey.pem`）时，Go 服务端启用 TLS 并把 HTTP 跳转到 HTTPS（跳转地址使用 `PUBLIC_HTTPS_PORT`），同时
  `/health` 保持可直接探测。没有证书时只跑 HTTP。
- Go 服务端内置 gzip 压缩（对 SSE 与 WebSocket 升级自动绕过）以及安全响应头（`X-Content-Type-Options`、
  `X-Frame-Options`、`Referrer-Policy`，TLS 下加 HSTS）。`SERVER_DOMAIN` 用于强制规范域名白名单。
- 持久化卷：`backend-data` → `/app/data`（SQLite 数据库、`.secret_key`、`.encryption_key`、`.agent_id`、
  上传的知识库文件、聊天附件）、`qdrant-data`（可选 Qdrant）、`local-embed-cache`（可选本地嵌入模型）。
  `docker compose down -v` 会把它们都删掉。升级与迁移时务必保留 `backend-data`。
- 只要 `backend-data` 还在，旧嵌入代码就继续有效：智能体 id 落在 `/app/data/.agent_id`，迁移机器时用
  `DEFAULT_AGENT_ID` 固定已知 id。搬之前至少备份 `/app/data/basjoo.db` 和 `/app/data/.agent_id`。
- 后台访问地址与访客访问地址不同时，设 `PUBLIC_BASE_URL`；否则嵌入代码会回落到请求自身的 `Host`。
- 新增第二个管理员要走超管 token（`POST /api/admin/users`）；自助注册只对第一个管理员开放，后台目前没有
  用户管理界面。
- 浏览器 sidecar 是一个独立的 Go 进程（`cmd/basjoo-browser`，基于 `chromedp`）：首次渲染请求时才懒启动
  Chromium，超过 `BROWSER_IDLE_TIMEOUT_SECONDS` 无请求后自动关闭，因此闲置时只占 Go 进程本身的内存。默认的
  light 抓取路径完全不需要 Chromium。

## 已知限制

- 单机设计：SQLite、单个 Go 服务端进程、进程内调度器与限流。默认向量存储也在 SQLite 中；Qdrant 是可选项。
- 一个知识库只能绑一个智能体（`agents.kb_id` 唯一），知识库不在智能体之间共享。
- 角色（`super_admin`、`admin`、`support`）由 API 强制，后台暴露的是账号设置与智能体成员，不是完整的
  管理员增删改查。
- 文档解析支持 `txt`、`md`、`html`、`pdf`、`docx`、`xlsx`；扫描版 PDF 没有 OCR。
- 工作区配额限制的是智能体数量、定制问答条数、文本总量；URL 与文件计数报的 500 上限服务端并不强制，消息量只按访客每分钟限流，没有每日总额。
- Webhook 是尽力而为：入队并退避重试，但长期失败的接收方只会出现在服务端日志里，后台没有告警。
- 会话记录邮件需要配好 SMTP；没配时该路由返回 `503`，按钮会把原因显示出来。
- `Agent.last_error_code` / `last_error_message` / `last_error_at` 三个字段目前没有任何写入方，后台也没有
  消费方；服务商失败只会体现为兜底回复和服务端日志，不会在控制台弹告警。
- 可选的浏览器 sidecar 与 Qdrant profile 是额外容器，不属于默认单容器部署。

## 仓库结构

| 路径 | 内容 |
|---|---|
| `cmd/basjoo/` | 单二进制入口、CLI 子命令、端到端集成测试（`app_test.go`）与跨端契约测试（`contracts_test.go`） |
| `cmd/basjoo-browser/` | 可选无头 Chromium sidecar（`chromedp`，空闲自动关闭） |
| `internal/config/` | 环境变量与 `.env` 初始化配置 |
| `internal/crypto/` | 兼容 Fernet 的 `enc:` 加密、bcrypt、JWT HS256、HMAC-SHA256 |
| `internal/i18n/` | 中英双语（`zh-CN` / `en-US`）消息目录与语言解析 |
| `internal/models/` | 常量、实体结构体、JSON DTO、归一化辅助 |
| `internal/db/` | 纯 Go SQLite 驱动（`modernc.org/sqlite`）、schema、幂等迁移、初始化 |
| `internal/vector/` | SQLite 内置向量存储与可选 Qdrant REST 客户端 |
| `internal/docparse/` | `txt`/`md`/`html`/`pdf`/`docx`/`xlsx` 解析、按 rune 切块、OpenAI 兼容 embedding 客户端 |
| `internal/llm/` | 13 家 LLM 服务商、SSE 流式、重试与错误分类 |
| `internal/crawler/` | 防 SSRF 的轻量 HTTP + Readability + HTML→Markdown 抓取、浏览器 sidecar 客户端、`TaskLock` |
| `internal/middleware/` | 恢复、CORS、i18n、进程内限流、请求体大小限制、请求日志 |
| `internal/ws/` | 进程内管理端 WebSocket 中枢 |
| `internal/chat/` | 营业时间、会话状态机、垃圾信息防护、回答质量、访客身份、流程、关键词回落 |
| `internal/ops/` | 留资、会话记录邮件（SMTP）、签名 Webhook、结果归类、数据看板/CSV |
| `internal/kb/` | 知识库生命周期、文档处理、检索、问答、URL 入库/整站抓取、附件、示例数据初始化 |
| `internal/api/` | 完整 HTTP/SSE/WebSocket REST API（`/api/admin/*`、`/api/v1/*`、`/health`、`/sdk.js`、`/basjoo-logo.png`、`/widget-demo`） |
| `internal/scheduler/` | 7 个后台维护与投递循环 |
| `internal/web/` | `go:embed` 静态资源/单页后台处理、gzip、安全响应头、`SERVER_DOMAIN` 域名守卫、TLS 与 HTTPS 跳转 |
| `frontend-nextjs/` | Vite + React 18 单页后台（`src/views`、`src/components`、`src/index.css` 设计令牌） |
| `widget/` | 可嵌入 TypeScript 聊天组件（`npm run sync-widget` 把 `widget/dist/basjoo-widget.min.js` 复制到 `internal/web/static/sdk.js`） |
| `scripts/` | `sync-widget.sh`、`build-release.sh`、`prod_stability_check.sh` |
| `tests/e2e/` | Playwright 用例（smoke、prod-like、组件跨域）与跨域测试宿主配置 |
| `resource/screenshots/` | 这两份 README 用到的图片 |

`AGENTS.md` 详细记录了架构契约（知识库作用域、SSE watchdog、设计令牌），改动这些区域的代码前先读它。

## 许可证

[MIT](LICENSE)。

## 致谢

- **[Qdrant](https://qdrant.tech/)** —— 可选的向量检索后端，支撑每个知识库独立集合。
- **[modernc.org/sqlite](https://modernc.org/sqlite)** —— 纯 Go SQLite 驱动，内置数据库与向量存储的基础。
- **[chromedp](https://github.com/chromedp/chromedp)** —— 可选无头 Chromium sidecar 驱动。
- **[go-readability](https://codeberg.org/readeck/go-readability)** 与
  **[html-to-markdown](https://github.com/JohannesKaufmann/html-to-markdown)** —— 内置抓取器的轻量提取与
  Markdown 转换。
- **[Text Embeddings Inference](https://github.com/huggingface/text-embeddings-inference)** —— 可选的 CPU
  embedding 服务。
- **[Go](https://go.dev/)**、**[Vite](https://vite.dev/)** 与 **[React](https://react.dev/)** —— 服务端与
  后台工具链。

## Star 趋势

[![Star History Chart](https://api.star-history.com/svg?repos=haoyiyin/basjoo&type=Date)](https://star-history.com/#haoyiyin/basjoo&Date)
