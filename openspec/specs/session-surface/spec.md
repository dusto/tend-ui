# session-surface Specification

> Living spec: current observable behavior of the `tend-ui` webview shell, loopback
> HTTP/SSE adapter, and sandboxed artifact preview surface. Updated by folding OpenSpec
> changes in the same PR as code changes; Git history is its record.

## Purpose

Provide a rich visual surface for durable `tendd` sessions (timeline, diffs, markdown,
inline artifacts, approvals) as a peer client of `tendd` without adding HTTP or UI
responsibilities to the daemon.

## Requirements

### Requirement: Loopback-only tokenized UI adapter over shared daemon client
`tend-ui` SHALL connect to `tendd` over the Unix socket through the shared
`github.com/dusto/tend/client` package and SHALL serve its own UI fragments and SSE
event stream exclusively over an in-process `127.0.0.1` loopback HTTP server bound to a
random port and gated by a per-run unguessable path token. (Constrained by: G-0006 R1, G-0006 R2, G-0006 R3)

#### Scenario: Request without the per-run token is rejected
- **WHEN** an HTTP client requests a shell route without the active per-run path token
- **THEN** the loopback server rejects the request without exposing session data or daemon controls

#### Scenario: Live session events stream over SSE
- **WHEN** `tendd` publishes session or workspace events on subscribed streams
- **THEN** `tend-ui` forwards the rendered HTML fragments over SSE so the session timeline and approval queue update without polling

### Requirement: Sandboxed agent-authored previews isolated from privileged shell
`tend-ui` SHALL render agent-authored HTML/SVG/preview content from a separate loopback
origin confined to the target artifact directory with its own per-run token and cleanup
on exit, exposing zero daemon socket access or privileged shell APIs to previewed
content. (Constrained by: G-0006 R4, G-0006 R5)

#### Scenario: Preview content cannot reach shell endpoints or escape its artifact directory
- **WHEN** agent-authored HTML executes inside a preview iframe
- **THEN** it runs on a distinct loopback origin with no access to the privileged shell token or `tend.sock`
- **AND** path traversal outside the artifact root is refused
