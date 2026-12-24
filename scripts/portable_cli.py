#!/usr/bin/env python3
"""Package one Kaede executable and its platform-specific alias."""

import argparse
from pathlib import Path
import re
import tarfile
import zipfile


def portable_name(platform):
    if not re.fullmatch(r"(?:windows|linux|darwin)-(?:amd64|arm64)", platform):
        raise ValueError(f"unsupported portable platform: {platform}")
    extension = "zip" if platform.startswith("windows-") else "tar.gz"
    return f"kaede-{platform}.{extension}"


def write_portable_cli(executable, platform, output):
    license_file = Path(__file__).resolve().parents[1] / "LICENSE"
    archive_path = output / portable_name(platform)
    if platform.startswith("windows-"):
        with zipfile.ZipFile(archive_path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
            archive.write(executable, "kaede.exe")
            archive.write(license_file, "LICENSE")
            archive.writestr(
                "kae.cmd",
                '@echo off\r\n"%~dp0kaede.exe" %*\r\nexit /b %ERRORLEVEL%\r\n',
            )
    else:
        with tarfile.open(archive_path, "w:gz") as archive:
            executable = executable.resolve(strict=True)
            executable_info = archive.gettarinfo(executable, "kaede")
            executable_info.mode = 0o755
            with executable.open("rb") as source:
                archive.addfile(executable_info, source)
            archive.add(license_file, "LICENSE")
            alias = tarfile.TarInfo("kae")
            alias.type = tarfile.SYMTYPE
            alias.linkname = "kaede"
            alias.mode = 0o777
            archive.addfile(alias)
    return archive_path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("executable", type=Path)
    parser.add_argument("platform", help="target such as windows-amd64, linux-amd64 or darwin-arm64")
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    if not args.executable.is_file():
        parser.error("executable must be a regular file")
    args.output.mkdir(parents=True, exist_ok=True)
    print(write_portable_cli(args.executable, args.platform, args.output))


if __name__ == "__main__":
    main()
