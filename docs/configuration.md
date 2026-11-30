# Configuration

This guide follows the admin page from a fresh installation to a verified two-way setup.

## Before you start

You need:

- The Plex account that owns the Plex server.
- A Silo administrator account.
- A Silo admin API key if you want the complete Silo profile list, Plex → Silo mappings, or historical import.
- Network reachability in both directions: the plugin process to Plex and the Silo API, and Plex to the Silo webhook URL.

Keep **Preview Silo → Plex live updates** enabled until you have verified matching and mappings. Preview blocks Plex writes while still recording the decision in **Activity**.

## 1. Connect Plex

1. Open **Plex Watch Sync → Connections**.
2. Select **Connect Plex**. Silo opens the Plex authorization flow.
3. Sign in to the Plex account that owns the server.
4. Select the server from **Available Plex servers**.
5. Select **Test connection**.

The connection stores the Plex account token, server identity and, where applicable, the Home profile identity in host-encrypted plugin state.

A PIN-protected Plex Home profile is handled when you map that profile: enter its PIN in the mapping form. The PIN is stored with the mapping and is never returned to the admin page.

Reconnecting to the same server preserves outgoing mappings. Selecting a different server disables both live directions, removes incoming mappings and marks outgoing mappings for review. The webhook secret remains stored; verify or re-register the URL with the new server.

### Account types

| Plex account type | PMS writes | Plex.tv Watch History | Notes |
| --- | --- | --- | --- |
| Owner | Yes | Yes | Full path, including Discover Watch History for dated exports. |
| Plex Home profile | Yes | Yes | Requires the Home profile identity and PIN where set. |
| Shared account (Manage Library Access) | Yes | No | The server-scoped token cannot write that user's Plex.tv Watch History. |

Plex can report a Home profile through more than one identifier. The plugin accepts the identifiers Plex exposes on the server session.

## 2. Silo API access

Open **Connections → Silo API access → Open plugin configuration**.

| Setting | Default | Purpose |
| --- | --- | --- |
| Silo admin API key | empty | Loads users and profiles, creates scoped keys for Plex → Silo, and writes playback state to destination profiles. Stored encrypted by Silo. |
| Silo API address | `http://localhost:8080` | Origin the plugin process uses to call Silo. Must be reachable from the plugin process, not from your browser. |

After saving, return to **Connections** and select **Verify Silo access**.

Address rules:

- Use `http://localhost:8080` when the plugin shares Silo's network namespace.
- In separate containers, use Silo's internal service name and port, for example `http://silo:8080`.
- Do not use the browser-facing URL unless it is also reachable from the plugin process.
- HTTPS is recommended when traffic crosses an untrusted network.
- Plain HTTP is limited to loopback, private and link-local addresses, and the connection is pinned to the resolved private address.

The admin API key is optional for Silo → Plex live sync if the required profiles have already been observed and the Silo host can resolve catalog media. Without it, the plugin cannot load the complete profile directory or configure Plex → Silo.

## 3. Profile mappings

Open **Profiles**.

1. Select **Refresh lists**.
2. Select **Add profile mapping**.
3. Choose the Silo account, Silo profile and Plex account.
4. Choose the direction:
   - **Both directions** — Silo → Plex and Plex → Silo.
   - **Silo → Plex** — live playback and watched-history export.
   - **Plex → Silo** — live webhooks and native watched/progress import.
5. For a protected Plex Home profile, enter its PIN when the form requests it.
6. Select **Save mappings**.

One mapping associates one Silo profile with one Plex account. Different profiles can map to different Plex accounts. The selected Plex account remains visible beside each Silo profile in the admin page.

Removing an incoming mapping queues revocation of the scoped Silo API key the plugin created for it. If revocation fails, the key remains in the retry queue; use **Retry key revocation** or save the mappings again. Keys without a stored ID must be revoked manually in Silo.

### Watch-sync keys

Each mapping can create a profile-scoped watch-sync key:

1. Select **Create connection key** for the mapped profile.
2. Copy the key immediately; it is shown only once.
3. Sign in as that Silo account or use **Admin → Users → View as user**.
4. Open **Settings → Watch Providers → Plex**.
5. Select **Connect** and paste the key into **API key**.
6. Enable **Send watched changes**.

Only a SHA-256 hash of the key is persisted. The key is bound to the Silo user, profile, Plex account and Plex server. Rotating the key invalidates the old one; reconnect the Silo Watch Provider connection with the new key.

Silo exports the profile's completed history on the first sync. Plays that predate key creation by more than ten minutes are skipped so connecting a profile does not backfill old positions over newer Plex state. The skip appears in **Activity**.

**Full resync** beside the connection key schedules one complete Plex snapshot
for that profile on its next watch-provider sync. It re-reads watched state
only; local Silo history is never deleted.

Do not also enable Silo's built-in Plex watch provider for the same profile. Plex → Silo is covered by Silo's native Watch Provider import and webhooks; enabling both can duplicate or conflict.

## 4. Live sync Silo → Plex

Open **Live sync → Silo → Plex**.

| Control | Default | Effect |
| --- | --- | --- |
| **Send Silo playback to Plex** | Off on a fresh installation; on for upgraded installations that predate the setting | Enables Silo session events to update Plex. |
| **Preview Silo → Plex live updates** | Off | Records matching and decisions without writing to Plex. |
| **Choose the first exact Plex match** | Off | When several Plex items match exactly, selects the lowest Plex item ID instead of skipping the ambiguous match. |

Recommended sequence:

1. Save with **Send Silo playback to Plex** on and **Preview** on.
2. Play, pause and stop a mapped movie or episode.
3. Review **Activity** for mapping, media match and the preview decision.
4. Turn off **Preview**, save and confirm **Enable Plex writes**.
5. Repeat the playback test and confirm the Plex result.

Completed plays write dated history and do not write a resume position, so a finished item is not reopened as in progress. In-progress events update the Plex Timeline resume position.

## 5. Live sync Plex → Silo

Open **Live sync → Plex → Silo**.

1. Select **Create webhook URL**. Creating again is idempotent; the URL registered in Plex remains valid. Use **Replace webhook URL** only when you intend to replace it.
2. Register the URL in Plex Web under **Settings → Webhooks**.
3. Select **Check webhook in Plex**. The check requires a recent authenticated delivery; registering the URL alone does not prove Plex can reach Silo.
4. Enable **Receive Plex playback in Silo** and save.
5. Play an item in Plex and select **Refresh result**.

Avoid registering the same destination URL twice. Identical payload bytes are deduplicated for 24 hours, with at most 512 retained receipts.

The plugin creates scoped `watch:write`, `watch:read` and `catalog:read` Silo keys for destination accounts. It rechecks the mapping before each write so a mapping removed during delivery is not applied.

## 6. Native Watch Provider import and export

Silo schedules watched-state and resume-progress import, plus watched-history export, through its Watch Provider scheduler. The plugin does not run a separate catch-up or resume-comparison task.

- Import cadence is controlled by Silo, not by a plugin setting.
- Silo checks due connections every 60 minutes by default. Use **Settings → Watch Providers → Sync now** for an immediate run.
- Export uses the profile-scoped connection created in step 3.
- Unwatch export is advertised for SDK compatibility, but the current Silo host forces it off.
- For owner and Plex Home mappings, the plugin also creates dated Plex.tv Watch History through Plex Discover.
- Shared accounts can receive PMS state changes but not Plex.tv Watch History.

## Settings reference

| Setting | Default | Notes |
| --- | --- | --- |
| Log level | `info` | `debug` adds HTTP and synchronization diagnostics. Changing it restarts/reconfigures the plugin. |
| Capture redacted JSON API payloads | Off | Requires `debug`. Captures JSON bodies up to 4 KiB after recursive secret redaction. Playback metadata can remain. |
| Send Silo playback to Plex | Fresh install: off | Upgraded installations without the field keep the previous on behavior. |
| Preview Silo → Plex live updates | Off | Blocks writes while recording decisions. |
| Choose the first exact Plex match | Off | Only affects exact external-ID matches. |
| Receive Plex playback in Silo | Off | Requires a saved incoming mapping and webhook. |
| Webhook URL | empty until generated | Rotate only when re-registering Plex. |

## Validation checklist

- [ ] **Connections → Test connection** succeeds.
- [ ] **Verify Silo access** succeeds.
- [ ] At least one mapping is saved for each intended profile.
- [ ] A previewed Silo playback event reaches the expected Plex item.
- [ ] A Plex playback event reaches the expected Silo profile.
- [ ] The Watch Provider connection shows connected for each profile.
- [ ] **Activity** shows a confirmed result, not only an accepted or pending one.
- [ ] Webhook registration is confirmed by an authenticated delivery.
