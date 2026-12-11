# approvals-and-controls Specification

> Living spec: current observable behavior of interactive approval resolution, prompt
> dispatch, and session controls in `tend-ui`. Updated by folding OpenSpec changes in
> the same PR as code changes; Git history is its record.

## Purpose

Allow a human observing sessions in `tend-ui` to review and approve/deny pending
approvals for the focused session, send prompts, and cancel or stop the focused
session over a dedicated prompt-capable daemon connection.

## Requirements

### Requirement: Dedicated prompt-capable control client
Mutation RPCs (`approval.respond`, `agent.prompt`, `agent.cancel`, `agent.stop`) SHALL
use a dedicated lazily-dialed daemon client (`ClientID: "tend-ui-control"`,
`PromptCapable: true`, `MinPluginToDaemon: "0.8.0"`) separate from the read-only
observer connections, re-dialing automatically if the underlying connection closes.
(Constrained by: G-0003 R2, G-0006 R3)

#### Scenario: Control connection recovers after daemon disconnect
- **WHEN** the daemon socket drops and restarts before the user clicks Approve
- **THEN** `control.Controller` detects the closed connection, re-dials, re-registers, and completes the RPC

### Requirement: Approvals panel is strictly scoped to the focused session
`GET /<token>/approvals` SHALL fetch pending approvals via `approval.list` scoped to
the currently focused session (`tl.Current()`). When no session is focused, `tend-ui`
SHALL return an empty panel without calling `approval.list` (preventing unfocused
workspace-wide approvals from leaking into the panel). Approval cards SHALL render
diffs for `file_edit`, commands for `pane_run`, title + JSON input for `agent_tool`,
and kind-appropriate titles with Approve/Deny controls for `pane_open`,
`filesystem_access`, and `code_action`.
(Constrained by: G-0003 R2, G-0004 R1, G-0004 R2, G-0005 R1)

#### Scenario: No focused session returns an empty approvals panel
- **WHEN** `GET /<token>/approvals` is requested before any session is selected
- **THEN** `tend-ui` renders an empty panel and does not invoke `approval.list`

### Requirement: Approve and deny guard against cross-session or stale IDs
`POST /<token>/approve` and `POST /<token>/deny` SHALL require a non-empty
`approval_id` (`400` if missing; `405` on non-POST), SHALL verify `approval_id` belongs
to the currently focused session's pending approval list before invoking
`approval.respond`, and SHALL treat a foreign or already-resolved `approval_id` as a
safe no-op returning the refreshed focused-session panel. Daemon RPC errors SHALL
return `502 Bad Gateway`.
(Constrained by: G-0003 R2, G-0004 R2)

#### Scenario: Stale or foreign approval ID is ignored safely
- **WHEN** the user switches sessions and submits an `approval_id` from a different session
- **THEN** `tend-ui` does not call `approval.respond` and returns the refreshed approvals panel for the currently focused session

#### Scenario: Valid approval resolves and refreshes the panel
- **WHEN** `POST /<token>/approve` submits an active `approval_id` for the focused session
- **THEN** `tend-ui` calls `approval.respond` with `Approved: true` and returns the updated `ApprovalsPanel`

### Requirement: Non-blocking prompt submission and session lifecycle controls
`POST /<token>/prompt`, `POST /<token>/cancel`, and `POST /<token>/stop` SHALL require
a focused session (`400` if none; `405` on non-POST). `POST /<token>/prompt` SHALL
treat whitespace-only text as a `204 No Content` no-op without calling `tendd`; for
non-empty text it SHALL dispatch `agent.prompt` asynchronously and immediately return
`204 No Content` so streaming output renders over SSE. `POST /<token>/cancel` and
`POST /<token>/stop` SHALL call `agent.cancel` / `agent.stop` and return `204 No
Content`, or `502 Bad Gateway` on daemon RPC failure.
(Constrained by: G-0006 R2, G-0006 R3)

#### Scenario: Submitting a prompt does not block the HTTP handler
- **WHEN** the user submits non-empty prompt text via `POST /<token>/prompt`
- **THEN** `tend-ui` returns `204 No Content` immediately while the daemon turn runs in the background and streams events to `#timeline`

#### Scenario: Whitespace-only prompt is ignored
- **WHEN** `POST /<token>/prompt` is called with only spaces or newlines
- **THEN** `tend-ui` returns `204 No Content` and does not invoke `agent.prompt`
