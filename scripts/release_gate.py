"""Pin external regression inputs and enforce release verification rules.

Only the version, digest and required package names go into release/verification.json.
The deterministic archive is kept outside Git. Go's overlay leaves checkouts untouched.
"""

import argparse
import collections
import hashlib
import io
import json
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


def overlay(archive, work):
    pin = json.loads(PIN.read_text(encoding="utf-8"))
    require_core(pin)
    if pin["format"] != 1 or pin["version"] != VERSION:
        raise ValueError(f"expected verification inputs for cpx {VERSION}")
    with archive.open("rb") as stream:
        data = stream.read(MAX_BYTES + 1)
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


def verify(archive, race):
    with tempfile.TemporaryDirectory(prefix="cpx-verification-") as temp:
        pin, config = overlay(archive, Path(temp))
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
        tails = collections.defaultdict(lambda: collections.deque(maxlen=40))
        env = dict(os.environ, CPX_VERIFICATION_FIXTURES=str(config.parent / ".qa"))
        with subprocess.Popen(command, cwd=ROOT, env=env, stdout=subprocess.PIPE, encoding="utf-8", errors="replace") as proc:
            for line in proc.stdout:
                event = json.loads(line)
                package, test, action = event.get("Package", ""), event.get("Test", ""), event["Action"]
                if action == "output":
                    tails[package].append(event["Output"])
                elif action == "build-output":
                    print(event["Output"], file=sys.stderr, end="")
                elif action == "fail":
                    failures.add(package + ("/" + test if test else ""))
                    if not test:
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
    verify_cmd = commands.add_parser("verify")
    verify_cmd.add_argument("archive", type=Path)
    verify_cmd.add_argument("--race", action="store_true")
    args = parser.parse_args()
    try:
        if args.mode == "pack":
            pack(args.archive, args.update_pin)
        else:
            verify(args.archive, args.race)
    except (KeyError, ValueError, OSError, zipfile.BadZipFile, subprocess.CalledProcessError) as err:
        parser.exit(1, f"verification unavailable or failed: {err}\n")


if __name__ == "__main__":
    main()
