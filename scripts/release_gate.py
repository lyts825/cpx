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
# Keep each ASCII value below the Windows environment variable size limit.
PART_SIZE = 32000
MAX_PARTS = 16
BRANCH = "team" if "-team." in VERSION else "main"
ENVIRONMENT = f"cpx-verification-{BRANCH}"
PATH = re.compile(r"internal/(?:[a-z][a-z0-9_]*/)+[a-zA-Z0-9_]+_test\.go")
FIXTURES = {".qa/m5-wasi/generator.wasm", ".qa/m5-wasi/network.wasm",
            ".qa/wasirun-threads/blocked.wasm", ".qa/wasirun-threads/parallel.wasm",
            ".qa/wasirun-threads/probe.wasm",
            ".qa/wasirun-files/files-single.wasm", ".qa/wasirun-files/files-threads.wasm"}
CORE = {"actioncache", "build", "bundle", "cli", "env", "model", "platform", "registry",
        "resolve", "sdk", "teamcache", "toolchain", "wasigen", "wasirun"}


def checked_name(name):
    if not PATH.fullmatch(name) and name not in FIXTURES:
        raise ValueError(f"unexpected verification path {name!r}")
    return name


def metadata(data, names):
    if not names or len(data) > MAX_BYTES or len(names) != len({n.casefold() for n in names}):
        raise ValueError("empty, too large or ambiguous verification archive")
    return {"format": 1, "version": VERSION, "sha256": hashlib.sha256(data).hexdigest(),
            "files": len(names), "packages": sorted({"cpx/" + n.rsplit("/", 1)[0] for n in names if PATH.fullmatch(n)})}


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
    if dest.exists() and dest.read_bytes() != data:
        raise ValueError(f"refusing to replace a different archive at {dest}")
    if not dest.exists():
        with dest.open("xb") as stream:
            stream.write(data)
    encoded = json.dumps(info, indent=2) + "\n"
    if update:
        PIN.write_text(encoded, encoding="utf-8", newline="\n")
    print(encoded, end="")


def require_core(pin):
    missing = {"cpx/internal/" + p for p in CORE} - set(pin["packages"])
    if missing:
        raise ValueError(f"missing mandatory suites: {sorted(missing)}")


def read_archive(archive):
    with archive.open("rb") as stream:
        return stream.read(MAX_BYTES + 1)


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
            if (file.compress_type != zipfile.ZIP_STORED or file.file_size != file.compress_size
                    or not stat.S_ISREG(file.external_attr >> 16)):
                raise ValueError(f"invalid verification entry {name}")
            source, target = ROOT / name, work / name
            if name not in FIXTURES and (source.resolve() != source or not source.parent.is_dir()):
                raise ValueError(f"invalid package directory for {name}")
            target.parent.mkdir(parents=True, exist_ok=True)
            with target.open("xb") as stream:
                stream.write(bundle.read(file))
            if name not in FIXTURES:
                replace[str(source)] = str(target)
    # An extra unpinned file on a maintainer machine must not make an empty suite pass.
    extra = [p for p in (ROOT / "internal").rglob("*_test.go") if str(p) not in replace]
    if extra:
        raise ValueError(f"unlisted verification inputs include {extra[0]}")
    config = work / "overlay.json"
    config.write_text(json.dumps({"Replace": replace}), encoding="utf-8")
    return pin, config


def encode_parts(data):
    encoded = base64.b64encode(lzma.compress(data, format=lzma.FORMAT_XZ, preset=6))
    if len(encoded) > MAX_PARTS * PART_SIZE:
        raise ValueError("verification archive exceeds the configured Actions secret slots")
    return [encoded[i:i + PART_SIZE] for i in range(0, len(encoded), PART_SIZE)]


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
    if rules["total_count"] != len(actual) or ("branch", BRANCH) not in actual or not actual <= allowed:
        raise ValueError(f"unexpected branch or tag access to {ENVIRONMENT}")
    for index, part in enumerate(parts, 1):
        key = f"CPX_VERIFY_{pin['sha256'].upper()}_{index:02d}"
        # Only gh receives the value, on stdin. It encrypts it before sending.
        subprocess.run(["gh", "secret", "set", key, "--env", ENVIRONMENT, "--repo", repo],
                       input=part, check=True, capture_output=True)
    print(f"{repo}: stored {len(parts)} encrypted parts in {ENVIRONMENT} for {pin['sha256']}")


def restore():
    # Remove all slots before invoking any child process, including Go.
    parts = [os.environ.pop(f"CPX_VERIFY_{i:02d}", "") for i in range(1, MAX_PARTS + 1)]
    while parts and not parts[-1]:
        parts.pop()
    if not parts or any(len(p) != PART_SIZE for p in parts[:-1]) or len(parts[-1]) > PART_SIZE:
        raise ValueError(f"missing or invalid verification parts in {ENVIRONMENT}")
    compressed = base64.b64decode("".join(parts), validate=True)
    decoder = lzma.LZMADecompressor(format=lzma.FORMAT_XZ, memlimit=64 << 20)
    data = decoder.decompress(compressed, max_length=MAX_BYTES + 1)
    if len(data) > MAX_BYTES or not decoder.eof or decoder.unused_data:
        raise ValueError("incomplete, oversized or trailing verification data")
    return data


def diagnostic_hints(output):
    # Only line numbers and fixed error categories may leave the private test run.
    hints = {"line " + n for n in re.findall(r"_test\.go:([1-9][0-9]{0,5}):", output)}
    message = output.lower()
    for category in ("access is denied", "permission denied", "cannot find the file",
                     "cannot find the path", "not supported", "invalid handle", "exit status",
                     "timed out", "timeout", "already exists", "being used by another process"):
        if category in message:
            hints.add(category)
    return hints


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
        tails = collections.defaultdict(lambda: collections.deque(maxlen=40))
        env = dict(os.environ, CPX_VERIFICATION_FIXTURES=str(config.parent / ".qa"))
        # Public job logs must never contain compiler excerpts or private test output.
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
                        # Correlate with a local top-level test without logging names or subtest inputs.
                        token = hashlib.sha256(test.partition("/")[0].encode()).hexdigest()[:12]
                        print(json.dumps(dict(case=token, elapsed=event.get("Elapsed"),
                                              hints=sorted(hints[package, test]))))
                        test = token
                    failures.add(package + ("/" + test if test else ""))
                    if not test and not private:
                        print("".join(tails[package]), file=sys.stderr, end="")
                elif test and "/" not in test:
                    if action == "run":
                        started.add((package, test))
                    elif action == "pass" and (package, test) in started:
                        passed[package] += 1
                    elif action == "skip":
                        skipped[package] += 1
            status = proc.wait()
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
