# SPDX-License-Identifier: Apache-2.0
"""Check that docs/uninstall.md names the Secrets install.sh deletes.

install.sh --uninstall reads a fixed list of Secret names and deletes those
the installation made; it keeps the others and says so. The guide lists the
same names and quotes that message. A name added to or dropped from either
side without the other makes the guide wrong about what stays.

Usage: verify-uninstall-secrets.py [install.sh] [uninstall.md]
"""
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
KEPT = "kept secret/{}: no install.sh label"


def script_secrets(text):
    match = re.search(r'^[ \t]*uninstall_secrets=\(([^)]*)\)', text, re.M)
    if not match:
        raise ValueError("install.sh: the uninstall Secret list not found")
    if not re.search(r'^[ \t]*for secret in "\$\{uninstall_secrets\[@\]\}"; do$', text[match.end():], re.M):
        raise ValueError("install.sh: the loop over the uninstall Secret list not found")
    names = set()
    for word in match.group(1).split():
        name = re.fullmatch(r'"\$NAME-([a-z0-9-]+)"', word)
        if not name:
            raise ValueError("install.sh: unreadable name in the uninstall Secret list")
        names.add(name.group(1))
    kept = KEPT.format("$secret")
    if kept not in text:
        raise ValueError(f"install.sh: message {kept!r} not found")
    return names


def doc_secrets(text):
    flat = re.sub(r"\s+", " ", text)
    match = re.search(r"The names are (.*?)\. A Secret that", flat)
    if not match:
        raise ValueError('uninstall.md: the sentence "The names are ..." not found')
    names = set(re.findall(r"`<name>-([a-z0-9-]+)`", match.group(1)))
    kept = KEPT.format("<name>")
    if f"`{kept}`" not in flat:
        raise ValueError(f"uninstall.md: message {kept!r} not found")
    return names


def main(argv):
    script = Path(argv[1]) if len(argv) > 1 else ROOT / "deploy/install.sh"
    doc = Path(argv[2]) if len(argv) > 2 else ROOT / "docs/uninstall.md"
    try:
        want = script_secrets(script.read_text())
        got = doc_secrets(doc.read_text())
    except ValueError as err:
        print(f"verify-uninstall-secrets: {err}", file=sys.stderr)
        return 1
    if want != got:
        for name in sorted(want - got):
            print(f"verify-uninstall-secrets: {doc} does not name <name>-{name}", file=sys.stderr)
        for name in sorted(got - want):
            print(f"verify-uninstall-secrets: {doc} names <name>-{name}, which install.sh does not delete", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
