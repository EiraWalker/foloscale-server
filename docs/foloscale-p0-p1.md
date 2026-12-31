# FoloScale P0 and P1 acceptance

Server base `66daf4a3` (`main`). Client base `c32cbc205` (`foloscale-dev`, the deployed lock). Both contain their respective `dev` tip. The existing server container workflow and the client Web and Windows workflow passed on these baselines.

| Scope | Renderer and API entry point | Server baseline | Acceptance evidence required |
| --- | --- | --- | --- |
| P0 identity | Connect, password form, account store, `better-auth/get-session` | Partial. A local session exists. Capability response is empty. | Normal username, reload, expiry, logout, second origin, wrong credentials, and official mode. |
| P0 discovery | Unified Discover, FeedForm, `discover`, `discover/rsshub`, `feeds`, `subscriptions` | Partial. Native discovery and subscription exist. Catalog is a small sample. Preview is empty. | Bilibili homepage, X homepage matching, RSS/Atom and HTML autodiscovery, live fixture preview, view and category, duplicate and timeout, 31 RSSHub feeds. |
| P1 media | Timeline cards, entry content and player, `entries`, `entries/readability` | Stub media. Native crawler and enclosure storage available. Player availability is external. | Six views, Bilibili cover, audio enclosure and progress, safe video fallback, readable article, proxied images and invalid-source rejection. [Issue #2](https://github.com/EiraWalker/miniflux-folo/issues/2) |
| P1 subscription management | Sidebar and settings, categories, subscriptions, feed refresh, OPML | Partial. Writes and OPML exist. Category mutation and reset need review. | Rename/delete category, bulk edits, refresh errors, icon and metadata round-trip, retained reads and stars. |
| P1 device sync | Store sync engine and settings queue, `sync/state`, `sync/delta`, `settings` | Stub. Sync returns 404 and settings are empty. | Repeat and paginate deltas, reconnect, cursor reset, concurrent writes, and persistent read/star/settings after restart. |
| P1 RSSHub instances | RSSHub settings and Discover, `rsshub`, `rsshub/use`, `subscriptions` | Partial. Multiple records exist. Changing the default remaps existing feeds. | Two mock instances with distinct credentials, explicit binding, future-only defaults, secret isolation, and status/failure. |
| Out of scope | Push delivery, official registration, social, payments, wallet and AI services | External or unsupported. | Self-hosted navigation must reflect availability. |

## Verification

- Repository bases were verified against their remote refs. The pre-existing server publish workflow and Web/Windows client workflow completed successfully on the bases. [Server baseline](https://github.com/EiraWalker/miniflux-folo/actions/runs/52865571181) · [Client baseline](https://github.com/EiraWalker/folo-client/actions/runs/52854219651)
- Linux Go tests passed with an isolated PostgreSQL 17 database. The Folo compatibility tests also passed against PostgreSQL 11. Set both `FOLOSCALE_TEST_DATABASE_URL` and `TEST_FOLO_DATABASE_URL` to a disposable database to enable discovery, media, and sync integration tests during `go test -timeout 160s ./...`.
- The upgrade test started from the original server binary with Folo schema v1. Applying v2 and v3 preserved the fixture feed and entry IDs, category, Videos view, read status and star. The candidate image booted with PostgreSQL through the existing Compose file and returned the Web application and Folo health response.
- Isolated Chromium runs verified local username sign-in, command-line session interoperability, Bilibili Radar discovery and preview, and a decoded cover in Videos. A separate WAV smoke test verified playback and an independent Chromium profile resuming from saved progress.
- The source build and verification use the existing [server PR](https://github.com/EiraWalker/miniflux-folo/pull/3) and [client PR](https://github.com/EiraWalker/folo-client/pull/1). The client workflow exercises installed Windows Electron on a real Windows runner. The full browser and Windows outcomes are recorded with their run links in the PRs.

## Deployment and provider behavior

- RSSHub site rules that depend on unsupplied parameters require input in the route form. Functions in upstream Radar metadata are unavailable in JSON. Like upstream Radar's published rules, FoloScale uses the declarative route template for those entries.
- OPML preserves logical RSSHub addresses and supported presentation metadata. Import chooses the active instance. Instance access keys are kept out of OPML.
- Video embeds depend on each provider and deployment. The video layout offers the original-site link for opening the original in the system browser. Notifications is a reading view, with push delivery outside this change.
