"""Gateway recovery in a disposable OpenWrt rootfs. No production services."""
import hashlib
import unittest

import test_router
from test_opkg_rollback import archive


class GatewayRepairTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        test_router.RouterTests.setUpClass()

    def fixture(self, fmt="ipk"):
        case = test_router.RouterTests()
        case.setUp()
        self.addCleanup(case.tearDown)
        # On 25.12 the real apk precedes the simulated /bin managers in PATH.
        (case.root / "usr/bin/apk").unlink(missing_ok=True)
        if fmt == "apk":
            case.use_apk()
            case.write("/etc/apk/arch", (case.root / "tmp/arch").read_text())
        return case

    def verify(self, case):
        cgi = case.root / "www/cgi-bin/daed-router"
        proxy = case.root / "usr/libexec/daed/luci-proxy"
        self.assertEqual(cgi.read_bytes(), (test_router.OPENWRT / "files/luci-cgi").read_bytes())
        self.assertEqual(cgi.stat().st_mode & 0o777, 0o755)
        self.assertEqual(proxy.readlink().as_posix(), "luci-proxy.bin")
        self.assertEqual(proxy.stat().st_mode & 0o777, 0o755)
        before = (cgi.stat().st_ino, proxy.lstat().st_ino)
        repeat = case.run_router("/bin/sh", "/usr/libexec/daed/repair-gateway")
        self.assertEqual(repeat.returncode, 0, repeat.stderr)
        self.assertEqual((cgi.stat().st_ino, proxy.lstat().st_ino), before)
        self.assertNotIn("已修复", repeat.stderr)

    def test_first_install_repairs_missing_files_and_wrong_permissions(self):
        for fmt in ("ipk", "apk"):
            with self.subTest(fmt=fmt):
                case = self.fixture(fmt)
                with (case.root / "fixtures/install").open("a") as f:
                    f.write("\nrm /www/cgi-bin/daed-router /usr/libexec/daed/luci-proxy\n"
                            "chmod 0644 /usr/libexec/daed/luci-proxy.bin\n")
                result = case.install("--install")
                self.assertEqual(result.returncode, 0, result.stderr)
                self.verify(case)
                self.assertFalse((case.root / "tmp/autostart").exists())

    def test_same_version_noop_package_manager_and_read_only_modes(self):
        for fmt in ("ipk", "apk"):
            with self.subTest(fmt=fmt):
                case = self.fixture(fmt)
                case.managed(running=False)
                case.script("/fixtures/install", "exit 0")
                case.write("/tmp/autostart", "")
                cfg = case.root / "etc/config/daed"
                before = cfg.read_bytes()
                db = case.write("/etc/daed/wing.db", "nodes, subscriptions and groups")
                cgi = case.root / "www/cgi-bin/daed-router"
                cgi.chmod(0o644)
                proxy = case.root / "usr/libexec/daed/luci-proxy"
                proxy.unlink()
                for flag in ("--check", "--dry-run"):
                    result = case.install(flag)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertFalse(proxy.exists())
                    self.assertEqual(cgi.stat().st_mode & 0o777, 0o644)
                result = case.install("--install")
                self.assertEqual(result.returncode, 0, result.stderr)
                self.verify(case)
                self.assertEqual(cfg.read_bytes(), before)
                self.assertEqual(db.read_text(), "nodes, subscriptions and groups")
                self.assertTrue((case.root / "tmp/autostart").exists())
                self.assertFalse((case.root / "tmp/daemon-running").exists())

    def test_missing_private_files_recovered_only_from_verified_package(self):
        case = self.fixture()
        case.managed(running=False)
        case.script("/fixtures/install", "exit 0")
        private = ["usr/libexec/daed/luci-proxy.bin", "usr/share/daed-router/luci-proxy.sha256",
                   "usr/libexec/daed/repair-gateway", "usr/libexec/daed/gateway-check"]
        files = {"./" + name: (case.root / name).read_bytes() for name in private}
        files["./etc/config/daed"] = b"must not be extracted over user settings"
        before = (case.root / "etc/config/daed").read_bytes()
        package = case.write("/assets/runtime.ipk", archive({"./data.tar.gz": archive(files)}))
        for name in private:
            (case.root / name).unlink()
        result = case.install("--install")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Checksum mismatch", result.stderr)
        self.assertTrue(all(not (case.root / name).exists() for name in private))
        manifest = case.root / "assets/manifest.tsv"
        lines = manifest.read_text().splitlines()
        row = lines[1].split("\t")
        row[4] = hashlib.sha256(package.read_bytes()).hexdigest()
        lines[1] = "\t".join(row)
        manifest.write_text("\n".join(lines) + "\n")
        result = case.install("--install")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.verify(case)
        self.assertEqual((case.root / "etc/config/daed").read_bytes(), before)
        for name in private:
            self.assertEqual((case.root / name).read_bytes(), files["./" + name])

    def test_postinst_rejects_untrusted_targets_and_never_rewrites_shared_web_settings(self):
        case = self.fixture()
        case.managed()
        config = case.write("/etc/config/uhttpd", "config uhttpd 'main'\n option home '/custom'\n")
        original = config.read_bytes()
        entry = case.root / "www/cgi-bin/daed-router"
        entry.unlink()
        entry.symlink_to("/etc/config/uhttpd")
        recipe = (test_router.OPENWRT / "Makefile").read_text()
        script = recipe.split("define Package/luci-app-daed-router/postinst\n")[1].split("\nendef")[0]
        case.write("/postinst", script.replace("$$", "$"))
        self.assertNotEqual(case.run_router("/bin/sh", "/postinst").returncode, 0)
        self.assertEqual(config.read_bytes(), original)
        entry.unlink()
        case.script("/www/cgi-bin/daed-router", "touch /tmp/untrusted")
        result = case.run_router("/bin/sh", "/postinst")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((case.root / "tmp/untrusted").exists())
        self.verify(case)
        self.assertEqual(config.read_bytes(), original)

    def test_bad_payload_and_unexpected_cgi_reply_do_not_pass(self):
        case = self.fixture()
        case.managed()
        payload = case.script("/usr/libexec/daed/luci-proxy.bin", "touch /tmp/untrusted; echo 'Status: 200 OK'")
        def repair():
            return case.run_router("/bin/sh", "/usr/libexec/daed/repair-gateway")
        self.assertNotEqual(repair().returncode, 0)
        self.assertFalse((case.root / "tmp/untrusted").exists())
        case.write("/usr/share/daed-router/luci-proxy.sha256", hashlib.sha256(payload.read_bytes()).hexdigest())
        self.assertIn("授权响应异常", repair().stderr)
