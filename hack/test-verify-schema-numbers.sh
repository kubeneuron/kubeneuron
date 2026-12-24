#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
checker="$PWD/hack/verify-schema-numbers.py"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cd "$dir"
mkdir docs
echo '## Upgrading from v1.0' > docs/upgrade.md
cat > CHANGELOG.md <<'MD'
## [Unreleased]

## [v1.2]
SQLite 0039
## [v1.1] - 2026-01-01
SQLite 0038
MD
# The tagged source has an undated heading. Main adds the tag day later.
cp CHANGELOG.md candidate
for suffix in "" " - 2026-01-02"; do
    sed "s/^## \[v1.2\]$/&$suffix/" candidate > CHANGELOG.md
    if python3 -I "$checker" 0040 0031 2>error; then
        echo "expected a stale schema in the newly cut release" >&2
        exit 1
    fi
    grep -qxF 'CHANGELOG.md:4: highest SQLite schema mentioned is 0039; expected migration head 0040' error
done
# A current migration-free entry leaves the older release outside the check.
sed '2s/^$/A documentation fix./' CHANGELOG.md > populated
mv populated CHANGELOG.md
python3 -I "$checker" 0040 0031

# expect_stale <message> runs the checker and wants exactly that one finding.
expect_stale() {
    if python3 -I "$checker" 0040 0031 2>error; then
        echo "expected: $1" >&2
        exit 1
    fi
    if [ "$(cat error)" != "$1" ]; then
        echo "expected: $1" >&2
        echo "got: $(cat error)" >&2
        exit 1
    fi
}

# An entry above an untagged release does not hide that release.
cat > CHANGELOG.md <<'MD'
## [Unreleased]
A documentation fix.
## [v1.2]
SQLite 0039, PostgreSQL 0031
## [v1.1] - 2026-01-01
SQLite 0038
MD
expect_stale 'CHANGELOG.md:4: highest SQLite schema mentioned is 0039; expected migration head 0040'
sed 's/SQLite 0039/SQLite 0040/' CHANGELOG.md > current
mv current CHANGELOG.md
python3 -I "$checker" 0040 0031

# Every upgrade path ends at the current heads, not only the first one.
cat > docs/upgrade.md <<'MD'
## Upgrading from v1.2
SQLite 0040 and PostgreSQL 0031
## Upgrading from v1.1
SQLite 0039 to SQLite 0040, PostgreSQL 0030 to
PostgreSQL 0031
## Rolling back
SQLite 0039
MD
python3 -I "$checker" 0040 0031
cp docs/upgrade.md upgrade
sed '4s/SQLite 0040/SQLite 0039/' upgrade > docs/upgrade.md
expect_stale 'docs/upgrade.md:4: highest SQLite schema mentioned is 0039; expected migration head 0040'
sed '5s/0031/0030/' upgrade > docs/upgrade.md
expect_stale 'docs/upgrade.md:5: highest PostgreSQL schema mentioned is 0030; expected migration head 0031'
sed '2s/SQLite 0040/SQLite 0041/' upgrade > docs/upgrade.md
expect_stale 'docs/upgrade.md:2: highest SQLite schema mentioned is 0041; expected migration head 0040'
# One right number in a section does not cover a range that ends too early.
cat > upgrade <<'MD'
## Upgrading from v1.1
SQLite 0040 and PostgreSQL 0031
from SQLite 0038, PostgreSQL 0029 to SQLite 0040, PostgreSQL 0031
(SQLite 0039 to
0040, PostgreSQL 0030 to 0031), SQLite 0039 or later
MD
cp upgrade docs/upgrade.md
python3 -I "$checker" 0040 0031
sed '5s/^0040/0039/' upgrade > docs/upgrade.md
expect_stale 'docs/upgrade.md:5: the SQLite schemas end at 0039; expected migration head 0040'
sed '5s/0031/0030/' upgrade > docs/upgrade.md
expect_stale 'docs/upgrade.md:5: the PostgreSQL schemas end at 0030; expected migration head 0031'
sed '3s/SQLite 0040/SQLite 0039/' upgrade > docs/upgrade.md
expect_stale 'docs/upgrade.md:3: the SQLite schemas end at 0039; expected migration head 0040'
sed '3s/0031/0030/' upgrade > docs/upgrade.md
expect_stale 'docs/upgrade.md:3: the PostgreSQL schemas end at 0030; expected migration head 0031'
echo '## Rolling back' > docs/upgrade.md
expect_stale 'docs/upgrade.md: current release section not found'
