"""Check the recovery payload after SDK stripping, independently of the pinned extension builder."""
import argparse
import hashlib
import io
from pathlib import Path
import stat
import subprocess
import tarfile
import tempfile


def verify(root):
    lib = root / "usr/libexec/daed"
    entry = lib / "luci-proxy"
    if not entry.is_symlink() or entry.readlink().as_posix() != "luci-proxy.bin":
        raise ValueError("Invalid LuCI gateway link")

    def read_regular(path, mode):
        attrs = path.lstat()
        if not stat.S_ISREG(attrs.st_mode) or stat.S_IMODE(attrs.st_mode) != mode:
            raise ValueError(f"Invalid gateway package file or permissions: {path}")
        return path.read_bytes()

    payload = read_regular(lib / "luci-proxy.bin", 0o755)
    checksum = read_regular(root / "usr/share/daed-router/luci-proxy.sha256", 0o644)
    if not payload or checksum.strip() != hashlib.sha256(payload).hexdigest().encode():
        raise ValueError("Packaged LuCI gateway digest mismatch")
    for script in ("repair-gateway", "gateway-check"):
        if read_regular(lib / script, 0o755) != (Path(__file__).parent / "files" / script).read_bytes():
            raise ValueError(f"Packaged gateway script mismatch: {script}")


def check_package(package, sdk):
    with tempfile.TemporaryDirectory(prefix="nailink-gateway-") as directory:
        if package.suffix == ".ipk":
            with tarfile.open(package) as outer:
                data = next(name for name in outer.getnames() if name.endswith("data.tar.gz"))
                with tarfile.open(fileobj=io.BytesIO(outer.extractfile(data).read())) as archive:
                    archive.extractall(directory, filter="data")
        elif package.suffix == ".apk":
            subprocess.run([sdk / "staging_dir/host/bin/apk", "extract", "--allow-untrusted",
                            "--no-chown", "--destination", directory, package], check=True)
        else:
            raise ValueError(f"Unexpected package format: {package}")
        verify(Path(directory))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("sdk", type=Path)
    args = parser.parse_args()
    packages = sorted(args.directory.glob("daed-router-*.*pk"))
    if not packages:
        parser.error("no router packages found")
    for package in packages:
        check_package(package, args.sdk)
