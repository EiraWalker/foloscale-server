# FoloScale 服务端部署

镜像 `ghcr.io/eirawalker/miniflux-folo` 是带 Folo API、Folo Web 和 RSSHub 的 Miniflux 派生版。镜像包含 [Apache-2.0 服务端许可证](../LICENSE) 及 Web 目录内的 AGPL 客户端许可证与对应源码链接。Compose 适用于 Linux amd64 和 arm64。

## 启动

需要 Docker Engine 和 Docker Compose v2。从空目录运行下面的命令。使用 HTTPS 的下载地址只包含公开部署文件。

```sh
mkdir foloscale && cd foloscale
curl -fLO https://raw.githubusercontent.com/EiraWalker/miniflux-folo/main/deploy/compose.yaml
curl -fLO https://raw.githubusercontent.com/EiraWalker/miniflux-folo/main/deploy/.env.example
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

服务端启动时以 `RUN_MIGRATIONS=1` 应用兼容层迁移。迁移增加同步日志和设置表，并将 RSSHub 逻辑地址的唯一性限定在所属实例。原有账号、订阅、条目及收藏的主键保持原值。部署多副本时，请先运行一个迁移实例，再更新其余副本。

RSSHub 目录默认来自所选实例的 `/api/namespace`，每 15 分钟刷新。旧实例可以由管理员挂载 RSSHub 生成的完整 namespace JSON 并设置 `FOLO_RSSHUB_ROUTES_FILE`。Radar 只使用声明式元数据。若路线需要站点未提供的参数，请在目录中填写。网站没有原生 feed 或相应 RSSHub 路线时，Discover 会显示错误。

更改默认 RSSHub 只影响后续订阅。修改单个 RSSHub 实例的地址会更新绑定到该实例的请求地址。更换地址时需要重新输入对应密钥。服务端不返回已保存的密钥。若配置持久化的 `FOLO_RSSHUB_ENCRYPTION_KEY`（标准 Base64 编码的 32 字节），通过客户端新建或重新保存的实例密钥将在 PostgreSQL 内加密。已有密钥可逐个保存以完成转换。重启和多副本须继续使用同一密钥。OPML 保存分类、视图、隐私和时间线隐藏属性。导入时，RSSHub 地址由当前选定的实例解析。

FoloScale Web 和 Electron 接受 Miniflux 用户名及密码，也可将 Miniflux API key 一次性交换成 FoloScale 会话。Miniflux API key 和 RSSHub access key 分别在对应的服务上使用。七天内使用会话的客户端可续期，退出将撤销会话。

先将服务端候选提交推到开发分支，再构建对应的 Web 和 Windows 客户端。默认检查保留 Go 单元与基础集成测试、客户端类型检查和单元测试、Windows 安装与启动、以及 Docker Compose 健康和重启检查。需要排查时可手动运行客户端工作流并勾选 `full_diagnostics`。服务端可在隔离环境中向 `deploy/test-container.sh` 提供第二个参数，使用已准备好 Chromium、CLI 和测试数据库的客户端工作区运行完整 Web 诊断。

分发时记录服务端源码、配套客户端源码和产物 SHA-256。服务端 `main` 发布流程使用 `deploy/client.lock` 中锁定的源码构建内置 Web 和 OCI 镜像。Windows 的本地登录、订阅和实际播放由使用者手动验收。
