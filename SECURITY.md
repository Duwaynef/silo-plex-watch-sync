# Security policy

## Supported versions

The project is pre-release software. Security fixes are applied to the latest release candidate on the default branch.

| Version | Supported |
| --- | --- |
| Latest `0.1.0-rc*` | Yes |
| Older release candidates | No |

## Reporting a vulnerability

Do not open a public issue for a vulnerability that could expose credentials, allow unauthorized writes, bypass mapping checks or permit forged webhook activity.

Use the repository's private security advisory feature if it is enabled. Otherwise, contact the maintainer through the profile listed on the repository and request a private channel. Include:

- Affected version and commit.
- Silo and Plex versions when relevant.
- Reproduction steps or a minimal proof of concept.
- Impact and any known mitigation.

Do not include real Plex tokens, Silo API keys, webhook URLs or personal playback data. Use disposable test credentials.

## Scope

In scope:

- Credential storage and redaction.
- Scoped Silo key creation and revocation.
- Plex webhook authentication and replay behavior.
- Mapping and authorization bypass.
- Path traversal, request smuggling or SSRF in plugin HTTP handling.
- Unsafe state decoding or unbounded resource use.

Out of scope:

- Vulnerabilities in Silo, Plex or their APIs.
- Issues that require an attacker to already control the Silo host or plugin configuration.
- Missing hardening that has no demonstrated impact.

## Security model

- Plex and Silo credentials are stored in host-encrypted plugin state.
- Watch-sync keys are stored as hashes.
- The webhook URL secret is the only authentication for Plex webhook deliveries; Plex does not sign them.
- Plain HTTP Silo API access is restricted to private destinations and remains unencrypted.
- Diagnostic payload capture is off by default, capped at 4 KiB and recursively redacted, but playback metadata can remain.

There is no bug bounty program and no guaranteed response time.
