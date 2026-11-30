# Troubleshooting

Start with **Activity**. It records the decision, result, endpoint and a sanitized cause for live and scheduled operations. If Activity is insufficient, enable `debug` logging and export the raw plugin log.

## A profile is missing from the mapping list

- Set the **Silo admin API key** and **Silo API address**, save, then select **Verify Silo access**.
- Return to **Profiles** and select **Refresh lists**.
- Without the key, a profile appears only after the plugin observes playback for it.
- In container deployments, the API address must be reachable from the plugin process. Use the Silo service name, not `localhost`, when they are separate containers.

## A playback event has no mapping

- Confirm the Silo account, profile and Plex account are in the same saved mapping.
- Confirm the mapping allows the direction being tested.
- Save the mapping again, then retry the event.
- Removing and re-adding a mapping rotates its plugin-created incoming key; verify that Silo's watch-provider connection still uses the current key.

## Media is not matched

- Confirm the Silo item has an IMDb, TMDB or TVDB identifier.
- Title similarity is not enough and is never used.
- If Plex has several exact matches, the plugin skips by default. Enable **Choose the first exact Plex match** only when selecting the lowest Plex item ID is correct.
- For episodes, check that the episode or its series carries usable provider IDs.

## Silo → Plex writes do not appear

- Check **Send Silo playback to Plex** is on and **Preview Silo → Plex live updates** is off.
- Confirm **Test connection** still succeeds.
- Look for `skipped` or `failed` rows in **Activity**; a preview row is intentionally not a write.
- A completed stop writes watched history, not a resume position.
- Shared accounts can write PMS state but not Plex.tv Watch History.
- If the Plex item is already watched at a newer date, the plugin avoids moving it backwards.

## Plex → Silo webhooks do not arrive

- Generate the webhook URL and register exactly that URL in Plex Web.
- Select **Check webhook in Plex**. The check requires a recent authenticated delivery.
- Confirm Plex can reach the Silo server at that URL; a URL reachable only from your browser is not enough.
- Enable **Receive Plex playback in Silo** and save.
- Avoid duplicate registrations for the same destination.
- Inspect **Activity** for `unmapped_account`, `no_match` or `write_refused`.

## A webhook is accepted but nothing changes

- A delivery and its playback outcome are separate. Select **Refresh result**.
- Check whether the mapping was removed or changed during delivery.
- Confirm the destination key has `watch:write`, `watch:read` and `catalog:read`.
- `skipped` means the plugin deliberately did not write; read the cause.

## Marking an item watched in Plex does not update Silo immediately

This is expected for a manual **Mark as watched** action:

- Plex does not emit a webhook for a manual library mark. The live path only receives playback events, and `media.scrobble` fires when playback crosses Plex's watched threshold.
- Automatic import runs from Silo's `Sync Watch Providers` task, every 60 minutes by default.
- Select **Settings → Watch Providers → Sync now** to import immediately. If a run was just triggered, wait for its cooldown and check the sync run status.
- Confirm the connection has watched import enabled and the mapping allows **Plex → Silo**.
- If the manual mark was made by a different Plex user than the mapped account, it belongs to another profile and will not map.

An administrator can shorten the Silo task interval, but avoid very short intervals because each run scans Plex library/history state.

## History says “Accepted by Plex” or “Needs verification”

- “Accepted by Plex” means the server accepted the request, not that the original date was verified.
- “Needs verification” means the plugin has a saved submission marker and will not resend blindly.
- Inspect the mapped Plex account's history for the title and date before retrying.
- Do not delete receipts or force a resend unless you accept duplicate history entries.

## Watch-sync key is rejected

- The key is shown once. If it was lost, rotate it and reconnect the Silo Watch Provider connection.
- A key is bound to one Silo user, profile, Plex account and Plex server. Do not reuse it for another mapping.
- Revoked or rotated keys return `INVALID_CREDENTIAL`.
- After changing the Plex server, reconnect and create a new key.

## Too many old plays were skipped after connecting

This is the key baseline. Plays that predate key creation by more than ten minutes are skipped so a new connection does not overwrite newer Plex state. The skip is recorded in **Activity**. Create a new key only when you intend to establish a new baseline.

## Plugin state or activity is missing

- State is bounded to 256 KiB; older resume bookkeeping is trimmed before current mappings and secrets.
- Activity keeps the 100 newest rows.
- Uninstalling removes installation state. Restore the Silo backup if needed.
- Keys created in Silo accounts are not removed by uninstall; revoke them manually.

## Diagnostic collection

Include:

1. Plugin version and Silo/Plex versions when known.
2. The approximate time with timezone.
3. The affected direction and profile.
4. The exported activity JSON for the relevant rows.
5. The matching raw-log lines, preferably filtered by `correlation_id`.
6. Expected versus actual behavior.

Do not include Plex tokens, Silo API keys, webhook URLs or full payloads. Redact account names if they are sensitive.

## Escalation

Open an issue in the [project issue tracker](https://github.com/buzzromain/silo-plex-watch-sync/issues). For security-sensitive reports, follow [SECURITY.md](../SECURITY.md) instead of posting details publicly.
