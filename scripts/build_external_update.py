#!/usr/bin/env python3
"""Generate the self-contained external_update.py with the release zip embedded.

The generated tool installs the embedded release package offline, without
contacting GitHub. Run after ManyMouth.zip is built (release workflow or local):

    python3 scripts/build_external_update.py --zip ManyMouth.zip --output external_update.py
"""

import argparse
import base64
import os
import stat
import sys
import zipfile

PLACEHOLDER_VERSION = "__EMBEDDED_VERSION__"
PLACEHOLDER_PAYLOAD = "__EMBEDDED_PAYLOAD__"
WRAP_WIDTH = 120


def zip_version(path):
    try:
        with zipfile.ZipFile(path) as zf:
            for name in zf.namelist():
                if name == "VERSION" or name.endswith("/VERSION"):
                    return zf.read(name).decode("utf-8-sig").strip()
    except (zipfile.BadZipFile, OSError) as e:
        sys.exit("invalid release zip: %s" % e)
    return ""


def main():
    repo = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    parser = argparse.ArgumentParser(description="Build self-contained external_update.py")
    parser.add_argument("--zip", required=True, help="release package zip (e.g. ManyMouth.zip)")
    parser.add_argument(
        "--template",
        default=os.path.join(repo, "external_update.py"),
        help="external_update.py template path",
    )
    parser.add_argument(
        "--output",
        default=os.path.join(repo, "dist", "external-update", "external_update.py"),
        help="output file path",
    )
    parser.add_argument("--version", help="override embedded version (default: read VERSION from zip)")
    args = parser.parse_args()

    zip_path = os.path.abspath(args.zip)
    if not os.path.isfile(zip_path):
        sys.exit("release zip not found: %s" % zip_path)
    template_path = os.path.abspath(args.template)
    if not os.path.isfile(template_path):
        sys.exit("template not found: %s" % template_path)

    version = (args.version or zip_version(zip_path) or "").strip().lstrip("vV")
    if not version:
        sys.exit("cannot determine version: zip has no VERSION and --version not given")

    with open(template_path, "r", encoding="utf-8") as f:
        text = f.read()
    if PLACEHOLDER_VERSION not in text or PLACEHOLDER_PAYLOAD not in text:
        sys.exit("template placeholders missing: %s" % template_path)

    with open(zip_path, "rb") as f:
        payload = f.read()
    encoded = base64.b64encode(payload).decode("ascii")
    wrapped = "\n".join(encoded[i:i + WRAP_WIDTH] for i in range(0, len(encoded), WRAP_WIDTH))

    text = text.replace(PLACEHOLDER_VERSION, version)
    text = text.replace(PLACEHOLDER_PAYLOAD, "\n" + wrapped + "\n")

    output_path = os.path.abspath(args.output)
    os.makedirs(os.path.dirname(output_path), exist_ok=True)
    with open(output_path, "w", encoding="utf-8", newline="\n") as f:
        f.write(text)
    if os.name != "nt":
        os.chmod(output_path, os.stat(output_path).st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
    print("external update tool built: %s (version %s, zip %d bytes)" % (output_path, version, len(payload)))


if __name__ == "__main__":
    main()
