# Project context: tend-ui (standalone webview rich session UI)

- Role: standalone `webview_go` client of `tendd`; consumes `plugin_to_daemon` and
  `daemon_to_client` over `tend.sock` via `github.com/dusto/tend/client` per
  `../tend-planning/design/contracts/daemon-jsonrpc.md`.
- Constraints: accepted ADRs in `../tend-planning/adr/global/` (`G`) and
  `../tend-planning/adr/tend-ui/` (`U`) — this repo holds no ADRs (G-0001 R1).
  Cite by ID (`G-NNNN Rn`, `U-NNNN Rn`) in every proposal and spec.
- New permanent rules: open an ADR PR in `tend-planning` and decide it before writing code.
- Changes: draft in `openspec/changes/<id>/` during a PR; fold deltas into `openspec/specs/`
  and remove the change folder before merge.
- Work tracking: beads in `../tend-planning/.beads/` (`BEADS_DIR=../tend-planning/.beads bd ...`,
  label `repo:tend-ui`).
