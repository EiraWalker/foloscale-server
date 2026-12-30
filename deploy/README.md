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
