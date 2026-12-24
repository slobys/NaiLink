"""Run against the same temporary outbound module as the router build."""
from pathlib import Path
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "openwrt"))
from runtime import vless_modfile


def main():
    core = Path(sys.argv[1]).resolve(strict=True) / "dae-core"
    if not (core / "component/outbound/dialer/router_ws_ready_test.go").is_file():
        raise SystemExit("Run openwrt/prepare-wing.py first")
    with tempfile.TemporaryDirectory(prefix="nailink-vless-test-") as tmp:
        modfile = vless_modfile(core, Path(tmp))
        subprocess.run(["go", "test", "-modfile=" + str(modfile), "-race", "-count=2",
                        "-run", "^TestRouterReadyTLS", "./component/outbound/dialer"], cwd=core, check=True)


if __name__ == "__main__":
    main()
