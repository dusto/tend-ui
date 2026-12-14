# Releasing

Releases are built and published by `.github/workflows/release.yml` on any `v*`
SemVer tag (pre-1.0 `v0.x` tags are marked prerelease):

- **Prebuilt cgo archives** for all four Unix targets:
  - `tend-ui_<ver>_linux_amd64.tar.gz` (Ubuntu / GTK 3 + WebKitGTK 4.1)
  - `tend-ui_<ver>_linux_arm64.tar.gz` (Ubuntu arm64 / GTK 3 + WebKitGTK 4.1)
  - `tend-ui_<ver>_darwin_amd64.tar.gz` (macOS Intel x86_64 / WebKit)
  - `tend-ui_<ver>_darwin_arm64.tar.gz` (macOS Apple Silicon / WebKit)
- **Version stamping**: `internal/version.Version` is stamped via `-ldflags`
  (`tend-ui --version`).
- **Integrity & provenance**: SHA-256 `checksums.txt` plus GitHub Artifact
  Attestations (`actions/attest-build-provenance`) for all four archives and
  `checksums.txt`.

> Note: macOS binaries currently ship unsigned (not notarized with an Apple
> Developer certificate).

## Prerequisite: pin a tagged `github.com/dusto/tend` version

`tend-ui` releases **must** pin a tagged `github.com/dusto/tend` version in
`go.mod` (never a Go pseudo-version or local `replace`). The `release` workflow
enforces this via `.github/scripts/check_tend_pin.py`.

When `tend-ui` depends on newer `tend/api` or `tend/client` changes:

1. Cut a `v*` release tag in `dusto/tend` first.
2. Update `go.mod` in `tend-ui` and merge that PR:

   ```sh
   GOWORK=off go get github.com/dusto/tend@v0.2.0
   GOWORK=off go mod tidy
   python3 .github/scripts/check_tend_pin.py
   ```

## 1. Merge a PR with a release label (the usual path)

Add one label to the PR before it merges:

| Label           | Bump  | Example         |
| --------------- | ----- | --------------- |
| `release:patch` | patch | v0.1.0 → v0.1.1 |
| `release:minor` | minor | v0.1.0 → v0.2.0 |
| `release:major` | major | v0.1.0 → v1.0.0 |

On merge, the `tag` workflow runs `.github/scripts/tag_release.py` to compute
the next `vX.Y.Z` tag, push it, and dispatch `release.yml`.

> One-time setup: create the labels in the repo:
> `gh label create release:patch release:minor release:major`

## 2. Trigger manually

Run the **tag** workflow from the Actions tab (or
`gh workflow run tag.yml -f bump=minor`) with a bump level.

## 3. Push a tag yourself

```sh
git tag -a v0.1.0 -m "Release v0.1.0"
git push origin v0.1.0
```

To re-run a release for an existing tag, dispatch the **release** workflow with
that tag selected as the ref.

## Verify published artifacts

```sh
gh attestation verify tend-ui_0.1.0_linux_amd64.tar.gz --repo dusto/tend-ui
gh attestation verify checksums.txt --repo dusto/tend-ui
```

## Validate locally

```sh
python3 -m unittest discover -s .github/scripts -p 'test_*.py' -v
python3 .github/scripts/check_tend_pin.py
make check
```
