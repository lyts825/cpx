#!/usr/bin/env python3
"""Prepare the pinned Linux runtime inputs for cpx release packaging."""

import argparse
import json
import subprocess
from urllib.parse import quote

from package import ROOT, fetch_archive, sha256

REPOSITORY = "lyts825/cpx"
# Bootstrap packagers until these same bytes are available as release assets.
BOOTSTRAP_REVISION = "b9b3acfb3d8cd639891dfc05be2c820a65d79399"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--release-tag", help="download missing inputs from this GitHub release tag")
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
                if args.release_tag:
                    tag = quote(args.release_tag, safe="")
                    url = f"https://github.com/{REPOSITORY}/releases/download/{tag}/{pin['filename']}"
                else:
                    url = f"https://raw.githubusercontent.com/{REPOSITORY}/{BOOTSTRAP_REVISION}/release/{pin['source']}"
                destination.parent.mkdir(parents=True, exist_ok=True)
                fetch_archive({**pin, "url": url}, destination)
        except (OSError, ValueError, subprocess.CalledProcessError) as error:
            parser.exit(1, f"{error}\nSee docs/release.md for the pinned runtime inputs.\n")
        print(f"Verified {destination.relative_to(ROOT)}")


if __name__ == "__main__":
    main()
