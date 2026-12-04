#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Compare required in-repository Go modules with their local release tags."""

import json
import os
from pathlib import Path
import subprocess
import sys


def changed_paths(root, ref, directory):
    # A comparison to a single tag includes staged and unstaged changes. Add
    # untracked files too so the same check is useful before committing.
    commands = (
        ["diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", ref],
        ["ls-files", "--others", "--exclude-standard", "-z"],
    )
    paths = set()
    for command in commands:
        output = subprocess.check_output(
            ["git", "--literal-pathspecs", *command, "--", directory], cwd=root,
        )
        paths.update(os.fsdecode(path) for path in output.split(b"\0") if path)
    return sorted(paths)


def main():
    root = Path(subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).rstrip("\n"))
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", GOFLAGS="")
    manifest = json.loads(subprocess.check_output(
        [env.get("GO", "go"), "mod", "edit", "-json", "go.mod"], cwd=root, env=env,
    ))
    prefix = manifest["Module"]["Path"] + "/"
    replacements = {item["Old"]["Path"] for item in manifest.get("Replace") or []}
    ok = True
    for requirement in manifest.get("Require") or []:
        module = requirement["Path"]
        if not module.startswith(prefix):
            continue
        directory = module[len(prefix):]
        tag = f"{directory}/{requirement['Version']}"
        ref = f"refs/tags/{tag}"
        if module in replacements:
            print(f"{module}: root go.mod has a replace directive", file=sys.stderr)
            ok = False
        if subprocess.run(["git", "rev-parse", "--verify", "--quiet", f"{ref}^{{commit}}"],
                          cwd=root, stdout=subprocess.DEVNULL).returncode:
            print(f"{module}: missing tag {tag} (fetch the module tags before checking)", file=sys.stderr)
            ok = False
            continue
        modfile = f"{directory}/go.mod"
        if subprocess.run(["git", "cat-file", "-e", f"{ref}:{modfile}"],
                          cwd=root, stderr=subprocess.DEVNULL).returncode:
            print(f"{tag}: required module file {modfile} is absent from the tag", file=sys.stderr)
            ok = False
            continue
        source_changes = False
        for path in changed_paths(root, ref, directory):
            if path.endswith("_test.go"):
                print(f"{tag}: test-only difference (informational): {path}")
            elif path == modfile or path.endswith(".go"):
                print(f"{tag}: source differs: {path}", file=sys.stderr)
                source_changes = True
        if source_changes:
            ok = False
        else:
            print(f"{tag}: non-test Go sources and go.mod match")
    return 0 if ok else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, subprocess.CalledProcessError) as error:
        sys.exit(str(error))
