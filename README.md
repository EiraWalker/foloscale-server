<div align="center">

# Miniflux for FoloScale

**A self-hosted feed server with a Folo-compatible reading interface.**

Miniflux's native RSS/Atom reader, PostgreSQL storage, and scheduling engine — extended with an independent Folo compatibility layer and an optional Web interface.

[Quick start](#quick-start) · [Configuration](#configuration) · [Client repository](https://github.com/EiraWalker/folo-client) · [Container builds](https://github.com/EiraWalker/foloscale-server/actions/workflows/foloscale-server.yml)

![Go](https://img.shields.io/badge/Go-1.27-00ADD8) ![PostgreSQL](https://img.shields.io/badge/PostgreSQL-17-4169E1) ![Container](https://img.shields.io/badge/container-amd64%20%7C%20arm64-2496ED) ![License](https://img.shields.io/badge/license-Apache--2.0-64748b)

</div>

---

## Why FoloScale?

Keep subscription data and feed fetching on infrastructure you control while using a compatible Folo reader. The project extends Miniflux rather than introducing a second RSS fetching engine.

- **One reader and one database.** The compatibility layer reuses native Miniflux feeds, entries, categories, polling, and persisted reading state.
- **A compatible client API.** Local credentials, session handling, feed management, timeline browsing, read and saved state, and OPML transfer.
- **RSSHub integration.** Configurable RSSHub instances, scoped access and route discovery; feed fetching remains inside the native reader path.
- **Self-contained deployment.** A multi-platform container build includes the locked FoloScale Web bundle; Docker Compose supplies PostgreSQL.
- **Controlled network access.** Explicit trusted feed/RSSHub bases restrict private-network exceptions instead of enabling arbitrary private feed requests.

This is a compatibility project, not a full reimplementation of the official Folo cloud. Check each feature against the server and client versions you deploy.

## Architecture

```mermaid
flowchart TD
    A[FoloScale Web / desktop] --> B[Folo API and Web host]
    C[Miniflux native clients] --> D[Miniflux HTTP API]
    B --> E[Shared Miniflux storage and reader]
    D --> E
    E --> F[(PostgreSQL)]
    E --> G[RSS / Atom sources]
    E --> H[Configured RSSHub instance]
```

Folo routes live under [internal/folo](internal/folo). The existing Miniflux API and reader remain separate interface layers over the same storage. Folo-specific session and RSSHub metadata extend the database; ordinary subscription and entry data remains in the native tables.

## Quick start

Requirements: Docker Engine with Compose v2, a supported Linux host/container platform, and access to the published image.

```bash
git clone --branch main https://github.com/EiraWalker/foloscale-server.git
cd foloscale-server/deploy
cp .env.example .env
```

Edit `.env` before starting. Set a strong URL-safe `FOLOSCALE_DB_PASSWORD` and a separate `MINIFLUX_ADMIN_PASSWORD`. Change the administrator username if desired. Keep this file private.

```bash
docker compose pull
docker compose up -d --wait
docker compose ps
curl -fsS http://127.0.0.1:3210/readyz
curl -fsS http://127.0.0.1:3210/folo/healthz
```

Open [http://127.0.0.1:3210](http://127.0.0.1:3210) on the deployment host and sign in with the configured account. The app binds to loopback by default.

> [!IMPORTANT]
> For network access, use a reverse proxy with TLS and set the host, origin, and secure-cookie configuration to match the real address. The Compose example does not expose the database or automatically configure public HTTPS.

## Configuration

| Variable | Purpose |
| --- | --- |
| `FOLOSCALE_IMAGE` | Server container reference; defaults to `ghcr.io/eirawalker/miniflux-folo:main`. Use a reviewed digest for reproducible deployments. |
| `FOLOSCALE_PORT` | Local host port, default `3210`. |
| `MINIFLUX_BASE_URL` | Canonical server origin. |
| `FOLO_WEB_HOSTS`, `FOLO_API_HOSTS` | Allowed host names (and ports when appropriate) for Folo Web and API routing. |
| `FOLO_WEB_ORIGINS`, `FOLO_SECURE_COOKIE` | Allowed Web origins and HTTPS cookie behavior. |
| `FOLO_RSSHUB_BASE_URL`, `FOLO_RSSHUB_ACCESS_KEY` | Optional RSSHub endpoint and access key. |
| `FOLO_TRUSTED_RSSHUB_BASES`, `FOLO_TRUSTED_FEED_BASES` | Explicit exceptions for trusted private-network feed origins. |
| `FOLO_SUBSCRIPTION_LIMIT` | Per-user subscription limit (default 500). |

See [deploy/.env.example](deploy/.env.example), [deploy/compose.yaml](deploy/compose.yaml), and the [Miniflux configuration guide](docs/configuration.md) for the actual service defaults. Keep private-network fetch allowances narrow.

For updates, back up PostgreSQL, preserve the existing Compose project and volume, review migration/release changes, and then pull the chosen image and recreate the app. Do **not** run `docker compose down -v` unless you intend to remove the database volume.

## Development

The backend uses Go (version declared in [go.mod](go.mod)) and PostgreSQL.

```bash
go test ./...
go vet ./...
go build -o miniflux-folo .
```

For database-backed integration and container/browser verification, follow the service fixtures and exact steps in the [FoloScale server workflow](.github/workflows/foloscale-server.yml). The client revision used in container builds is pinned in [deploy/client.lock](deploy/client.lock).

| Code | Responsibility |
| --- | --- |
| [internal/folo](internal/folo) | Compatibility API, Web routing, feed and entry adapters, and OPML |
| [internal/rsshub](internal/rsshub) | RSSHub request scope and access rules |
| [internal/reader](internal/reader) | Native feed fetching and processing |
| [internal/storage](internal/storage) | Database models, queries and migrations |
| [deploy](deploy) | Compose example and image validation/release tooling |

## Release process

The server workflow builds images for Linux amd64 and arm64, runs Go tests and container checks, then publishes the tested OCI image to GHCR. It also checks an anonymously pulled image using the public Compose deployment path. Consult the workflow run for the exact commit, client lock, and published image digest.

## Credits and license

This project extends [Miniflux](https://github.com/miniflux/v2), whose code is licensed under [Apache-2.0](LICENSE). The separately built Folo-derived Web client has its own [license and source repository](https://github.com/EiraWalker/folo-client); the server license does not replace the client license.

[Upstream Miniflux](https://miniflux.app/) · [FoloScale client](https://github.com/EiraWalker/folo-client) · [Security policy](SECURITY.md)
