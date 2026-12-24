#!/usr/bin/env python3
"""Build a versioned static runtime and helpers for one reviewed CPU profile."""
import argparse
import json
import gzip
import hashlib
import os
from pathlib import Path
import re
import subprocess
import tempfile
import zipfile

from build import ARCHITECTURES, HERE, prepare_sdk, verify_elf


def vless_modfile(wing, stage):
    """Build from an isolated copy of the exact pinned outbound module.

    Its delayed TCP header callback writes the constructor's named return
    variable and emits an empty WS frame even after a normal first write.
    Keep server-first support, sharing the writer lock and onceWrite flag.
    Never edit the module cache, submodule go.mod, or upstream go.sum.
    """
    module = "github.com/olicesx/outbound"
    version = "v0.0.0-sticky-ip.0.20260421051008-8de5a31bdbe1"
    pin = f"replace github.com/daeuniverse/outbound => {module} {version}"
    mod = (wing / "go.mod").read_text()
    if mod.splitlines().count(pin) != 1:
        raise ValueError("Review VLESS timer fix for changed outbound version")
    path = stage / "router.mod"
    path.write_text(mod, newline="\n")
    path.with_suffix(".sum").write_bytes((wing / "go.sum").read_bytes())
    info = json.loads(subprocess.check_output(
        ["go", "mod", "download", "-modfile=" + str(path), "-json", module + "@" + version], cwd=wing))
    if info["Sum"] != "h1:HmxvqX/4f1RaaynWIM9IMWDQkTWfAVWsC4ogmryTjJo=":
        raise ValueError("Unrecognized outbound module")
    with zipfile.ZipFile(info["Zip"]) as archive:
        archive.extractall(stage)
    copy = stage / (module + "@" + version)
    source = copy / "protocol/vless/conn.go"
    raw = source.read_bytes()
    if hashlib.sha256(raw).hexdigest() != "6b0377c14fcb2279101874e2165e34a4ff9f7c44630f4f081c1263a1817933b6":
        raise ValueError("Unrecognized VLESS constructor")
    text = raw.decode()
    start = text.index('if metadata.Network == "tcp" && metadata.IsClient {')
    end = text.index('if metadata.Flow != "" {', start)
    # Install the timer after all fallible setup. Capture a fully initialized
    # local pointer, never the constructor's return variables.
    timer = '''if metadata.Network == "tcp" && metadata.IsClient {
		client := c
		time.AfterFunc(100*time.Millisecond, func() {
			client.writeMutex.Lock()
			defer client.writeMutex.Unlock()
			if !client.onceWrite {
				_, _ = client.write(nil)
			}
		})
	}
	'''
    text = text[:start] + text[end:]
    pos = text.index("return c, nil", start)
    source.write_text(text[:pos] + timer + text[pos:], newline="\n")
    path.write_text(mod.replace(pin, 'replace github.com/daeuniverse/outbound => ' + json.dumps(str(copy))), newline="\n")
    return path


def verify_web_bundle(web, bundled):
    """Reject make/copy failures that otherwise silently embed a stale UI."""
    expected = {p.relative_to(web).as_posix(): p for p in web.rglob("*") if p.is_file()}
    used = set()
    for name, source in expected.items():
        target = bundled / name
        if target.is_file():
            content = target.read_bytes()
        elif not name.endswith(".gz") and target.with_name(target.name + ".gz").is_file():
            target = target.with_name(target.name + ".gz")
            content = gzip.decompress(target.read_bytes())
        else:
            raise ValueError("Bundled frontend missing: " + name)
        if hashlib.sha256(content).digest() != hashlib.sha256(source.read_bytes()).digest():
            raise ValueError("Bundled frontend differs from current build: " + name)
        used.add(target.relative_to(bundled).as_posix())
    actual = {p.relative_to(bundled).as_posix() for p in bundled.rglob("*") if p.is_file()}
    if actual != used or "index.html" not in expected:
        raise ValueError("Unexpected or incomplete bundled frontend; refuse stale assets")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cpu", choices=ARCHITECTURES, required=True)
    parser.add_argument("--wing", type=Path, required=True)
    parser.add_argument("--web", type=Path, required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--work", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if not re.fullmatch(r"\d+\.\d+\.\d+", args.version):
        parser.error("version must be X.Y.Z")
    wing, web = args.wing.resolve(strict=True), args.web.resolve(strict=True)
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    profile = ARCHITECTURES[args.cpu]
    env = os.environ.copy()
    # Avoid carrying an incompatible ABI selection from an earlier build.
    for key in ("GOARM", "GOARM64", "GOAMD64", "GOMIPS", "GOMIPS64", "CC", "CGO_CFLAGS", "CGO_LDFLAGS", "GO_LDFLAGS"):
        env.pop(key, None)
    env.update(GOOS="linux", GOARCH=profile["goarch"], CGO_ENABLED="0")
    env.update(profile["env"])
    if profile.get("cgo"):
        matrix = json.loads((HERE / "sdk-matrix.json").read_text())
        sdk = prepare_sdk(next(row for row in matrix if row["name"] == "ipk-" + args.cpu), args.work)
        compilers = list(sdk.glob("staging_dir/toolchain-*/bin/*-openwrt-linux-musl-gcc"))
        if len(compilers) != 1:
            raise ValueError("Pinned SDK must contain one musl cross compiler")
        # MIPS uses the existing CGO SQLite driver. CGO=0 compiles a stub which
        # exits at database initialization; external static linking is required.
        env.update(CGO_ENABLED="1", CC=str(compilers[0]), STAGING_DIR=str(sdk / "staging_dir"))
        # The pinned SQLite amalgamation requests the legacy *64 POSIX names;
        # musl exposes these 64-bit aliases only with this feature macro.
        env["CGO_CFLAGS"] = "-O2 -D_LARGEFILE64_SOURCE"
        env["PATH"] = str(compilers[0].parent) + os.pathsep + env.get("PATH", "")
        env["GO_LDFLAGS"] = "-linkmode=external -extldflags=-static"
    subprocess.run(["python3", str(HERE / "prepare-wing.py"), str(wing)], check=True)
    with tempfile.TemporaryDirectory(prefix="nailink-outbound-") as tmp:
        modfile = vless_modfile(wing, Path(tmp))
        build_env = dict(env, GOFLAGS=(env.get("GOFLAGS", "") + " -modfile=" + str(modfile)).strip())
        subprocess.run(["make", "APPNAME=daed", "VERSION=" + args.version, "WEB_DIST=" + str(web),
                        "OUTPUT=" + str(output / "daed"), "bundle"], cwd=wing, env=build_env, check=True)
    verify_web_bundle(web, wing / "webrender/web")
    # The helpers do not use SQLite and remain pure Go on every architecture.
    env["CGO_ENABLED"] = "0"
    for name in ("btf-probe", "luci-proxy"):
        sources = [str(HERE / (name + ".go"))]
        if name == "luci-proxy":
            sources += [str(HERE / "maintenance.go"), str(HERE / "maintenance-geodata.go"), str(HERE / "maintenance-core.go"), str(HERE / "maintenance-core-updates.go")]
        subprocess.run(["go", "build", "-trimpath", "-ldflags=-s -w", "-o", str(output / name),
                        *sources], cwd=wing, env=env, check=True)
    for name in ("daed", "btf-probe", "luci-proxy"):
        verify_elf(output / name, args.cpu)


if __name__ == "__main__":
    main()
