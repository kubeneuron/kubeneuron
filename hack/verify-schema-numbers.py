#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Compare migration heads with the largest schema numbers in the docs of the current release."""

import re
import sys
from pathlib import Path


def split_sections(text, heading):
    """Return (heading line, start of the body, body) of each matching section."""
    found = []
    for start in re.finditer(heading, text, re.MULTILINE):
        body = re.split(r"^##[ \t]+", text[start.end():], maxsplit=1, flags=re.MULTILINE)[0]
        found.append((start[0].strip(), start.end(), body))
    return found


def current_releases(sections):
    """Return the changelog sections that describe the release being prepared.

    These are the sections above the newest dated release. When they are all
    empty, the newest section with text is the release that was just cut.
    """
    undated = []
    for section in sections:
        if re.search(r"\] - \d{4}-\d{2}-\d{2}$", section[0]):
            break
        undated.append(section)
    if any(body.strip() for _, _, body in undated):
        return undated
    return [section for section in sections if section[2].strip()][:1]


def schema_numbers(section, store):
    """Return (number, offset, ends a range) of each schema number of the store.

    "SQLite 0042 to 0044" and "to SQLite 0044 and PostgreSQL 0035" end at a
    number that is the head of the release the section describes.
    """
    numbers = []
    for m in re.finditer(rf"\b{store}\s+(\d{{4}})\b(?:\s+to\s+(\d{{4}})\b)?", section):
        before = section[:m.start()]
        ends = re.search(r"\bto\s+(?:\w+\s+\d{4}(?:,|\s+and|,\s+and)\s+)?$", before)
        goes_on = re.match(r"\s+to\s", section[m.end(1):])
        numbers.append((int(m[1]), m.start(1), bool(ends) and not goes_on))
        if m[2]:
            numbers.append((int(m[2]), m.start(2), True))
    return numbers


def check_sections(path, text, sections, heads):
    valid = True

    def report(offset, message):
        nonlocal valid
        line = text.count("\n", 0, offset) + 1
        print(f"{path}:{line}: {message}", file=sys.stderr)
        valid = False

    for _, start, section in sections:
        for store, head in heads.items():
            numbers = schema_numbers(section, store)
            if not numbers:
                continue
            largest = max(number for number, _, _ in numbers)
            if largest != head:
                offset = [at for number, at, _ in numbers if number == largest][-1]
                report(start + offset, f"highest {store} schema mentioned is {largest:04d}; "
                       f"expected migration head {head:04d}")
                continue
            for number, offset, ends in numbers:
                if ends and number != head:
                    report(start + offset, f"the {store} schemas end at {number:04d}; "
                           f"expected migration head {head:04d}")
    return valid


def main():
    sqlite, postgres = sys.argv[1:]
    heads = {"SQLite": int(sqlite), "PostgreSQL": int(postgres)}
    valid = True
    for name, heading, select in (
        # Every upgrade path ends at the current release.
        ("docs/upgrade.md", r"^## Upgrading from [^\n]+", lambda sections: sections),
        ("CHANGELOG.md", r"^## \[[^\]\n]+\][^\n]*", current_releases),
    ):
        path = Path(name)
        text = path.read_text(encoding="utf-8")
        sections = split_sections(text, heading)
        if not sections:
            print(f"{path}: current release section not found", file=sys.stderr)
            valid = False
            continue
        valid = check_sections(path, text, select(sections), heads) and valid
    return valid


if __name__ == "__main__":
    sys.exit(0 if main() else 1)
