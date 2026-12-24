"""Regression coverage for the upstream-to-reviewed-core update boundary."""
import hashlib
import json
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import patch

OPENWRT = Path(__file__).resolve().parents[2] / "openwrt"
TRACKER = runpy.run_path(str(OPENWRT / "core-upstream.py"))
PACKAGER = runpy.run_path(str(OPENWRT / "core-updates-build.py"))


class CoreUpstreamTest(unittest.TestCase):
    def test_new_stable_source_is_pinned_and_equal_version_is_unchanged(self):
        baseline = json.loads((OPENWRT / "core-updates-sources.json").read_text())
        sha = "a" * 40
        repo = "https://api.github.com/repos/SagerNet/sing-box"
        source_url = "https://codeload.github.com/SagerNet/sing-box/tar.gz/" + sha
        responses = {
            repo + "/releases/latest": {"tag_name": "v99.0.0", "draft": False, "prerelease": False},
            repo + "/commits/v99.0.0": {"sha": sha},
            "https://api.github.com/repos/MetaCubeX/mihomo/releases/latest": {
                "tag_name": "v" + baseline["mihomo"]["upstream"], "draft": False, "prerelease": False,
            },
        }

        def fetch(url, _):
            return b"source" if url == source_url else json.dumps(responses[url]).encode()

        discover = TRACKER["discover"]
        received = discover(baseline, "nailink-cores-20261209-1", fetch)
        self.assertEqual(received["sources"]["mihomo"], baseline["mihomo"])
        new = received["sources"]["sing-box"]
        self.assertEqual(new["version"], "99.0.0-nailink.1")
        self.assertEqual(new["source_url"], source_url)
        self.assertEqual(new["source_sha256"], hashlib.sha256(b"source").hexdigest())
        self.assertIsNone(discover(received["sources"], "nailink-cores-20261209-2", fetch))
        responses[repo + "/releases/latest"]["prerelease"] = True
        with self.assertRaisesRegex(ValueError, "official stable release"):
            discover(baseline, "nailink-cores-20261209-3", fetch)

    def test_catalog_requires_both_abis_and_existing_core_hashes(self):
        baseline = json.loads((OPENWRT / "core-updates.json").read_text())
        sources = json.loads((OPENWRT / "core-updates-sources.json").read_text())
        sources["sing-box"]["version"] = "99.0.0-nailink.1"
        plan = {"sources": sources, "release": "nailink-cores-20261209-1"}
        with tempfile.TemporaryDirectory() as temp:
            archives = Path(temp)
            for arch, cpu in (("amd64", "x86_64"), ("arm64", "arm64")):
                (archives / f"nailink-sing-box-99.0.0-nailink.1-{cpu}.tar.gz").write_bytes(cpu.encode())
                asset = baseline["engines"]["mihomo"]["assets"][arch]
                (archives / asset["archive"]).write_bytes(cpu.encode())
                asset["sha256"] = hashlib.sha256(cpu.encode()).hexdigest()
            create = TRACKER["candidate_catalog"]
            catalog = create(plan, baseline, archives)
            self.assertEqual(catalog["engines"]["sing-box"]["version"], sources["sing-box"]["version"])
            self.assertEqual(catalog["engines"]["mihomo"], baseline["engines"]["mihomo"])
            (archives / catalog["engines"]["sing-box"]["assets"]["arm64"]["archive"]).unlink()
            with self.assertRaises(FileNotFoundError):
                create(plan, baseline, archives)
            (archives / catalog["engines"]["sing-box"]["assets"]["arm64"]["archive"]).write_bytes(b"recreated")
            (archives / catalog["engines"]["mihomo"]["assets"]["arm64"]["archive"]).write_bytes(b"modified")
            with self.assertRaisesRegex(ValueError, "Rebuilt approved core differs"):
                create(plan, baseline, archives)

    def test_install_fixture_uses_pinned_archive_not_moving_catalog(self):
        builder = runpy.run_path(str(OPENWRT / "build-universal.py"))
        pin = b"pinned install"
        rows = [("mihomo", "x86_64", "stable-base", "pinned.tar.gz", hashlib.sha256(pin).hexdigest())]
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            archives, cache = root / "updates", root / "install"
            archives.mkdir()
            candidate = archives / "newer.tar.gz"
            candidate.write_bytes(b"verified candidate")

            def download(argv, check):
                self.assertTrue(check)
                self.assertEqual(argv[-1], builder["RELEASE"] + "/stable-base/pinned.tar.gz")
                Path(argv[argv.index("-o") + 1]).write_bytes(pin)

            with patch.dict(builder["core_files"].__globals__, pinned_cores=lambda: rows), \
                    patch("subprocess.run", side_effect=download) as fetch:
                get = TRACKER["install_archive"]
                path = get(builder, "mihomo", "x86_64", archives, cache)
                self.assertEqual(path.read_bytes(), pin)
                self.assertEqual(path.parent, cache)
                self.assertEqual(list(archives.iterdir()), [candidate])
                self.assertEqual(candidate.read_bytes(), b"verified candidate")
                local = archives / "pinned.tar.gz"
                local.write_bytes(pin)
                self.assertEqual(get(builder, "mihomo", "x86_64", archives, cache), local)
                local.write_bytes(b"wrong content")
                with self.assertRaisesRegex(ValueError, "checksum mismatch"):
                    get(builder, "mihomo", "x86_64", archives, cache)
                with self.assertRaisesRegex(ValueError, "outside"):
                    get(builder, "mihomo", "x86_64", archives, archives / "cache")
                fetch.assert_called_once()

    def test_gateway_keeps_install_and_upgrade_fixtures_separate(self):
        workflow = (OPENWRT.parent / ".github/workflows/openwrt.yml").read_text()
        self.assertIn("core-upstream.py install-archive --engine mihomo", workflow)
        self.assertIn('DAED_TEST_MIHOMO_ARCHIVE="$mihomo_archive"', workflow)
        self.assertIn('DAED_TEST_CORE_UPDATES="$GITHUB_WORKSPACE/.build/reviewed-cores"', workflow)

    def test_reality_patch_accepts_upstream_without_the_legacy_filter(self):
        source = (
            "\terr := uConn.BuildHandshakeState()\n"
            "\tkeyShareKeys := uConn.HandshakeState.State13.KeyShareKeys\n"
            "\tecdheKey := keyShareKeys.Ecdhe\n"
        )
        patch = PACKAGER["patch_reviewed_reality"]
        patched = patch(source)
        self.assertEqual(patched.count("uConn.BuildHandshakeState()"), 1)
        self.assertIn("ecdheKey = keyShareKeys.MlkemEcdhe", patched)
        with self.assertRaisesRegex(ValueError, "Unexpected upstream REALITY implementation"):
            patch(source.replace("uConn.BuildHandshakeState()", "differentCall()"))
