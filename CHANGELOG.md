# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/).

## [0.1.0-rc8] - 2026-11-30

### Changed

- Missing Plex watched dates are now resolved from item metadata after the
  Plex history lookup, before falling back to the import time. Metadata
  lookups are bounded to 200 items per snapshot and run four at a time.

## [0.1.0-rc7] - 2026-11-30

### Fixed

- Plex Home watch states that arrive without `lastViewedAt` are no longer
  silently ignored by Silo. The plugin fills the date from Plex history, or
  uses the import time when history has no play for the item, and reports the
  count in the import warning.

## [0.1.0-rc6] - 2026-11-30

### Added

- **Full resync** action beside each profile's watch-sync key. It schedules
  one complete Plex watched-state snapshot for that profile only on its next
  watch-provider sync.

### Fixed

- The forced snapshot is cleared only when Silo sends back the cursor produced
  by that snapshot, so a failed import is retried as a snapshot instead of
  silently resuming an old cursor.

## [0.1.0-rc5] - 2026-11-30

### Changed

- Remote-state diagnostics list every series on a page, ordered by episode
  count, so a season spread across a page is always visible in the log.

## [0.1.0-rc4] - 2026-11-30

### Changed

- Watched imports ask Plex only for items at or after the stored cursor
  instead of traversing the whole library on every scheduled sync.
- A short-lived library cache is shared by the watched and progress passes.

### Fixed

- Episodes whose show GUID array is missing from the section listing are
  hydrated from the show metadata, and imported episode media now carries the
  series year for Silo's title/year fallback.
- Remote-state diagnostics include bounded item samples so a specific title
  can be traced through the import.

### Notes

- The watched cursor moves to v3: the first sync after upgrading performs one
  more idempotent full snapshot so previously skipped episodes are served
  again.

## [0.1.0-rc3] - 2026-11-30

### Fixed

- Plex Home credential checks no longer perform an extra `/accounts` lookup.
  Watched history still probes the profile's server-side IDs, but an HTTP
  rejection for one probe no longer fails the whole import.

## [0.1.0-rc2] - 2026-11-30

### Fixed

- Episodes imported from Plex keep their series identity. Plex's modern agent
  returns only a `plex://show/...` URI on episode rows, so the plugin now
  reads the show's IMDb, TMDB and TVDB IDs from the library's show listing.
- Plex Home profiles query watched history with the server's own account row
  ID, then fall back to the profile's other server-side IDs instead of
  importing nothing.
- Installed plugins re-read Plex watch state once after upgrading, so episodes
  skipped by earlier releases are imported without reconnecting the provider.

## [0.1.0-rc1] - 2026-11-30

### Added

- Native Watch Provider import and export for Plex watched state, resume
  progress and dated Silo watched history.
- Live playback synchronization in both directions through Silo session events
  and Plex webhooks.
- Dated Plex.tv Watch History creation for owner and Plex Home accounts through
  Plex Discover.
- Manual-watch reconciliation from Plex library state and Plex.tv history, with
  throttling and per-profile limits.
- Plex Watch Sync admin page with connection checks, profile mappings,
  direction controls, activity, import status and guarded key cleanup.
- Profile-scoped watch-sync keys, durable history receipts, webhook
  deduplication, bounded persisted state and diagnostic log export.

### Fixed

- Accepted-but-unapplied Plex scrobbles no longer wedge the durable receipt.
- Manual Plex watched marks are imported even when Plex creates no server
  history row.
- Recent undated plays can fall back to an undated scrobble; historical dates
  are never downgraded.
- Shared Plex accounts and Plex Home profiles use the correct PMS account IDs.
- Pending Silo key revocations send the guarded-delete `If-Match` header.

[0.1.0-rc8]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc8
[0.1.0-rc7]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc7
[0.1.0-rc6]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc6
[0.1.0-rc5]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc5
[0.1.0-rc4]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc4
[0.1.0-rc3]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc3
[0.1.0-rc2]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc2
[0.1.0-rc1]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc1
