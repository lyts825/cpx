#!/usr/bin/env python3
"""Build immutable curated archives or a cpx sparse site and its identical offline ZIP."""

import argparse
import base64
import hashlib
import io
import json
import os
from pathlib import Path, PurePosixPath
import re
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import tomllib
from urllib.request import Request, urlopen
import zipfile


ROOT = Path(__file__).resolve().parents[1]
REGISTRY = "curated"
MIRROR_MANIFEST = ".cpx-mirror.json"
SHA256 = re.compile(r"[0-9a-f]{64}\Z")


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def check_digest(label, actual, expected):
    if actual != expected:
        raise ValueError(f"{label}: SHA-256 {actual}, expected {expected}")


def atomic_write(path, data):
    if path.is_file() and path.read_bytes() == data:
        return
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = tempfile.NamedTemporaryFile(dir=path.parent, delete=False)
    temporary_path = Path(temporary.name)
    try:
        with temporary:
            temporary.write(data)
        temporary_path.replace(path)
    finally:
        temporary_path.unlink(missing_ok=True)


def read_upstream(config, downloads, fetch):
    path = downloads / config["filename"]
    if path.is_file():
        data = path.read_bytes()
    elif fetch:
        request = Request(config["url"], headers={"User-Agent": "cpx-registry-builder"})
        with urlopen(request, timeout=60) as response:
            data = response.read()
        check_digest(path.name, sha256(data), config["sha256"])
        atomic_write(path, data)
        return data
    else:
        raise ValueError(f"missing upstream archive {path}; pass --fetch to download it")
    check_digest(path.name, sha256(data), config["sha256"])
    return data


def select_files(data, config):
    prefix = config["root"] + "/"
    license_files = set(config["licenses"])
    copies = config.get("copies", {})
    patterns = {pattern: False for pattern in config["include"]}
    selected = {}
    mode = "r:bz2" if config["filename"].endswith(".tar.bz2") else "r:gz"
    with tarfile.open(fileobj=io.BytesIO(data), mode=mode) as archive:
        for member in archive:
            if not member.name.startswith(prefix) or member.isdir():
                continue
            path = member.name.removeprefix(prefix)
            matching = [pattern for pattern in patterns
                        if PurePosixPath("/" + path).match("/" + pattern)]
            if not matching and path not in license_files and path not in copies:
                continue
            if (not member.isfile() or path in selected or "\\" in path
                    or any(part in ("", ".", "..") for part in path.split("/"))):
                raise ValueError(f"invalid source archive member {member.name}")
            with archive.extractfile(member) as source:
                selected[path] = source.read()
            for pattern in matching:
                patterns[pattern] = True
    # Some projects distribute a public-domain notice in a header instead
    # of a separate license file. Record a verbatim, bounded source prefix.
    if notice := config.get("notice"):
        name, lines = notice["name"], notice["lines"]
        original = selected[notice["source"]].splitlines(keepends=True)
        if (name not in license_files or name in selected or not 1 <= lines <= len(original)
                or not re.fullmatch(r"[A-Za-z][A-Za-z0-9_.-]*", name)):
            raise ValueError(f"invalid source notice {name}")
        selected[name] = b"".join(original[:lines])
    missing = (license_files | copies.keys()) - selected.keys()
    missing.update(pattern for pattern, matched in patterns.items() if not matched)
    if missing:
        raise ValueError(f"missing entries in {config['filename']}: {', '.join(sorted(missing))}")
    for source, destination in copies.items():
        if destination in selected:
            raise ValueError(f"duplicate source archive path {destination}")
        selected[destination] = selected[source]
    for prefix, destination in config.get("relocate", {}).items():
        files = [k for k in selected if k.startswith(prefix + "/")]
        if not files or any(k in license_files for k in files):
            raise ValueError(f"invalid source subtree {prefix}")
        for old in files:
            new = destination + old[len(prefix):]
            if new in selected:
                raise ValueError(f"duplicate source archive path {new}")
            selected[new] = selected.pop(old)
    for path in selected:
        if "\\" in path or ":" in path or any(p in ("", ".", "..") for p in path.split("/")):
            raise ValueError(f"invalid destination in source archive {path}")
    return selected


def tree_digest(files):
    directories = {str(parent) for path in files for parent in PurePosixPath(path).parents}
    directories.discard(".")
    digest = hashlib.sha256()
    for path in sorted(directories | files.keys(), key=str.encode):
        if path in directories:
            entry = f"D\0{path}\0"
        else:
            entry = "\0".join(("F", path, sha256(files[path]), "0", ""))
        digest.update(entry.encode("utf-8"))
    return digest.hexdigest()


def zip_files(files, compression):
    output = io.BytesIO()
    with zipfile.ZipFile(output, mode="w") as archive:
        for path in sorted(files, key=str.encode):
            member = zipfile.ZipInfo(path)
            member.create_system = 3
            member.external_attr = (stat.S_IFREG | 0o644) << 16
            archive.writestr(member, files[path], compress_type=compression)
    return output.getvalue()


def mirror_zip(files):
    paths = sorted(files, key=str.encode)
    manifest = {"format": 1, "files": [
        {"path": path, "sha256": sha256(files[path])} for path in paths
    ]}
    data = (json.dumps(manifest, separators=(",", ":")) + "\n").encode("utf-8")
    return zip_files({**files, MIRROR_MANIFEST: data}, zipfile.ZIP_DEFLATED)


def read_patches(directory, source):
    patches = source.get("patches", [])
    patched_tree = source.get("patched-tree-sha256")
    files = {}
    if not isinstance(patches, list):
        raise ValueError(f"{directory.name}: patches must be a list of SHA-256 values")
    if patches and (not isinstance(patched_tree, str) or not SHA256.fullmatch(patched_tree)):
        raise ValueError(f"{directory.name}: patches require a patched source tree SHA-256")
    for digest in patches:
        if not isinstance(digest, str) or not SHA256.fullmatch(digest):
            raise ValueError(f"{directory.name}: invalid patch SHA-256 {digest!r}")
        name = f"patches/{digest}.patch"
        data = (directory / name).read_bytes()
        check_digest(f"{directory.name}/{name}", sha256(data), digest)
        files[name] = data
    return files


def local_sources(directory, upstream):
    """Only the explicitly listed, tracked cpx headers enter a first-party archive."""
    # Preserve the exact notice in the first five immutable archives.
    notice = upstream.get("notice", "NOTICE")
    if notice not in ("NOTICE", "NOTICE.library"):
        raise ValueError(f"invalid local notice {notice!r}")
    files = {"NOTICE": (ROOT / "ports" / notice).read_bytes()}
    for name in upstream["include"]:
        if (not re.fullmatch(r"include/cpx/[a-z_]+\.h(pp)?", name) or name in files):
            raise ValueError(f"invalid local header {name!r}")
        source = directory / name
        if source.is_symlink() or not source.resolve().is_relative_to(directory.resolve()):
            raise ValueError(f"invalid local source path {source}")
        files[name] = source.read_bytes()
    return files


def package_port(directory, downloads, fetch):
    recipe = (directory / "port.toml").read_text(encoding="utf-8")
    provenance = (directory / "upstream.toml").read_text(encoding="utf-8")
    port = tomllib.loads(recipe)
    upstream = tomllib.loads(provenance)
    if upstream.get("kind") == "local":
        files = local_sources(directory, upstream)
    else:
        files = select_files(read_upstream(upstream, downloads, fetch), upstream)
    # Store source members so identical upstream bytes produce identical archive hashes.
    archive = zip_files(files, zipfile.ZIP_STORED)
    archive_hash = sha256(archive)
    source_hash = tree_digest(files)
    check_digest(f"{directory.name} source tree", source_hash, port["source"]["tree-sha256"])
    check_digest(f"{directory.name} source archive", archive_hash, port["source"]["sha256"])

    port_files = {"port.toml": recipe.encode("utf-8"), "upstream.toml": provenance.encode("utf-8")}
    port_files.update({name: files[name] for name in upstream["licenses"]})
    port_files.update(read_patches(directory, port["source"]))
    port_hash = tree_digest(port_files)
    entry = {key: port["port"][key] for key in ("name", "version", "revision")}
    entry.update({
        "archive-sha256": archive_hash,
        "source-tree-sha256": source_hash,
        "port-tree-sha256": port_hash,
    })
    objects = {f"ports/{port_hash}/{name}": data for name, data in port_files.items()}
    objects[f"archives/{archive_hash}"] = archive
    return entry, objects


def version_identity(entry):
    return entry["name"], entry["version"], entry["revision"]


def add_history(versions, files, downloads, fetch):
    known = {version_identity(entry): entry for entry in versions}
    history = []
    for snapshot in sorted((ROOT / "ports/history").glob("*/index.json")):
        data = snapshot.read_bytes()
        digest = sha256(data)
        check_digest(str(snapshot), digest, snapshot.parent.name)
        index = json.loads(data)
        if index["format"] != 1 or index["name"] != REGISTRY:
            raise ValueError(f"invalid historical registry index {snapshot}")
        records = {
            version_identity(entry): {key: value for key, value in entry.items() if key != "yanked"}
            for entry in index["versions"]
        }
        if len(records) != len(index["versions"]):
            raise ValueError(f"duplicate version records in {snapshot}")

        for recipe in sorted(snapshot.parent.glob("*/port.toml")):
            entry, objects = package_port(recipe.parent, downloads, fetch)
            identity = version_identity(entry)
            if entry != records.get(identity):
                raise ValueError(f"historical recipe {recipe} differs from its version record")
            if known.get(identity, entry) != entry:
                raise ValueError(f"recipe {identity} changed without a new revision")
            known[identity] = entry
            files.update(objects)

        history.append((snapshot, records))
        files[f"registries/{REGISTRY}/snapshots/{digest}.json"] = data

    for snapshot, records in history:
        for identity, record in records.items():
            if known.get(identity) != record:
                raise ValueError(f"missing or changed historical recipe {identity} for {snapshot}")


def build_site(cpx, downloads, fetch, bundle, output_dir=None, sign_key=None):
    """Use the same packer as package authors. Only expose a fully verified site."""
    cpx = str(cpx.resolve())
    names = []
    with tempfile.TemporaryDirectory(prefix="cpx-site-") as tmp:
        work = Path(tmp)
        site = work / "site"
        env = dict(os.environ, CPX_CACHE_DIR=str(work / "cache"))
        env.pop("CPX_REGISTRY_DIR", None)
        env.pop("CPX_MIRROR", None)
        env.pop("CPX_REGISTRY_CONFIG", None)
        # Packaging must not depend on a developer's default registry or keyring.
        env["APPDATA"] = env["XDG_CONFIG_HOME"] = str(work / "config")

        def run(*args):
            return subprocess.run([cpx, *args], cwd=work, env=env, check=True, stdout=subprocess.PIPE).stdout

        history = sorted((ROOT / "ports/cpx-history").glob("*/*/port.toml"))
        current = sorted((ROOT / "ports").glob("*/port.toml"))
        signer = None
        for recipe in history + current:
            entry, objects = package_port(recipe.parent, downloads, fetch)
            name = entry["name"]
            if name != recipe.parent.name:
                raise ValueError(f"unexpected package name {name} in {recipe}")
            if recipe in current:
                names.append(name)
            archive = work / f"{name}.zip"
            archive.write_bytes(objects["archives/" + entry["archive-sha256"]])
            port = work / "ports" / entry["port-tree-sha256"]
            for path, data in objects.items():
                if path.startswith("ports/"):
                    atomic_write(work / path, data)
            signing = ["--sign-key", str(sign_key.resolve())] if sign_key else []
            result = json.loads(run("registry", "pack", port, "--source", archive, "--registry-name", "cpx",
                                    "--registry-dir", site, "--json", *signing))
            if sign_key:
                # Pin the identity reported by the local signing process.
                # A public key from the site is usable only after it matches
                # that identity, including on the first offline replay.
                key_id = result.get("signing-key", "")
                if not SHA256.fullmatch(key_id) or (signer and signer != key_id):
                    raise ValueError("missing or inconsistent local signing identity")
                if not signer:
                    signer = key_id
                    envelope = json.loads((site / "config.json").read_bytes())
                    config = json.loads(base64.b64decode(envelope["payload"], validate=True))
                    key = config["trusted-keys"][key_id]
                    raw = base64.b64decode(key, validate=True)
                    if len(raw) != 32 or sha256(raw) != signer:
                        raise ValueError("local signer did not match the registry public key")
                    trust = work / "registries.toml"
                    trust.write_text('offline = true\n[registries.cpx]\nrequire-signature = true\n'
                                     f'[registries.cpx.trusted-keys]\n"{key_id}" = "{key}"\n', encoding="utf-8")
                    env["CPX_REGISTRY_CONFIG"] = str(trust)
        if not names:
            raise ValueError("no cpx ports found")
        # Explicit trust comes from the client, never from the downloaded mirror.
        run("registry", "verify", "--registry-dir", site)
        files = {p.relative_to(site).as_posix(): p.read_bytes() for p in site.rglob("*") if p.is_file()}
        packed = mirror_zip(files)
        mirror = work / "offline.zip"
        mirror.write_bytes(packed)
        run("registry", "verify", "--registry-dir", mirror)
        run("init", "consumer")
        run("add", *names, "--project", "consumer", "--offline", "--registry-dir", mirror)
        lock = tomllib.loads((work / "consumer/cpx.lock").read_text(encoding="utf-8"))
        if {reg["name"] for reg in lock["registry"]} != {"cpx"}:
            raise ValueError("bundled dependencies must resolve entirely from cpx")
        if output_dir is not None:
            # Do not replace an existing immutable snapshot with different bytes.
            if output_dir.exists() and any(output_dir.iterdir()):
                existing = {p.relative_to(output_dir).as_posix(): p.read_bytes()
                            for p in output_dir.rglob("*") if p.is_file()}
                if existing != files:
                    raise ValueError(f"choose a new snapshot directory, {output_dir} contains different objects")
            else:
                output_dir.parent.mkdir(parents=True, exist_ok=True)
                with tempfile.TemporaryDirectory(dir=output_dir.parent) as pending:
                    staged = Path(pending) / "site"
                    for path, data in files.items():
                        atomic_write(staged / path, data)
                    if output_dir.exists():
                        output_dir.rmdir()
                    # Scanners can briefly retain a handle to the populated
                    # Windows directory. Never retry into an occupied name.
                    for attempt in range(9):
                        try:
                            staged.rename(output_dir)
                            break
                        except PermissionError as err:
                            if (getattr(err, "winerror", None) not in (5, 32)
                                    or attempt == 8 or output_dir.exists()):
                                raise
                            time.sleep(min(0.025 * 2**attempt, 0.4))
        atomic_write(bundle, packed)
    print(f"cpx: {len(names)} packages, SHA-256 {sha256(packed)}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--downloads", type=Path, default=ROOT / ".bootstrap/registry-downloads")
    parser.add_argument("--fetch", action="store_true", help="download missing pinned upstream archives")
    version = (ROOT / "internal/version/VERSION").read_text(encoding="ascii").strip()
    dist = ROOT / "dist" / version
    parser.add_argument("--source", choices=("curated", "cpx"), default="curated")
    parser.add_argument("--cpx", type=Path, help="host cpx binary for sparse publication")
    parser.add_argument("--sign-key", type=Path, help="Ed25519 key for cpx sparse publication")
    parser.add_argument("--output-dir", type=Path)
    parser.add_argument("--bundle", type=Path)
    args = parser.parse_args()
    if ((args.bundle.parent if args.bundle else dist) / "SHA256SUMS.sig").exists():
        parser.error("refusing to replace a signed release, use a fresh --bundle destination")
    if args.source == "cpx":
        if not args.cpx:
            parser.error("--source cpx requires --cpx PATH")
        try:
            build_site(args.cpx, args.downloads, args.fetch, args.bundle or dist / "cpx-registry.zip",
                       args.output_dir or dist / "cpx-registry", args.sign_key)
        except (KeyError, OSError, ValueError, tarfile.TarError, subprocess.CalledProcessError) as error:
            parser.exit(status=1, message=f"{error}\n")
        return
    if args.sign_key or args.cpx:
        parser.error("--sign-key and --cpx require --source cpx")
    args.output_dir = args.output_dir or dist / "offline-registry"
    args.bundle = args.bundle or dist / "cpx-offline-registry.zip"

    try:
        versions, files = [], {}
        for recipe in sorted((ROOT / "ports/curated").glob("*/port.toml")):
            entry, objects = package_port(recipe.parent, args.downloads, args.fetch)
            versions.append(entry)
            files.update(objects)
        if not versions:
            raise ValueError("no curated ports found")
        index = {"format": 1, "name": REGISTRY, "versions": versions}
        index_path = f"registries/{REGISTRY}/index.json"
        index_data = (json.dumps(index, indent=2) + "\n").encode("utf-8")
        add_history(versions, files, args.downloads, args.fetch)

        # Publish the index after the objects it references.
        for path, data in sorted(files.items()):
            atomic_write(args.output_dir / path, data)
        atomic_write(args.output_dir / index_path, index_data)
        files[index_path] = index_data
        atomic_write(args.bundle, mirror_zip(files))
    except (KeyError, OSError, ValueError, tarfile.TarError) as error:
        parser.exit(status=1, message=f"{error}\n")

    print(f"{REGISTRY}: {len(versions)} ports")
    print(f"Directory: {args.output_dir}")
    print(f"Bundle: {args.bundle}")


if __name__ == "__main__":
    main()
