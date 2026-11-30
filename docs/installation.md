# Installation

Plex Watch Sync is a Silo plugin binary. Silo installs and runs it; it is not a separate service or container.

## Requirements

| Requirement | Details |
| --- | --- |
| Silo | Plugin support for API `v1`. Tested with Silo build 2987; no minimum version is defined. |
| Host OS | Linux `amd64` or `arm64`. |
| Plex | A Plex server whose owner account you can authorize. Plex Home and shared accounts are supported with limits described in [configuration](configuration.md). |
| Network | Plex must reach Silo's plugin webhook URL for Plex → Silo live sync. The plugin must reach the Plex server and the Silo API address you configure. |
| Silo API key | Required to list Silo users/profiles and to create scoped keys for Plex → Silo. Optional for Silo → Plex live sync when profiles were already observed and the host provides catalog media lookup. |

## Artifacts

Each release publishes two binaries:

- `plugin-linux-amd64`
- `plugin-linux-arm64`

Silo's release workflow also publishes `checksums.txt` and `plugin.sigstore.json` when the release runs on GitHub. The local `make build-all` target produces the same binary names in `dist/`; it does not sign them.

## Verify the download

At minimum, compare the binary with the published checksum:

```sh
sha256sum plugin-linux-amd64
```

The value must match the corresponding line in `checksums.txt`.

If the artifact was published by the Silo GitHub release workflow, verify its build provenance with GitHub CLI:

```sh
gh attestation verify plugin-linux-amd64 --repo <owner>/<repository>
```

Do not install a binary whose checksum or attestation does not match. Locally built binaries are not covered by GitHub artifact attestations.

## Install from a file

1. In Silo, open **Admin → Plugins → Catalog**.
2. Select **Install from a file** and upload `plugin-linux-amd64` or `plugin-linux-arm64`.
3. Confirm the plugin version and enable it if Silo does not enable it automatically.
4. Open **Plex Watch Sync** in the admin navigation.

Replace an existing installation with the same flow. Silo preserves the plugin's installation-scoped instance state when the plugin ID and installation are unchanged.

## First start

The plugin does not write to Plex until you configure a mapping and explicitly enable a direction.

1. Open **Plex Watch Sync → Connections** and connect Plex.
2. Configure Silo API access if you need the profile directory or Plex → Silo.
3. Add and save profile mappings.
4. Enable live directions only after reviewing **Activity** in preview mode.

See [configuration](configuration.md) for the complete walkthrough.

## Upgrade

1. Read the release notes and [CHANGELOG](../CHANGELOG.md).
2. Back up the Silo instance according to your normal procedure.
3. Install the new binary over the existing plugin installation.
4. Open **Plex Watch Sync** and check **Connections**, **Profiles**, **Live sync** and **Activity**.
5. Run a single previewed playback event before re-enabling writes if the release changes matching or write behavior.

Upgrading the same Silo plugin installation preserves mappings, watch-sync keys and import state. Reconnecting to the same Plex server also preserves mappings.

## Rollback

Keep the previous binary until the upgrade is verified. To roll back, reinstall that binary through the same **Install from a file** flow. Instance state written by a newer version is not migrated backwards; review mappings and activity after a downgrade. If the older version cannot decode newer state, restore the Silo backup taken before the upgrade.

## Uninstall

Uninstalling removes the plugin installation state, including the saved Plex connection, mappings, activity and import receipts.

Uninstalling does **not** automatically revoke the scoped `Plex Watch Sync` API keys the plugin created in Silo accounts. Revoke those keys in Silo under the affected users before or after removal. Removing a mapping inside the plugin queues revocation of its plugin-created key; failed revocations remain queued and can be retried from the admin page.

## Network and permissions

- The plugin process must reach the Plex server and the configured Silo API origin.
- Silo must be able to serve the plugin webhook route publicly enough for Plex to reach it.
- For plain HTTP Silo API access, the plugin accepts only loopback, private or link-local destinations and pins the resolved address. HTTP traffic is unencrypted; use HTTPS when other hosts can observe it.
- The Plex server owner token, Silo admin key and profile-scoped watch-sync keys are stored in host-encrypted plugin state, not in the admin page or activity logs.
