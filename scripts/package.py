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
from portable_cli import portable_name, write_portable_cli

ROOT = Path(__file__).resolve().parent.parent
# 发行工具链版本还用于核对第三方许可说明，开发机的引导脚本也从这里读取同一版本。
RELEASE_GO_VERSION = "go1.27.4"
ENCODER = ROOT / "scripts" / "packzstd"
# 与 Go 安装端约定的载荷、索引和树清单名称。安装完成标记和租约文件由接收端管理，
# 不能由上游归档提供。
PAYLOAD_NAME = "toolchain.tar.zst"
INDEX_NAME = "cpx-toolchain.json"
TREE_NAME = "cpx-toolchain-tree.json.zst"
SHIM_NAME = "kaede-shim.zst"
READY_NAME = ".cpx-complete"
LEASE_NAME = ".cpx-lease-v1"
CRITICAL_CHUNK_SIZE = 4 * 1024 * 1024
COPY_SIZE = 1024 * 1024
DERIVED_RUNTIME_PATH = "cpx-runtime/libcpx-cxx.so"
DERIVED_RUNTIME_SOURCE = "runtime/linux-amd64/libcpx-cxx.so"
# 映射宿主平台、cpx 目标三元组和驱动使用的目标名称。交叉编译仍按宿主选取可运行的驱动。
PLATFORMS = {
    "windows-amd64": ("x86_64-w64-windows-gnu", ""),
    "linux-amd64": ("x86_64-unknown-linux-gnu", "x86_64-linux-gnu.2.17"),
}
CROSS_TARGETS = {
    "windows-amd64": PLATFORMS["linux-amd64"],
    "linux-amd64": (PLATFORMS["windows-amd64"][0], "x86_64-windows-gnu"),
}


# 统一描述 ZIP 和 tar 中的原始条目。保留源对象以便流式读取，
# 权限、文件类型和链接目标则按同一规则处理。
@dataclass(frozen=True)
class Entry:
    source: tarfile.TarInfo | zipfile.ZipInfo
    mode: int
    kind: int
    link: str = ""


# 读取文件的实际内容计算摘要，供原始归档、准备缓存和最终发行校验清单使用。
def sha256(path):
    with path.open("rb") as stream:
        return stream_sha256(stream)


# 按块读取到流结束，避免将大型工具链载荷整体保存在内存中。
def stream_sha256(stream):
    checksum = hashlib.sha256()
    for block in iter(lambda: stream.read(1024 * 1024), b""):
        checksum.update(block)
    return checksum.hexdigest()


# 为 tar 写入器提供读接口。一次传输同时计算完整文件摘要和关键文件分块摘要，
# 避免再遍历一次上游归档。
class HashingReader:
    # 所有文件都需要整文件摘要，只有关键文件维护额外的分块状态，普通头文件不产生分块索引。
    def __init__(self, stream, critical):
        self.stream = stream
        self.checksum = hashlib.sha256()
        self.chunk = hashlib.sha256() if critical else None
        self.chunk_bytes = 0
        self.chunks = []

    # 每次读取可能跨越固定分块边界。按剩余容量切分输入，使摘要与外层复制缓冲区的大小无关。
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

    # 追加尚未凑满一块的尾部摘要。恰好落在边界时直接返回完整块列表，避免多出一个空块。
    def chunk_hashes(self):
        if self.chunk_bytes:
            return [*self.chunks, self.chunk.hexdigest()]
        return self.chunks


# 把未压缩数据流送入本机编码器，正文和元数据分别选择压缩模式。先关闭标准输入，
# 再检查编码器是否完整输出。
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


# 只接受已经规范化的 POSIX 相对路径，
# 排除越出根目录的引用、反斜杠、盘符及包含空字节的名字。
def safe_path(name):
    return (
        isinstance(name, str)
        and bool(name)
        and name not in {".", ".."}
        and not name.startswith(("/", "../"))
        and not any(ch in name for ch in "\\:\x00")
        and posixpath.normpath(name) == name
    )


# 根据宿主与跨平台清单组合驱动、头文件和目标系统链接输入，
# 要求原生与交叉配置使用同一 Zig 版本。
def cross_provenance(platform):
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
        # Windows 端使用能在本机执行的 LLVM 驱动，同时保留 Linux 归档用于提取头文件，
        # 并加入预生成的 glibc 链接输入。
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
        # Linux 端保留本机 Zig，改选 Windows 目标需要的 MinGW 资源，
        # 排除只适用于 Linux 目标的派生运行库。
        base.pop("derived_runtime")
        base["include"] = [s for s in base["include"] if not s.startswith(("lib/libc/glibc/", "lib/libc/include/"))]
        base["include"].extend(["lib/libc/glibc/LICENSES", *target["sysroot"]])
        base["components"]["mingw"] = {"paths": target["sysroot"], "license": "lib/libc/mingw/COPYING"}
    return base


# 校验平台与编译目标的一致性，把清单中的命令数组拆成可执行路径和默认参数，
# 生成安装端使用的工具链索引。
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
        # Windows 上的 Clang 和 Zig 驱动采用不同的目标参数形式，不能直接沿用宿主原生配置。
        if result["flavor"] == "clang-linux" and role in ("cc", "cxx"):
            args.extend(["--target=" + target, "-no-canonical-prefixes", "-fintegrated-cc1", "-gen-reproducer=off"])
        elif compiler_target and role in ("cc", "cxx"):
            args.extend(["-target", compiler_target])
        result[role] = {"path": name, "args": args}
    return result


# 检查包含和排除规则。末尾斜杠表示目录前缀，其他规则必须精确对应一条归档路径。
def path_patterns(rules, key):
    if not isinstance(rules, list) or any(
        not isinstance(rule, str) or not safe_path(rule.removesuffix("/")) for rule in rules
    ):
        raise ValueError(f"release manifest {key} must contain exact paths or directory prefixes")
    return rules


# 按完整路径或带分隔符的目录前缀匹配，避免短前缀误选名称相近的兄弟目录。
def matches(name, rules):
    return any(
        name == rule.removesuffix("/") or rule.endswith("/") and name.startswith(rule)
        for rule in rules
    )


# 去掉上游归档的唯一顶层目录，按平台配置筛选条目并转换为统一描述，
# 后续只从通过检查的集合中解析链接。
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
        # 在筛选规则生效前先拒绝不规范路径和安装端保留名称，避免上游内容与本地状态文件冲突。
        if not safe_path(name) or name.lower() in {INDEX_NAME, TREE_NAME, READY_NAME, LEASE_NAME}:
            raise ValueError(f"invalid upstream archive path {original!r}")
        if included is not None and not matches(name, included) or matches(name, excluded):
            continue
        # 路径应按安装平台判重。即使在区分大小写的系统上打包，
        # Windows 目标也不能含有仅大小写不同的同名项。
        key = name.casefold() if windows else name
        if key in keys:
            raise ValueError(f"duplicate upstream archive path {original!r}")
        keys.add(key)
        if is_zip:
            # 部分 ZIP 未记录 Unix 类型和权限，依据目录标记与程序后缀补全默认值。
            # 带链接属性的成员单独读取目标。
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


# 把归档中的链接目标换算到去掉顶层目录后的路径空间。tar 硬链接相对归档根，
# 符号链接相对所在目录。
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


# 沿链接链查找最终普通文件。目标缺失、指向目录以及循环引用都不能作为实际文件内容使用。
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


# 为上游成员和附加资源补齐未显式列出的父目录，保留已有的目录权限，
# 并拒绝把普通文件当成上级目录。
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


# 同步写入归档成员和安装树清单。普通文件直接对流入 tar 的字节计算摘要，
# 关键文件还返回供快速核验的分块信息。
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


# 合并两类固定输入，为 Windows 宿主准备 Linux 交叉编译环境。头文件来自本地 Zig 归档，
# 链接输入来自仓库中的派生 sysroot。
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
            # 在 Windows 目标目录规则下检查头文件，并把链接还原成普通文件内容。
            # 许可文件保留索引约定的独立位置。
            prefix, entries = source_entries(archive, {"include": include}, True)
            for name, entry in entries.items():
                if entry.kind != stat.S_IFDIR:
                    regular = regular_target(name, entries, prefix)
                    dest = name if name in provenance["licenses"] else "sysroot/" + name
                    inputs[dest] = archive.extractfile(entries[regular].source).read()
    return inputs


# 把上游工具链、补充许可和派生资源规范化为压缩载荷、树清单与编译器索引。
# 三者由同一次遍历建立文件内容和摘要的对应关系。
def normalize_archive(upstream, workspace, platform, provenance, supplements, runtime, encoder):
    windows = platform.startswith("windows-")
    index = compiler_index(platform, provenance)
    opener = zipfile.ZipFile if upstream.suffix == ".zip" else tarfile.open
    with opener(upstream) as source:
        prefix, entries = source_entries(source, provenance, windows)
        licenses = index["licenses"]
        if not isinstance(licenses, list) or not licenses or any(not safe_path(name) for name in licenses):
            raise ValueError("release manifest licenses must contain relative file paths")
        # Windows 驱动还可能依赖链接器、动态库和配置文件，将这些输入一起纳入关键文件校验。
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

        # Windows 会把上游链接展开为普通文件，其他平台可让多个入口共享最终文件的分块记录。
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
                    # 每条链接先校验目标。保留符号链接的原始相对写法，
                    # 硬链接则延后到其实际内容已经入包时再写入。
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
                # 补充材料通常只需整文件摘要，sysroot/lib 中的链接输入还要加入关键文件分块索引。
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

    # 树清单覆盖全部条目，主索引通过压缩树摘要关联清单。
    # 关键文件另列解析后的实际路径和分块摘要。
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


# 用程序名和宿主平台生成统一的发行文件名，仅 Windows 产物带可执行文件后缀。
def artifact_name(platform, program="kaede"):
    return f"{program}-{platform}" + (".exe" if platform.startswith("windows-") else "")


# 替换已准备好的单个发行文件。仅在 Windows 出现指定的访问或共享冲突时退避重试，
# 其他异常立即上报。
def publish(source, destination):
    for attempt in range(7):
        try:
            os.replace(source, destination)
            return
        except OSError as error:
            if getattr(error, "winerror", None) not in {5, 32, 33} or attempt == 6:
                raise
            time.sleep(0.05 * 2 ** attempt)


# 核对补充许可的来源、目标相对路径和固定摘要，避免重复写入或打包空的许可文件。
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


# 使用 HTTPS 下载到缓存所在文件系统的临时目录。长度和内容摘要都匹配时才移入正式位置。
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


# 直接读取运行时共用的 WASI SDK 版本和宿主归档清单，避免打包端单独维护一套摘要。
def wasi_release():
    return json.loads((ROOT / "internal/toolchain/wasi.json").read_text(encoding="utf-8"))


# 按宿主核对 WASI SDK 原始归档。准备模式只填充缓存，
# 需要随发行文件交付时再次校验复制后的内容。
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


# 只有校验清单精确列出载荷、索引和压缩树且各文件均匹配时才返回命中，
# 缺项或损坏都交由调用方重新准备。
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


# 验证上游和派生资源，按发行配置、归档与打包工具的内容定位缓存。原生和交叉编译包分别保存。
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
    # 打包脚本和压缩器源码按原始字节参与缓存键。即使只改注释也会触发重新准备，
    # 最终产物仍按实际内容单独计算摘要。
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
        # 先发布三个内容文件，再替换校验清单。中断留下的混合版本无法通过下次完整的缓存检查。
        destination.mkdir(exist_ok=True)
        for name in (*digests, "SHA256SUMS"):
            publish(work / name, destination / name)
    return destination, digests


# 在相同宿主下以独立后缀区分原生和交叉工具链载荷，运行时据此寻找随程序分发的文件。
def payload_name(platform, cross):
    suffix = "-cross" if cross else ""
    return f"cpx-toolchain-{platform}{suffix}.tar.zst"


# 针对一个宿主构建环境入口、完整命令行程序和独立运行器，并按选项生成轻量版及外置工具链。
# 所有正式文件先在临时目录中准备。
def package(platform, bundle, digests, encoder, args, cross=None):
    go_os, go_arch = platform.split("-")
    with tempfile.TemporaryDirectory(prefix=f"package-{platform}-", dir=args.cache) as directory:
        work = Path(directory)
        virtual = ROOT / "internal" / "toolchain" / "bundles"
        overlay = work / "overlay.json"
        env = go_environment()
        env.update(GOOS=go_os, GOARCH=go_arch)
        shim = work / ("kaede-shim.exe" if go_os == "windows" else "kaede-shim")
        subprocess.run(
            [args.go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
             "-ldflags=-s -w", "-o", str(shim), "./cmd/kaede-shim"],
            cwd=ROOT, env=env, check=True,
        )
        packed_shim = work / SHIM_NAME
        with shim.open("rb") as source, packed_shim.open("wb") as output:
            subprocess.run([str(encoder), "tree"], stdin=source, stdout=output, check=True)
        # 利用 Go overlay 把归档、元数据和压缩后的环境入口映射到嵌入路径，
        # 避免将大型生成物写入源码目录。
        replacements = {str(virtual / name): str(bundle / name) for name in digests}
        replacements[str(ROOT / "internal" / "env" / "bundles" / SHIM_NAME)] = str(packed_shim)
        tags = ["kaede_bundle"]
        if args.seed:
            replacements[str(ROOT / "internal/registry/bundles/kaede-registry.zip")] = str(args.seed)
            tags.append("kaede_registry")
        print(f"Linking {platform} with embedded SHA-256 {digests[PAYLOAD_NAME]}...", flush=True)
        # 通过链接参数注入各项资源的预期摘要，运行时可以对照同一组摘要校验内嵌或单独分发的内容。
        link_flags = [
            "-s", "-w",
            "-X", f"kaede/internal/toolchain.bundleSHA256={digests[PAYLOAD_NAME]}",
            "-X", f"kaede/internal/toolchain.indexSHA256={digests[INDEX_NAME]}",
            "-X", f"kaede/internal/toolchain.treeSHA256={digests[TREE_NAME]}",
            "-X", f"kaede/internal/env.shimSHA256={sha256(packed_shim)}",
        ]
        if cross:
            # 交叉编译只嵌入索引和压缩树，载荷作为独立文件复制。三项摘要都需要传给运行时。
            directory, hashes = cross
            tags.append("kaede_cross")
            for name in (INDEX_NAME, TREE_NAME):
                replacements[str(virtual / ("cross-" + name))] = str(directory / name)
            for field, name in (("Bundle", PAYLOAD_NAME), ("Tree", TREE_NAME), ("Index", INDEX_NAME)):
                link_flags.extend(["-X", f"kaede/internal/toolchain.cross{field}SHA256={hashes[name]}"])
        if args.official_registry_url:
            link_flags.extend([
                "-X", f"kaede/internal/registry.officialRegistryURL={args.official_registry_url}",
                "-X", f"kaede/internal/registry.officialRegistryKey={args.official_registry_key}",
            ])
        with tempfile.TemporaryDirectory(prefix=f".package-{platform}-", dir=args.dist) as out:
            # 每次链接前按当前资源映射重写 overlay，保证完整程序与轻量版各自看到正确的嵌入内容。
            def link(program):
                artifact = Path(out) / artifact_name(platform, program)
                overlay.write_text(json.dumps({"Replace": replacements}), encoding="utf-8")
                subprocess.run(
                    [args.go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-tags=" + ",".join(tags),
                     f"-overlay={overlay}", "-ldflags=" + " ".join(link_flags),
                     "-o", str(artifact), "./cmd/kaede"],
                    cwd=ROOT, env=env, check=True,
                )
                artifact.chmod(0o755)
                return artifact

            artifact = link("kaede")
            if args.portable:
                extras = [write_portable_cli(artifact, platform, Path(out))]
            else:
                extras = []
            if args.with_light:
                # 在完整程序链接完成后才用空文件替换内嵌载荷。轻量版仍保留实际工具链的校验信息。
                empty = work / "empty.tar.zst"
                empty.write_bytes(b"")
                replacements[str(virtual / PAYLOAD_NAME)] = str(empty)
                extras.append(link("kaede-light"))
            for is_cross, source in ((False, (bundle, digests) if args.with_light else None), (True, cross)):
                if source is None:
                    continue
                archive = Path(out) / payload_name(platform, is_cross)
                shutil.copyfile(source[0] / PAYLOAD_NAME, archive)
                if sha256(archive) != source[1][PAYLOAD_NAME]:
                    raise ValueError(f"toolchain payload changed during packaging: {archive.name}")
                extras.append(archive)
            runner = Path(out) / artifact_name(platform, "kaede-vm")
            subprocess.run(
                [args.go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                 "-ldflags=-s -w", "-o", str(runner), "./cmd/kaede-vm"],
                cwd=ROOT, env=env, check=True,
            )
            runner.chmod(0o755)
            # 先发布可选载荷和运行器，最后替换主程序，减少主程序已可见但所需配套文件尚未到位的时间。
            for extra in extras:
                publish(extra, args.dist / extra.name)
            publish(runner, args.dist / runner.name)
            destination = args.dist / artifact.name
            publish(artifact, destination)
        print(f"Built {destination}", flush=True)


# 固定 Go 构建环境并清除调用方的目标平台设置。本机辅助工具使用宿主默认值，
# 发行程序另行指定 GOOS 和 GOARCH。
def go_environment():
    env = dict(os.environ, CGO_ENABLED="0", GOAMD64="v1",
               GOENV="off", GOFLAGS="", GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off")
    env.pop("GOOS", None)
    env.pop("GOARCH", None)
    return env


# 先为打包机本身编译压缩器，后续处理所有目标平台的资源时均复用该程序。
def build_encoder(go, work):
    encoder = work / ("packzstd.exe" if os.name == "nt" else "packzstd")
    subprocess.run(
        [go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-o", str(encoder), "./scripts/packzstd"],
        cwd=ROOT, env=go_environment(), check=True,
    )
    return encoder


# 只对预期的发行文件名生成校验记录，按名称排序并跳过未构建的可选产物，
# 最后一次替换 SHA256SUMS。
def write_checksums(dist):
    paths = [dist / artifact_name(platform, program)
             for platform in PLATFORMS for program in ("kaede", "kaede-light", "kaede-vm")]
    paths.extend(dist / portable_name(platform) for platform in PLATFORMS)
    paths.extend(dist / payload_name(platform, cross) for platform in PLATFORMS for cross in (False, True))
    paths.extend(dist / pin["filename"] for pin in wasi_release()["hosts"].values())
    paths.append(dist / "kaede-offline-registry.zip")
    paths.append(dist / "kaede-registry.zip")
    with tempfile.TemporaryDirectory(prefix=".checksums-", dir=dist) as directory:
        checksums = Path(directory) / "SHA256SUMS"
        with checksums.open("w", encoding="ascii", newline="\n") as stream:
            for path in sorted(paths):
                if path.is_file():
                    stream.write(f"{sha256(path)}  {path.name}\n")
        publish(checksums, dist / checksums.name)


# 校验发行参数和本机工具链，准备共用的压缩器与可选仓库快照，再逐个平台生成文件。
# 任一平台失败都不能更新总校验清单。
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
    parser.add_argument("--portable", action="store_true", help="also archive the full CLI with the kae alias")
    parser.add_argument("--with-cross", action="store_true", help="pin and ship the cross driver and target sysroot per host")
    parser.add_argument("--no-bundled-registry", action="store_true", help="build a CLI with no embedded package snapshot")
    parser.add_argument("--cache", type=Path, default=ROOT / ".bootstrap", help="upstream archive directory")
    parser.add_argument("--official-registry-url", help="official HTTPS base URL for the kaede registry")
    parser.add_argument("--official-registry-key", help="official raw Ed25519 public key encoded as standard base64")
    version = (ROOT / "internal/version/VERSION").read_text(encoding="ascii").strip()
    parser.add_argument("--dist", type=Path, default=ROOT / "dist" / version, help="artifact output directory")
    args = parser.parse_args()
    # 官方仓库地址和公钥必须成对提供。
    # 验证 HTTPS 基址、原始公钥长度和 Base64 规范编码后才允许写入链接参数。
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
    # 准备模式只操作缓存。实际发行前还要检查输出目录中是否已有签名，防止替换签名所对应的文件。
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
            # 配置官方 HTTPS 信任根后不能回退到未签名的内置快照。
            # 需要内置仓库时只生成一次，让两个平台使用相同字节。
            if not (args.prepare or args.official_registry_url or args.no_bundled_registry):
                host = Path(directory) / ("cpx-host.exe" if os.name == "nt" else "cpx-host")
                subprocess.run([args.go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false",
                                "-o", str(host), "./cmd/kaede"], cwd=ROOT, env=go_environment(), check=True)
                args.seed = Path(directory) / "kaede-registry.zip"
                build_site(host, args.cache / "registry-downloads", args.fetch_registry, args.seed)
                publish(args.seed, args.dist / args.seed.name)
                args.seed = args.dist / args.seed.name
        except (KeyError, ValueError, tarfile.TarError) as error:
            parser.error(f"cannot build kaede registry: {error}")
        except (OSError, subprocess.CalledProcessError) as error:
            parser.error(f"cannot prepare release tools or registry: {error}")
        # 保留命令行首次指定平台的顺序并去重。单个平台失败时继续处理其他平台，
        # 最终统一返回失败状态。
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
