# Plex Watch Sync for Silo

Plex Watch Sync is a community plugin for [Silo Media Server](https://github.com/Silo-Server/silo-server) that keeps playback state in sync between Silo profiles and Plex accounts.

It covers three paths:

- **Live playback in both directions** — Silo session events update Plex Timeline; Plex webhooks update mapped Silo profiles.
- **Native Watch Provider import** — Silo schedules watched-state and resume-progress imports from Plex for each connected profile.
- **Dated watched-history export** — Silo sends completed watches to Plex through the Watch Provider SDK, with receipts and read-back verification.

> **Unofficial plugin.** This project is independent and is not affiliated with, sponsored by, or endorsed by Plex, Inc. or Silo. Plex and the Plex logo are trademarks of Plex, Inc.

## Capabilities

| Capability | Status | Notes |
| --- | --- | --- |
| Plex → Silo watched history | Supported | Native Watch Provider import, scheduled by Silo. |
| Plex → Silo resume progress | Supported | Snapshot import; Plex exposes no position-change event history. |
| Plex → Silo live playback | Supported | Plex webhooks, profile-scoped mappings. |
| Silo → Plex resume progress | Supported | Plex Timeline on start, pause, resume and stop. |
| Silo → Plex completed plays | Supported | Dated PMS scrobble where accepted, verified by read-back. |
| Silo → Plex watched history | Supported | Native export with a per-key baseline to avoid backfilling old plays. |
| Silo → Plex live playback | Supported | Silo session events, mapped profiles. |
| Plex.tv Watch History | Limited | Owner and Plex Home accounts only; shared accounts cannot write it. |
| Unwatch propagation | Not supported | The current Silo host does not emit provider unwatch events. |
| Ratings | Not supported | Not advertised by this plugin. |
| Date preservation | Best effort | Plex's dated scrobble parameter is undocumented; the plugin verifies the result rather than assuming it. |

## Requirements

- A Silo server with plugin support for API `v1` and the ability to install a plugin from a file.
- Linux on `amd64` or `arm64`.
- A Plex account that owns the server to authorize. Plex Home and shared accounts can be mapped, subject to Plex's own sharing rules.
- For Plex → Silo live sync, Plex must be able to reach the plugin webhook URL, and the Silo admin API key must be allowed to create scoped keys for destination profiles.
- The admin page needs a Silo admin API key to list Silo users and profiles and configure Plex → Silo mappings.

A minimum Silo or Plex version has not been established. Installation and admin navigation were verified on Silo build 2987.

## Install

1. Download `plugin-linux-amd64` or `plugin-linux-arm64` from the [releases](https://github.com/buzzromain/silo-plex-watch-sync/releases), or build it with `make build-all`.
2. In Silo, open **Admin → Plugins → Catalog → Install from a file** and upload the matching binary.
3. Open **Plex Watch Sync** in the admin navigation.
4. Follow [docs/installation.md](docs/installation.md) to verify the artifact, install it and confirm the first start.

## Configure

1. In **Connections**, select **Connect Plex**, authorize the server owner and choose the server. Use **Test connection** to verify access.
2. In **Connections → Silo API access**, set the **Silo admin API key** and **Silo API address**, then select **Verify Silo access**.
3. In **Profiles**, refresh the lists and add one mapping per Silo profile and Plex account. Choose the direction and save.
4. Enable **Live sync** directions deliberately. Keep **Preview Silo → Plex live updates** on until matching and mappings are verified.
5. For Plex → Silo, create the webhook URL, register it in Plex Web and select **Check webhook in Plex**.
6. Connect each mapped Silo profile under **Settings → Watch Providers → Plex** with its profile-scoped key.

The complete walkthrough, defaults and account-type differences are in [docs/configuration.md](docs/configuration.md).

## How synchronization works

- **Matching uses external IDs only** — IMDb, TMDB or TVDB. Title similarity is never enough. Ambiguous matches are skipped unless **Choose the first exact Plex match** is enabled.
- **Live and scheduled paths are separate** — Plex webhooks and Silo session events carry live sessions. Silo's Watch Provider scheduler controls historical import and export cadence; the plugin has no custom catch-up task.
- **Writes are verified** — the plugin reserves durable receipts before writes, rechecks mappings, and treats uncertain responses as unconfirmed rather than retrying blindly.
- **State is bounded** — plugin state, activity, webhook receipts and diagnostic logs have explicit limits and are trimmed or failed closed.

Architecture and invariants: [docs/architecture.md](docs/architecture.md) and [docs/operations.md](docs/operations.md).

## Known limitations

- Plex's dated scrobble parameter is not documented. The plugin reads the item back, but Plex behavior can vary by server version.
- Shared Plex accounts only expose a server-scoped token; they cannot receive Plex.tv Watch History writes.
- Silo does not currently send provider unwatch events, so unwatch propagation is not emulated by polling.
- Plex has no progress-change history; imported progress is the current snapshot.
- Plex webhooks are not signed. Anyone who obtains the webhook URL secret can post payloads; the plugin deduplicates bytes but does not authenticate the sender.
- A minimum supported Silo or Plex version is not established.

Full list and evidence levels: [docs/operations.md#known-limitations](docs/operations.md#known-limitations).

## Documentation

| Document | Contents |
| --- | --- |
| [Installation](docs/installation.md) | Requirements, artifacts, verification, upgrade, rollback, uninstall. |
| [Configuration](docs/configuration.md) | Plex authorization, Silo API access, mappings, webhooks, settings reference. |
| [Operations](docs/operations.md) | Sync flows, idempotence, diagnostics, data handling, limitations. |
| [Troubleshooting](docs/troubleshooting.md) | Symptom-based fixes and diagnostic collection. |
| [Development](docs/development.md) | Toolchain, build, tests, admin assets, releases. |
| [Changelog](CHANGELOG.md) | Released and unreleased changes. |
| [Architecture](docs/architecture.md) | Capabilities, runtime flows, state and reliability. |
| [Glossary](docs/glossary.md) | Canonical product and code terms. |

## Development

The plugin uses Go and the Silo Plugin SDK. `provider/web/admin.ts` is the source for the embedded admin page; `provider/web/admin.js` is generated.

```sh
make test
make vet
make build-all
make admin-assets
make admin-test
```

Release binaries are written to `dist/` as `plugin-linux-amd64` and `plugin-linux-arm64`. See [docs/development.md](docs/development.md) and [CONTRIBUTING.md](CONTRIBUTING.md).

## Support and security

Report bugs and feature requests through the [issue tracker](https://github.com/buzzromain/silo-plex-watch-sync/issues). For security issues, follow [SECURITY.md](SECURITY.md). Do not include Plex tokens, Silo API keys, webhook URLs or full payloads in public reports.

## License

[AGPL-3.0-or-later](LICENSE). The bundled Plus Jakarta Sans font is covered by the [SIL Open Font License](provider/web/OFL.txt).
