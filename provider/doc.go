// Package provider implements the Plex Watch Sync plugin for Silo Media Server.
//
// The package owns the plugin's event consumer, Watch Provider, and
// administrator HTTP routes. It deliberately stays one package: the SDK
// entry points, the persisted administrator state, and the Plex/Silo clients
// share a single lifecycle and are only meaningful together. Domain boundaries
// are expressed by files and named types rather than by speculative packages.
//
// The main responsibilities are:
//
//   - Plex and Silo HTTP/JSON contracts (plex_*.go, silo_*.go, catalog.go).
//   - Profile and account mappings (profile_mappings.go, plex_accounts.go).
//   - Media identity and matching (guids.go, plex_match.go).
//   - Live playback in both directions (live_inbound.go, live_outbound.go).
//   - Watched-state import (watch_sync_import.go) and export
//     (watch_sync_export.go, history_receipts.go).
//   - Persisted state and receipts (admin_state.go, history_receipts.go).
//   - Administration, activity, and diagnostics (admin_*.go, activity.go,
//     diagnostic_logs.go).
//
// Important invariants are documented in docs/architecture.md and exercised by
// the provider tests. In particular, preview mode never writes, a completed
// stop never writes a resume position, ambiguous media matches are rejected,
// and an accepted write is not reported as confirmed until the destination
// proves it.
package provider
