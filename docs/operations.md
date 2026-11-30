# Operations

This document explains what the plugin does at runtime, how it protects against duplicate writes, what it stores, and what remains unverified.

## Sync paths

| Path | Trigger | Direction | Cadence |
| --- | --- | --- | --- |
| Live session sync | Silo session events | Silo → Plex | Event-driven |
| Plex webhooks | Plex webhook delivery | Plex → Silo | Event-driven |
| Watched-state import | Silo Watch Provider scheduler | Plex → Silo | Scheduled by Silo |
| Progress import | Silo Watch Provider scheduler | Plex → Silo | Scheduled by Silo |
| Watched-history export | Silo Watch Provider scheduler | Silo → Plex | Scheduled by Silo |

There is no plugin-owned scheduled task. The plugin does not poll Plex for new plays to compensate for missed webhooks.

Silo's `Sync Watch Providers` task checks enabled provider connections every 60 minutes by default. That interval is a Silo task trigger, not a plugin setting. Use **Settings → Watch Providers → Sync now** to run the mapped connection immediately, or change the task interval under Silo's admin task scheduler.

Plex does not send a webhook for a manual **Mark as watched** library action. Its webhooks cover playback events (`media.play`, `media.pause`, `media.resume`, `media.stop`, `media.scrobble`, `media.rate`); `media.scrobble` fires when playback crosses Plex's watched threshold. A manual mark is therefore imported by the next scheduled or manual Watch Provider sync, not by the live webhook path.

When a watched import delivers items, **Activity** shows a **Plex import** row with the number of items delivered. The row records what the plugin served to Silo's Watch Provider import; Silo decides whether each item changes local state.

Some Plex Home tokens report a watched item without `lastViewedAt`. Silo
ignores a watched row with no date, so the plugin fills it from Plex history,
then from the item metadata endpoint (bounded to 200 items per snapshot), and
otherwise uses the import time. The import warning reports how many items
needed the final fallback.

## Matching

The plugin matches a Silo media item to a Plex library item using IMDb, TMDB or TVDB identifiers. Title matching is never used.

- An item with no usable external ID is skipped.
- Conflicting identifiers on one candidate are rejected.
- Several exact candidates are ambiguous and skipped by default.
- **Choose the first exact Plex match** selects the lowest Plex item ID when the administrator accepts that risk.

Episodes are matched by their own provider IDs first. When those are missing,
the plugin falls back to the show's IMDb, TMDB or TVDB identity plus season and
episode numbers. Plex's modern agent returns only a `plex://show/...` URI on an
episode row, so the plugin reads each show's external IDs from the library's
show listing during the same traversal.

After an upgrade that changes watched-state interpretation, the plugin asks
Silo for one complete Plex snapshot instead of resuming the stored cursor. The
snapshot is idempotent and re-imports items an earlier release skipped.

After that snapshot, watched import asks Plex only for items whose
`lastViewedAt` is at or after the cursor. Progress import still reads the full
library because Plex exposes no progress-change history.

## Idempotence and retries

- **Webhook deliveries** are deduplicated by payload bytes for 24 hours, with at most 512 receipts.
- **Inbound writes** use original observation times so a delayed retry cannot overwrite newer progress.
- **Watched-history exports** reserve a durable receipt before writing. A retry reuses the receipt instead of submitting the same dated history again.
- **2xx without effect** — if Plex accepts a scrobble but still reports the item as unwatched, a later retry may re-send it. A watched item is never re-sent automatically.
- **Uncertain writes** are verified or left unconfirmed; the plugin does not retry blindly when the destination may already have accepted the write.
- **Receipt shards fail closed** when they reach their size limit instead of evicting a marker that prevents duplicates.

## Dates and Plex.tv history

Plex's dated PMS scrobble parameter is undocumented. The plugin sends it, then reads the item's watched state and history back. A `200` response alone is not treated as proof that the requested date was preserved.

- Owner and Plex Home accounts can also receive a dated Plex.tv Watch History entry through Plex Discover.
- Shared accounts have a server-scoped token only; they can receive PMS watched state but not Plex.tv Watch History.
- If the requested date cannot be confirmed, the activity records the uncertainty instead of claiming success.
- If Plex ignores a dated scrobble and the requested play is within five minutes of the current time, a retry may fall back to an undated scrobble so the item is still marked watched. Historical dates are never downgraded this way.

## State and storage

The plugin stores state through the Silo host. Credentials remain host-encrypted.

| Data | Bound |
| --- | --- |
| Persisted admin/sync state | 256 KiB; oldest resume bookkeeping is trimmed first |
| Activity rows | 100 newest |
| Webhook replay receipts | 512, 24-hour window |
| Watched-history receipt shard | 240 KiB per shard |
| Raw diagnostic log buffer | 512 KiB |
| Captured JSON payload | 4 KiB per request/response |
| Watch-sync batch | 20 events |

Uninstall removes installation state but does not revoke scoped Silo keys created for Plex → Silo. Revoke those keys manually after removal.

## Diagnostics

Open **Activity**:

- **Export diagnostic activity** downloads the latest 100 outcomes as JSON.
- **Export raw plugin logs** downloads the bounded JSON Lines log for the current plugin process.
- **Clear activity** removes the plugin's activity history after confirmation. It preserves mappings, import receipts, pending key revocations and Silo keys.

Set **Plugin logging → Log level** to `debug` while investigating. Enable **Capture redacted JSON API payloads** only for an API investigation; it requires `debug`, is capped at 4 KiB, and recursively redacts credential-like fields. Playback titles, profile identifiers and history data can remain in the export.

Useful fields:

- `correlation_id` and `operation_id` follow one request across the log.
- `component=http` records external HTTP method, endpoint, status, size and duration.
- Activity rows record the decision, result, endpoint and a sanitized cause.

Share exports privately. Remove unrelated records before sending them.

## Data handling and security

- The Silo admin API key is stored in Silo's encrypted plugin configuration and is not returned to the admin page.
- Plex tokens, watch-sync keys, webhook secrets, mappings and receipts are stored in host-encrypted instance state.
- Only a hash of each watch-sync key is persisted.
- Activity and logs avoid tokens, but they contain account/profile identifiers and media names.
- Plex webhooks are not signed. The URL secret is the only credential; anyone who obtains it can forge payloads.
- The plugin contacts the configured Silo API origin and Plex services. It does not contact third-party telemetry services.

## Compatibility and evidence

| Area | Evidence |
| --- | --- |
| Silo API v2 calls | Checked against the committed API contract. |
| Silo plugin SDK | Built against `v0.35.0`. |
| Silo installation | Verified on Silo build 2987 in a disposable environment. |
| Plex authorization | Exercised with simulated Plex responses. |
| Plex webhooks | Exercised with simulated deliveries. |
| Dated Plex writes | Verified by simulated read-back; live Plex behavior remains unverified. |
| Plex.tv Watch History | Exercised with simulated Plex Discover/community responses. |

## Known limitations

- A minimum Silo or Plex version is not established.
- Plex's dated scrobble parameter may be ignored silently by some server versions.
- Shared Plex accounts cannot write Plex.tv Watch History.
- The current Silo host does not emit provider unwatch events.
- Plex has no progress-change history; imported progress is a snapshot.
- Plex can retain history for media no longer accessible to the mapped account; such rows are skipped with a warning.
- Matching depends on external IDs. Items without IMDb/TMDB/TVDB data cannot sync.
- The plugin does not authenticate Plex webhook senders beyond the URL secret.
- Live end-to-end writes against a real Plex server have not been verified in this repository.
- Catalog publication requires a public Silo-Community repository and catalog approval; the release workflow alone does not grant either.
