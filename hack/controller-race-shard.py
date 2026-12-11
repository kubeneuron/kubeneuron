#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Print the exact go test -run pattern for one of three controller shards."""

import argparse
import hashlib
import re
import subprocess


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("shard", type=int, choices=range(3))
    args = parser.parse_args()

    prefixes = ("Test", "Fuzz", "Example")
    listing = subprocess.check_output(
        ["go", "test", "-race", "-list", "^(Test|Fuzz|Example)", "./internal/controller"],
        text=True,
    )
    names = [line for line in listing.splitlines() if line.startswith(prefixes)]
    shards = [[], [], []]
    for name in names:
        # Test names are Go identifiers, so none contains a regexp metacharacter.
        if not re.fullmatch(r"\w+", name):
            raise SystemExit(f"Unexpected go test -list entry: {name!r}")
        digest = hashlib.sha256(name.encode()).digest()
        shards[int.from_bytes(digest, "big") % len(shards)].append(name)

    assigned = [name for shard in shards for name in shard]
    if sorted(assigned) != sorted(names) or len(set(assigned)) != len(assigned):
        raise SystemExit("Controller shards must cover each discovered name exactly once")
    if not all(shards):
        raise SystemExit("Empty controller shard")
    print("^(" + "|".join(sorted(shards[args.shard])) + ")$")


if __name__ == "__main__":
    main()
