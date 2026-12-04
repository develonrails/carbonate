#!/usr/bin/env python3
"""Write drive-helper-sources.json from drive-helper/package-lock.json.

Flathub builds without network, so every npm package the Drive helper needs
is listed as a file for flatpak-builder to download beforehand, checked
against the hash in the lockfile. The build adds them to npm's cache and
installs with `npm ci --offline`.

Run it after changing drive-helper's dependencies:

    python3 build/flatpak/node-sources.py
"""

import base64
import json
import pathlib

root = pathlib.Path(__file__).resolve().parents[2]
lock = json.loads((root / "drive-helper" / "package-lock.json").read_text())

sources = []
for path, package in sorted(lock["packages"].items()):
    if not path or "resolved" not in package:
        continue

    algorithm, digest = package["integrity"].split("-", 1)
    if algorithm != "sha512":
        raise SystemExit(f"{path}: {algorithm} integrity, sha512 expected")

    name = path.split("node_modules/")[-1].replace("/", "-").lstrip("@")
    sources.append({
        "type": "file",
        "url": package["resolved"],
        "sha512": base64.b64decode(digest).hex(),
        "dest": "npm-tarballs",
        "dest-filename": f"{name}-{package['version']}.tgz",
    })

out = root / "build" / "flatpak" / "drive-helper-sources.json"
out.write_text(json.dumps(sources, indent=2) + "\n")
print(f"{len(sources)} packages -> {out.relative_to(root)}")
