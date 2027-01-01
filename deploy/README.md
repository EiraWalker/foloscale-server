# FoloScale 服务端部署

镜像 `ghcr.io/eirawalker/miniflux-folo` 是带 Folo API、Folo Web 和 RSSHub 的 Miniflux 派生版。镜像包含 [Apache-2.0 服务端许可证](../LICENSE) 及 Web 目录内的 AGPL 客户端许可证与对应源码链接。Compose 适用于 Linux amd64 和 arm64。

## 启动

需要 Docker Engine 和 Docker Compose v2。从空目录运行下面的命令。使用 HTTPS 的下载地址只包含公开部署文件。

```sh
mkdir foloscale && cd foloscale
curl -fLO https://raw.githubusercontent.com/EiraWalker/foloscale-server/main/deploy/compose.yaml
curl -fLO https://raw.githubusercontent.com/EiraWalker/foloscale-server/main/deploy/.env.example
umask 077
cp .env.example .env
```

编辑 `.env`，填写互不相同的 `FOLOSCALE_DB_PASSWORD` 和 `MINIFLUX_ADMIN_PASSWORD`。数据库密码应对 URL 安全，可用 `openssl rand -hex 24` 生成。创建管理员后可将 `MINIFLUX_CREATE_ADMIN` 改为 `0`。请将 `.env` 存在本机，限制读取权限。

```sh
docker compose pull
docker compose up -d --wait
curl -fsS http://localhost:3210/folo/healthz
```

Folo Web 在 `http://localhost:3210/`。要独立提供原生界面，请用不同主机名代理到同一回环端口，仅将 Folo 主机名加入 `FOLO_WEB_HOSTS` 和 `FOLO_API_HOSTS`，并把 `MINIFLUX_BASE_URL` 设为原生主机完整地址。使用 Miniflux 的本地账户登录 Folo。Windows 客户端的自建 API/Web 地址也填该 Folo origin。端口默认为回环监听，PostgreSQL 没有宿主机端口。默认每账号订阅上限为 500。RSSHub 实例可在 Folo 界面按账号设置，或使用 `FOLO_RSSHUB_BASE_URL` 与 `FOLO_RSSHUB_ACCESS_KEY` 指定服务端默认实例。确有需要访问内部服务时，按目标填写精确受信 base URL。普通 feed 与 RSSHub 分别使用 `FOLO_TRUSTED_FEED_BASES` 和 `FOLO_TRUSTED_RSSHUB_BASES`。

## HTTPS 反代

在主机上运行反向代理，保留原请求 Host 和转发协议。例如 Caddy：

```caddyfile
reader.example.net {
    reverse_proxy 127.0.0.1:3210
}
```

对应的 `.env` 取值如下：

```dotenv
MINIFLUX_BASE_URL=https://reader.example.net
FOLO_WEB_HOSTS=reader.example.net
FOLO_API_HOSTS=reader.example.net
FOLO_SECURE_COOKIE=1
```

Web 和 API 使用不同 origin 时，将允许的浏览器 origin 加入 `FOLO_WEB_ORIGINS`。部署示例中的域名应替换为你自己控制的域名。

## 升级和备份

`main` 是通过 CI 的滚动标签，`sha-<完整提交>` 是发布时固定的提交标签。正式发布另有 `vX.Y.Z` 标签，对应仓库的 `foloscale-vX.Y.Z` Git 标签。`latest` 由验收通过的稳定版本更新。对生产环境可将 `FOLOSCALE_IMAGE` 设为发布记录的 `ghcr.io/eirawalker/miniflux-folo@sha256:…`，并保留升级前的镜像引用和数据库备份。

```sh
umask 077
docker compose exec -T db pg_dump -U miniflux -Fc miniflux > "miniflux-$(date +%F).dump"
docker compose pull
docker compose up -d --wait
```

恢复前先停止应用，在单独的新数据库或新 Compose 项目用 `pg_restore` 验证备份，再切换生产流量。随备份安全保存 `.env`。日常升级和重启保留 PostgreSQL 持久卷。

### FoloScale P0/P1 升级

服务端启动时以 `RUN_MIGRATIONS=1` 应用兼容层迁移。RSSHub v4 以用户与逻辑路由标识新订阅。v3 中按实例分别保存的重复订阅保留，使用 URL 查找时选择最早的 feed，其余订阅仍可按原 feed ID 管理。旧的具体实例绑定与旧的服务端实例绑定都保留为显式覆盖。迁移保留原有账号、订阅、条目及收藏。部署多副本时，请先停止旧版本的写入和刷新，再迁移并启动新版本，确保所有副本按相同语义解析绑定。

在 Discover 顶部输入网页地址，结果卡片会显示原生 feed 和已配置实例声明匹配的 Radar 路线。各实例使用自己的 `/api/namespace`，缓存通常每 15 分钟刷新。服务端管理的实例无法提供元数据时，可由管理员挂载 namespace JSON 并设置 `FOLO_RSSHUB_ROUTES_FILE`。Radar 只使用声明式元数据；缺少必填参数的路线不自动生成。点击预览时实际抓取 feed，并显示成功响应的实例。

新订阅默认继承当前主实例。用户可在订阅表单覆盖首选实例，也可恢复继承。抓取依次尝试显式首选、全局主实例和按账户保存顺序排列的备用实例，重复实例只尝试一次。有效空 feed 也会停止尝试。回退成功后仍保留原绑定，下次从首选开始。RSSHub 抓取不跨实例复用 ETag 或 Last-Modified。普通 RSS/Atom 继续使用 Miniflux 的原有条件请求。

更改实例地址时需要重新输入对应密钥。服务端不会返回已保存的密钥。若配置持久化的 `FOLO_RSSHUB_ENCRYPTION_KEY`（标准 Base64 编码的 32 字节），通过客户端新建或重新保存的实例密钥将在 PostgreSQL 内加密。已有密钥可逐个保存以完成转换。重启和多副本须继续使用同一密钥。OPML 保存分类、视图、隐私和时间线隐藏属性，导入的 RSSHub 订阅继承全局主实例。

FoloScale Web 和 Electron 接受 Miniflux 用户名及密码，也可将 Miniflux API key 一次性交换成 FoloScale 会话。Miniflux API key 和 RSSHub access key 分别在对应的服务上使用。七天内使用会话的客户端可续期，退出将撤销会话。

先将服务端候选提交推到开发分支，再构建对应的 Web 和 Windows 客户端。默认检查保留 Go 单元与基础集成测试、客户端类型检查和单元测试、Windows 安装与启动、以及 Docker Compose 健康和重启检查。需要排查时可手动运行客户端工作流并勾选 `full_diagnostics`。服务端可在隔离环境中向 `deploy/test-container.sh` 提供第二个参数，使用已准备好 Chromium、CLI 和测试数据库的客户端工作区运行完整 Web 诊断。

分发时记录服务端源码、配套客户端源码和产物 SHA-256。服务端 `main` 发布流程使用 `deploy/client.lock` 中锁定的源码构建内置 Web 和 OCI 镜像。Windows 的本地登录、订阅和实际播放由使用者手动验收。

## OPML import and feed routing

Folo Web and Windows use the same import job API. Uploads on a compatible
server queue a job and return HTTP 202. The client polls the job endpoint and
opens the latest job from **Discover → Import OPML → View recent import**.
Closing a tab or disconnecting does not cancel the job. Failed and canceled
items are separate from existing or imported subscriptions. Retry creates a
new job from retryable failures so completed progress on the original job
stays stable. Cancel stops new writes for that job and leaves imported feeds
in place. Completed job history expires after 30 days on the next import
for that account.

The authenticated endpoints are under /subscriptions/import/jobs, optionally
with the configured /folo API prefix:

- GET collection returns the latest job or null. A 404 means the server
  predates async import support.
- POST collection accepts multipart file, items (JSON array of selected URLs,
  optional) and requestId (12–100 ASCII letters, digits, underscores or
  hyphens). Response data.jobId is stable across retries with the same
  account and requestId. An account can have one active job at a time.
- GET /{job} returns authoritative processed, total, state counts and
  redacted failure records. Only the job owner can read it.
- POST /{job}/cancel cancels uncompleted items. POST /{job}/retry takes
  JSON requestId and queues only retryable failures from a finished job.
- The legacy synchronous POST /subscriptions/import still returns the
  successfulItems, conflictItems and parsedErrorItems result. It uses the
  same durable queue. Prefer async clients behind a reverse proxy.

Providers are tried in the existing account order, with any explicit
subscription override first. HTTPS URLs on the exact public rsshub.app
origin are normalized to the same logical identity as rsshub:// URLs. With
a configured provider they use that provider's base and key. Public fallback
for logical subscriptions is opt-in. A direct public URL with no private
provider still works as a public source. A normal RSS URL keeps its identity
and never becomes an RSSHub route. Auth and route errors can move to a
different configured RSSHub, but never replay secrets against a different
destination. Malformed or blocked destinations (including forbidden
redirects) do not trigger a retry.

| Environment | Default | Purpose |
| --- | --- | --- |
| FOLO_IMPORT_WORKERS | 4 | Global simultaneous import item leases, up to 16 |
| FOLO_FETCH_HOST_LIMIT | 2 | Import leases and per-process HTTP attempts per hostname, up to 16 |
| FOLO_FETCH_ATTEMPT_SECONDS | 5 | Deadline per attempt, 1–30 seconds |
| FOLO_FETCH_TOTAL_SECONDS | 20 | Total fetch deadline per feed, 1–60 seconds |
| FOLO_FETCH_MAX_ATTEMPTS | 4 | Maximum attempts per feed, 1–8 |
| FOLO_FETCH_PROXY_FALLBACK | 0 | Set to 1 to permit additional attempts using the existing application proxy or rotation configuration |
| FOLO_FETCH_DIRECT_FALLBACK | 0 | Set to 1 only if direct egress is authorized. It never bypasses a per-feed proxy |
| FOLO_RSSHUB_PUBLIC_FALLBACK | 0 | Set to 1 to allow the official public RSSHub as a final configured provider |

If operator policy permits proxy fallback, pass HTTP_PROXY/HTTPS_PROXY or
the Miniflux application proxy settings to the application container
through a local Compose override. Preserve NO_PROXY where applicable.
The retry planner does not add any proxy. Private trusted RSSHub/feed base
exceptions use direct routing only. Proxy requests validate and pin the
public destination while maintaining the original TLS hostname. Plain HTTP
fallback through a proxy rejects requests with authentication or query
parameters. Do not widen the private base allowlists to work around a
routing error. Operational logs record the route kind, attempt, time,
status and reason without feed URLs or credentials.

PostgreSQL migration 5 adds the import job tables. Job leases expire after
75 seconds. A replacement process can resume a lost attempt at lease
expiry. Subscription and result writes that succeed together are committed
in one transaction, so lost responses are safe to retry. Keep the existing
PostgreSQL volume and RSSHub credential encryption settings during an
upgrade. Build the server image with the matching client revision in
deploy/client.lock, verify a backup, then use the normal pinned image
upgrade with RUN_MIGRATIONS=1 and recreate only the app service. The
branches and local fixture builds do not deploy anything.

The server release workflow builds from main or a `foloscale-v*` release
tag on main. For an approved deployment, set FOLOSCALE_IMAGE to the
published digest in the existing environment and run:

    docker compose pull app
    docker compose up -d --no-deps --wait app

For a release of the matching Windows client, set FOLOSCALE_MINIFLUX_SHA
in the client workflow to the released server commit so the embedded Web
and Windows acceptance jobs test the same server revision.

To validate in a disposable database, run the existing Folo integration
suite plus the new job and proxy tests:

    FOLOSCALE_TEST_DATABASE_URL=<isolated-postgres-dsn> go test -race ./internal/folo ./internal/storage ./internal/reader/fetcher ./internal/rsshub

The browser/performance harness in deploy/test-opml.py accepts binaries built
from the old and new revisions and the matched embedded Web build. It creates
separate databases in a disposable PostgreSQL cluster, uses only loopback
fixtures and runs the same 44 feeds against each binary. Run it with
--web and --evidence to capture partial progress and the final status after
reopening the import page. For a custom test cluster provide OPML_FIXTURE_PSQL
as a psql executable path. Do not point the harness at a live database.

On the final local run the synchronous request took 20.747 s. The async endpoint
returned in 0.079 s and all work finished after 6.330 s. Both processed
44 feeds (36 successful, 8 deliberately failed). These timings measure the
local fixture, not a public RSSHub operator's network or reliability.
