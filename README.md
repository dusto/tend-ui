# tend-ui

The standalone **rich session surface** for [TEND](https://github.com/dusto/tend)
— a `webview` shell that attaches to the `tendd` daemon over its Unix socket as a peer
client and renders richer content than a terminal can: a live session timeline, tool
calls, diffs, inline artifacts, approvals, sandboxed HTML/SVG previews, and live
collaborative Markdown previews (`doc:*`).

`tend-ui` is not a second editor and is **not served by `tendd`**. The daemon stays a
pure local JSON-RPC runtime; `tend-ui` runs its own in-process loopback HTTP/SSE server
that adapts daemon JSON-RPC to HTML.

> **End-to-end guides:** See the [TEND User Documentation Hub](https://github.com/dusto/tend/blob/main/docs/README.md)
> ([Getting Started](https://github.com/dusto/tend/blob/main/docs/getting-started.md),
> [Configuration](https://github.com/dusto/tend/blob/main/docs/configuration.md),
> [Document Collaboration](https://github.com/dusto/tend/blob/main/docs/doc-collab.md),
> [Surfaces & Sandboxing](https://github.com/dusto/tend/blob/main/docs/surfaces-and-sandboxing.md)) for
> full-stack installation, daemon setup, and multi-agent collaboration workflows. This
> README covers `tend-ui` build, launch, and webview-specific features.

## Features

- **Live session timeline & activity feed:** Connects to `tendd` over `tend.sock` for
  the launch directory, auto-reconnecting if the daemon starts or restarts later.
- **Approvals & controls:** Review and approve/deny pending workspace approvals and
  follow active sessions alongside `tend.nvim`. Each approval card shows the same
  daemon-built summary as every other client: title, session, the agent's last
  message, risks, and the command or diff. When the agent offers them, the card also
  has "always allow" / "always deny" buttons (dashed outline); the agent keeps that
  standing rule. A failed answer stays on the card until dismissed.
- **Inline artifacts & preview sandbox:** Renders written-file artifacts inline and
  previews rich HTML/SVG artifacts inside a separate loopback origin (`sandbox="allow-scripts"`,
  strict CSP, in-memory capped at 256) with no path back to the shell, filesystem, or
  daemon (see [Optional Surfaces & Sandboxing](https://github.com/dusto/tend/blob/main/docs/surfaces-and-sandboxing.md#rich-webview-surface-tend-ui)).
- **Live collaborative document preview:** Open the `collab preview` view in the
  titlebar and attach a Markdown document (file path or `file://` URI, plus optional
  `doc:*` stream ID) to watch live rendered updates as you and agents collaborate in
  Neovim (see [Document Collaboration](https://github.com/dusto/tend/blob/main/docs/doc-collab.md)).

## Stack

- **webview_go** shell (WebKitGTK) — the desktop window.
- An in-process **loopback HTTP server** (`127.0.0.1`, random port, per-run token in the
  URL path) — the only thing the webview talks to.
- **htmx** + **SSE** for live updates, **Alpine.js** for local UI state, **templ** for
  type-safe Go HTML — all vendored/embedded, no JS build step.
- The shared **`github.com/dusto/tend/client`** package for the daemon socket.

## Install

Prebuilt binaries are published on [GitHub Releases](https://github.com/dusto/tend-ui/releases)
for Linux and macOS (`linux_amd64`, `linux_arm64`, `darwin_amd64` Intel, and
`darwin_arm64` Apple Silicon), along with SHA-256 `checksums.txt` and GitHub Artifact
Attestations.

> Because `tend-ui` uses cgo and a local `replace ./third_party/webview_go` directive in
> `go.mod`, `go install github.com/dusto/tend-ui@latest` is not supported — use a
> prebuilt release archive or build from a local checkout below.

1. Download `tend-ui_<ver>_<os>_<arch>.tar.gz` and `checksums.txt` from
   [Releases](https://github.com/dusto/tend-ui/releases).
2. Verify the checksum and SLSA build provenance attestation:

   ```sh
   sha256sum -c --ignore-missing checksums.txt
   gh attestation verify tend-ui_<ver>_<os>_<arch>.tar.gz --repo dusto/tend-ui
   ```

3. Extract `tend-ui` onto your `PATH` and verify the version:

   ```sh
   tar -xzf tend-ui_<ver>_<os>_<arch>.tar.gz -C ~/.local/bin tend-ui
   tend-ui --version
   ```

- **Linux runtime libraries:** Prebuilt Linux binaries dynamically link GTK 3 and
  WebKitGTK 4.1 (`gtk3` / `webkit2gtk-4.1` runtime packages must be installed).
- **macOS (unsigned binary):** macOS release binaries currently ship unsigned (not
  notarized). Before first launch, clear Gatekeeper's quarantine attribute:

  ```sh
  xattr -d com.apple.quarantine ~/.local/bin/tend-ui
  ```

  (Alternatively, allow `tend-ui` under **System Settings → Privacy & Security**.)

## Requirements (building from source)

- **Go 1.26+**, cgo enabled, and a C toolchain (`gcc`).
- **GTK 3** and **WebKitGTK 4.1** dev packages (Fedora:
  `gtk3-devel webkit2gtk4.1-devel`). The vendored `webview_go`
  (`third_party/webview_go`) carries the one-line `webkit2gtk-4.0 → 4.1`
  pkg-config change via a `go.mod` replace.
- [`templ`](https://templ.guide) only to regenerate templates
  (`go install github.com/a-h/templ/cmd/templ@latest`); the generated
  `*_templ.go` files are committed, so a plain build does not need it.

## Build & run

```sh
make build      # go build -o tend-ui .
make run        # build + launch the window
make test       # go test ./...
make js-test    # JS unit tests (Node built-in runner)
make lint       # golangci-lint
make generate   # regenerate templ + tidy
make check      # full pre-PR gate (mirrors CI)
```

Launch `tend-ui` from the repository directory you want to observe (it attaches to
`tendd` for the current working directory and reconnects automatically):

```sh
cd /path/to/your/repo
tend-ui
```

Set `TENDUI_DEBUG=1 tend-ui` to enable the WebKitGTK developer inspector.

Contributor standards and the pre-PR checklist live in [AGENTS.md](AGENTS.md).

## License

MIT — see [LICENSE](LICENSE).
