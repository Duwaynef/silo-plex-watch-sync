# Plex Watch Sync glossary

The glossary is normative for code, logs, tests, API messages, and
documentation. Prefer these terms over near-synonyms.

| Term | Meaning |
| --- | --- |
| Provider | The Silo Watch Provider integration implemented by this plugin. |
| Provider connection | A Silo profile's authenticated connection to the Plex provider. |
| Credential | The opaque, profile-scoped watch-sync API key used by that connection. |
| Silo account | A Silo user identity. Identified by a Silo user ID. |
| Silo profile | A playback profile inside a Silo account. Identified by a profile ID. |
| Plex user | A Plex account identity used for authorization or webhook attribution. |
| Plex account | A Plex server account or shared account selected as a synchronization destination. |
| Plex server | The PMS instance identified by its machine identifier. |
| Plex rating key | A PMS-local identifier for a library item; it is scoped to its Plex server. |
| Plex Home profile | A managed Plex Home identity switched to with a Home user ID and optional PIN. |
| Profile mapping | An association from one Silo profile to one Plex account, in one direction. |
| Outbound mapping | A Silo → Plex mapping. Stored as `outboundMapping`. |
| Inbound mapping | A Plex → Silo mapping. Stored as `inboundMapping`. |
| Playback | A viewing or listening session. |
| Playback session | One active playback instance, identified by its session ID. |
| Playback event | A Silo lifecycle event or a Plex webhook delivery. |
| Watch state | Aggregated state: played/unplayed plus a resume position. |
| Watch history | The sequence of completed plays. |
| History entry | One completed play with a start, end, and media identity. |
| Play count | Plex's aggregate number of completed plays for one library item. |
| Resume position | The offset from which playback should continue. |
| Playback progress | A position update during an in-progress play. |
| Media item | A movie, episode, season, series, audiobook, or ebook. |
| Media identity | The stable external IDs (IMDb, TMDB, TVDB) and local content ID used to match media. |
| Media match | The Plex library item selected for a media identity. An ambiguous match is rejected. |
| Live sync | Playback synchronization driven by an event or webhook. |
| Watch Provider import | Scheduled Silo SDK operation importing Plex watched state or progress. |
| Watch Provider export | Silo SDK operation exporting watched-history events to Plex. |
| Remote state | Watched or progress state returned by the provider to Silo. |
| Desired state | The watched or progress state Silo intends to apply remotely. |
| Scrobble | Plex's PMS request to mark a library item watched. |
| Timeline | Plex's live playback-state endpoint; it does not create watch history. |
| Apply result | The provider's outcome for one Silo watch event. |
| Preview | A user-facing, non-writing view of what an import or live update would do. |
| Dry run | The plugin-wide switch that prevents all destination writes. |
| Operation | One top-level plugin action with a start, outcome, and optional error. |
| Attempt | One delivery or write attempt inside an operation. |
| Result | The outcome of one attempt, including accepted, confirmed, skipped, failed, or needs verification. |
| Decision | The recorded reason a synchronization rule selected a result. |
| Verification | A destination read proving that a write reached the intended item and date. |
| Resume conflict | Both sides changed since the baseline; the plugin keeps both and reports the conflict. |
| Webhook delivery | The raw Plex request received by the plugin. |
| Key revocation | Deletion of a Silo watch key created for an inbound mapping. |

## Disambiguations

- **Silo account vs Plex account**: always qualify the product. The Go type
  `plexAccount` means a Plex account; a Silo account is represented by a user
  ID or `siloProfile`.
- **Profile vs account**: a Silo profile belongs to a Silo account. A Plex
  Home profile is a Plex identity, not a Silo profile.
- **Play vs history entry**: a play is one session; a history entry is the
  completed record. A watched flag alone is not proof that a history entry was
  imported.
- **Resume position vs progress**: progress is the ongoing event stream;
  resume position is the stored offset. A progress event may be accepted
  without changing the stored position because of merge or threshold rules.
- **Accepted vs confirmed**: accepted means the destination accepted the
  request. Confirmed means a read-back proved the intended state.
- **Preview vs dry run**: preview describes a specific user action; dry run is
  the persisted global write guard.
- **Native import vs live sync**: the Watch Provider imports watched and
  progress state on Silo's schedule; webhooks and session events carry live
  playback updates.
