"""Render the Homebrew formula from a release tag and GoReleaser's checksums."""

from pathlib import Path
import re
from string import Template
import sys

tag, manifest = sys.argv[1:]
if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag):
    sys.exit(f"Invalid release tag: {tag}")

checksums = {}
for line in Path(manifest).read_text().splitlines():
    digest, name = line.split(maxsplit=1)
    if name in checksums or not re.fullmatch(r"[0-9a-f]{64}", digest):
        sys.exit(f"Duplicate or invalid checksum for {name}")
    checksums[name] = digest

values = {"version": tag[1:]}
for os in ("darwin", "linux"):
    for arch in ("amd64", "arm64"):
        target = f"{os}_{arch}"
        archive = f"moomux_{target}.tar.gz"
        if archive not in checksums:
            sys.exit(f"Missing checksum for {archive}")
        values[target] = checksums[archive]

template = Path(__file__).resolve().parents[1] / "packaging/moomux.rb.tmpl"
sys.stdout.write(Template(template.read_text()).substitute(values))
