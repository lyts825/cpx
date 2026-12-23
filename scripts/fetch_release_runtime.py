#!/usr/bin/env python3
"""Prepare the pinned Linux runtime inputs for cpx release packaging."""

import argparse
import json
import subprocess
from urllib.parse import quote

from package import ROOT, fetch_archive, sha256

REPOSITORY = "lyts825/cpx"
RUNTIME_RELEASE_TAG = "linux-runtime-v1"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--release-tag", default=RUNTIME_RELEASE_TAG,
                        help=f"download missing inputs from this GitHub release tag (default: {RUNTIME_RELEASE_TAG})")
    args = parser.parse_args()

    release = ROOT / "release"
    cross = json.loads((release / "cross.json").read_text(encoding="utf-8"))
    linux = json.loads((release / "linux-amd64.json").read_text(encoding="utf-8"))
    for pin in (cross["windows-amd64"]["sysroot"], linux["derived_runtime"]):
        destination = release / pin["source"]
        try:
            if destination.exists():
                if destination.stat().st_size != pin["size"] or sha256(destination) != pin["sha256"]:
                    raise ValueError(f"local input failed verification: {destination}")
            else:
                tag = quote(args.release_tag or RUNTIME_RELEASE_TAG, safe="")
                url = f"https://github.com/{REPOSITORY}/releases/download/{tag}/{pin['filename']}"
                destination.parent.mkdir(parents=True, exist_ok=True)
                fetch_archive({**pin, "url": url}, destination)
        except (OSError, ValueError, subprocess.CalledProcessError) as error:
            parser.exit(1, f"{error}\nSee docs/release.md for the pinned runtime inputs.\n")
        print(f"Verified {destination.relative_to(ROOT)}")


if __name__ == "__main__":
    main()
