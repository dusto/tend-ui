# artifact-preview-sandbox Specification

> Living spec: current observable behavior of the isolated artifact preview server in
> `tend-ui` (`internal/preview`). Updated by folding OpenSpec changes in the same PR as
> code changes; Git history is its record.

## Purpose

Render untrusted, agent-authored rich artifacts (`.html`, `.htm`, `.svg`) inside a
separate loopback origin with strict browser sandboxing so rendered content cannot
access the privileged `tend-ui` shell, its token, the local filesystem, or `tend.sock`.

## Requirements

### Requirement: Separate loopback origin and per-run token
`tend-ui` SHALL run a dedicated second loopback HTTP server on `127.0.0.1:0` (distinct
port and browser origin from `internal/ui`) gated by a 24-byte (48-hex-char) per-run
random path token (`/<token>/a/<32-hex-id>`). Every other path, invalid token, or
unknown artifact ID SHALL return `404`. The preview server SHALL hold no daemon client
and expose no shell routes. (Constrained by: G-0006 R4)

#### Scenario: Shell routes and unknown paths are absent on the preview origin
- **WHEN** a request hits the preview server at `/`, `/<token>/`, or `/<token>/approve`
- **THEN** the server responds `404`

### Requirement: Bounded in-memory artifact store with no filesystem access
The preview server SHALL store defensive copies of non-empty `.html`/`.htm`
(`text/html; charset=utf-8`) and `.svg` (`image/svg+xml`) `artifact_written` payloads
in memory keyed by unguessable 16-byte random hex IDs, capped at 256 entries with
oldest-first FIFO eviction, and SHALL never resolve paths against the local filesystem.
Empty media types or empty/truncated artifact contents SHALL NOT be registered.
(Constrained by: G-0006 R4, G-0006 R5)

#### Scenario: Path traversal cannot escape the preview store
- **WHEN** a client requests `/<token>/a/../../etc/passwd`
- **THEN** exact map lookup fails and the preview server responds `404`

#### Scenario: FIFO eviction bounds memory
- **WHEN** more than 256 preview artifacts are registered during a run
- **THEN** the oldest entry is evicted and subsequent requests for its ID return `404`

### Requirement: Strict sandbox response headers, iframe isolation, and cleanup
Every served preview response SHALL include `X-Content-Type-Options: nosniff`,
`Cache-Control: no-store`, and a restrictive `Content-Security-Policy` starting with
`sandbox allow-scripts; default-src 'none'; connect-src 'none'; form-action 'none';
base-uri 'none'; frame-src 'none'`. Timeline artifact cards SHALL embed previews via
`<iframe sandbox="allow-scripts" loading="lazy" referrerpolicy="no-referrer">` (never
`allow-same-origin`) alongside a `target="_blank" rel="noopener noreferrer"` external
browser link. Closing `tend-ui` SHALL shut down the preview listener and drop all
stored artifacts. (Constrained by: G-0006 R4, G-0006 R5)

#### Scenario: Preview iframe runs in an opaque origin without network or shell access
- **WHEN** an HTML artifact loads inside a timeline card's preview iframe
- **THEN** the response carries the strict sandbox CSP and `Cache-Control: no-store`
- **AND** the iframe lacks `allow-same-origin` so scripts cannot read the parent shell DOM or token
