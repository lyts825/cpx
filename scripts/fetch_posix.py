#!/usr/bin/env python3
"""Acquire and verify the pinned Linux Zig archive using Python 3.12 or newer."""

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
PLATFORMS = ("linux-amd64",)
CHUNK_SIZE = 2 * 1024 * 1024


# 先按发行清单核对长度，快速排除截断的归档，再读取全部内容校验摘要。
def verify(path, archive):
    if path.stat().st_size != archive["size"]:
        raise ValueError(f"Unexpected archive size: {path}")
    verify_digest(path, archive["sha256"])


# 按文件流计算 SHA-256，下载归档和从源码重建的运行库都必须匹配各自的固定摘要。
def verify_digest(path, expected):
    with path.open("rb") as file:
        if hashlib.file_digest(file, "sha256").hexdigest() != expected:
            raise ValueError(f"Unexpected SHA-256: {path}")


# 并发请求固定区间，再按起始偏移顺序写入同一文件。调用方在文件完成后复核整包摘要。
def download(archive, path):
    size = archive["size"]

    # HTTP Range 的结束偏移包含最后一个字节，末块按归档总长度截短。仅对出错的区间重试，
    # 最多请求三次。
    def read_chunk(start):
        end = min(start + CHUNK_SIZE, size) - 1
        expected = end - start + 1
        request = urllib.request.Request(
            archive["url"], headers={"Range": f"bytes={start}-{end}"}
        )
        for attempt in range(3):
            try:
                with urllib.request.urlopen(request, timeout=20) as response:
                    # 同时检查状态、范围和实际字节数，拒绝忽略 Range 返回整包或声称范围正确却多发数据的响应。
                    if response.status != 206 or response.headers.get("Content-Range") != f"bytes {start}-{end}/{size}":
                        raise ValueError(f"Unexpected HTTP range at byte {start}")
                    data = response.read(expected + 1)
                if len(data) != expected:
                    raise ValueError(f"Incomplete HTTP range at byte {start}")
                return data
            except (OSError, ValueError):
                if attempt == 2:
                    raise

    # 每个请求的读取量受分块大小限制，map 按输入顺序交付结果，即使不同区间的下载速度不同也不会打乱文件。
    with ThreadPoolExecutor(max_workers=8) as pool, path.open("wb") as output:
        for data in pool.map(read_chunk, range(0, size, CHUNK_SIZE)):
            output.write(data)


# 从平台清单定位 Zig 归档，缓存命中也须重新核验。新下载先写入暂存目录，
# 验证通过才发布到固定路径。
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
                # 并发进程可能已先完成改名。仅在目标目录中能找到 Zig 程序时接受这一结果。
                contents.rename(unpacked)
            except OSError:
                if not (unpacked / "zig").is_file():
                    raise
    if not (unpacked / "zig").is_file():
        raise ValueError(f"Missing Zig executable: {unpacked / 'zig'}")
    print(f"Zig directory {unpacked}")
    return destination, manifest


# 只使用已核验 Zig 发行包中的源码重建 Linux 共享 C++ 运行库，
# 再以发行清单中的预期摘要进行验收。
def build_linux_runtime(archive, manifest, cache):
    runtime = manifest["derived_runtime"]
    destination = cache / runtime["filename"]
    with tempfile.TemporaryDirectory(prefix="cpx-linux-runtime-") as temporary:
        work = Path(temporary)
        with tarfile.open(archive, "r:xz") as source:
            source.extractall(work, filter="data")
        release = work / archive.name.removesuffix(".tar.xz")
        lib = release / "lib"
        # 隔离用户目录和 Zig 缓存，固定时间输入，避免本机已有的编译结果或路径设置影响本次重建。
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

        # 所有编译与链接步骤都使用本次解压出的驱动、工作目录和环境，任一步失败即停止发布。
        def zig(*args):
            subprocess.run((release / "zig", *args), check=True, cwd=release, env=env)

        # 使用 Zig 源码中的共享库可见性声明重新编译，分别为 C、C++ 和汇编输入选择相应驱动与参数。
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

        # 按路径排序源码，固定链接输入顺序。
        # 排除这里不参与构建的整数内建实现和无异常版本的 ABI 实现。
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
        # 先在工作区核对派生库，再复制到缓存所在文件系统的临时目录，确保最终替换不跨卷。
        verify_digest(output, runtime["sha256"])
        with tempfile.TemporaryDirectory(dir=cache) as stage:
            ready = Path(stage) / destination.name
            copyfile(output, ready)
            ready.replace(destination)
    print(f"Verified {destination}")


# 根据命令行选择下载、解压或重建运行库。下载可在其他宿主执行，
# 运行库重建仅接受 x86_64 Linux。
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
