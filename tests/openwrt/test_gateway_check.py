"""Run the standalone diagnostic in a disposable OpenWrt rootfs."""
import unittest

import test_router


class GatewayCheckTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        test_router.RouterTests.setUpClass()

    def setUp(self):
        self.router = test_router.RouterTests()
        self.router.setUp()
        self.addCleanup(self.router.tearDown)
        self.root = self.router.root
        self.router.write("/check.sh", (test_router.OPENWRT / "files/gateway-check").read_bytes())
        self.router.write("/usr/share/daed-router/version", "0.6.96-1\n")
        self.router.script("/www/cgi-bin/daed-router", "exit 1")
        self.router.script("/usr/libexec/daed/luci-proxy", "exit 1")
        self.config = self.router.write("/etc/config/uhttpd", """config uhttpd 'main'
 option home '/www'
 option cgi_prefix '/cgi-bin'
 list listen_http '0.0.0.0:80'
 list listen_https '127.0.0.1:8443'
""")
        self.curl = self.router.script("/usr/sbin/curl", """echo "$*" >> /tmp/calls
case "$*" in
 *https://*) cat /tmp/https ;;
 *) cat /tmp/http ;;
esac""")

    def check(self, expected):
        before = self.config.read_bytes()
        result = self.router.run_router("/bin/sh", "/check.sh")
        self.assertEqual(result.returncode, expected, result.stdout + result.stderr)
        self.assertEqual(before, self.config.read_bytes())
        self.assertFalse((self.root / "tmp/service-calls").exists())
        self.assertNotIn("PRIVATE", result.stdout + result.stderr)
        return result.stdout

    def test_missing_non_file_and_non_executable_are_local_failures(self):
        entry = self.root / "www/cgi-bin/daed-router"
        entry.unlink()
        self.assertIn("cgi=missing", self.check(1))
        entry.mkdir()
        self.assertIn("cgi=invalid", self.check(1))
        (self.root / "usr/libexec/daed/luci-proxy").chmod(0o644)
        self.assertIn("luci_proxy=not_executable", self.check(1))
        self.assertFalse((self.root / "tmp/calls").exists())

    def test_only_expected_anonymous_response_proves_reachability(self):
        self.router.write("/tmp/http", "<html>PRIVATE</html>\n401")
        self.router.write("/tmp/https", '{"code":"session_expired"}\n401')
        out = self.check(0)
        self.assertIn("local_http=401 unconfirmed", out)
        self.assertIn("local_https=401 session_expired", out)
        calls = (self.root / "tmp/calls").read_text().splitlines()
        self.assertEqual(len(calls), 2)
        for call, origin in zip(calls, ["http://127.0.0.1:80", "https://127.0.0.1:8443"]):
            self.assertTrue(call.startswith("-q "))
            self.assertIn("--noproxy *", call)
            self.assertIn("--data {}", call)
            self.assertIn("Origin: " + origin, call)
            self.assertTrue(call.endswith(origin + "/cgi-bin/daed-router/session"))
            self.assertNotRegex(call, r"--location| -L\b|[Cc]ookie")

    def test_404_is_not_proof_of_missing_files(self):
        self.router.write("/tmp/http", "PRIVATE\n404")
        self.router.write("/tmp/https", "PRIVATE\n200")
        out = self.check(2)
        self.assertIn("cgi=executable luci_proxy=executable", out)
        self.assertIn("local_http=404 unconfirmed", out)
        self.assertIn("local_https=200 unconfirmed", out)

    def test_custom_config_is_not_disclosed_or_used_as_a_destination(self):
        self.config.write_text("""config uhttpd 'main'
 option home '/PRIVATE'
 option cgi_prefix '/PRIVATE'
 list listen_http 'PRIVATE:80'
 list listen_https '127.0.0.1:8443/PRIVATE'
""")
        self.assertIn("uhttpd_main_home=custom cgi_prefix=custom", self.check(2))
        self.assertFalse((self.root / "tmp/calls").exists())
        self.curl.unlink()
        self.assertIn("local_probe=skipped", self.check(2))
