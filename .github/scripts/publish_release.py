#!/usr/bin/env python3
"""Verify 4-target archives, generate checksums.txt, and publish GitHub Release (G-0011 R1, R3, R5)."""

from __future__ import annotations

import argparse
import hashlib
import os
import subprocess
import sys
from pathlib import Path

REQUIRED_TARGETS = (
    ("linux", "amd64"),
    ("linux", "arm64"),
    ("darwin", "amd64"),
    ("darwin", "arm64"),
)


def expected_archive_names(version: str) -> list[str]:
    """Return sorted archive filenames required for a tend-ui release."""
    clean_ver = version.lstrip("v").strip()
    if not clean_ver:
        raise ValueError("RELEASE_VERSION must not be empty")
    return sorted(
        f"tend-ui_{clean_ver}_{os_name}_{arch}.tar.gz"
        for os_name, arch in REQUIRED_TARGETS
    )


def verify_archives_present(dist_dir: Path, version: str) -> list[Path]:
    """Assert all four required Unix target archives exist in dist_dir."""
    expected = expected_archive_names(version)
    missing = [name for name in expected if not (dist_dir / name).is_file()]
    if missing:
        raise ValueError(f"missing required release archives in {dist_dir}: {', '.join(missing)}")
    return [dist_dir / name for name in expected]


def sha256_file(path: Path) -> str:
    """Return lowercase hex SHA-256 digest of a file."""
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(65536), b""):
            digest.update(chunk)
    return digest.hexdigest()


def write_checksums(archives: list[Path], checksums_path: Path) -> str:
    """Write standard sha256sum-compatible checksums.txt for sorted archives."""
    lines = [
        f"{sha256_file(path)}  {path.name}"
        for path in sorted(archives, key=lambda p: p.name)
    ]
    content = "\n".join(lines) + "\n"
    checksums_path.write_text(content, encoding="utf-8")
    return content


def release_exists(tag: str) -> bool:
    """Return True if a GitHub Release already exists for tag."""
    result = subprocess.run(
        ["gh", "release", "view", tag],
        text=True,
        capture_output=True,
    )
    return result.returncode == 0


def publish_github_release(
    tag: str,
    prerelease: bool,
    assets: list[Path],
) -> None:
    """Create or update the GitHub Release and upload all assets."""
    asset_args = [str(p) for p in assets]
    if release_exists(tag):
        print(f"Release {tag} already exists; uploading assets with --clobber")
        subprocess.run(
            ["gh", "release", "upload", tag, *asset_args, "--clobber"],
            check=True,
        )
        return

    cmd = [
        "gh",
        "release",
        "create",
        tag,
        *asset_args,
        "--title",
        tag,
        "--generate-notes",
    ]
    if prerelease:
        cmd.append("--prerelease")
    subprocess.run(cmd, check=True)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument(
        "--prepare",
        action="store_true",
        help="Verify all 4 target archives exist and write dist/checksums.txt",
    )
    mode.add_argument(
        "--publish",
        action="store_true",
        help="Create or update the GitHub Release with archives and checksums.txt",
    )
    parser.add_argument("--dist-dir", default=os.environ.get("DIST_DIR", "dist"))
    args = parser.parse_args(argv)

    try:
        release_tag = os.environ.get("RELEASE_TAG", "").strip()
        release_version = os.environ.get("RELEASE_VERSION", "").strip() or release_tag.lstrip("v")
        prerelease = os.environ.get("PRERELEASE", "false").strip().lower() == "true"
        dist_dir = Path(args.dist_dir)
        checksums_path = dist_dir / "checksums.txt"

        if not release_tag:
            raise ValueError("RELEASE_TAG environment variable is required")

        archives = verify_archives_present(dist_dir, release_version)
        if args.prepare:
            content = write_checksums(archives, checksums_path)
            print(f"Wrote {checksums_path}:\n{content}", end="")
        else:
            if not checksums_path.is_file():
                raise ValueError(f"{checksums_path} missing; run --prepare first")
            publish_github_release(release_tag, prerelease, [*archives, checksums_path])
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        detail = exc.stderr.strip() if isinstance(exc, subprocess.CalledProcessError) and exc.stderr else str(exc)
        print(f"::error::{detail}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
