#!/usr/bin/env python3
"""Build cpx release executables from the pinned toolchain archives in .bootstrap."""

import argparse
import base64
import binascii
import hashlib
import io
import json
import os
import posixpath
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import zipfile
from contextlib import contextmanager
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit

from make_registry import build_site

ROOT = Path(__file__).resolve().parent.parent
RELEASE_GO_VERSION = "go1.27.4"
ENCODER = ROOT / "scripts" / "packzstd"
PAYLOAD_NAME = "toolchain.tar.zst"
INDEX_NAME = "cpx-toolchain.json"
TREE_NAME = "cpx-toolchain-tree.json.zst"
SHIM_NAME = "cpx-shim.zst"
READY_NAME = ".cpx-complete"
LEASE_NAME = ".cpx-lease-v1"
CRITICAL_CHUNK_SIZE = 4 * 1024 * 1024
COPY_SIZE = 1024 * 1024
DERIVED_RUNTIME_PATH = "cpx-runtime/libcpx-cxx.so"
DERIVED_RUNTIME_SOURCE = "runtime/linux-amd64/libcpx-cxx.so"
PLATFORMS = {
    "windows-amd64": ("x86_64-w64-windows-gnu", ""),
    "linux-amd64": ("x86_64-unknown-linux-gnu", "x86_64-linux-gnu.2.17"),
}
CROSS_TARGETS = {
    "windows-amd64": PLATFORMS["linux-amd64"],
    "linux-amd64": (PLATFORMS["windows-amd64"][0], "x86_64-windows-gnu"),
}


@dataclass(frozen=True)
class Entry:
    source: tarfile.TarInfo | zipfile.ZipInfo
    mode: int
    kind: int
    link: str = ""


def sha256(path):
    with path.open("rb") as stream:
        return stream_sha256(stream)


def stream_sha256(stream):
    checksum = hashlib.sha256()
    for block in iter(lambda: stream.read(1024 * 1024), b""):
        checksum.update(block)
    return checksum.hexdigest()


class HashingReader:
    def __init__(self, stream, critical):
        self.stream = stream
        self.checksum = hashlib.sha256()
        self.chunk = hashlib.sha256() if critical else None
        self.chunk_bytes = 0
        self.chunks = []

    def read(self, size):
        data = self.stream.read(size)
        self.checksum.update(data)
        if self.chunk is not None:
            remaining = memoryview(data)
            while remaining:
                count = min(CRITICAL_CHUNK_SIZE - self.chunk_bytes, len(remaining))
                self.chunk.update(remaining[:count])
                self.chunk_bytes += count
                remaining = remaining[count:]
                if self.chunk_bytes == CRITICAL_CHUNK_SIZE:
                    self.chunks.append(self.chunk.hexdigest())
                    self.chunk = hashlib.sha256()
                    self.chunk_bytes = 0
        return data

    def chunk_hashes(self):
        if self.chunk_bytes:
            return [*self.chunks, self.chunk.hexdigest()]
        return self.chunks


@contextmanager
def zstd_writer(path, encoder, *, metadata=False):
    command = [encoder, "tree" if metadata else "payload"]
    with path.open("wb") as output, subprocess.Popen(
        command, stdin=subprocess.PIPE, stdout=output, env=dict(os.environ, GOMAXPROCS="2"),
    ) as process:
        with process.stdin as stream:
            yield stream
        if process.wait():
            raise subprocess.CalledProcessError(process.returncode, command)


def safe_path(name):
    return (
        isinstance(name, str)
        and bool(name)
        and name not in {".", ".."}
        and not name.startswith(("/", "../"))
        and not any(ch in name for ch in "\\:\x00")
        and posixpath.normpath(name) == name
    )


def cross_provenance(platform):
    # Reuse the verified native host drivers and pin the other system's SDK.
    base = json.loads((ROOT / "release/linux-amd64.json").read_text(encoding="utf-8"))
    spec = json.loads((ROOT / "release/cross.json").read_text(encoding="utf-8"))
    if spec["zig_version"] != base["version"]:
        raise ValueError("Zig native and cross versions differ")
    target = spec[platform]
    base.update(platform=platform, cross=True, target=target["target"], compiler_target=target["compiler_target"])
    base.pop("validation", None)
    base["components"].pop("other_targets", None)
    if platform == "windows-amd64":
        host = json.loads((ROOT / "release/windows-amd64.json").read_text(encoding="utf-8"))
        base["header_archive"], base["sysroot"] = base["archive"], target["sysroot"]
        base["archive"], base["tools"] = host["archive"], host["tools"]
        base["driver_source"] = host["source"]
        base["components"]["llvm_driver"] = host["components"]["llvm"]
        base["toolchain"] = "Clang + Zig glibc sysroot"
        base["version"] = host["components"]["llvm"]["version"] + "+zig." + base["version"]
        for role in ("cc", "cxx"):
            base["tools"][role] = [arg for arg in base["tools"][role] if not arg.startswith("--target=")]
        base["include"] = [name for name in host["include"] if name.startswith(("bin/", "lib/clang/23/include/"))
                           and not name.endswith(".cfg")] + ["LICENSE.TXT"]
        base["licenses"] += ["LICENSE.TXT", *[item["path"] for item in host["license_supplements"]]]
        base["license_supplements"].extend(host["license_supplements"])
        base.pop("exclude", None)
    else:
        base.pop("derived_runtime")
        base["include"] = [s for s in base["include"] if not s.startswith(("lib/libc/glibc/", "lib/libc/include/"))]
        base["include"].extend(["lib/libc/glibc/LICENSES", *target["sysroot"]])
        base["components"]["mingw"] = {"paths": target["sysroot"], "license": "lib/libc/mingw/COPYING"}
    return base


def compiler_index(platform, provenance):
    target, compiler_target = (CROSS_TARGETS if provenance.get("cross") else PLATFORMS)[platform]
    if provenance["platform"] != platform or provenance["target"] != target:
        raise ValueError("release manifest must describe the selected platform and target")
    if provenance["compiler_target"] != (compiler_target or target):
        raise ValueError("release manifest has an unexpected compiler_target")
    result = {
        "format": 2,
        "target": target,
        "flavor": "clang-linux" if "header_archive" in provenance else "zig" if compiler_target else "llvm-mingw",
        "licenses": provenance["licenses"],
        "runtime_dirs": provenance.get("runtime_dirs", []),
        "source": provenance,
    }
    for role in ("cc", "cxx", "ar"):
        command = provenance["tools"][role]
        if not isinstance(command, list) or not command or not all(isinstance(part, str) for part in command):
            raise ValueError(f"release manifest tools.{role} must be a command array")
        name, *args = command
        if result["flavor"] == "clang-linux" and role in ("cc", "cxx"):
            args.extend(["--target=" + target, "-no-canonical-prefixes", "-fintegrated-cc1", "-gen-reproducer=off"])
        elif compiler_target and role in ("cc", "cxx"):
            args.extend(["-target", compiler_target])
        result[role] = {"path": name, "args": args}
    return result


def path_patterns(rules, key):
    if not isinstance(rules, list) or any(
        not isinstance(rule, str) or not safe_path(rule.removesuffix("/")) for rule in rules
    ):
        raise ValueError(f"release manifest {key} must contain exact paths or directory prefixes")
    return rules


def matches(name, rules):
    return any(
        name == rule.removesuffix("/") or rule.endswith("/") and name.startswith(rule)
        for rule in rules
    )


def source_entries(source, provenance, windows):
    is_zip = isinstance(source, zipfile.ZipFile)
    entries = {}
    keys = set()
    prefix = None
    included = path_patterns(provenance["include"], "include") if "include" in provenance else None
    excluded = path_patterns(provenance.get("exclude", []), "exclude")
    for item in source.infolist() if is_zip else source.getmembers():
        original = (item.filename if is_zip else item.name).rstrip("/")
        top, _, name = original.partition("/")
        if not safe_path(top) or prefix is not None and prefix != top:
            raise ValueError("upstream archive must have a single root directory")
        prefix = top
        if not name:
            continue
        if not safe_path(name) or name.lower() in {INDEX_NAME, TREE_NAME, READY_NAME, LEASE_NAME}:
            raise ValueError(f"invalid upstream archive path {original!r}")
        if included is not None and not matches(name, included) or matches(name, excluded):
            continue
        key = name.casefold() if windows else name
        if key in keys:
            raise ValueError(f"duplicate upstream archive path {original!r}")
        keys.add(key)
        if is_zip:
            mode = (item.external_attr >> 16) & 0o777 if item.create_system == 3 else 0
            kind = stat.S_IFMT(item.external_attr >> 16) if item.create_system == 3 else 0
            if not kind:
                kind = stat.S_IFDIR if item.is_dir() else stat.S_IFREG
            if item.create_system != 3 or not item.external_attr >> 16:
                mode = 0o755 if item.is_dir() or name.lower().endswith(".exe") else 0o644
            link = ""
            if kind == stat.S_IFLNK:
                if item.file_size > 4096:
                    raise ValueError(f"oversized upstream link {original!r}")
                link = source.read(item).decode("utf-8")
        else:
            mode = item.mode & 0o777
            kind = stat.S_IFDIR if item.isdir() else stat.S_IFREG
            link = item.linkname
            if item.issym() or item.islnk():
                kind = stat.S_IFLNK
            elif not item.isdir() and not item.isfile():
                raise ValueError(f"unsupported upstream archive entry {original!r}")
        if kind not in {stat.S_IFDIR, stat.S_IFREG, stat.S_IFLNK}:
            raise ValueError(f"unsupported upstream archive entry {original!r}")
        entries[name] = Entry(item, mode, kind, link)
    return prefix, entries


def link_target(name, entry, prefix):
    if entry.link.startswith("/") or any(ch in entry.link for ch in "\\:\x00") or not entry.link:
        raise ValueError(f"invalid upstream archive link {name!r} to {entry.link!r}")
    if isinstance(entry.source, tarfile.TarInfo) and entry.source.islnk():
        target = entry.link.removeprefix(prefix + "/")
        if target == entry.link:
            raise ValueError(f"hard link {name!r} has a target outside the upstream root")
    else:
        target = posixpath.normpath(posixpath.join(posixpath.dirname(name), entry.link))
    if not safe_path(target) and target != ".":
        raise ValueError(f"invalid upstream archive link {name!r} to {entry.link!r}")
    return target


def regular_target(name, entries, prefix):
    seen = set()
    while name not in seen:
        seen.add(name)
        entry = entries.get(name)
        if entry and entry.kind == stat.S_IFREG:
            return name
        if not entry or entry.kind != stat.S_IFLNK:
            break
        name = link_target(name, entry, prefix)
    raise ValueError(f"archive link has no regular file target {name!r}")


def payload_directories(entries, additional):
    directories = {name: entry.mode for name, entry in entries.items() if entry.kind == stat.S_IFDIR}
    for name in (*entries, *additional):
        parent = posixpath.dirname(name)
        while parent and parent not in directories:
            if parent in entries or parent in additional:
                raise ValueError(f"archive member {name!r} has a nondirectory ancestor {parent!r}")
            directories[parent] = 0o755
            parent = posixpath.dirname(parent)
    return directories


def emit_member(tar, tree, name, mode, kind, *, stream=None, size=0, target="", critical=False):
    header = tarfile.TarInfo(name)
    header.mode = mode
    record = {"path": name, "type": kind, "mode": mode}
    if kind == "file":
        header.size = size
        reader = HashingReader(stream, critical)
        tar.addfile(header, reader)
        record.update(size=size, sha256=reader.checksum.hexdigest())
        tree.append(record)
        if critical:
            return {"size": size, "chunks": reader.chunk_hashes()}
        return None
    header.type = {"dir": tarfile.DIRTYPE, "symlink": tarfile.SYMTYPE, "hardlink": tarfile.LNKTYPE}[kind]
    if kind != "dir":
        header.linkname = target
        record["link"] = target
    tar.addfile(header)
    tree.append(record)
    return None


def linux_sysroot(cache, provenance):
    inputs = {}
    for key in ("header_archive", "sysroot"):
        pin = provenance[key]
        if key == "sysroot":
            if pin["source"] != "runtime/linux-amd64/cpx-linux-sysroot.tar":
                raise ValueError("unexpected derived Linux runtime path")
            source = ROOT / "release" / pin["source"]
        else:
            source = cache / pin["filename"]
        if not source.is_file() or source.stat().st_size != pin["size"] or sha256(source) != pin["sha256"]:
            raise ValueError(f"expected a verified {source} (see scripts/fetch_posix.py and scripts/prepare_linux_sysroot.py)")
        with tarfile.open(source) as archive:
            if key == "sysroot":
                for entry in archive:
                    if not entry.isfile() or not safe_path(entry.name) or "/" in entry.name:
                        raise ValueError(f"invalid Linux runtime member {entry.name}")
                    inputs["sysroot/lib/" + entry.name] = archive.extractfile(entry).read()
                continue
            include = ["lib/libcxx/include/", "lib/libcxxabi/include/", "lib/libunwind/include/",
                       *[f"lib/libc/include/{part}/" for part in
                         ("x86_64-linux-gnu", "generic-glibc", "x86-linux-any", "any-linux-any")],
                       *[name for name in provenance["licenses"] if not name.startswith("licenses/")]]
            prefix, entries = source_entries(archive, {"include": include}, True)
            for name, entry in entries.items():
                if entry.kind != stat.S_IFDIR:
                    regular = regular_target(name, entries, prefix)
                    dest = name if name in provenance["licenses"] else "sysroot/" + name
                    inputs[dest] = archive.extractfile(entries[regular].source).read()
    return inputs


def normalize_archive(upstream, workspace, platform, provenance, supplements, runtime, encoder):
    windows = platform.startswith("windows-")
    index = compiler_index(platform, provenance)
    opener = zipfile.ZipFile if upstream.suffix == ".zip" else tarfile.open
    with opener(upstream) as source:
        prefix, entries = source_entries(source, provenance, windows)
        licenses = index["licenses"]
        if not isinstance(licenses, list) or not licenses or any(not safe_path(name) for name in licenses):
            raise ValueError("release manifest licenses must contain relative file paths")
        tools = {index[role]["path"] for role in ("cc", "cxx", "ar")}
        if windows:
            if "linker" in provenance["tools"]:
                tools.add(provenance["tools"]["linker"][0])
            tools.update(name for name in entries if name.lower().endswith((".exe", ".dll", ".cfg")))
        if any(name in entries or name not in licenses for name in supplements):
            raise ValueError("release license supplements must be unique entries listed in licenses")
        if "header_archive" in provenance:
            inputs = linux_sysroot(upstream.parent, provenance)
            if inputs.keys() & (entries.keys() | supplements.keys()):
                raise ValueError("Linux SDK member collides with a driver file")
            supplements = {**supplements, **inputs}
        for name in sorted(tools | (set(licenses) - supplements.keys())):
            if not safe_path(name):
                raise ValueError(f"invalid required archive file path {name!r}")
            regular_target(name, entries, prefix)
        for name in index["runtime_dirs"]:
            if not safe_path(name) or not any(path.startswith(name + "/") for path in entries):
                raise ValueError(f"required runtime directory {name!r} is missing")

        resolved = {name: name if windows else regular_target(name, entries, prefix) for name in tools}
        additional = set(supplements)
        if runtime:
            if DERIVED_RUNTIME_PATH in entries or DERIVED_RUNTIME_PATH in additional:
                raise ValueError(f"upstream archive already contains {DERIVED_RUNTIME_PATH}")
            index["runtime_dirs"] = [*index["runtime_dirs"], posixpath.dirname(DERIVED_RUNTIME_PATH)]
            additional.add(DERIVED_RUNTIME_PATH)
            resolved[DERIVED_RUNTIME_PATH] = DERIVED_RUNTIME_PATH
        critical_names = set(resolved.values())
        audited = {}
        tree = []
        hardlinks = {}
        directories = payload_directories(entries, additional)
        with zstd_writer(workspace / PAYLOAD_NAME, encoder) as compressed:
            with tarfile.open(fileobj=compressed, mode="w|", format=tarfile.PAX_FORMAT, copybufsize=COPY_SIZE) as tar:
                for name, mode in sorted(directories.items()):
                    emit_member(tar, tree, name, mode, "dir")
                for name, entry in entries.items():
                    if entry.kind == stat.S_IFDIR:
                        continue
                    if entry.kind == stat.S_IFLNK:
                        link_target(name, entry, prefix)
                        if windows:
                            entry = entries[regular_target(name, entries, prefix)]
                        elif isinstance(entry.source, tarfile.TarInfo) and entry.source.islnk():
                            hardlinks[name] = regular_target(name, entries, prefix)
                            continue
                        else:
                            emit_member(tar, tree, name, entry.mode, "symlink", target=entry.link)
                            continue
                    if isinstance(source, zipfile.ZipFile):
                        stream, size = source.open(entry.source), entry.source.file_size
                    else:
                        stream, size = source.extractfile(entry.source), entry.source.size
                    with stream:
                        record = emit_member(tar, tree, name, entry.mode, "file", stream=stream, size=size,
                                             critical=name in critical_names)
                    if record is not None:
                        audited[name] = record
                for name, data in sorted(supplements.items()):
                    critical = posixpath.dirname(name) == "sysroot/lib"
                    record = emit_member(tar, tree, name, 0o644, "file", stream=io.BytesIO(data),
                                         size=len(data), critical=critical)
                    if critical:
                        audited[name] = record
                        resolved[name] = name
                if runtime:
                    with runtime.open("rb") as stream:
                        audited[DERIVED_RUNTIME_PATH] = emit_member(
                            tar, tree, DERIVED_RUNTIME_PATH, 0o755, "file", stream=stream,
                            size=runtime.stat().st_size, critical=True,
                        )
                    if tree[-1]["sha256"] != provenance["derived_runtime"]["sha256"]:
                        raise ValueError("normalized archive contains an unexpected Linux runtime SHA-256")
                for name, target in sorted(hardlinks.items()):
                    emit_member(tar, tree, name, entries[target].mode, "hardlink", target=target)

    with zstd_writer(workspace / TREE_NAME, encoder, metadata=True) as compressed:
        compressed.write(json.dumps({"format": 1, "entries": tree}, ensure_ascii=False, separators=(",", ":")).encode("utf-8"))
    index["tree_sha256"] = sha256(workspace / TREE_NAME)
    index["archive_size"] = (workspace / PAYLOAD_NAME).stat().st_size
    index["critical_files"] = {
        name: audited[target] if name == target else dict(audited[target], resolved=target)
        for name, target in sorted(resolved.items())
    }
    data = json.dumps(index, ensure_ascii=False, sort_keys=True, indent=2).encode("utf-8") + b"\n"
    (workspace / INDEX_NAME).write_bytes(data)


def artifact_name(platform, program="cpx"):
    return f"{program}-{platform}" + (".exe" if platform.startswith("windows-") else "")


def publish(source, destination):
    for attempt in range(7):
        try:
            os.replace(source, destination)
            return
        except OSError as error:
            if getattr(error, "winerror", None) not in {5, 32, 33} or attempt == 6:
                raise
            time.sleep(0.05 * 2 ** attempt)


def license_supplements(provenance):
    supplements = {}
    for license_file in provenance.get("license_supplements", []):
        source, name = license_file["source"], license_file["path"]
        if (not safe_path(source) or not source.startswith("licenses/")
                or not safe_path(name) or not name.startswith("licenses/") or name in supplements):
            raise ValueError("release license supplements require unique licenses/ paths")
        content = (ROOT / "release" / source).read_bytes()
        if not content or hashlib.sha256(content).hexdigest() != license_file["sha256"]:
            raise ValueError(f"license supplement failed SHA-256 verification: {source}")
        supplements[name] = content
    return supplements


def fetch_archive(archive, upstream):
    print(f"Downloading {upstream.name}...", flush=True)
    with tempfile.TemporaryDirectory(prefix=".download-", dir=upstream.parent) as directory:
        download = Path(directory) / upstream.name
        subprocess.run(
            ["curl", "--fail", "--location", "--retry", "1", "--connect-timeout", "12",
             "--max-time", "600", "--proto", "=https", "--silent", "--show-error",
             "--output", str(download), archive["url"]],
            check=True,
        )
        if download.stat().st_size != archive["size"] or sha256(download) != archive["sha256"]:
            raise ValueError(f"downloaded archive failed verification: {archive['url']}")
        os.replace(download, upstream)


def wasi_release():
    return json.loads((ROOT / "internal/toolchain/wasi.json").read_text(encoding="utf-8"))


def prepare_wasi(platform, args):
    spec = wasi_release()
    pin = spec["hosts"][platform]
    archive = args.cache / pin["filename"]
    if not archive.exists() and args.fetch_wasi:
        url = f'https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-{spec["version"]}/{archive.name}'
        fetch_archive(dict(pin, url=url), archive)
    if not archive.is_file() or archive.stat().st_size != pin["size"] or sha256(archive) != pin["sha256"]:
        raise ValueError(f"missing or incorrect WASI SDK archive {archive} (see --fetch-wasi)")
    if args.with_wasi_sdk and not args.prepare:
        with tempfile.TemporaryDirectory(prefix=".wasi-", dir=args.dist) as work:
            copy = Path(work) / archive.name
            shutil.copyfile(archive, copy)
            if sha256(copy) != pin["sha256"]:
                raise ValueError(f"WASI SDK archive changed during copy: {archive}")
            publish(copy, args.dist / archive.name)


def prepared_digests(directory):
    names = {PAYLOAD_NAME, INDEX_NAME, TREE_NAME}
    try:
        records = (directory / "SHA256SUMS").read_text(encoding="ascii").splitlines()
        hashes = {name: checksum for checksum, name in (line.split(maxsplit=1) for line in records)}
        if len(records) != len(names) or hashes.keys() != names:
            return None
        if all(sha256(directory / name) == expected for name, expected in hashes.items()):
            return hashes
    except (OSError, ValueError):
        pass
    return None


def prepare_bundle(platform, cache, download_windows, encoder, *, cross=False):
    config = (ROOT / "release" / f"{platform}.json").read_bytes()
    provenance = json.loads(config.decode("utf-8-sig"))
    if cross:
        provenance = cross_provenance(platform)
        config = json.dumps(provenance, sort_keys=True).encode("utf-8")
    supplements = license_supplements(provenance)
    runtime = None
    if "derived_runtime" in provenance:
        metadata = provenance["derived_runtime"]
        if (provenance["target"] != PLATFORMS["linux-amd64"][0] or metadata["path"] != DERIVED_RUNTIME_PATH
                or metadata["source"] != DERIVED_RUNTIME_SOURCE):
            raise ValueError("the derived libcpx-cxx.so runtime is only supported on Linux")
        runtime = ROOT / "release" / DERIVED_RUNTIME_SOURCE
        if not runtime.is_file() or sha256(runtime) != metadata["sha256"]:
            raise ValueError(f"put the verified derived runtime at {runtime}")
    archive = provenance["archive"]
    filename = archive["filename"]
    if not safe_path(filename) or "/" in filename or not filename.endswith((".zip", ".tar.xz")):
        raise ValueError("upstream archive filename must be a local ZIP or tar.xz name")
    upstream = cache / filename
    if not upstream.is_file() and download_windows and platform == "windows-amd64":
        cache.mkdir(parents=True, exist_ok=True)
        fetch_archive(archive, upstream)
    if not upstream.is_file():
        raise ValueError(f"put the pinned upstream archive at {upstream} (source {archive['url']})")
    actual_digest = sha256(upstream)
    if actual_digest != archive["sha256"].lower():
        raise ValueError(f"upstream archive SHA-256 mismatch for {upstream}")
    key = hashlib.sha256(config + actual_digest.encode("ascii"))
    for material in (Path(__file__), ENCODER / "main.go", ROOT / "go.mod", ROOT / "go.sum"):
        key.update(material.read_bytes())
    identity = key.hexdigest()
    bundles = cache / "bundles"
    bundles.mkdir(parents=True, exist_ok=True)
    kind = "cross-" if cross else ""
    destination = bundles / f"{kind}{platform}-{identity}"
    digests = prepared_digests(destination)
    if digests is not None:
        return destination, digests
    print(f"Preparing {platform} from {filename}...", flush=True)
    with tempfile.TemporaryDirectory(prefix=f".prepare-{platform}-", dir=bundles) as directory:
        work = Path(directory)
        normalize_archive(upstream, work, platform, provenance, supplements, runtime, encoder)
        digests = {name: sha256(work / name) for name in sorted((PAYLOAD_NAME, INDEX_NAME, TREE_NAME))}
        (work / "SHA256SUMS").write_text(
            "".join(f"{digest}  {name}\n" for name, digest in digests.items()), encoding="ascii", newline="\n",
        )
        destination.mkdir(exist_ok=True)
        for name in (*digests, "SHA256SUMS"):
            publish(work / name, destination / name)
    return destination, digests


def payload_name(platform, cross):
    suffix = "-cross" if cross else ""
    return f"cpx-toolchain-{platform}{suffix}.tar.zst"


def package(platform, bundle, digests, encoder, args, cross=None):
    go_os, go_arch = platform.split("-")
    with tempfile.TemporaryDirectory(prefix=f"package-{platform}-", dir=args.cache) as directory:
        work = Path(directory)
        virtual = ROOT / "internal" / "toolchain" / "bundles"
        overlay = work / "overlay.json"
        env = go_environment()
        env.update(GOOS=go_os, GOARCH=go_arch)
        shim = work / ("cpx-shim.exe" if go_os == "windows" else "cpx-shim")
        subprocess.run(
            [args.go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
             "-ldflags=-s -w", "-o", str(shim), "./cmd/cpx-shim"],
            cwd=ROOT, env=env, check=True,
        )
        packed_shim = work / SHIM_NAME
        with shim.open("rb") as source, packed_shim.open("wb") as output:
            subprocess.run([str(encoder), "tree"], stdin=source, stdout=output, check=True)
        replacements = {str(virtual / name): str(bundle / name) for name in digests}
        replacements[str(ROOT / "internal" / "env" / "bundles" / SHIM_NAME)] = str(packed_shim)
        tags = ["cpx_bundle"]
        if args.seed:
            replacements[str(ROOT / "internal/registry/bundles/cpx-registry.zip")] = str(args.seed)
            tags.append("cpx_registry")
        print(f"Linking {platform} with embedded SHA-256 {digests[PAYLOAD_NAME]}...", flush=True)
        link_flags = [
            "-s", "-w",
            "-X", f"cpx/internal/toolchain.bundleSHA256={digests[PAYLOAD_NAME]}",
            "-X", f"cpx/internal/toolchain.indexSHA256={digests[INDEX_NAME]}",
            "-X", f"cpx/internal/toolchain.treeSHA256={digests[TREE_NAME]}",
            "-X", f"cpx/internal/env.shimSHA256={sha256(packed_shim)}",
        ]
        if cross:
            directory, hashes = cross
            tags.append("cpx_cross")
            for name in (INDEX_NAME, TREE_NAME):
                replacements[str(virtual / ("cross-" + name))] = str(directory / name)
            for field, name in (("Bundle", PAYLOAD_NAME), ("Tree", TREE_NAME), ("Index", INDEX_NAME)):
                link_flags.extend(["-X", f"cpx/internal/toolchain.cross{field}SHA256={hashes[name]}"])
        if args.official_registry_url:
            link_flags.extend([
                "-X", f"cpx/internal/registry.officialRegistryURL={args.official_registry_url}",
                "-X", f"cpx/internal/registry.officialRegistryKey={args.official_registry_key}",
            ])
        with tempfile.TemporaryDirectory(prefix=f".package-{platform}-", dir=args.dist) as out:
            def link(program):
                artifact = Path(out) / artifact_name(platform, program)
                overlay.write_text(json.dumps({"Replace": replacements}), encoding="utf-8")
                subprocess.run(
                    [args.go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-tags=" + ",".join(tags),
                     f"-overlay={overlay}", "-ldflags=" + " ".join(link_flags),
                     "-o", str(artifact), "./cmd/cpx"],
                    cwd=ROOT, env=env, check=True,
                )
                artifact.chmod(0o755)
                return artifact

            artifact = link("cpx")
            extras = []
            if args.with_light:
                empty = work / "empty.tar.zst"
                empty.write_bytes(b"")
                replacements[str(virtual / PAYLOAD_NAME)] = str(empty)
                extras.append(link("cpx-light"))
            for is_cross, source in ((False, (bundle, digests) if args.with_light else None), (True, cross)):
                if source is None:
                    continue
                archive = Path(out) / payload_name(platform, is_cross)
                shutil.copyfile(source[0] / PAYLOAD_NAME, archive)
                if sha256(archive) != source[1][PAYLOAD_NAME]:
                    raise ValueError(f"toolchain payload changed during packaging: {archive.name}")
                extras.append(archive)
            runner = Path(out) / artifact_name(platform, "cpx-vm")
            subprocess.run(
                [args.go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                 "-ldflags=-s -w", "-o", str(runner), "./cmd/cpx-vm"],
                cwd=ROOT, env=env, check=True,
            )
            runner.chmod(0o755)
            for extra in extras:
                publish(extra, args.dist / extra.name)
            publish(runner, args.dist / runner.name)
            destination = args.dist / artifact.name
            publish(artifact, destination)
        print(f"Built {destination}", flush=True)


def go_environment():
    env = dict(os.environ, CGO_ENABLED="0", GOAMD64="v1",
               GOENV="off", GOFLAGS="", GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off")
    env.pop("GOOS", None)
    env.pop("GOARCH", None)
    return env


def build_encoder(go, work):
    encoder = work / ("packzstd.exe" if os.name == "nt" else "packzstd")
    subprocess.run(
        [go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-o", str(encoder), "./scripts/packzstd"],
        cwd=ROOT, env=go_environment(), check=True,
    )
    return encoder


def write_checksums(dist):
    paths = [dist / artifact_name(platform, program)
             for platform in PLATFORMS for program in ("cpx", "cpx-light", "cpx-vm")]
    paths.extend(dist / payload_name(platform, cross) for platform in PLATFORMS for cross in (False, True))
    paths.extend(dist / pin["filename"] for pin in wasi_release()["hosts"].values())
    paths.append(dist / "cpx-offline-registry.zip")
    paths.append(dist / "cpx-registry.zip")
    with tempfile.TemporaryDirectory(prefix=".checksums-", dir=dist) as directory:
        checksums = Path(directory) / "SHA256SUMS"
        with checksums.open("w", encoding="ascii", newline="\n") as stream:
            for path in sorted(paths):
                if path.is_file():
                    stream.write(f"{sha256(path)}  {path.name}\n")
        publish(checksums, dist / checksums.name)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--platform", action="append", choices=PLATFORMS,
                        help="build only this platform (repeat to select multiple, default is all)")
    parser.add_argument("--go", help=f"path to the release toolchain {RELEASE_GO_VERSION} (.bootstrap/go or PATH)")
    parser.add_argument("--prepare", action="store_true", help="prepare the internal toolchain archives without linking")
    parser.add_argument("--fetch-windows", action="store_true", help="download the pinned Windows archive if missing")
    parser.add_argument("--fetch-registry", action="store_true", help="download missing pinned package archives")
    parser.add_argument("--fetch-wasi", action="store_true", help="cache and verify missing WASI SDK archives")
    parser.add_argument("--with-wasi-sdk", action="store_true", help="copy verified WASI SDK archives next to cpx")
    parser.add_argument("--with-light", action="store_true", help="also build the small CLI and its verified native payload")
    parser.add_argument("--with-cross", action="store_true", help="pin and ship the cross driver and target sysroot per host")
    parser.add_argument("--no-bundled-registry", action="store_true", help="build a CLI with no embedded package snapshot")
    parser.add_argument("--cache", type=Path, default=ROOT / ".bootstrap", help="upstream archive directory")
    parser.add_argument("--official-registry-url", help="official HTTPS base URL for the cpx registry")
    parser.add_argument("--official-registry-key", help="official raw Ed25519 public key encoded as standard base64")
    version = (ROOT / "internal/version/VERSION").read_text(encoding="ascii").strip()
    parser.add_argument("--dist", type=Path, default=ROOT / "dist" / version, help="artifact output directory")
    args = parser.parse_args()
    if args.official_registry_url is not None or args.official_registry_key is not None:
        endpoint, key = args.official_registry_url, args.official_registry_key
        if not endpoint or not key:
            parser.error("the official registry URL and public key must be supplied together")
        try:
            url = urlsplit(endpoint)
            valid_endpoint = (
                url.scheme == "https" and url.hostname and url.username is None
                and url.fragment == "" and url.query == "" and url.port != 0
                and not any(ord(ch) < 33 or ord(ch) > 126 or ch in "\\\"'?#" for ch in endpoint)
            )
            public_key = base64.b64decode(key, validate=True)
        except (ValueError, binascii.Error):
            parser.error("invalid official registry URL or public key")
        if not valid_endpoint or len(public_key) != 32 or base64.b64encode(public_key).decode("ascii") != key:
            parser.error("expected an HTTPS base URL and a raw 32-byte Ed25519 public key in standard base64")
    args.cache = args.cache.resolve()
    args.dist = args.dist.resolve()
    local = args.cache / "go" / "bin" / ("go.exe" if os.name == "nt" else "go")
    args.go = args.go or (str(local) if local.is_file() else shutil.which("go"))
    if not args.go:
        parser.error(f"{RELEASE_GO_VERSION} is required to match the release notices; run scripts/bootstrap_go.py")
    if args.go and Path(args.go).is_file():
        args.go = str(Path(args.go).resolve())
    try:
        version = subprocess.check_output(
            [args.go, "version"], text=True, cwd=ROOT, env=go_environment(),
        ).strip()
    except (OSError, subprocess.CalledProcessError) as error:
        parser.error(f"could not check release Go toolchain: {error}")
    if version.split()[2:3] != [RELEASE_GO_VERSION]:
        parser.error(f"expected {RELEASE_GO_VERSION} to match the release notices, found {version}")
    if not args.prepare:
        args.dist.mkdir(parents=True, exist_ok=True)
        if (args.dist / "SHA256SUMS.sig").exists():
            parser.error("refusing to replace a signed release, use a fresh --dist directory")
    args.cache.mkdir(parents=True, exist_ok=True)
    failed = False
    with tempfile.TemporaryDirectory(prefix=".encoder-", dir=args.cache) as directory:
        args.seed = None
        try:
            encoder = build_encoder(args.go, Path(directory))
            # A release configured with an HTTPS trust root must never fallback to
            # an unsigned seed. Both platform binaries embed the very same snapshot.
            if not (args.prepare or args.official_registry_url or args.no_bundled_registry):
                host = Path(directory) / ("cpx-host.exe" if os.name == "nt" else "cpx-host")
                subprocess.run([args.go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                                "-o", str(host), "./cmd/cpx"], cwd=ROOT, env=go_environment(), check=True)
                args.seed = Path(directory) / "cpx-registry.zip"
                build_site(host, args.cache / "registry-downloads", args.fetch_registry, args.seed)
                publish(args.seed, args.dist / args.seed.name)
                args.seed = args.dist / args.seed.name
        except (KeyError, ValueError, tarfile.TarError) as error:
            parser.error(f"cannot build cpx registry: {error}")
        except (OSError, subprocess.CalledProcessError) as error:
            parser.error(f"cannot prepare release tools or registry: {error}")
        for platform in dict.fromkeys(args.platform or PLATFORMS):
            try:
                if args.fetch_wasi or args.with_wasi_sdk:
                    prepare_wasi(platform, args)
                bundle, digests = prepare_bundle(platform, args.cache, args.fetch_windows, encoder)
                cross = (prepare_bundle(platform, args.cache, args.fetch_windows, encoder, cross=True)
                         if args.with_cross else None)
                if args.prepare:
                    print(bundle / PAYLOAD_NAME, flush=True)
                    if cross:
                        print(cross[0] / PAYLOAD_NAME, flush=True)
                else:
                    package(platform, bundle, digests, encoder, args, cross)
            except (OSError, ValueError, KeyError, subprocess.CalledProcessError, tarfile.TarError,
                    zipfile.BadZipFile) as error:
                print(f"{platform}: {error}", file=sys.stderr)
                failed = True
        if not failed and not args.prepare:
            write_checksums(args.dist)
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
