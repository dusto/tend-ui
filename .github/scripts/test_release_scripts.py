"""Unit tests for tend-ui .github/scripts release automation (G-0012 R2)."""

from __future__ import annotations

import hashlib
import os
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import build_release_archive
import check_tend_pin
import publish_release
import tag_release
import verify_release_tag


class TagReleaseTests(unittest.TestCase):
    def test_determine_bump_precedence(self) -> None:
        self.assertEqual(tag_release.determine_bump("workflow_dispatch", "minor", []), "minor")
        self.assertEqual(
            tag_release.determine_bump("pull_request", "", ["release:patch", "release:major"]),
            "major",
        )
        self.assertEqual(
            tag_release.determine_bump("pull_request", "", ["release:patch", "release:minor"]),
            "minor",
        )
        self.assertEqual(
            tag_release.determine_bump("pull_request", "", ["release:patch"]),
            "patch",
        )
        with self.assertRaises(ValueError):
            tag_release.determine_bump("pull_request", "", ["docs"])

    def test_compute_next_tag(self) -> None:
        self.assertEqual(tag_release.compute_next_tag([], "minor"), ("v0.0.0", "v0.1.0"))
        self.assertEqual(
            tag_release.compute_next_tag(["v0.1.0", "v0.2.3", "v0.10.0"], "patch"),
            ("v0.10.0", "v0.10.1"),
        )


class VerifyReleaseTagTests(unittest.TestCase):
    def test_parse_release_tag(self) -> None:
        self.assertEqual(verify_release_tag.parse_release_tag("v0.1.0"), ("0.1.0", True))
        self.assertEqual(verify_release_tag.parse_release_tag("v1.0.0-rc.1"), ("1.0.0-rc.1", True))
        self.assertEqual(verify_release_tag.parse_release_tag("v1.2.3"), ("1.2.3", False))
        with self.assertRaises(ValueError):
            verify_release_tag.parse_release_tag("0.1.0")


class CheckTendPinTests(unittest.TestCase):
    def test_accepts_tagged_semver(self) -> None:
        go_mod = """
module github.com/dusto/tend-ui

go 1.26.3

replace github.com/webview/webview_go => ./third_party/webview_go

require (
\tgithub.com/dusto/tend v0.2.0
)
"""
        self.assertEqual(check_tend_pin.validate_go_mod_content(go_mod), "v0.2.0")

    def test_accepts_single_line_require_with_comment(self) -> None:
        go_mod = "module github.com/dusto/tend-ui\nrequire github.com/dusto/tend v1.0.0 // indirect\n"
        self.assertEqual(check_tend_pin.validate_go_mod_content(go_mod), "v1.0.0")

    def test_rejects_pseudo_versions(self) -> None:
        for pseudo in (
            "v0.1.1-0.20260831131238-93fa494c7710",
            "v0.0.0-20260831131238-93fa494c7710",
            "v0.2.0-rc.1.0.20260831131238-93fa494c7710",
        ):
            go_mod = f"module github.com/dusto/tend-ui\nrequire (\n\tgithub.com/dusto/tend {pseudo}\n)\n"
            with self.assertRaises(ValueError, msg=f"expected rejection for {pseudo}"):
                check_tend_pin.validate_go_mod_content(go_mod)

    def test_rejects_replace_directive_for_tend(self) -> None:
        go_mod = """
module github.com/dusto/tend-ui
replace github.com/dusto/tend => ../tend
require github.com/dusto/tend v0.2.0
"""
        with self.assertRaises(ValueError):
            check_tend_pin.validate_go_mod_content(go_mod)

    def test_rejects_missing_tend_require(self) -> None:
        with self.assertRaises(ValueError):
            check_tend_pin.validate_go_mod_content("module github.com/dusto/tend-ui\n")


class BuildReleaseArchiveTests(unittest.TestCase):
    def test_archive_filename(self) -> None:
        self.assertEqual(
            build_release_archive.archive_filename("v0.1.0", "darwin", "amd64"),
            "tend-ui_0.1.0_darwin_amd64.tar.gz",
        )
        with self.assertRaises(ValueError):
            build_release_archive.archive_filename("0.1.0", "windows", "amd64")

    def test_build_env_sets_xcode_arch_flags_on_darwin(self) -> None:
        env = build_release_archive.build_env({"CGO_CFLAGS": "-O2"}, "darwin", "amd64")
        self.assertEqual(env["CGO_ENABLED"], "1")
        self.assertEqual(env["GOOS"], "darwin")
        self.assertEqual(env["GOARCH"], "amd64")
        self.assertEqual(env["CGO_CFLAGS"], "-O2 -arch x86_64")
        self.assertEqual(env["CGO_CXXFLAGS"], "-arch x86_64")
        self.assertEqual(env["CGO_LDFLAGS"], "-arch x86_64")

    def test_build_env_linux_does_not_add_darwin_arch(self) -> None:
        env = build_release_archive.build_env({}, "linux", "arm64")
        self.assertEqual(env["CGO_ENABLED"], "1")
        self.assertEqual(env["GOOS"], "linux")
        self.assertEqual(env["GOARCH"], "arm64")
        self.assertNotIn("CGO_CFLAGS", env)

    def test_is_native_target(self) -> None:
        self.assertTrue(build_release_archive.is_native_target("linux", "amd64", "Linux", "x86_64"))
        self.assertTrue(build_release_archive.is_native_target("linux", "arm64", "Linux", "aarch64"))
        self.assertTrue(build_release_archive.is_native_target("darwin", "arm64", "Darwin", "arm64"))
        self.assertFalse(build_release_archive.is_native_target("darwin", "amd64", "Darwin", "arm64"))

    def test_package_archive_contents_and_modes(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            binary = tmp / "tend-ui"
            binary.write_bytes(b"fake-binary")
            readme = tmp / "README.md"
            readme.write_text("# tend-ui\n", encoding="utf-8")
            license_file = tmp / "LICENSE"
            license_file.write_text("MIT\n", encoding="utf-8")
            archive = tmp / "dist" / "tend-ui_0.1.0_linux_amd64.tar.gz"

            build_release_archive.package_archive(binary, archive, [readme, license_file])

            with tarfile.open(archive, "r:gz") as tar:
                names = tar.getnames()
                self.assertEqual(names, ["LICENSE", "README.md", "tend-ui"])
                self.assertEqual(tar.getmember("tend-ui").mode, 0o755)
                self.assertEqual(tar.getmember("README.md").mode, 0o644)


class PublishReleaseTests(unittest.TestCase):
    def test_verify_archives_present_and_write_checksums(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            dist = Path(tmpdir)
            expected = publish_release.expected_archive_names("0.1.0")
            self.assertEqual(len(expected), 4)
            for name in expected:
                (dist / name).write_bytes(f"payload:{name}".encode("utf-8"))

            archives = publish_release.verify_archives_present(dist, "0.1.0")
            checksums_file = dist / "checksums.txt"
            content = publish_release.write_checksums(archives, checksums_file)
            lines = content.strip().splitlines()
            self.assertEqual(len(lines), 4)
            first_digest, first_name = lines[0].split("  ")
            self.assertEqual(first_name, expected[0])
            self.assertEqual(
                first_digest,
                hashlib.sha256(f"payload:{expected[0]}".encode("utf-8")).hexdigest(),
            )

    def test_verify_archives_fails_when_target_missing(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            dist = Path(tmpdir)
            (dist / "tend-ui_0.1.0_linux_amd64.tar.gz").write_bytes(b"only-one")
            with self.assertRaises(ValueError):
                publish_release.verify_archives_present(dist, "0.1.0")

    def test_main_prepare_writes_checksums(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            dist = Path(tmpdir)
            for name in publish_release.expected_archive_names("0.1.0"):
                (dist / name).write_bytes(b"abc")
            env = {
                "RELEASE_TAG": "v0.1.0",
                "RELEASE_VERSION": "0.1.0",
                "PRERELEASE": "true",
            }
            with mock.patch.dict(os.environ, env, clear=False):
                rc = publish_release.main(["--prepare", "--dist-dir", str(dist)])
            self.assertEqual(rc, 0)
            self.assertTrue((dist / "checksums.txt").is_file())


if __name__ == "__main__":
    unittest.main()
