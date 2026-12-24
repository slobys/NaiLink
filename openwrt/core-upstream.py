#!/usr/bin/env python3
"""Track released upstream cores and describe a candidate for the existing OpenWrt CI."""
import argparse
from copy import deepcopy
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
from urllib.parse import urlsplit
from urllib.request import Request, urlopen

ROOT = Path(__file__).resolve().parent
REPOSITORIES = {"sing-box": "SagerNet/sing-box", "mihomo": "MetaCubeX/mihomo"}
VERSION = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")


def read(url, limit):
    headers = {"User-Agent": "NaiLink-core-upstream"}
    request = Request(url, headers=headers)
    if urlsplit(url).hostname == "api.github.com":
        request.add_header("Accept", "application/vnd.github+json")
        if token := os.environ.get("GH_TOKEN"):
            request.add_unredirected_header("Authorization", "Bearer " + token)
    with urlopen(request, timeout=60) as response:
        if urlsplit(response.geturl()).hostname != urlsplit(url).hostname:
            raise ValueError("Unexpected upstream host")
        data = response.read(limit + 1)
    if not data or len(data) > limit:
        raise ValueError("Invalid upstream response size")
    return data


def stable_version(tag):
    match = VERSION.fullmatch(tag)
    if match is None:
        raise ValueError("Upstream release is not a stable X.Y.Z tag")
    return tuple(map(int, match.groups()))


def discover(current, release_tag, fetch=read):
    sources = deepcopy(current)
    for engine, repository in REPOSITORIES.items():
        api = "https://api.github.com/repos/" + repository
        release = json.loads(fetch(api + "/releases/latest", 2 << 20))
        if release.get("draft") is not False or release.get("prerelease") is not False:
            raise ValueError("Expected an official stable release")
        tag = release["tag_name"]
        version = stable_version(tag)
        source = current[engine]
        print(f"{engine}: {source['upstream']} -> {tag[1:]}")
        if version <= stable_version("v" + source["upstream"]):
            continue
        commit = json.loads(fetch(f"{api}/commits/{tag}", 2 << 20))["sha"]
        if re.fullmatch(r"[a-f0-9]{40}", commit) is None:
            raise ValueError("Unexpected upstream commit")
        source_url = f"https://codeload.github.com/{repository}/tar.gz/{commit}"
        archive = fetch(source_url, 32 << 20)
        sources[engine] = {
            "version": tag[1:] + "-nailink.1",
            "upstream": tag[1:],
            "commit": commit,
            "source_url": source_url,
            "source_sha256": hashlib.sha256(archive).hexdigest(),
        }

    if current == sources:
        return None
    return {"release": release_tag, "sources": sources}


def candidate_catalog(plan, baseline, archives):
    if re.fullmatch(r"nailink-cores-[0-9]{8}-[1-9][0-9]*", plan["release"]) is None:
        raise ValueError("Invalid candidate release tag")
    catalog = deepcopy(baseline)
    catalog["release"] = plan["release"]
    for engine in REPOSITORIES:
        entry = catalog["engines"][engine]
        version = plan["sources"][engine]["version"]
        entry["version"] = version
        for arch, cpu in (("amd64", "x86_64"), ("arm64", "arm64")):
            name = f"nailink-{engine}-{version}-{cpu}.tar.gz"
            with (archives / name).open("rb") as artifact:
                checksum = hashlib.file_digest(artifact, "sha256").hexdigest()
            approved = baseline["engines"][engine]["assets"][arch]
            if name == approved["archive"] and checksum != approved["sha256"]:
                raise ValueError(f"Rebuilt approved core differs: {name}")
            entry["assets"][arch] = {"archive": name, "sha256": checksum}
    return catalog


def install_archive(builder, engine, cpu, archives, cache):
    """Resolve a first-install fixture from the installer pins, never the update catalog."""
    # A cache miss must not inject an older binary into the publishable candidates.
    if cache.resolve() == archives.resolve() or archives.resolve() in cache.resolve().parents:
        raise ValueError("Keep install fixtures outside the candidate archives")
    cache.mkdir(parents=True, exist_ok=True)
    files, _ = builder["core_files"](archives, cache, True, only=(engine, cpu))
    return files[f"assets/cores/{engine}-{cpu}.tar.gz"].resolve(strict=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    check = commands.add_parser("check")
    check.add_argument("--plan", type=Path)
    check.add_argument("--run-id", default="1")
    check.add_argument("--github-output", type=Path)
    finalize = commands.add_parser("catalog")
    finalize.add_argument("--plan", type=Path, required=True)
    finalize.add_argument("--archives", type=Path, required=True)
    finalize.add_argument("--output", type=Path, required=True)
    install = commands.add_parser("install-archive")
    install.add_argument("--engine", choices=REPOSITORIES, required=True)
    install.add_argument("--cpu", choices=("x86_64", "arm64"), required=True)
    install.add_argument("--archives", type=Path, required=True)
    install.add_argument("--cache", type=Path, required=True)
    args = parser.parse_args()
    if args.command == "install-archive":
        builder = runpy.run_path(str(ROOT / "build-universal.py"))
        print(install_archive(builder, args.engine, args.cpu, args.archives, args.cache))
        return
    if args.command == "check":
        if re.fullmatch(r"[1-9][0-9]*", args.run_id) is None:
            parser.error("--run-id must be a positive integer")
        date = datetime.now(timezone.utc).strftime("%Y%m%d")
        current = json.loads((ROOT / "core-updates-sources.json").read_text(encoding="utf-8"))
        plan = discover(current, f"nailink-cores-{date}-{args.run_id}")
        if plan is not None:
            encoded = json.dumps(plan, separators=(",", ":"))
            if args.plan:
                args.plan.write_text(encoded + "\n", encoding="utf-8")
            else:
                print(encoded)
            if args.github_output:
                with args.github_output.open("a", encoding="utf-8") as output:
                    output.write("plan=" + encoded + "\n")
    else:
        plan = json.loads(args.plan.read_text(encoding="utf-8"))
        baseline = json.loads((ROOT / "core-updates.json").read_text(encoding="utf-8"))
        catalog = candidate_catalog(plan, baseline, args.archives)
        args.output.write_text(json.dumps(catalog, indent=2) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
