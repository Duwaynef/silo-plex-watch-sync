# Development

## Toolchain

- Go `1.26.11` (the version in `go.mod`).
- Node.js 24 or newer for the admin page tests and asset bundling.
- `golangci-lint` for the repository lint target.
- Optional: `staticcheck`, `govulncheck`, `gh` for release attestations.

The plugin builds against Silo Plugin SDK `v0.35.0`.

## Repository layout

| Path | Purpose |
| --- | --- |
| `main.go` | Plugin entry point, embedded manifest and runtime registration. |
| `manifest.json` | Plugin identity, capabilities, routes and admin presentation. |
| `provider/` | SDK handlers, Plex/Silo adapters and persisted state. |
| `provider/web/` | Embedded admin page. `admin.ts` is the source; `admin.js` is generated. |
| `docs/` | User, operator and conformance documentation. |
| `scripts/` | Manual probes and maintenance helpers. |
| `dist/` | Local build output; ignored by Git. |

Keep the entry point and manifest at the repository root. Silo's packaging tools expect that layout.

## Build

```sh
make build          # linux/amd64 only
make build-all      # linux/amd64 and linux/arm64
```

`make build-all` writes `dist/plugin-linux-amd64` and `dist/plugin-linux-arm64`. The version embedded by ldflags comes from `manifest.json`; override with `VERSION=...` only for a local experiment.

Inspect the runtime manifest and embedded checksum:

```sh
./dist/plugin-linux-amd64 manifest
```

The checked-in manifest uses `__CHECKSUM__`; the runtime command fills it in for the binary being run.

## Test

```sh
make test
go test -race ./...
go test -shuffle=on ./...
make vet
golangci-lint run ./...
staticcheck ./...
```

If the installed `golangci-lint` was built with an older Go release than the
module targets, use `make lint-latest` or install a newer binary.

Tests use simulated Plex and Silo responses. They must not call a real Plex or Silo instance. Shared fixtures live in `provider/helpers_test.go`; conventions are documented in [CONTRIBUTING.md](../CONTRIBUTING.md#tests).

`provider/ui_preview_test.go` is a `ui_preview`-tagged manual harness. It is not part of the default suite:

```sh
PLEX_SYNC_UI_PREVIEW=1 go test -tags ui_preview ./provider -run TestUIPreviewServer
```

Use it only with fixture data and label any screenshot as simulated.

## Admin assets

`provider/web/admin.ts` is the source. Regenerate the bundle after editing it:

```sh
make admin-assets
node --experimental-strip-types --test provider/web/*.test.ts
```

Do not edit `provider/web/admin.js` by hand. Commit the generated bundle with the TypeScript change.

## Manual scripts

`scripts/` contains maintainer-only experiments, not installation steps:

- `plex-scrobble-probe.sh` runs one controlled Plex write per step against a dedicated test server and records before/after state.
- `update-silo-plex-url.sh` edits one Plex webhook connection in Silo's bundled PostgreSQL database. It is specific to the maintainer's Docker/omnibus layout, backs up the database first and asks for confirmation.

Run these only against disposable test infrastructure. They are not part of the plugin runtime or the release pipeline.

## Validation

Run the full check before a release candidate:

```sh
gofmt -w $(find . -name '*.go' -not -path './dist/*')
go test ./...
go test -race ./...
go test -shuffle=on ./...
go vet ./...
go build ./...
go mod tidy
go mod verify
golangci-lint run ./...
staticcheck ./...
node --experimental-strip-types --test provider/web/*.test.ts
make admin-assets
git diff --check
```

Check that regenerating the admin bundle produces no unexpected diff. Then build and inspect both architectures:

```sh
make clean
make build-all
make checksums
./dist/plugin-linux-amd64 manifest
file dist/plugin-linux-amd64 dist/plugin-linux-arm64
```

`make checksums` writes `dist/checksums.txt` for the two local binaries. The
release workflow generates and signs the published assets. Run the `manifest`
subcommand on a host that matches the binary architecture; on an `amd64` host,
verify the `arm64` artifact exists and is a statically linked AArch64 ELF.

`govulncheck` is recommended when available:

```sh
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

## Release process

1. Update `manifest.json` and confirm `main.go` embeds the same version. `TestVersionMatchesManifest` guards this.
2. Add the release entry to [CHANGELOG.md](../CHANGELOG.md).
3. Merge the version bump to `main`.
4. Push the matching `v<version>` tag on that release commit on `main`. The shared workflow rejects tags that are not on `main`'s first-parent history or do not raise `manifest.json` above its parent.
5. The shared Silo release workflow builds and signs both Linux binaries and publishes the release assets.
6. Prerelease tags publish a GitHub prerelease and must not notify the catalog. A full release notifies the catalog only when `SILO_PLUGINS_DISPATCH_TOKEN` is configured.

The release workflow is a GitHub Actions reusable workflow. Do not hand-build release assets without checksums and provenance.

Verify a published artifact:

```sh
sha256sum plugin-linux-amd64
gh attestation verify plugin-linux-amd64 --repo <owner>/<repository>
```

Catalog publication also requires a public Silo-Community repository and catalog approval; the workflow alone does not grant it.

## Documentation

- Keep user-facing documentation in English.
- Keep only public user and developer documentation in `docs/`; do not add internal audits, design drafts or release checklists.
- Link to the canonical term table in [glossary.md](glossary.md) instead of inventing near-synonyms.
- Do not claim a feature or verification that the code and evidence do not support.
