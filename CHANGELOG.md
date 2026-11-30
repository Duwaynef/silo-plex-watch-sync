# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/).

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

[0.1.0-rc1]: https://github.com/buzzromain/silo-plex-watch-sync/releases/tag/v0.1.0-rc1
