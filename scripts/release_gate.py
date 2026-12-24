"""Pin external regression inputs and enforce release verification rules.

Only the version, digest and required package names go into release/verification.json.
The deterministic archive is kept outside Git. Go's overlay leaves checkouts untouched.
"""

import argparse
import base64
import collections
import hashlib
import io
import json
import lzma
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import zipfile

ROOT = Path(__file__).resolve().parents[1]
PIN = ROOT / "release/verification.json"
VERSION = (ROOT / "internal/version/VERSION").read_text(encoding="ascii").strip()
MAX_BYTES = 32 << 20
# 每段 ASCII 文本都须短于 Windows 对单个环境变量长度的限制。
PART_SIZE = 32000
MAX_PARTS = 16
# 不同发行系列使用独立的验证环境。上传前还要检查该环境实际开放的分支和标签范围。
BRANCH = "team" if "-team." in VERSION else "main"
ENVIRONMENT = f"cpx-verification-{BRANCH}"
# 限定允许被验证包带入临时目录的文件。Go 测试通过 overlay 替换，
# WASI 样本由单独的环境变量定位。
PATH = re.compile(r"internal/(?:[a-z][a-z0-9_]*/)+[a-zA-Z0-9_]+_test\.go")
FIXTURES = {".qa/m5-wasi/generator.wasm", ".qa/m5-wasi/network.wasm",
            ".qa/wasirun-threads/blocked.wasm", ".qa/wasirun-threads/parallel.wasm",
            ".qa/wasirun-threads/probe.wasm",
            ".qa/wasirun-files/files-single.wasm", ".qa/wasirun-files/files-threads.wasm"}
CORE = {"actioncache", "build", "bundle", "cli", "env", "model", "platform", "registry",
        "resolve", "sdk", "toolchain", "wasigen", "wasirun"}


# 同时用于打包和恢复，防止归档包含生产代码、任意覆盖路径或未登记的运行样本。
def checked_name(name):
    if not PATH.fullmatch(name) and name not in FIXTURES:
        raise ValueError(f"unexpected verification path {name!r}")
    return name


# 从原始 ZIP 字节和文件清单推导校验记录。忽略大小写后路径也必须唯一，
# 避免跨平台恢复时发生覆盖。
def metadata(data, names):
    if not names or len(data) > MAX_BYTES or len(names) != len({n.casefold() for n in names}):
        raise ValueError("empty, too large or ambiguous verification archive")
    return {"format": 1, "version": VERSION, "sha256": hashlib.sha256(data).hexdigest(),
            "files": len(names), "packages": sorted({"kaede/" + n.rsplit("/", 1)[0] for n in names if PATH.fullmatch(n)})}


# 按固定顺序将本地回归输入写入无压缩 ZIP，统一时间与权限。
# 只有显式要求更新时才改写仓库中的校验清单。
def pack(dest, update):
    files = sorted((ROOT / "internal").rglob("*_test.go"), key=lambda p: p.as_posix())
    files.extend(ROOT / name for name in sorted(FIXTURES))
    output = io.BytesIO()
    with zipfile.ZipFile(output, "w", compression=zipfile.ZIP_STORED) as bundle:
        for file in files:
            name = checked_name(file.relative_to(ROOT).as_posix())
            if not file.is_file() or file.is_symlink() or file.resolve() != file or file.stat().st_size > MAX_BYTES:
                raise ValueError(f"unsafe verification input {name}")
            entry = zipfile.ZipInfo(name)
            entry.create_system = 3
            entry.external_attr = (stat.S_IFREG | 0o644) << 16
            bundle.writestr(entry, file.read_bytes())
            if output.tell() > MAX_BYTES:
                raise ValueError("verification archive too large")
        names = bundle.namelist()
    data = output.getvalue()
    info = metadata(data, names)
    require_core(info)
    dest.parent.mkdir(parents=True, exist_ok=True)
    # 内容一致的既有归档可以复用，内容不同则要求选择新位置，避免旧版本的回归输入被覆盖。
    if dest.exists() and dest.read_bytes() != data:
        raise ValueError(f"refusing to replace a different archive at {dest}")
    if not dest.exists():
        with dest.open("xb") as stream:
            stream.write(data)
    encoded = json.dumps(info, indent=2) + "\n"
    if update:
        PIN.write_text(encoded, encoding="utf-8", newline="\n")
    print(encoded, end="")


# 在打包与恢复时同时检查必要包是否齐全，避免缺失整个模块的测试却仍产生看似有效的清单。
def require_core(pin):
    missing = {"kaede/internal/" + p for p in CORE} - set(pin["packages"])
    if missing:
        raise ValueError(f"missing mandatory suites: {sorted(missing)}")


# 比允许的最大长度多读一个字节，使上层可以可靠区分恰好达到上限和超限的输入。
def read_archive(archive):
    with archive.open("rb") as stream:
        return stream.read(MAX_BYTES + 1)


# 先核对版本、摘要和成员清单，再把验证文件写入临时目录并生成 Go overlay。
# 整个过程无需向检出目录写入测试源码。
def overlay(data, work):
    pin = json.loads(PIN.read_text(encoding="utf-8"))
    require_core(pin)
    if pin["format"] != 1 or pin["version"] != VERSION:
        raise ValueError(f"expected verification inputs for cpx {VERSION}")
    if len(data) > MAX_BYTES or hashlib.sha256(data).hexdigest() != pin["sha256"]:
        raise ValueError("verification archive SHA-256 mismatch")
    replace = {}
    with zipfile.ZipFile(io.BytesIO(data)) as bundle:
        if metadata(data, bundle.namelist()) != pin or not FIXTURES.issubset(bundle.namelist()):
            raise ValueError("verification archive inventory differs from its pin")
        for file in bundle.infolist():
            name = checked_name(file.filename)
            # 只接受无压缩的普通文件，确保归档长度限制同时约束恢复的数据量，避免把链接当作测试源码。
            if (file.compress_type != zipfile.ZIP_STORED or file.file_size != file.compress_size
                    or not stat.S_ISREG(file.external_attr >> 16)):
                raise ValueError(f"invalid verification entry {name}")
            source, target = ROOT / name, work / name
            if name not in FIXTURES and (source.resolve() != source or not source.parent.is_dir()):
                raise ValueError(f"invalid package directory for {name}")
            target.parent.mkdir(parents=True, exist_ok=True)
            with target.open("xb") as stream:
                stream.write(bundle.read(file))
            # 只有 Go 测试进入虚拟文件映射。WASM 样本在测试运行时直接从临时目录读取。
            if name not in FIXTURES:
                replace[str(source)] = str(target)
    # 拒绝本地额外测试，防止维护者机器上的文件让原本为空的测试包通过验证。
    extra = [p for p in (ROOT / "internal").rglob("*_test.go") if str(p) not in replace]
    if extra:
        raise ValueError(f"unlisted verification inputs include {extra[0]}")
    config = work / "overlay.json"
    config.write_text(json.dumps({"Replace": replace}), encoding="utf-8")
    return pin, config


# 将归档压缩并编码成可传给环境变量的 ASCII 分片，超过预设总容量时在上传前停止。
def encode_parts(data):
    encoded = base64.b64encode(lzma.compress(data, format=lzma.FORMAT_XZ, preset=6))
    if len(encoded) > MAX_PARTS * PART_SIZE:
        raise ValueError("verification archive exceeds the configured Actions secret slots")
    return [encoded[i:i + PART_SIZE] for i in range(0, len(encoded), PART_SIZE)]


# 先离线核验归档，再检查指定仓库的验证环境和访问策略。分片键包含整包摘要，
# 旧版本仍可引用各自的输入。
def upload(archive, repo):
    if not re.fullmatch(r"[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+", repo):
        raise ValueError("expected --repo OWNER/REPO")
    data = read_archive(archive)
    with tempfile.TemporaryDirectory(prefix="cpx-verification-") as temp:
        pin, _ = overlay(data, Path(temp))
    parts = encode_parts(data)
    endpoint = f"repos/{repo}/environments/{ENVIRONMENT}"
    settings = json.loads(subprocess.check_output(["gh", "api", endpoint]))
    policy = settings.get("deployment_branch_policy") or {}
    if not policy.get("custom_branch_policies"):
        raise ValueError(f"restrict {ENVIRONMENT} to trusted refs before uploading")
    rules = json.loads(subprocess.check_output(["gh", "api", endpoint + "/deployment-branch-policies"]))
    allowed = {("branch", BRANCH), ("tag", "v*-team.*" if BRANCH == "team" else "v*")}
    actual = {(r["type"], r["name"]) for r in rules["branch_policies"]}
    # 要求分支规则完整且只覆盖允许的引用。若接口结果未包含全部规则，
    # 也不能据此推断剩余规则符合要求。
    if rules["total_count"] != len(actual) or ("branch", BRANCH) not in actual or not actual <= allowed:
        raise ValueError(f"unexpected branch or tag access to {ENVIRONMENT}")
    for index, part in enumerate(parts, 1):
        key = f"KAEDE_VERIFY_{pin['sha256'].upper()}_{index:02d}"
        # 通过标准输入将分片交给 gh 加密并上传，避免把分片内容放在命令行中。
        subprocess.run(["gh", "secret", "set", key, "--env", ENVIRONMENT, "--repo", repo],
                       input=part, check=True, capture_output=True)
    print(f"{repo}: stored {len(parts)} encrypted parts in {ENVIRONMENT} for {pin['sha256']}")


# 依次恢复运行环境中的验证分片，拒绝中间缺片、过长、截断和附有额外数据的归档。
def restore():
    # 启动任何子进程前移除所有分片变量，防止 Go 和测试程序继承这些内容。
    parts = [os.environ.pop(f"KAEDE_VERIFY_{i:02d}", "") for i in range(1, MAX_PARTS + 1)]
    while parts and not parts[-1]:
        parts.pop()
    if not parts or any(len(p) != PART_SIZE for p in parts[:-1]) or len(parts[-1]) > PART_SIZE:
        raise ValueError(f"missing or invalid verification parts in {ENVIRONMENT}")
    compressed = base64.b64decode("".join(parts), validate=True)
    # 分别限制 XZ 解码器自身可用内存和实际解压长度，确保只消费一条完整的压缩数据流。
    decoder = lzma.LZMADecompressor(format=lzma.FORMAT_XZ, memlimit=64 << 20)
    data = decoder.decompress(compressed, max_length=MAX_BYTES + 1)
    if len(data) > MAX_BYTES or not decoder.eof or decoder.unused_data:
        raise ValueError("incomplete, oversized or trailing verification data")
    return data


# 提取公开诊断允许出现的行号和固定错误类别，避免把私有测试文本或输入值完整写入流水线日志。
def diagnostic_hints(output):
    hints = {"line " + n for n in re.findall(r"_test\.go:([1-9][0-9]{0,5}):", output)}
    message = output.lower()
    for category in ("access is denied", "permission denied", "cannot find the file",
                     "cannot find the path", "not supported", "invalid handle", "exit status",
                     "timed out", "timeout", "already exists", "being used by another process"):
        if category in message:
            hints.add(category)
    return hints


# 校验回归输入并逐条消费 go test 的 JSON 事件。除返回码和失败事件外，
# 还要求清单中的每个包确实运行并通过顶层测试。
def verify(archive, race):
    private = archive is None
    data = restore() if private else read_archive(archive)
    with tempfile.TemporaryDirectory(prefix="cpx-verification-") as temp:
        pin, config = overlay(data, Path(temp))
        go = subprocess.check_output(["go", "version"], text=True, cwd=ROOT).strip()
        revision = os.environ.get("GITHUB_SHA")
        if not revision:
            git = subprocess.run(["git", "rev-parse", "--verify", "HEAD"], cwd=ROOT, capture_output=True, text=True)
            revision = git.stdout.strip() or "unversioned"
        command = ["go", "test", "-count=1", "-json", f"-overlay={config}"]
        if race:
            command.append("-race")
        command.append("./...")
        passed, skipped = collections.Counter(), collections.Counter()
        failures, started = set(), set()
        hints = collections.defaultdict(set)
        # 本地失败时只回放相应包的末尾输出，避免长时间运行把完整日志留在内存中。
        tails = collections.defaultdict(lambda: collections.deque(maxlen=40))
        env = dict(os.environ, KAEDE_VERIFICATION_FIXTURES=str(config.parent / ".qa"))
        # 流水线的公开日志不能包含编译器摘录或私有测试的原始输出。
        with subprocess.Popen(command, cwd=ROOT, env=env, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL if private else None,
                              encoding="utf-8", errors="replace") as proc:
            for line in proc.stdout:
                event = json.loads(line)
                package, test, action = event.get("Package", ""), event.get("Test", ""), event["Action"]
                if action == "output":
                    if private:
                        hints[package, test].update(diagnostic_hints(event["Output"]))
                    else:
                        tails[package].append(event["Output"])
                elif action == "build-output" and not private:
                    print(event["Output"], file=sys.stderr, end="")
                elif action == "fail":
                    if private and test:
                        # 用顶层用例名的短摘要与本地测试对应，避免记录用例名和子测试输入。
                        token = hashlib.sha256(test.partition("/")[0].encode()).hexdigest()[:12]
                        print(json.dumps(dict(case=token, elapsed=event.get("Elapsed"),
                                              hints=sorted(hints[package, test]))))
                        test = token
                    failures.add(package + ("/" + test if test else ""))
                    if not test and not private:
                        print("".join(tails[package]), file=sys.stderr, end="")
                # 顶层用例须先出现 run 再出现 pass 才计入通过数。
                # 子用例和跳过的测试不能替代整个包的有效执行。
                elif test and "/" not in test:
                    if action == "run":
                        started.add((package, test))
                    elif action == "pass" and (package, test) in started:
                        passed[package] += 1
                    elif action == "skip":
                        skipped[package] += 1
            status = proc.wait()
        # 即使 Go 进程正常退出，也要拒绝所有用例均跳过或未执行的必需测试包。
        empty = sorted(set(pin["packages"]) - set(passed))
        ok = not (status or failures or empty)
        print(json.dumps(dict(version=VERSION, revision=revision, go=go, race=race, sha256=pin["sha256"],
                              passed=sum(passed.values()), skipped=sum(skipped.values()), suites=passed,
                              failures=sorted(failures), empty=empty, success=ok), sort_keys=True))
        if os.environ.get("GITHUB_STEP_SUMMARY"):
            with open(os.environ["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as summary:
                print(f"Regression gate {'passed' if ok else 'failed'} for `{revision}`, `{go}`. "
                      f"Top-level tests passed {sum(passed.values())}, skipped {sum(skipped.values())}. "
                      f"Input SHA-256 `{pin['sha256']}`.", file=summary)
        if not ok:
            raise ValueError(f"regression gate failed, missing or fully skipped suites: {empty}")


# 将归档生成、上传与验证分成独立子命令。
# 验证时必须在本地文件和流水线注入的分片之间选择一个输入来源。
def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="mode", required=True)
    pack_cmd = commands.add_parser("pack")
    pack_cmd.add_argument("archive", type=Path)
    pack_cmd.add_argument("--update-pin", action="store_true")
    upload_cmd = commands.add_parser("upload", help="encrypt and upload a pinned archive with GitHub CLI")
    upload_cmd.add_argument("archive", type=Path)
    upload_cmd.add_argument("--repo", required=True, metavar="OWNER/REPO")
    verify_cmd = commands.add_parser("verify")
    source = verify_cmd.add_mutually_exclusive_group(required=True)
    source.add_argument("archive", type=Path, nargs="?")
    source.add_argument("--from-secrets", action="store_true", help="restore the pinned archive from Actions")
    verify_cmd.add_argument("--race", action="store_true")
    args = parser.parse_args()
    try:
        if args.mode == "pack":
            pack(args.archive, args.update_pin)
        elif args.mode == "upload":
            upload(args.archive, args.repo)
        else:
            verify(args.archive, args.race)
    except (KeyError, ValueError, OSError, lzma.LZMAError, zipfile.BadZipFile, subprocess.CalledProcessError) as err:
        parser.exit(1, f"verification unavailable or failed: {err}\n")


if __name__ == "__main__":
    main()
