#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Compare the store schema numbers in the docs of the current release with the migration files.

The numbers of an earlier release come from its git tag. Without the tag (a
shallow clone has none) the numbers of a section are compared with each other.
"""

import re
import subprocess
import sys
from pathlib import Path
from typing import NamedTuple

DIRS = {"SQLite": "internal/store/sqlite/migrations", "PostgreSQL": "internal/store/postgres/migrations"}
STORE = r"(SQLite|PostgreSQL)"
DASH = r"\s*(?:-{1,3}|[\u2010-\u2015\u2212])\s*"
RANGE = rf"(?:\s+(?:up\s+to|to|through)\s+|{DASH})"
JOIN = r"(?:(?:[,;]|\s+and|\s+or|,\s+and|,\s+or)\s+|\s+\((?=[A-Za-z]+\s+\d{4}\)))"
# What may stand between two numbers when no punctuation parts them.
BETWEEN = rf"{RANGE}|\s+(?:or\s+later\s+)?(?:and|or|from)\s+"

GUIDE = "docs/upgrade.md"
CHANGELOG = "CHANGELOG.md"
# The one form of a section heading, and lines that look like such a heading.
HEADINGS = {
    GUIDE: (r"^## Upgrading from (v\d[^\s#]*)$",
            r"^[^\S\n]*(?:[#>]+[^\S\n]*upgrad(?:e|ing)[^\S\n]+from\b[^\n]*"
            r"|[^\w\n]*upgrad(?:e|ing)[^\S\n]+from[^\S\n]+v?\d\S*[^\w\n]*)$"),
    CHANGELOG: (r"^## \[(Unreleased|v\d[^\]\s]*)\](?: - \d{4}-\d{2}-\d{2})?$",
                r"^[^\S\n]*#+[^\S\n]*\[?(?:unreleased|v?\d+\.\d)[^\n]*$"),
}


class Number(NamedTuple):
    store: str
    value: int
    at: int
    end: int
    starts: bool  # a range follows: "SQLite 0042 to ..."
    ends: bool    # the number ends a range: "to SQLite 0047"


class Claim(NamedTuple):
    """A number that tells where the earlier release ends."""

    store: str
    value: int
    at: int
    first: bool  # the first new migration, not the last one of the earlier release


def numbered(paths):
    """Return {number: name} of the migration files."""
    found = (re.fullmatch(r"(\d{4})_(.+)\.sql", Path(path).name) for path in paths)
    return {int(m[1]): m[2] for m in found if m}


def git(*args):
    return subprocess.run(["git", *args], capture_output=True, text=True, check=False)


def tagged_heads(tag):
    """Return the last migration of each store at a tag, or None without the tag."""
    if git("rev-parse", "--verify", "--quiet", f"refs/tags/{tag}^{{tree}}").returncode:
        return None
    heads = {}
    for store, path in DIRS.items():
        files = numbered(git("ls-tree", "--name-only", f"refs/tags/{tag}", f"{path}/").stdout.split())
        if not files:
            sys.exit(f"{tag}: no migrations found in {path}")
        heads[store] = max(files)
    return heads


def split_sections(text, heading):
    """Return (heading match, body) of each matching section."""
    found = []
    for start in re.finditer(heading, text, re.MULTILINE):
        body = re.split(r"^##[ \t]+", text[start.end():], maxsplit=1, flags=re.MULTILINE)[0]
        found.append((start, body))
    return found


def current_releases(sections):
    """Return the changelog sections that describe the release being prepared.

    These are the sections above the newest dated release. When they are all
    empty, the newest section with text is the release that was just cut.
    """
    undated = []
    for section in sections:
        if not section[0][0].endswith("]"):
            break
        undated.append(section)
    if any(section[1].strip() for section in undated):
        return undated
    return [section for section in sections if section[1].strip()][:1]


def missing_paths(sections, paths):
    """Return the earlier releases, by changelog section or by tag, that have no upgrade path."""
    current = current_releases(sections)
    names = [section[0][1] for section in sections if section not in current]
    # Only the tags of this history: a later release can have a tag too.
    names += git("tag", "--list", "v[0-9]*", "--merged", "HEAD").stdout.split()
    known = {"Unreleased", *paths, *(section[0][1] for section in current)}
    return [name for name in dict.fromkeys(names) if name not in known]


def schema_numbers(body):
    """Return the schema numbers of a section that follow a store's name or end its range."""
    numbers = []
    for m in re.finditer(rf"\b{STORE}\s+(\d{{4}})\b", body):
        follows = re.match(rf"{RANGE}(?:{STORE}\s+)?(\d{{4}})\b", body[m.end():])
        ends = re.search(rf"(?:\b(?:to|through)\s+|\b\d{{4}}{DASH})(?:{STORE}\s+\d{{4}}{JOIN})?$", body[:m.start()])
        numbers.append(Number(m[1], int(m[2]), m.start(2), m.end(), bool(follows), bool(ends) and not follows))
        if follows and not follows[1]:
            at, end = (m.end() + offset for offset in follows.span(2))
            numbers.append(Number(m[1], int(follows[2]), at, end, False, True))
    return numbers


def listed_migrations(body):
    """Return (SQLite number, offset) of each item "(SQLite 0042, PostgreSQL 0033)", in either order."""
    item = rf"\((?:SQLite\s+(\d{{4}}){JOIN}PostgreSQL\s+\d{{4}}|PostgreSQL\s+\d{{4}}{JOIN}SQLite\s+(\d{{4}}))\)"
    return [(int(m[m.lastindex]), m.start(m.lastindex)) for m in re.finditer(item, body)]


def joined_numbers(body, numbers):
    """Return the runs of numbers that are joined and change the store: "SQLite 0042, PostgreSQL 0033"."""
    runs = []
    # "SQLite 0042 to 0047, PostgreSQL 0033 to 0038" has the two starts apart.
    for group in (numbers, [number for number in numbers if number.starts]):
        last = None
        for number in group:
            joined = last and last.store != number.store and not (last.ends and number.starts) and re.match(
                rf"(?:\s+or\s+later|{RANGE}(?:{last.store}\s+)?\d{{4}})?{JOIN}{number.store}\s+", body[last.end:])
            if joined and last.end + joined.end() == number.at:
                runs[-1].append(number)
            else:
                runs.append([number])
            last = number
    return [run for run in runs if len(run) > 1]


def sentence(body, at, end):
    """Return the sentence around a number."""
    stop = r"\.\s|\n[^\S\n]*\n"
    return re.split(stop, body[:at])[-1] + re.split(stop, body[end:])[0]


def bare_numbers(body):
    """Return (match, store) of each "still at 0041", with the one store its sentence names, or None."""
    found = []
    for m in re.finditer(r"\bstill\s+at\s+(\d{4})\b", body):
        stores = set(re.findall(STORE, sentence(body, *m.span(1))))
        found.append((m, stores.pop() if len(stores) == 1 else None))
    return found


def base_claims(body, numbers, bare):
    """Return the numbers that tell where the earlier release ends, in the order of the text."""
    claims = [Claim(store, int(m[1]), m.start(1), False) for m, store in bare if store]
    for number in numbers:
        before, after = body[:number.at], body[number.end:]
        if re.search(rf"\bstill\s+at\s+(?:{STORE}\s+\d{{4}}\s+or\s+)?{STORE}\s+$", before):
            first = False
        elif (re.match(r"\s+or\s+later\b", after)
              and re.search(r"\brestore\b", sentence(body, number.at, number.end))):
            first = True
        elif number.starts:
            # "from SQLite 0041 to 0047", but "the migrations SQLite 0042 to 0047".
            first = not re.search(rf"\bfrom\s+(?:{STORE}\s+\d{{4}}{JOIN})?{STORE}\s+$", before, re.IGNORECASE)
        else:
            continue
        claims.append(Claim(number.store, number.value, number.at, first))
    return sorted(claims, key=lambda claim: claim.at)


class Section:
    """A section and the release it upgrades from.

    Without a tag, the first number that tells where the earlier release ends
    stands for the tag. inferred keeps it for the other sections about that release.
    """

    def __init__(self, path, section, previous, names, inferred):
        heading, self.body = section
        self.top, self.start = heading.span()
        self.numbers = schema_numbers(self.body)
        self.listed = listed_migrations(self.body)
        self.bare = bare_numbers(self.body)
        self.claims = base_claims(self.body, self.numbers, self.bare)
        self.base = tagged_heads(previous) if previous else None
        self.source = previous
        if self.base:
            return
        if previous:
            print(f"note: no tag {previous} here; the schema numbers of \"{heading[0]}\" "
                  "are only compared with each other")
        if previous in inferred:
            self.base, origin, self.source = inferred[previous]
            if origin != path:
                self.source += f" of {origin}"
            return
        if self.listed:
            claim = Claim("SQLite", *self.listed[0], True)
            self.source = "the first listed migration"
        elif self.claims:
            claim = self.claims[0]
            self.source = f"{claim.store} {claim.value:04d}"
        else:
            return
        last = claim.value - claim.first
        self.base = {claim.store: last}
        for store, files in names.items():
            # Both stores get the same migration under the same file name.
            same = [n for n, name in files.items() if name == names[claim.store].get(last + 1)]
            if same:
                self.base[store] = same[0] - 1
        inferred[previous] = self.base, path, self.source


def section_errors(section, names):
    """Yield (offset in the body, message) for each wrong number of a section."""
    body, numbers = section.body, section.numbers
    heads = {store: max(files) for store, files in names.items()}

    read = {number.at for number in numbers} | {m.start(1) for m, store in section.bare if store}
    for m in re.finditer(r"\b00\d\d\b", body):
        if m.start() not in read:
            yield m.start(), (f"schema number {m[0]} is in a form this check does not read; "
                              f"write it as \"SQLite {m[0]}\" or \"PostgreSQL {m[0]}\"")
    for left, right in zip(numbers, numbers[1:]):
        between = re.sub(rf"{STORE}\s+$", "", body[left.end:right.at])
        plain = re.fullmatch(r"[^,;:.()]*|\s*&\w+;\s*", between)
        if plain and len(between.split()) <= 4 and not re.fullmatch(BETWEEN, between):
            yield left.at, f"unknown text between two schema numbers: \"{' '.join(between.split())}\""

    compared = {claim.at for claim in section.claims} | {at for _, at in section.listed}
    for store, head in heads.items():
        own = [number for number in numbers if number.store == store]
        if not own:
            continue
        largest = max(number.value for number in own)
        compared |= {number.at for number in own if number.ends or number.value == largest}
        if largest != head:
            yield ([number.at for number in own if number.value == largest][-1],
                   f"highest {store} schema mentioned is {largest:04d}; expected migration head {head:04d}")
            continue
        for number in own:
            if number.ends and number.value != head:
                yield number.at, (f"the {store} schemas end at {number.value:04d}; "
                                  f"expected migration head {head:04d}")

    pairs = {}
    for run in joined_numbers(body, numbers):
        if len(run) % 2:
            yield run[0].at, "the SQLite and PostgreSQL numbers joined here do not make pairs"
            continue
        for left, right in zip(run[::2], run[1::2]):
            pairs[left.at], pairs[right.at] = right, left
            # Both stores get the same migration under the same file name.
            if names[left.store].get(left.value) != names[right.store].get(right.value):
                yield right.at, (f"{left.store} {left.value:04d} and {right.store} {right.value:04d} "
                                 "are different migrations")
    for left, right in zip(numbers, numbers[1:]):
        # Only "SQLite 0041, PostgreSQL 0032 to SQLite 0047, PostgreSQL 0038" may change the store.
        if left.starts and left.store != right.store and not (left.at in pairs and right.at in pairs):
            yield left.at, (f"a range from {left.store} {left.value:04d} to {right.store} {right.value:04d}; "
                            "name both ends of the range for each store")

    base = section.base or {}
    for claim in section.claims:
        expected = base.get(claim.store, claim.value - claim.first) + claim.first
        if claim.value != expected:
            yield claim.at, (f"{claim.store} {claim.value:04d} does not match {section.source}; "
                             f"expected {expected:04d}")
    due = None
    for value, at in section.listed:
        due = due or base.get("SQLite", value - 1) + 1
        if value != due:
            yield at, f"the listed migration is SQLite {value:04d}; expected SQLite {due:04d}"
        due = value + 1

    for number in numbers:
        if number.at not in compared and (number.at not in pairs or pairs[number.at].at not in compared):
            yield number.at, (f"{number.store} {number.value:04d} is not compared with anything; list the migration "
                              "as \"(SQLite 0042, PostgreSQL 0033)\", or leave the number out")


def unlisted_errors(sections, names):
    """Yield (section, offset, message) for each upgrade path whose list of migrations stops early.

    A list may stop where the list of a later release starts.
    """
    for section in sections:
        if not section.listed:
            continue
        ends = {max(names["SQLite"])} | {other.base.get("SQLite") for other in sections
                                             if other is not section and other.listed}
        value, at = max(section.listed)
        if value not in ends:
            yield section, at, f"the listed migrations stop at SQLite {value:04d}"


def main():
    names = {store: numbered(Path(path).glob("*.sql")) for store, path in DIRS.items()}
    if not all(names.values()):
        sys.exit("no store migrations found")
    valid = True

    def report(path, text, offset, message):
        nonlocal valid
        line = text.count("\n", 0, offset) + 1
        print(f"{path}:{line}: {message}", file=sys.stderr)
        valid = False

    inferred, paths = {}, []
    for path, (heading, like) in HEADINGS.items():
        text = Path(path).read_text(encoding="utf-8")
        others = [line.start() for line in re.finditer(like, text, re.MULTILINE | re.IGNORECASE)
                  if not re.fullmatch(heading, line[0])]
        for at in others:
            form = "## [v1.2.3] - 2026-01-31" if path == CHANGELOG else "## Upgrading from v1.2.3"
            report(path, text, at, f"write this heading in the form \"{form}\"")
        if others:
            continue  # the sections are not known
        found = split_sections(text, heading)
        if not found:
            print(f"{path}: current release section not found", file=sys.stderr)
            valid = False
            continue
        if path == CHANGELOG:
            for name in missing_paths(found, paths) if paths else []:
                print(f"{GUIDE}: section \"## Upgrading from {name}\" not found", file=sys.stderr)
                valid = False
            current = current_releases(found)
            older = found[found.index(current[-1]) + 1:] if current else []
            previous = older[0][0][1] if older else None
            sections = [Section(path, section, previous, names, inferred)
                        for section in current if section[1].strip()]
            numbers = [number for section in sections for number in section.numbers]
            needed = [(section.top, numbers) for section in sections
                      if re.search(r"\bmigrat", section.body, re.IGNORECASE)][:1]
        else:
            # Every upgrade path ends at the current release.
            paths = [section[0][1] for section in found]
            sections = [Section(path, section, section[0][1], names, inferred) for section in found]
            needed = [(section.top, section.numbers) for section in sections]
        for top, numbers in needed:
            for store in DIRS:
                if store not in {number.store for number in numbers}:
                    report(path, text, top, f"no {store} schema number found in this section; "
                           f"name the last one as \"{store} {max(names[store]):04d}\"")
        for section in sections:
            for at, message in section_errors(section, names):
                report(path, text, section.start + at, message)
        if path == GUIDE:
            for m in re.finditer(r"\b00\d\d\b", text):
                if not any(section.start <= m.start() < section.start + len(section.body) for section in sections):
                    report(path, text, m.start(), f"schema number {m[0]} is outside the sections "
                           "\"## Upgrading from v1.2.3\", where this check does not compare it")
            for section, at, message in unlisted_errors(sections, names):
                report(path, text, section.start + at, message)
    return valid


if __name__ == "__main__":
    sys.exit(0 if main() else 1)
