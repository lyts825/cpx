#!/usr/bin/env python3
"""Acquire and verify the pinned POSIX Zig archives using Python 3.12 or newer."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
from pathlib import Path
import platform as host_platform
from shutil import copyfile
import subprocess
import tarfile
import tempfile
import urllib.request


ROOT = Path(__file__).resolve().parent.parent
PLATFORMS = ("linux-amd64", "darwin-arm64")
CHUNK_SIZE = 2 * 1024 * 1024


def verify(path, archive):
    if path.stat().st_size != archive["size"]:
        raise ValueError(f"Unexpected archive size: {path}")
    verify_digest(path, archive["sha256"])


def verify_digest(path, expected):
    with path.open("rb") as file:
        if hashlib.file_digest(file, "sha256").hexdigest() != expected:
            raise ValueError(f"Unexpected SHA-256: {path}")


def download(archive, path):
    size = archive["size"]

    def read_chunk(start):
        end = min(start + CHUNK_SIZE, size) - 1
        expected = end - start + 1
        request = urllib.request.Request(
            archive["url"], headers={"Range": f"bytes={start}-{end}"}
        )
        for attempt in range(3):
            try:
                with urllib.request.urlopen(request, timeout=20) as response:
                    if response.status != 206 or response.headers.get("Content-Range") != f"bytes {start}-{end}/{size}":
                        raise ValueError(f"Unexpected HTTP range at byte {start}")
                    data = response.read(expected + 1)
                if len(data) != expected:
                    raise ValueError(f"Incomplete HTTP range at byte {start}")
                return data
            except (OSError, ValueError):
                if attempt == 2:
                    raise

    # Explicit ranges keep the transfer bounded even on slow download routes.
    with ThreadPoolExecutor(max_workers=8) as pool, path.open("wb") as output:
        for data in pool.map(read_chunk, range(0, size, CHUNK_SIZE)):
            output.write(data)


def acquire(platform, cache, extract):
    manifest = json.loads((ROOT / "release" / f"{platform}.json").read_text(encoding="utf-8"))
    archive = manifest["archive"]
    destination = cache / archive["filename"]
    if destination.exists():
        verify(destination, archive)
    else:
        with tempfile.TemporaryDirectory(dir=cache) as stage:
            partial = Path(stage) / destination.name
            download(archive, partial)
            verify(partial, archive)
            partial.replace(destination)
    print(f"Verified {destination}")

    if not extract:
        return destination, manifest
    unpacked = cache / destination.name.removesuffix(".tar.xz")
    if not unpacked.exists():
        with tempfile.TemporaryDirectory(dir=cache) as stage:
            with tarfile.open(destination, "r:xz") as source:
                source.extractall(stage, filter="data")
            contents = Path(stage) / unpacked.name
            try:
                contents.rename(unpacked)
            except OSError:
                if not (unpacked / "zig").is_file():
                    raise
    if not (unpacked / "zig").is_file():
        raise ValueError(f"Missing Zig executable: {unpacked / 'zig'}")
    print(f"Zig directory {unpacked}")
    return destination, manifest


def build_linux_runtime(archive, manifest, cache):
    runtime = manifest["derived_runtime"]
    destination = cache / runtime["filename"]
    with tempfile.TemporaryDirectory(prefix="cpx-linux-runtime-") as temporary:
        work = Path(temporary)
        with tarfile.open(archive, "r:xz") as source:
            source.extractall(work, filter="data")
        release = work / archive.name.removesuffix(".tar.xz")
        lib = release / "lib"
        env = {
            "PATH": str(release),
            "HOME": str(work),
            "ZIG_LOCAL_CACHE_DIR": str(work / "local"),
            "ZIG_GLOBAL_CACHE_DIR": str(work / "global"),
            "SOURCE_DATE_EPOCH": "0",
        }
        target = ("-target", manifest["compiler_target"], f"-mcpu={manifest['cpu']}")
        common = (*target, "-O2", "-fPIC", "-DNDEBUG", "-fvisibility=hidden", "-fvisibility-inlines-hidden")
        cxx_common = (
            "-std=c++23", "-nostdlib++", "-nostdinc++", "-D_LIBCPP_PSTL_BACKEND_SERIAL",
            "-D_LIBCPP_ABI_VERSION=1", "-D_LIBCPP_ABI_NAMESPACE=__1",
            "-D_LIBCPP_HARDENING_MODE=_LIBCPP_HARDENING_MODE_NONE",
            "-D_LIBCPP_HAS_NO_VENDOR_AVAILABILITY_ANNOTATIONS",
            "-I", lib / "libcxx/include",
            "-I", lib / "libcxxabi/include",
            "-I", lib / "libcxx/src",
            "-I", lib / "libunwind/include",
        )

        def zig(*args):
            subprocess.run((release / "zig", *args), check=True, cwd=release, env=env)

        # Recompile the Zig sources with their shared-library visibility annotations.
        unwind_inputs = {
            "libunwind.cpp": ("c++", *cxx_common, "-fno-rtti", "-fno-exceptions"),
            "UnwindLevel1.c": ("cc", "-std=c99", "-fexceptions"),
            "UnwindLevel1-gcc-ext.c": ("cc", "-std=c99", "-fexceptions"),
            "gcc_personality_v0.c": ("cc", "-std=c99", "-fexceptions"),
            "UnwindRegistersRestore.S": ("cc",),
            "UnwindRegistersSave.S": ("cc",),
        }
        objects = []
        print("Building the Linux C++ runtime from the verified Zig sources", flush=True)
        for name, flags in unwind_inputs.items():
            output = work / f"{name}.o"
            zig(*flags, *common, "-D_LIBUNWIND_IS_NATIVE_ONLY", "-I", lib / "libunwind/include",
                "-Wa,--noexecstack", "-c", lib / "libunwind/src" / name, "-o", output)
            objects.append(output)

        cxx = lib / "libcxx/src"
        cxx_sources = sorted(
            source for directory in (cxx, cxx / "filesystem", cxx / "ryu")
            for source in directory.glob("*.cpp") if source.name != "int128_builtins.cpp"
        )
        abi_sources = sorted(
            source for source in (lib / "libcxxabi/src").glob("*.cpp")
            if source.name != "cxa_noexception.cpp"
        )
        output = work / destination.name
        zig(
            "c++", *common, *cxx_common, "-D_LIBCPP_BUILDING_LIBRARY",
            "-D_LIBCXXABI_BUILDING_LIBRARY", "-DLIBCXX_BUILDING_LIBCXXABI",
            "-D_LIBCPP_ENABLE_CXX17_REMOVED_UNEXPECTED_FUNCTIONS", "-faligned-allocation",
            "-shared", "-s", f"-Wl,-soname,{destination.name}", "-Wl,--no-undefined",
            *cxx_sources, *abi_sources, *objects, "-pthread", "-ldl", "-lm", "-lc", "-o", output,
        )
        verify_digest(output, runtime["sha256"])
        with tempfile.TemporaryDirectory(dir=cache) as stage:
            ready = Path(stage) / destination.name
            copyfile(output, ready)
            ready.replace(destination)
    print(f"Verified {destination}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("platform", choices=PLATFORMS + ("all",), nargs="?", default="all")
    parser.add_argument("--cache", type=Path, default=ROOT / ".bootstrap")
    parser.add_argument("--extract", action="store_true")
    parser.add_argument("--build-linux-runtime", action="store_true",
                        help="rebuild the pinned Linux shared C++ runtime on x86_64 Linux")
    options = parser.parse_args()
    cache = options.cache.resolve()
    cache.mkdir(parents=True, exist_ok=True)
    platforms = PLATFORMS if options.platform == "all" else (options.platform,)
    if options.build_linux_runtime and (
        "linux-amd64" not in platforms or host_platform.system() != "Linux" or host_platform.machine() != "x86_64"
    ):
        parser.error("--build-linux-runtime requires the linux-amd64 platform and an x86_64 Linux host")
    try:
        for platform in platforms:
            archive, manifest = acquire(platform, cache, options.extract)
            if options.build_linux_runtime and platform == "linux-amd64":
                build_linux_runtime(archive, manifest, cache)
    except (OSError, ValueError, subprocess.CalledProcessError, tarfile.TarError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
