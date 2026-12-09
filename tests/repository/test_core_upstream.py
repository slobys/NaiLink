"""Regression coverage for the upstream-to-reviewed-core update boundary."""
import hashlib
import json
from pathlib import Path
import runpy
import tempfile
import unittest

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
