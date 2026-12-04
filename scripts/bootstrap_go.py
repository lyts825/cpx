#!/usr/bin/env python3
"""Install the pinned Go compiler into the developer's local .bootstrap directory."""

import argparse
import os
import platform
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request
import zipfile
from pathlib import Path

from package import RELEASE_GO_VERSION, ROOT, safe_path, sha256

GO_VERSION = RELEASE_GO_VERSION
HOSTS = {
    ("Windows", "amd64"): ("windows-amd64.zip", "178ab98950ac69ab25069307dc6ade79f3816e414cce95b4da166a115cde1e7e"),
    ("Linux", "amd64"): ("linux-amd64.tar.gz", "7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840"),
    ("Darwin", "arm64"): ("darwin-arm64.tar.gz", "91a44a2b8a716600ad94a4f143e156116620db8828086a6e3602291be9bd0bb4"),
}


def check_member(name):
    cleaned = name.rstrip("/")
    if not safe_path(cleaned) or cleaned != "go" and not cleaned.startswith("go/"):
        raise ValueError(f"invalid Go archive path {name!r}")


def extract_go(archive, directory):
    if archive.suffix == ".zip":
        with zipfile.ZipFile(archive) as source:
            for name in source.namelist():
                check_member(name)
            source.extractall(directory)
    else:
        with tarfile.open(archive, "r:gz") as source:
            members = source.getmembers()
            for member in members:
                check_member(member.name)
                if not member.isdir() and not member.isfile():
                    raise ValueError(f"unrecognized Go archive entry {member.name!r}")
            source.extractall(directory, members=members)


def install(cache, suffix, digest):
    archive = cache / f"{GO_VERSION}.{suffix}"
    with tempfile.TemporaryDirectory(prefix=".install-go-", dir=cache) as directory:
        work = Path(directory)
        if not archive.is_file() or sha256(archive) != digest:
            location = f"https://dl.google.com/go/{archive.name}"
            print(f"Downloading {archive.name}...", flush=True)
            download = work / archive.name
            with urllib.request.urlopen(location, timeout=90) as response, download.open("wb") as stream:
                shutil.copyfileobj(response, stream, length=1024 * 1024)
            if sha256(download) != digest:
                raise ValueError(f"Go archive SHA-256 mismatch for {location}")
            os.replace(download, archive)
        extract_go(archive, work)
        os.rename(work / "go", cache / "go")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cache", type=Path, default=ROOT / ".bootstrap", help="developer toolchain directory")
    cache = parser.parse_args().cache.resolve()
    machine = platform.machine().lower()
    machine = {"x86_64": "amd64", "aarch64": "arm64"}.get(machine, machine)
    host = (platform.system(), machine)
    if host not in HOSTS:
        parser.error(f"host {host[0]}/{host[1]} is unavailable; pass --go to scripts/package.py")
    executable = cache / "go" / "bin" / ("go.exe" if os.name == "nt" else "go")
    try:
        if not (cache / "go").exists():
            cache.mkdir(parents=True, exist_ok=True)
            install(cache, *HOSTS[host])
        version = subprocess.check_output(
            [str(executable), "version"], text=True, env=dict(os.environ, GOTOOLCHAIN="local"), cwd=cache,
        ).strip()
        if version.split()[2:3] != [GO_VERSION]:
            raise ValueError(f"{cache / 'go'} already contains {version}; choose another --cache or use your installed Go")
        print(version)
        print(executable)
    except (OSError, ValueError, tarfile.TarError, zipfile.BadZipFile, subprocess.CalledProcessError) as error:
        print(error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
