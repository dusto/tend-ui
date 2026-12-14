#!/usr/bin/env python3
"""Build a cgo tend-ui binary for a target OS/arch and package a .tar.gz archive (G-0011 R3, G-0012 R1)."""

from __future__ import annotations

import argparse
import os
import platform
import subprocess
import sys
import tarfile
import tempfile
from collections.abc import Mapping
from pathlib import Path

ALLOWED_TARGETS = {
    ("linux", "amd64"),
    ("linux", "arm64"),
    ("darwin", "amd64"),
    ("darwin", "arm64"),
}
DARWIN_LIPO_ARCH = {
    "amd64": "x86_64",
    "arm64": "arm64",
}
HOST_ARCH_MAP = {
    "x86_64": "amd64",
    "amd64": "amd64",
    "arm64": "arm64",
    "aarch64": "arm64",
}
VERSION_SYMBOL = "github.com/dusto/tend-ui/internal/version.Version"


def archive_filename(version: str, target_os: str, target_arch: str) -> str:
    """Return canonical archive name tend-ui_<version>_<os>_<arch>.tar.gz."""
    clean_ver = version.lstrip("v").strip()
    if not clean_ver:
        raise ValueError("RELEASE_VERSION must not be empty")
    if (target_os, target_arch) not in ALLOWED_TARGETS:
        raise ValueError(f"unsupported target {target_os}/{target_arch}")
    return f"tend-ui_{clean_ver}_{target_os}_{target_arch}.tar.gz"


def build_env(
    base_env: Mapping[str, str],
    target_os: str,
    target_arch: str,
) -> dict[str, str]:
    """Construct cgo build environment, adding Xcode -arch flags for darwin/amd64."""
    if (target_os, target_arch) not in ALLOWED_TARGETS:
        raise ValueError(f"unsupported target {target_os}/{target_arch}")

    env = dict(base_env)
    env["CGO_ENABLED"] = "1"
    env["GOOS"] = target_os
    env["GOARCH"] = target_arch

    if target_os == "darwin":
        arch_flag = f"-arch {DARWIN_LIPO_ARCH[target_arch]}"
        for var in ("CGO_CFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS"):
            existing = env.get(var, "").strip()
            env[var] = f"{existing} {arch_flag}".strip()

    return env


def is_native_target(
    target_os: str,
    target_arch: str,
    host_system: str | None = None,
    host_machine: str | None = None,
) -> bool:
    """Return True if the target binary can execute natively on the current runner."""
    sys_name = (host_system or platform.system()).lower()
    mach_name = (host_machine or platform.machine()).lower()
    return sys_name == target_os and HOST_ARCH_MAP.get(mach_name) == target_arch


def package_archive(
    binary_path: Path,
    archive_path: Path,
    extra_files: list[Path],
) -> None:
    """Create a deterministic tar.gz archive containing tend-ui and doc files."""
    archive_path.parent.mkdir(parents=True, exist_ok=True)
    members: list[tuple[str, Path, int]] = [("tend-ui", binary_path, 0o755)]
    for path in sorted(extra_files, key=lambda p: p.name):
        if path.is_file():
            members.append((path.name, path, 0o644))

    with tarfile.open(archive_path, "w:gz", compresslevel=9) as tar:
        for arcname, src_path, mode in sorted(members, key=lambda item: item[0]):
            info = tar.gettarinfo(str(src_path), arcname=arcname)
            info.mode = mode
            info.uid = 0
            info.gid = 0
            info.uname = ""
            info.gname = ""
            info.mtime = 0
            with src_path.open("rb") as handle:
                tar.addfile(info, handle)


def verify_darwin_arch(binary_path: Path, target_arch: str) -> None:
    """Assert Mach-O binary architecture using lipo -archs on macOS."""
    expected = DARWIN_LIPO_ARCH[target_arch]
    result = subprocess.run(
        ["lipo", "-archs", str(binary_path)],
        check=True,
        text=True,
        capture_output=True,
    )
    archs = result.stdout.strip().split()
    if expected not in archs:
        raise ValueError(f"expected Mach-O arch {expected!r}, got {archs!r}")


def verify_native_version(binary_path: Path, release_tag: str) -> None:
    """Smoke-test tend-ui --version on native runners without requiring a display."""
    result = subprocess.run(
        [str(binary_path), "--version"],
        check=True,
        text=True,
        capture_output=True,
    )
    output = result.stdout.strip()
    expected = f"tend-ui {release_tag}"
    if output != expected:
        raise ValueError(f"version smoke check failed: got {output!r}, want {expected!r}")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output-dir", default=os.environ.get("OUTPUT_DIR", "dist"))
    args = parser.parse_args(argv)

    try:
        target_os = os.environ.get("TARGET_OS", "").strip()
        target_arch = os.environ.get("TARGET_ARCH", "").strip()
        release_tag = os.environ.get("RELEASE_TAG", "").strip()
        release_version = os.environ.get("RELEASE_VERSION", "").strip() or release_tag.lstrip("v")

        if not release_tag:
            raise ValueError("RELEASE_TAG environment variable is required")

        archive_name = archive_filename(release_version, target_os, target_arch)
        archive_path = Path(args.output_dir) / archive_name
        env = build_env(os.environ, target_os, target_arch)
        ldflags = f"-s -w -X {VERSION_SYMBOL}={release_tag}"

        with tempfile.TemporaryDirectory() as tmpdir:
            binary_path = Path(tmpdir) / "tend-ui"
            print(f"Building tend-ui {release_tag} for {target_os}/{target_arch}...")
            subprocess.run(
                ["go", "build", "-trimpath", "-ldflags", ldflags, "-o", str(binary_path), "."],
                check=True,
                env=env,
            )

            if target_os == "darwin":
                verify_darwin_arch(binary_path, target_arch)
            if is_native_target(target_os, target_arch):
                verify_native_version(binary_path, release_tag)

            extra_files = [p for p in (Path("README.md"), Path("LICENSE")) if p.is_file()]
            package_archive(binary_path, archive_path, extra_files)
            print(f"Packaged {archive_path}")
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        detail = exc.stderr.strip() if isinstance(exc, subprocess.CalledProcessError) and exc.stderr else str(exc)
        print(f"::error::{detail}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
