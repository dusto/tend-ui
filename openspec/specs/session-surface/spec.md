# session-surface Specification

> Living spec: current observable behavior of the `tend-ui` webview shell, loopback
> HTTP/SSE adapter, daemon-wide session rail, live timeline, and client controls.
> Updated by folding OpenSpec changes in the same PR as code changes; Git history is
> its record.

## Purpose

Provide a standalone rich visual surface (`webview_go`) for durable `tendd` sessions —
session list, live streaming timeline, rendered markdown, diffs, token/context usage,
tool-call jump index, and inline artifacts — as a peer client over `tend.sock` without
adding HTTP or UI concerns to `tendd`.

## Requirements

### Requirement: Standalone webview shell with main-thread affinity and opt-in inspector
`tend-ui` SHALL lock the OS thread (`runtime.LockOSThread()`) before initializing its
`webview_go` window (`1100x760`, titled `tend-ui`), SHALL disable the WebKitGTK
developer inspector unless `TENDUI_DEBUG` is non-empty, and SHALL cleanly close the
preview server, daemon clients, UI loopback server, and webview on exit.
(Constrained by: G-0006 R1, G-0006 R2)

#### Scenario: Debug inspector is off by default
- **WHEN** `tend-ui` launches without `TENDUI_DEBUG` set
- **THEN** the webview opens with developer inspector disabled

#### Scenario: Debug inspector enabled via environment
- **WHEN** `tend-ui` launches with `TENDUI_DEBUG=1`
- **THEN** the WebKitGTK developer inspector is enabled

### Requirement: Loopback-only tokenized UI server with embedded zero-build assets
`tend-ui` SHALL bind its privileged HTTP/SSE server exclusively on `127.0.0.1:0`
behind an unguessable per-run 16-byte (32-hex-char) path token (`/<token>/`), SHALL
return `404` for any request outside `/<token>/` or to unknown paths, and SHALL serve
vendored frontend assets (`app.css`, `htmx`, `htmx-ext-sse`, `alpine`, fonts,
`js/autoscroll.js`) from `go:embed` with no JS/TS build step.
(Constrained by: G-0006 R1, G-0006 R2, G-0006 R5)

#### Scenario: Request without the active per-run token is rejected
- **WHEN** an HTTP client requests `/` or any route with a missing or wrong token
- **THEN** the loopback server returns `404`

### Requirement: Peer daemon connections, reconnect, and cursor recovery
All daemon communication SHALL use `github.com/dusto/tend/client` over `tend.sock`
with `MinPluginToDaemon >= "0.8.0"`. Read paths (`bridge`, `timeline`, `session`)
SHALL register as non-prompt-capable observers, reconnect automatically on drop,
reset cursors on a new `daemon_epoch`, re-subscribe on `event.subscription_closed`,
and resume at `BoundarySeq` on `ErrCursorCompacted`.
(Constrained by: G-0002 R3, G-0006 R3, G-0007 R1)

#### Scenario: Daemon restart triggers clean replay
- **WHEN** `tendd` restarts with a new `daemon_epoch`
- **THEN** `tend-ui` resets `lastSeq` to `0` and replays from the start of the stream

#### Scenario: Compacted cursor resumes at summary boundary
- **WHEN** `events.subscribe` returns `ErrCursorCompacted` with `BoundarySeq`
- **THEN** `tend-ui` re-subscribes from `BoundarySeq` and renders the `summary` record as a collapsible block

### Requirement: Daemon-wide session rail and isolated session switching
`GET /<token>/sessions` SHALL list sessions across all workspaces (`session.list` with
empty `WorkspaceID`) grouped by workspace basename in first-seen order. When no
explicit session is selected, `timeline` SHALL auto-select the first `running` session
or else the first listed session. `POST /<token>/select` (requiring form param
`session`; `400` if missing, `405` on non-POST) SHALL switch the followed stream,
unsubscribe from the previous stream, drop stale in-flight events from prior streams,
reset coalesced buffers/usage/tool index, and broadcast an OOB timeline clear frame;
re-selecting the already-focused stream SHALL be a no-op.
(Constrained by: G-0006 R2, G-0006 R3)

#### Scenario: Switching sessions clears previous timeline state cleanly
- **WHEN** the user posts `POST /<token>/select` with a different session ID
- **THEN** `tend-ui` unsubscribes from the old stream, emits an OOB clear for `#timeline`, resets header usage and jump index, and replays the newly selected session

#### Scenario: Re-selecting the active session does not flicker or clear
- **WHEN** `POST /<token>/select` names the already-followed session on the same epoch
- **THEN** the timeline is not cleared or replayed

### Requirement: Live SSE timeline, chunk coalescing, safe markdown, and inline artifacts
`GET /<token>/timeline` SHALL stream pre-rendered HTML timeline blocks and OOB updates
over SSE (`event: item`, with 15s keepalive pings and non-blocking drop for full
64-item subscriber channels). Consecutive `agent_message_chunk` and
`agent_thought_chunk` events SHALL coalesce until the chunk kind changes or a discrete
event arrives. `tool_call_update` SHALL update status chips (`tcs-<id>`) when `Status`
is non-empty and refine tool name/args (`tcn-`/`tca-`/`tcd-`) via OOB swaps. Agent
markdown SHALL be rendered through GFM + `bluemonday` allowlist sanitization (stripping
raw HTML, scripts, images, and non-`http`/`https`/`mailto` links; keeping fenced
`mermaid` blocks as inert code). `artifact_written` events SHALL render inline in the
timeline where produced: `.svg`/`.html`/`.htm` (non-empty, non-truncated) via the
preview sandbox iframe, `.md`/`.markdown` via sanitized markdown, binary images as a
placeholder note, and other files as colorized unified diffs or raw code.
(Constrained by: G-0006 R4, G-0006 R5)

#### Scenario: Refined tool call arguments update an existing tool block in place
- **WHEN** `tool_call_update` arrives with populated `Name` or `RawInput` and empty `Status`
- **THEN** `tend-ui` swaps the tool name, summary, and details in place without blanking the existing status chip

#### Scenario: Untrusted HTML in assistant markdown is stripped
- **WHEN** an assistant message contains `<script>` tags or `javascript:` links
- **THEN** the rendered timeline HTML omits the unsafe tags and links

### Requirement: Usage header, client-side filters, jump index, and smart autoscroll
`GET /<token>/header` SHALL display latest-event-wins context fullness (warning at
`>= 80%`) and turn token usage, `GET /<token>/jump` SHALL index rendered tool calls
for smooth-scrolling to `#tc-<id>`, `GET /<token>/status` SHALL reflect workspace
bridge connectivity, Alpine.js filter tabs (`all`, `tool`, `edit`) SHALL filter
timeline entries client-side, and `autoscroll.js` SHALL pin scroll to the bottom only
while the viewport is within 80px of the bottom.
(Constrained by: G-0006 R5)

#### Scenario: Reading earlier timeline output pauses autoscroll
- **WHEN** the user scrolls more than 80px above the bottom of the timeline and new SSE items arrive
- **THEN** the scroll position remains anchored where the user is reading
