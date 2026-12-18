#!/usr/bin/env python3
"""Produce the x86-64 glibc link inputs used by the Windows cross compiler."""

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import subprocess
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parent.parent
# 按固定顺序收集启动对象、glibc 链接桩和运行库。这里的成员和顺序都会影响最终 tar 的摘要。
LIBRARIES = (
    "crt1.o", "libc++abi.a", "libc++.a", "libunwind.a", "libm.so.6",
    "libpthread.so.0", "libc.so.6", "libdl.so.2", "librt.so.1", "libld.so.2",
    "libutil.so.1", "libresolv.so.2", "libc_nonshared.a", "libcompiler_rt.a",
)


# 对源归档和已有输出进行流式散列，避免为核对文件再读入一整份内存副本。
def sha256(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


# 从校验通过的 Zig 发行包中按目标平台生成交叉链接输入，返回经过规范化的 USTAR 归档字节。
def derive(source, metadata, target):
    if source.stat().st_size != metadata["size"] or sha256(source) != metadata["sha256"]:
        raise ValueError(f"unexpected upstream Zig archive {source}")
    with tempfile.TemporaryDirectory(prefix="cpx-sysroot-") as work:
        root = Path(work)
        with tarfile.open(source) as tar:
            tar.extractall(root, filter="data")
        driver = root / source.name.removesuffix(".tar.xz") / "zig"
        # 使用独立缓存并固定区域与时间设置，后续只从本轮链接产生的中间文件中选取输入。
        env = dict(PATH="/usr/bin:/bin", HOME=work, LC_ALL="C", SOURCE_DATE_EPOCH="0",
                   ZIG_GLOBAL_CACHE_DIR=str(root / "global"), ZIG_LOCAL_CACHE_DIR=str(root / "local"))
        # 用最小程序触发目标启动对象、GNU 符号桩和运行库的生成。链接出的程序只用于触发构建，不运行也不分发。
        subprocess.run(
            [str(driver), "c++", "-target", target, "-O2", "-g0", "-x", "c++", "-", "-o", "link"],
            cwd=root, env=env, input=b"int main(){return 0;}\n", check=True,
        )
        output = io.BytesIO()
        with tarfile.open(mode="w", fileobj=output, format=tarfile.USTAR_FORMAT) as tar:
            for name in LIBRARIES:
                # 同名候选必须唯一。取目录枚举的第一项可能混入错误目标或版本的库，无法保证可重复生成。
                matches = list((root / "global/o").glob("*/" + name))
                if len(matches) != 1 or not matches[0].is_file():
                    raise ValueError(f"expected one link input named {name}")
                cleaned = root / name
                # Zig 的归档成员带有绝对路径。GNU objcopy 去除调试段时会将这些路径规范化为文件名。
                result = subprocess.run(["objcopy", "--strip-debug", "--enable-deterministic-archives",
                                         str(matches[0]), str(cleaned)], stderr=subprocess.PIPE, env=env)
                if result.returncode:
                    raise ValueError(result.stderr.decode(errors="replace"))
                data = cleaned.read_bytes()
                # 调试信息处理后再检查临时路径是否残留，防止每次构建的随机目录名称进入发布归档。
                if os.fsencode(work) in data:
                    raise ValueError(f"non-reproducible work path in {name}")
                # 只填充发布所需的成员名、长度和权限，避免继承本地文件的时间戳和所有者。
                info = tarfile.TarInfo(name)
                info.size, info.mode = len(data), 0o644
                tar.addfile(info, io.BytesIO(data))
        return output.getvalue()


# 在 Linux x86_64 上重建供 Windows 交叉编译使用的 sysroot。
# 默认缓存输出必须与跨平台发行清单中的长度及摘要一致。
def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cache", type=Path, default=ROOT / ".bootstrap")
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    if platform.system() != "Linux" or platform.machine() != "x86_64":
        parser.error("derive the sysroot on Linux x86_64")
    release = json.loads((ROOT / "release/linux-amd64.json").read_text(encoding="utf-8"))
    archive = release["archive"]
    data = derive(args.cache / archive["filename"], archive, release["compiler_target"])
    digest = hashlib.sha256(data).hexdigest()
    pin = json.loads((ROOT / "release/cross.json").read_text(encoding="utf-8"))["windows-amd64"]["sysroot"]
    # 显式指定输出路径时允许检查新生成的候选版本。无论是否指定路径，
    # 都不能覆盖内容不同的已有文件。
    if (digest != pin["sha256"] or len(data) != pin["size"]) and not args.output:
        parser.error(f"sysroot SHA-256 {digest} differs from the release, check the pinned inputs and binutils")
    destination = args.output or args.cache / pin["filename"]
    if destination.exists() and sha256(destination) != digest:
        parser.error(f"refusing to replace different contents in {destination}")
    if not destination.exists():
        with destination.open("xb") as output:
            output.write(data)
    print(f"{digest}  {destination}")


if __name__ == "__main__":
    main()
