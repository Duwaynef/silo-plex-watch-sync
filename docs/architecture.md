# Plex Watch Sync architecture

## Capabilities

The plugin exposes `event_consumer.v1`, `http_routes.v1`, and
`watch_sync_provider.v1`. Historical watched state and resume progress use the
Silo Watch Provider SDK (`import_watched`, `import_progress`, and
`export_watched`). There is no plugin scheduled task.

Plex webhooks (Plex → Silo) and Silo session events (Silo → Plex) remain the
real-time paths. They handle active sessions and are independent from the
scheduled native provider import. The import's cadence is controlled by Silo.

## Watch Provider

Each Silo profile is mapped to a Plex account and receives its own generated
watch-sync API key. Only a SHA-256 hash is persisted. The key is scoped to its
Silo user, profile, Plex account, and Plex server; every provider operation
revalidates the mapping and current server identity.

`ListRemoteState` serves `WATCHED` and `PROGRESS` from the mapped Plex library.
It uses external IMDb/TMDB/TVDB identifiers only, omits ambiguous or
unidentifiable items with warnings, and never matches by title. The initial
watched traversal is a snapshot; later traversals aggregate Plex play-history
deltas. Progress is a current-state snapshot because Plex does not expose a
position-change event history. Paging tokens are short-lived and scoped. A
page response can be replayed during the token lifetime so a lost RPC response
can be retried safely. Durable cursors are returned only on the final page.

`ApplyEvents` exports dated Silo watched events to Plex. It applies the key's
creation baseline to avoid replaying old history, reserves a durable receipt
before writes, verifies results, and calls `writeDiscover` for owner/Home
accounts when available. Shared Plex accounts remain limited to PMS writes.
Unwatch export is declared for SDK compatibility but the current Silo host
forces it off.

## Real-time flows

### Silo to Plex

Silo session events validate the profile mapping, resolve media by external
identity, deduplicate by session sequence, and update Plex Timeline. Completed
stops write dated history only; they do not write a resume offset. The SDK
export path separately handles manual watched marks and historical state.

### Plex to Silo

The Plex webhook receiver authenticates and deduplicates deliveries, resolves
the Plex account and inbound mapping, matches media by external identifiers,
then updates Silo progress or watched state using the mapped scoped key.
Original event observation times protect newer progress from delayed retries.

Manual Plex watched marks and resume state are imported by Silo's native
Watch Provider scheduler, not by custom plugin catch-up. Unwatch propagation
is unsupported and is intentionally not emulated by polling.

## State and reliability

`adminSyncState` persists mappings, hashed provider keys, webhook configuration,
activity and bounded delivery receipts. Old catch-up and resume-comparison JSON
fields are ignored when existing state is decoded and disappear on its next
write; there is no destructive migration. Silo credentials remain encrypted
by the host.

The plugin rechecks mappings before external writes, propagates context
cancellation, and treats uncertain writes as unconfirmed. Receipts fail closed
when capacity is exhausted rather than evicting markers that prevent duplicate
history writes. Preview and disabled directions block corresponding writes.

## External contract limits

- Plex `viewOffset` has no exact last-updated timestamp; `lastViewedAt` is the
  best available timestamp for progress state.
- Plex play-history deltas are paginated from PMS and combined with library
  metadata; incomplete or changing pages fail rather than advance the cursor.
- A history row without a matching accessible movie or episode is skipped with
  a warning because Plex can retain history after library access is removed.
- The dated PMS scrobble parameter is undocumented and verified by read-back.
- Shared Plex credentials do not authorize writes to that user's Plex.tv Watch
  History; `writeDiscover` is used only where the account token permits it.
- Silo does not currently emit provider unwatch events.
