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

# 与发行打包共用 Go 版本号。每个宿主的归档格式和摘要分别固定，
# 升级版本时需要同时核对两端的下载物。
GO_VERSION = RELEASE_GO_VERSION
HOSTS = {
    ("Windows", "amd64"): ("windows-amd64.zip", "178ab98950ac69ab25069307dc6ade79f3816e414cce95b4da166a115cde1e7e"),
    ("Linux", "amd64"): ("linux-amd64.tar.gz", "7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840"),
}


# 把归档成员限制在 go 目录及其子路径，复用打包脚本的路径规则排除绝对路径和向上跳转。
def check_member(name):
    cleaned = name.rstrip("/")
    if not safe_path(cleaned) or cleaned != "go" and not cleaned.startswith("go/"):
        raise ValueError(f"invalid Go archive path {name!r}")


# 先检查完整的成员列表再解压，避免在发现异常条目之前写入半套工具链。
# tar 还要排除链接和特殊文件。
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


# 仅复用摘要匹配的缓存归档。下载与解压都在缓存内的临时目录完成，
# 最后将整个 go 目录一次移到安装位置。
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
            # 新文件校验通过才替换原缓存，下载失败或中断不会让后续运行读到不完整的归档。
            os.replace(download, archive)
        extract_go(archive, work)
        os.rename(work / "go", cache / "go")


# 将宿主架构映射到发行文件名，并检查本地编译器实际报告的版本。
# 已有安装与预期不符时保留原目录。
def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cache", type=Path, default=ROOT / ".bootstrap", help="developer toolchain directory")
    cache = parser.parse_args().cache.resolve()
    machine = platform.machine().lower()
    machine = {"x86_64": "amd64"}.get(machine, machine)
    host = (platform.system(), machine)
    if host not in HOSTS:
        parser.error(f"host {host[0]}/{host[1]} is unavailable; pass --go to scripts/package.py")
    executable = cache / "go" / "bin" / ("go.exe" if os.name == "nt" else "go")
    try:
        if not (cache / "go").exists():
            cache.mkdir(parents=True, exist_ok=True)
            install(cache, *HOSTS[host])
        # 禁止 Go 自动切换到其他工具链，确保读到的是指定安装目录中编译器自身的版本。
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
