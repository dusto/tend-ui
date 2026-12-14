#!/usr/bin/env python3
"""Verify go.mod pins a tagged github.com/dusto/tend version (G-0011 R4)."""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

TEND_MODULE = "github.com/dusto/tend"
TAGGED_SEMVER_RE = re.compile(
    r"^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?$"
)
PSEUDO_VERSION_RE = re.compile(r"(?:^|[-.])\d{14}-[0-9a-f]{12}(?:\+incompatible)?$")


def validate_go_mod_content(content: str, module_path: str = TEND_MODULE) -> str:
    """Return the pinned version of module_path or raise ValueError if invalid."""
    in_require = False
    in_replace = False
    found_version: str | None = None

    for raw_line in content.splitlines():
        line = raw_line.split("//", 1)[0].strip()
        if not line:
            continue

        if line == ")":
            in_require = False
            in_replace = False
            continue

        if line.startswith("require ("):
            in_require = True
            continue
        if line.startswith("replace ("):
            in_replace = True
            continue

        if line.startswith("replace ") or in_replace:
            body = line[len("replace ") :].strip() if line.startswith("replace ") else line
            tokens = body.split()
            if tokens and tokens[0] == module_path:
                raise ValueError(
                    f"go.mod must not use a replace directive for {module_path} during release"
                )
            continue

        if line.startswith("require ") or in_require:
            body = line[len("require ") :].strip() if line.startswith("require ") else line
            tokens = body.split()
            if len(tokens) >= 2 and tokens[0] == module_path:
                found_version = tokens[1]

    if not found_version:
        raise ValueError(f"go.mod does not require {module_path}")

    if PSEUDO_VERSION_RE.search(found_version):
        raise ValueError(
            f"go.mod pins {module_path} at pseudo-version {found_version!r}; "
            "cut a tagged tend release first and pin vX.Y.Z before releasing tend-ui (G-0011 R4)"
        )

    if not TAGGED_SEMVER_RE.match(found_version):
        raise ValueError(
            f"go.mod pins {module_path} at non-SemVer version {found_version!r} (G-0011 R4)"
        )

    return found_version


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--go-mod",
        default="go.mod",
        help="Path to go.mod (default: go.mod)",
    )
    args = parser.parse_args(argv)

    try:
        content = Path(args.go_mod).read_text(encoding="utf-8")
        pinned = validate_go_mod_content(content)
        print(f"Verified tagged {TEND_MODULE} pin in {args.go_mod}: {pinned}")
    except (OSError, ValueError) as exc:
        print(f"::error::{exc}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
