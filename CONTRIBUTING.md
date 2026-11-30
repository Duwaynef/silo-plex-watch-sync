# Contributing

Plex Watch Sync is a Go plugin for Silo. Keep the plugin entry point and manifest at
the repository root because Silo's build and packaging tools expect them there.
The `provider` package contains the SDK handlers, Plex and Silo adapters, and
their shared persisted state. Keep one package while those components share a
lifecycle and internal types; use focused files to separate responsibilities.

## Conventions

- Follow Effective Go and the Go project's code review and documentation
  guidance. Use standard Go formatting and natural mixed-case names.
- Preserve SDK method names, protobuf fields, manifest identifiers, persisted
  keys, routes, and JSON names when changing internal terminology.
- Keep Plex HTTP models, SDK protobuf models, and persisted admin state distinct
  where their contracts differ. Put each adapter or domain responsibility in
  the file that owns its behavior; avoid generic helper packages and wrappers.
- Treat SDK and Plex requests as fallible. Propagate errors when incomplete
  data could produce an incorrect mapping or synchronization result.
- Update the canonical terms in `docs/glossary.md` when adding a domain concept.
- Tests should use simulated HTTP responses and must not require writes to a
  production Plex or Silo instance.
- `provider/web/admin.js` is generated from `provider/web/admin.ts`; update the
  TypeScript source and run `make admin-assets` rather than editing the bundle.
- Admin UI must use the five Silo theme IDs (`midnight-cinema`, `cinema-light`,
  `cobalt-studio`, `oxblood-noir`, `evergreen-studio`) from the `X-Silo-Theme`
  route context and mirror their tokens from Silo `web/src/app.css`. Keep
  loading, errors, accepted writes and verified writes distinct; do not label
  live playback events as scheduled watch-history imports.
- Use Silo's user-facing vocabulary: “Watch Providers”, “profile”, “watched
  history”, “paused progress”, “Sync now”, sentence case for controls. Keep
  directions and the selected Plex account visible beside each Silo profile.
  Preserve host/plugin boundaries: global credentials remain in Silo's native
  plugin configuration form, not in a duplicate page form.
- Before visual sign-off, inspect the plugin page in a browser at desktop and
  phone widths and in both Cinema Dark and Cinema Light. Mark any screenshots
  using fixtures as simulated; never describe them as a production connection.

## Tests

- Mirror production ownership in test file names (`plex_accounts.go` →
  `plex_accounts_test.go`, `admin_page.go` → `admin_page_test.go`). Do not add
  catch-all files such as `audit_regression_test.go` or `misc_test.go`; add a
  regression scenario to the test file that owns the behavior.
- Name tests after the invariant they protect (`TestWatchSyncApplyUnwatched`),
  not after the full scenario (`...WhenPlexHasANewerPlayAnd...`). Use subtests
  for the scenarios that vary the same invariant.
- Prefer a table with `t.Run` when several cases exercise one behavior. Keep
  independent behaviors in separate test functions; do not build one giant
  table just to reduce the test count.
- Shared fixtures live in `provider/helpers_test.go`: the in-memory Silo host,
  `newLiveServer`, `watchSyncTestEvent`, `historyFixtureTransport`,
  `adminRequest`, and the Plex delivery helpers. Prefer `httptest`, typed fakes
  and fixed clocks; add `t.Helper()` to helpers and use `t.Cleanup`/`t.TempDir`.
- Unit tests must not sleep, use the real clock, depend on execution order, or
  call Plex/Silo. Assert the observable effect (no extra read, no write, result
  code, preserved date), not only that an error is nil.
- Keep a regression test when it detects a distinct failure mode. Remove or
  merge it only after the same behavior is covered at the same layer.
- `provider/ui_preview_test.go` is a `ui_preview`-tagged manual harness. It is
  not part of `go test ./...`; use it only for visual inspection with fixtures.

## Validation

Run the checks relevant to the change before opening a pull request:

```sh
gofmt -w <changed-go-files>
go test ./...
go test -race ./...
go vet ./...
go build ./...
go mod verify
staticcheck ./...
golangci-lint run ./...
make admin-assets
make admin-test
git diff --check
```

For frontend changes, also run `make admin-assets` and inspect the generated
JavaScript diff. `make build-all` builds the Linux `amd64` and `arm64` plugin
artifacts. Do not commit generated binaries from `dist/`.

## Release

Maintainers cut releases from a commit that sets the same version in
`manifest.json` and `main.go`. `TestVersionMatchesManifest` fails when those
drift.

1. Update `manifest.json` and `main.go` to the release version.
2. Add the release entry to `CHANGELOG.md`.
3. Merge the version bump to `main`.
4. Tag that exact commit on `main`:

   ```sh
   git switch main
   git pull --ff-only
   git tag v0.2.0
   git push origin v0.2.0
   ```

The `Release` workflow calls the shared
`Silo-Server/.github` plugin release workflow. It builds and signs both Linux
binaries, publishes `plugin-linux-amd64`, `plugin-linux-arm64`,
`checksums.txt` and `plugin.sigstore.json`, and asks the Community catalog to
pick up a full release. A prerelease tag publishes a prerelease and must not
notify the catalog. Catalog notification requires the
`SILO_PLUGINS_DISPATCH_TOKEN` secret and does not grant catalog approval.

The release workflow is a GitHub Actions reusable workflow. Do not publish
hand-built assets without checksums and provenance.

Verify a downloaded release:

```sh
sha256sum plugin-linux-amd64
gh attestation verify plugin-linux-amd64 --repo <owner>/<repository>
```

## Architecture references

`docs/architecture.md` describes runtime responsibilities and synchronization
flows. `docs/glossary.md` defines canonical product terms. Compatibility
limits are documented in `docs/operations.md`. User and operator documentation
starts at `docs/README.md`.

The project follows [Effective Go](https://go.dev/doc/effective_go), [Go Code
Review Comments](https://go.dev/wiki/CodeReviewComments), [Go documentation
comments](https://go.dev/doc/comment), and the [Go Modules
Reference](https://go.dev/ref/mod). The [Google Go Style
Guide](https://google.github.io/styleguide/go/) and [Uber Go Style
Guide](https://github.com/uber-go/guide) are supplementary review references,
not substitutes for Go conventions. The SDK version is pinned in `go.mod`.
