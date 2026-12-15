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
LIBRARIES = (
    "crt1.o", "libc++abi.a", "libc++.a", "libunwind.a", "libm.so.6",
    "libpthread.so.0", "libc.so.6", "libdl.so.2", "librt.so.1", "libld.so.2",
    "libutil.so.1", "libresolv.so.2", "libc_nonshared.a", "libcompiler_rt.a",
)


def sha256(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def derive(source, metadata, target):
    if source.stat().st_size != metadata["size"] or sha256(source) != metadata["sha256"]:
        raise ValueError(f"unexpected upstream Zig archive {source}")
    with tempfile.TemporaryDirectory(prefix="cpx-sysroot-") as work:
        root = Path(work)
        with tarfile.open(source) as tar:
            tar.extractall(root, filter="data")
        driver = root / source.name.removesuffix(".tar.xz") / "zig"
        env = dict(PATH="/usr/bin:/bin", HOME=work, LC_ALL="C", SOURCE_DATE_EPOCH="0",
                   ZIG_GLOBAL_CACHE_DIR=str(root / "global"), ZIG_LOCAL_CACHE_DIR=str(root / "local"))
        # Request the target startup object, GNU symbol stubs and runtimes.
        # The output itself is never executed or distributed.
        subprocess.run(
            [str(driver), "c++", "-target", target, "-O2", "-g0", "-x", "c++", "-", "-o", "link"],
            cwd=root, env=env, input=b"int main(){return 0;}\n", check=True,
        )
        output = io.BytesIO()
        with tarfile.open(mode="w", fileobj=output, format=tarfile.USTAR_FORMAT) as tar:
            for name in LIBRARIES:
                matches = list((root / "global/o").glob("*/" + name))
                if len(matches) != 1 or not matches[0].is_file():
                    raise ValueError(f"expected one link input named {name}")
                cleaned = root / name
                # Zig uses absolute paths for archive members. GNU objcopy
                # normalizes them to basenames when it drops debug sections.
                result = subprocess.run(["objcopy", "--strip-debug", "--enable-deterministic-archives",
                                         str(matches[0]), str(cleaned)], stderr=subprocess.PIPE, env=env)
                if result.returncode:
                    raise ValueError(result.stderr.decode(errors="replace"))
                data = cleaned.read_bytes()
                if os.fsencode(work) in data:
                    raise ValueError(f"non-reproducible work path in {name}")
                info = tarfile.TarInfo(name)
                info.size, info.mode = len(data), 0o644
                tar.addfile(info, io.BytesIO(data))
        return output.getvalue()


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
