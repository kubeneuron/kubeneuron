#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
checker="$PWD/hack/verify-schema-numbers.py"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cd "$dir"
# A Git hook sets these for the repository it runs in.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
git init -q
mkdir docs

# add_migrations <first> <last> adds SQLite migrations and, nine numbers
# lower, the same migrations for PostgreSQL.
add_migrations() {
    local n
    mkdir -p internal/store/sqlite/migrations internal/store/postgres/migrations
    for ((n = $1; n <= $2; n++)); do
        touch "$(printf 'internal/store/sqlite/migrations/%04d_step%d.sql' "$n" "$n")" \
            "$(printf 'internal/store/postgres/migrations/%04d_step%d.sql' "$((n - 9))" "$n")"
    done
}
# tag_release <tag> tags the migrations that exist now.
tag_release() {
    git add internal
    git update-ref "refs/tags/$1" "$(git write-tree)"
}
add_migrations 10 36
tag_release v1.0
add_migrations 37 38
tag_release v1.1
add_migrations 39 40

# expect_ok wants no finding.
expect_ok() {
    if ! python3 -I "$checker" >output 2>error || [ -s error ]; then
        echo "expected no finding, got: $(cat error)" >&2
        exit 1
    fi
}
# expect_stale <message>... wants exactly these findings.
expect_stale() {
    if python3 -I "$checker" >output 2>error; then
        echo "expected: $*" >&2
        exit 1
    fi
    if [ "$(cat error)" != "$(printf '%s\n' "$@")" ]; then
        echo "expected: $*" >&2
        echo "got: $(cat error)" >&2
        exit 1
    fi
}
# change <file> <sed script> writes the changed copy of a good file.
change() {
    sed "$2" good > "$1"
    if cmp -s good "$1"; then
        echo "the change '$2' does nothing" >&2
        exit 1
    fi
}

cat > docs/upgrade.md <<'MD'
## Upgrading from v1.2
SQLite 0040 and PostgreSQL 0031
## Upgrading from v1.1
SQLite 0040 and PostgreSQL 0031
MD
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
    expect_stale 'CHANGELOG.md:4: highest SQLite schema mentioned is 0039; expected migration head 0040'
done
# A current migration-free entry leaves the older release outside the check.
sed '2s/^$/A documentation fix./' CHANGELOG.md > populated
mv populated CHANGELOG.md
expect_ok
# An entry about migrations names the schemas of both stores.
sed '2s/.*/Three store migrations, up to SQLite 0040./' CHANGELOG.md > populated
mv populated CHANGELOG.md
expect_stale 'CHANGELOG.md:1: no PostgreSQL schema number found in this section; name the last one as "PostgreSQL 0031"'

# An entry above an untagged release does not hide that release, and does not
# have to repeat its numbers.
cat > good <<'MD'
## [Unreleased]
An interrupted migration is logged.
## [v1.2]
The store is migrated (SQLite 0039 to 0040, PostgreSQL 0030 to 0031).
## [v1.1] - 2026-01-01
SQLite 0038
MD
cp good CHANGELOG.md
expect_ok
change CHANGELOG.md '4s/to 0040/to 0039/'
expect_stale 'CHANGELOG.md:4: highest SQLite schema mentioned is 0039; expected migration head 0040'
# The numbers start after the release below the current one.
change CHANGELOG.md '4s/0039/0037/;4s/0030/0028/'
expect_stale 'CHANGELOG.md:4: SQLite 0037 does not match v1.1; expected 0039' \
    'CHANGELOG.md:4: PostgreSQL 0028 does not match v1.1; expected 0030'
change CHANGELOG.md '4s/0039/0038/'
expect_stale 'CHANGELOG.md:4: SQLite 0038 and PostgreSQL 0030 are different migrations' \
    'CHANGELOG.md:4: SQLite 0038 does not match v1.1; expected 0039'
# A range of schemas starts at the earlier release, a range of migrations after it.
change CHANGELOG.md '4s/(SQLite 0039/(from SQLite 0038/;4s/0030/0029/'
expect_stale 'CHANGELOG.md:4: PostgreSQL 0029 does not match v1.1; expected 0030'
change CHANGELOG.md '4s/(.*)/from SQLite 0038, PostgreSQL 0029 to SQLite 0040, PostgreSQL 0031/'
expect_ok
change CHANGELOG.md '4s/(.*)/from SQLite 0039, PostgreSQL 0030 to SQLite 0040, PostgreSQL 0031/'
expect_stale 'CHANGELOG.md:4: PostgreSQL 0030 does not match v1.1; expected 0029'
cp good CHANGELOG.md

# Every upgrade path ends at the current heads, not only the first one.
cat > good <<'MD'
## Upgrading from v1.1
SQLite 0040 and PostgreSQL 0031
## Upgrading from v1.0
From SQLite 0036 to SQLite 0040, from PostgreSQL 0027 to
PostgreSQL 0031
## Rolling back
Restore the backup.
MD
cp good docs/upgrade.md
expect_ok
# A number outside these sections is not compared, so it is refused.
outside='is outside the sections "## Upgrading from v1.2.3", where this check does not compare it'
change docs/upgrade.md '7s/$/ It is at SQLite 0036./'
expect_stale "docs/upgrade.md:7: schema number 0036 $outside"
change docs/upgrade.md '1s/^/The last schema is SQLite 0040.\n/'
expect_stale "docs/upgrade.md:1: schema number 0040 $outside"
change docs/upgrade.md '3s/Upgrading/Upgrades/'
expect_stale "docs/upgrade.md:4: schema number 0036 $outside" "docs/upgrade.md:4: schema number 0040 $outside" \
    "docs/upgrade.md:4: schema number 0027 $outside" "docs/upgrade.md:5: schema number 0031 $outside"
change docs/upgrade.md '4s/SQLite 0040/SQLite 0039/'
expect_stale 'docs/upgrade.md:4: highest SQLite schema mentioned is 0039; expected migration head 0040'
change docs/upgrade.md '5s/0031/0030/'
expect_stale 'docs/upgrade.md:5: highest PostgreSQL schema mentioned is 0030; expected migration head 0031'
change docs/upgrade.md '2s/SQLite 0040/SQLite 0041/'
expect_stale 'docs/upgrade.md:2: highest SQLite schema mentioned is 0041; expected migration head 0040' \
    'docs/upgrade.md:2: SQLite 0041 and PostgreSQL 0031 are different migrations'
# A section without a number the check can read is not a pass.
change docs/upgrade.md '2s/.*/The store is migrated./'
expect_stale 'docs/upgrade.md:1: no SQLite schema number found in this section; name the last one as "SQLite 0040"' \
    'docs/upgrade.md:1: no PostgreSQL schema number found in this section; name the last one as "PostgreSQL 0031"'
change docs/upgrade.md '2s/PostgreSQL/PG/'
expect_stale 'docs/upgrade.md:1: no PostgreSQL schema number found in this section; name the last one as "PostgreSQL 0031"' \
    'docs/upgrade.md:2: schema number 0031 is in a form this check does not read; write it as "SQLite 0031" or "PostgreSQL 0031"'
# shellcheck disable=SC2016 # the backticks are Markdown
change docs/upgrade.md '2s/$/, not SQLite `0039`/'
expect_stale 'docs/upgrade.md:2: schema number 0039 is in a form this check does not read; write it as "SQLite 0039" or "PostgreSQL 0039"'

# A heading in another form does not take its section out of the check.
for heading in '##  Upgrading from v1.0' '## Upgrading  from v1.0' '##	Upgrading from v1.0' \
    ' ## Upgrading from v1.0' '### Upgrading from v1.0' '## Upgrading from v1.0 ##' \
    '## Upgrading From v1.0' '## Upgrade from v1.0' '## Upgrading from v1.0 or older' \
    '##  Upgrading from v1.0 or older' \
    '## Upgrading from 1.0' '**Upgrading from v1.0**' 'Upgrading from v1.0'; do
    change docs/upgrade.md "3s/.*/$heading/"
    expect_stale 'docs/upgrade.md:3: write this heading in the form "## Upgrading from v1.2.3"'
done
change docs/upgrade.md '2s/$/. Upgrading from v1.0 is described below./'
expect_ok
cp good docs/upgrade.md
cp CHANGELOG.md good
for heading in '##  [v1.2]' '## v1.2' '### [v1.2]' '## [v1.2] (candidate)' '## [v1.2] - soon'; do
    change CHANGELOG.md "3s/.*/$heading/"
    expect_stale 'CHANGELOG.md:3: write this heading in the form "## [v1.2.3] - 2026-01-31"'
done
cp good CHANGELOG.md

# One right number in a section does not cover a range that ends too early.
cat > good <<'MD'
## Upgrading from v1.1
SQLite 0040 and PostgreSQL 0031
from SQLite 0038, PostgreSQL 0029 to SQLite 0040, PostgreSQL 0031
(SQLite 0039 to
0040, PostgreSQL 0030 to 0031), SQLite 0040 or later
MD
cp good docs/upgrade.md
expect_ok
change docs/upgrade.md '5s/^0040/0039/'
expect_stale 'docs/upgrade.md:5: the SQLite schemas end at 0039; expected migration head 0040'
change docs/upgrade.md '5s/0031/0030/'
expect_stale 'docs/upgrade.md:5: the PostgreSQL schemas end at 0030; expected migration head 0031'
change docs/upgrade.md '3s/SQLite 0040/SQLite 0039/'
expect_stale 'docs/upgrade.md:3: the SQLite schemas end at 0039; expected migration head 0040' \
    'docs/upgrade.md:3: SQLite 0039 and PostgreSQL 0031 are different migrations'
change docs/upgrade.md '3s/0031/0030/'
expect_stale 'docs/upgrade.md:3: the PostgreSQL schemas end at 0030; expected migration head 0031' \
    'docs/upgrade.md:3: SQLite 0040 and PostgreSQL 0030 are different migrations'
# Other ways to write a range are ranges too, or are refused. The end of a
# range can repeat the name of the store.
for range in ' to ' ' through ' ' up to ' '-' '–' ' – ' ' — ' ' -- '; do
    for name in '' 'PostgreSQL '; do
        change docs/upgrade.md "2s/\$/, PostgreSQL 0030${range}${name}0031/"
        expect_ok
        change docs/upgrade.md "2s/\$/, PostgreSQL 0030${range}${name}0030/"
        expect_stale 'docs/upgrade.md:2: the PostgreSQL schemas end at 0030; expected migration head 0031'
    done
    change docs/upgrade.md "3s/\$/, from SQLite 0038, PostgreSQL 0029${range}SQLite 0040, PostgreSQL 0031/"
    expect_ok
    change docs/upgrade.md "3s/\$/, from SQLite 0038, PostgreSQL 0029${range}SQLite 0040, PostgreSQL 0030/"
    expect_stale 'docs/upgrade.md:3: the PostgreSQL schemas end at 0030; expected migration head 0031' \
        'docs/upgrade.md:3: SQLite 0040 and PostgreSQL 0030 are different migrations'
done
change docs/upgrade.md '3s/ to SQLite 0040, PostgreSQL 0031/ through SQLite 0039, PostgreSQL 0030/'
expect_stale 'docs/upgrade.md:3: the SQLite schemas end at 0039; expected migration head 0040' \
    'docs/upgrade.md:3: the PostgreSQL schemas end at 0030; expected migration head 0031'
for between in until 'up to and including' '/' '→' '&ndash;'; do
    change docs/upgrade.md "2s@\$@. SQLite 0040 ${between/&/\\&} SQLite 0040@"
    expect_stale "docs/upgrade.md:2: unknown text between two schema numbers: \"$between\""
done
change docs/upgrade.md '2s/$/, SQLite 0040 or later or PostgreSQL 0031/'
expect_ok
# A range stays with its store, unless it goes from both stores to both.
advice='name both ends of the range for each store'
change docs/upgrade.md '2s/$/, PostgreSQL 0030 – SQLite 0040/'
expect_stale "docs/upgrade.md:2: a range from PostgreSQL 0030 to SQLite 0040; $advice"
change docs/upgrade.md '3s/PostgreSQL 0029 to SQLite 0040, /PostgreSQL 0029 to /'
expect_ok
change docs/upgrade.md '3s/, PostgreSQL 0031//'
expect_stale "docs/upgrade.md:3: a range from PostgreSQL 0029 to SQLite 0040; $advice"
change docs/upgrade.md '3s/from SQLite 0038, /from /'
expect_stale "docs/upgrade.md:3: a range from PostgreSQL 0029 to SQLite 0040; $advice"
# The two stores can be named in either order.
change docs/upgrade.md '3s/.*/from PostgreSQL 0029, SQLite 0038 to PostgreSQL 0031, SQLite 0040/'
expect_ok
change docs/upgrade.md '3s/.*/from PostgreSQL 0028, SQLite 0038 to PostgreSQL 0031, SQLite 0040/'
expect_stale 'docs/upgrade.md:3: PostgreSQL 0028 and SQLite 0038 are different migrations'
change docs/upgrade.md '3s/.*/(PostgreSQL 0030 to 0031, SQLite 0040 to 0040)/'
expect_stale 'docs/upgrade.md:3: PostgreSQL 0030 and SQLite 0040 are different migrations' \
    'docs/upgrade.md:3: SQLite 0040 does not match v1.1; expected 0039'
for join in ', ' '; ' ' and ' ', or ' ' ('; do
    change docs/upgrade.md "3s/.*/New: SQLite 0040${join}PostgreSQL 0031)/"
    expect_ok
    change docs/upgrade.md "3s/.*/New: PostgreSQL 0031${join}SQLite 0039)/"
    expect_stale 'docs/upgrade.md:3: PostgreSQL 0031 and SQLite 0039 are different migrations'
done
change docs/upgrade.md '3s/.*/New: SQLite 0040, PostgreSQL 0031, SQLite 0040/'
expect_stale 'docs/upgrade.md:3: the SQLite and PostgreSQL numbers joined here do not make pairs'
# Numbers further apart are not a pair.
change docs/upgrade.md '3s/.*/New: SQLite 0040, PostgreSQL servers need PostgreSQL 0030 to 0031./'
expect_ok
# A right pair that says nothing the check can compare is not a pass.
unused='is not compared with anything; list the migration as "(SQLite 0042, PostgreSQL 0033)", or leave the number out'
change docs/upgrade.md '3s/.*/New: The first is SQLite 0038 and PostgreSQL 0029./'
expect_stale "docs/upgrade.md:3: SQLite 0038 $unused" "docs/upgrade.md:3: PostgreSQL 0029 $unused"
change docs/upgrade.md '3s/.*/New: A store at SQLite 0039 or later has it./'
expect_stale "docs/upgrade.md:3: SQLite 0039 $unused"

# The numbers for a return and the listed migrations follow the tag of the
# release the section is about.
cat > good <<'MD'
## Upgrading from v1.1
The store ends at SQLite 0040 and PostgreSQL 0031.
The first (SQLite 0039, PostgreSQL 0030) adds a table. The last (SQLite
0040, PostgreSQL 0031) adds a column. A store at SQLite 0040 or later has it.
To return, restore the backup of a store at SQLite 0039 or later, or
PostgreSQL 0030 or later. A store still at SQLite 0038
or PostgreSQL 0029 does not need it. Without space, a SQLite store is still at 0038.
## Upgrading from v1.0
From SQLite 0036, PostgreSQL 0027 to SQLite 0040, PostgreSQL 0031.
The first (SQLite 0037, PostgreSQL 0028) adds a table. The next (SQLite
0038, PostgreSQL 0029) adds a column.
MD
cp good docs/upgrade.md
expect_ok
change docs/upgrade.md '6s/0038/0037/;7s/0029/0028/'
expect_stale 'docs/upgrade.md:6: SQLite 0037 does not match v1.1; expected 0038' \
    'docs/upgrade.md:7: PostgreSQL 0028 does not match v1.1; expected 0029'
change docs/upgrade.md '6s/0038/0037/'
expect_stale 'docs/upgrade.md:7: SQLite 0037 and PostgreSQL 0029 are different migrations' \
    'docs/upgrade.md:6: SQLite 0037 does not match v1.1; expected 0038'
change docs/upgrade.md '5s/0039/0040/;6s/0030/0031/'
expect_stale 'docs/upgrade.md:5: SQLite 0040 does not match v1.1; expected 0039' \
    'docs/upgrade.md:6: PostgreSQL 0031 does not match v1.1; expected 0030'
change docs/upgrade.md '6s/0030/0031/'
expect_stale 'docs/upgrade.md:6: SQLite 0039 and PostgreSQL 0031 are different migrations' \
    'docs/upgrade.md:6: PostgreSQL 0031 does not match v1.1; expected 0030'
change docs/upgrade.md '7s/0038/0037/'
expect_stale 'docs/upgrade.md:7: SQLite 0037 does not match v1.1; expected 0038'
# A number without a store belongs to the one store of its sentence.
change docs/upgrade.md '7s/0038/0029/'
expect_stale 'docs/upgrade.md:7: SQLite 0029 does not match v1.1; expected 0038'
change docs/upgrade.md '7s/a SQLite store is still at 0038/a PostgreSQL store is still at 0029/'
expect_ok
for subject in 'the store' 'a SQLite or PostgreSQL store'; do
    change docs/upgrade.md "7s/a SQLite store/$subject/"
    expect_stale 'docs/upgrade.md:7: schema number 0038 is in a form this check does not read; write it as "SQLite 0038" or "PostgreSQL 0038"'
done
change docs/upgrade.md '4s/0031/0030/'
expect_stale 'docs/upgrade.md:4: SQLite 0040 and PostgreSQL 0030 are different migrations'
change docs/upgrade.md '10s/0037, PostgreSQL 0028/0038, PostgreSQL 0029/'
expect_stale 'docs/upgrade.md:10: the listed migration is SQLite 0038; expected SQLite 0037' \
    'docs/upgrade.md:11: the listed migration is SQLite 0038; expected SQLite 0039'
change docs/upgrade.md '10s/0037, PostgreSQL 0028/0036, PostgreSQL 0027/'
expect_stale 'docs/upgrade.md:10: the listed migration is SQLite 0036; expected SQLite 0037' \
    'docs/upgrade.md:11: the listed migration is SQLite 0038; expected SQLite 0037'
change docs/upgrade.md '11s/^0038, PostgreSQL 0029/0037, PostgreSQL 0028/'
expect_stale 'docs/upgrade.md:11: the listed migration is SQLite 0037; expected SQLite 0038' \
    'docs/upgrade.md:11: the listed migrations stop at SQLite 0037'
for item in 'PostgreSQL 0030, SQLite 0039' 'SQLite 0039; PostgreSQL 0030' 'PostgreSQL 0030 and SQLite 0039'; do
    change docs/upgrade.md "3s/SQLite 0039, PostgreSQL 0030/$item/"
    expect_ok
done
change docs/upgrade.md '3s/SQLite 0039, PostgreSQL 0030/PostgreSQL 0031, SQLite 0040/'
expect_stale 'docs/upgrade.md:3: the listed migration is SQLite 0040; expected SQLite 0039' \
    'docs/upgrade.md:4: the listed migration is SQLite 0040; expected SQLite 0041'
change docs/upgrade.md '3s/SQLite 0039, PostgreSQL 0030/PostgreSQL 0031, SQLite 0039/'
expect_stale 'docs/upgrade.md:3: PostgreSQL 0031 and SQLite 0039 are different migrations'
change docs/upgrade.md '3s/ The last.*/ The last/;4s/^0040, PostgreSQL 0031)/migration/'
expect_stale 'docs/upgrade.md:3: the listed migrations stop at SQLite 0039'
# A list may stop early only where a later path has the rest of the list.
change docs/upgrade.md '3s/.*/The migrations add a table./;4s/.*/A store at SQLite 0040 or later has it./'
expect_stale 'docs/upgrade.md:11: the listed migrations stop at SQLite 0038'

# A path from a release that has no tag yet, and no list, changes nothing.
{ printf '## Upgrading from v1.2\nOne migration, up to SQLite 0040 and PostgreSQL 0031.\n'; cat good; } > new
mv new good
cp good docs/upgrade.md
expect_ok
change docs/upgrade.md '6s/0040, PostgreSQL 0031/0039, PostgreSQL 0030/'
expect_stale 'docs/upgrade.md:6: the listed migration is SQLite 0039; expected SQLite 0040' \
    'docs/upgrade.md:6: the listed migrations stop at SQLite 0039'
sed 1,2d good > new
mv new good

# The list of the changelog starts after that release too, and need not be complete.
cp good docs/upgrade.md
cp CHANGELOG.md log
sed '4s/$/ The first (SQLite 0039, PostgreSQL 0030) adds a table./' log > CHANGELOG.md
expect_ok
sed '4s/$/ The first (SQLite 0040, PostgreSQL 0031) adds a table./' log > CHANGELOG.md
expect_stale 'CHANGELOG.md:4: the listed migration is SQLite 0040; expected SQLite 0039'
# Without the tag, the numbers of a section are compared with each other.
git update-ref -d refs/tags/v1.1
expect_stale 'CHANGELOG.md:4: the listed migration is SQLite 0040; expected SQLite 0039'
cp log CHANGELOG.md
expect_ok
grep -qxF 'note: no tag v1.1 here; the schema numbers of "## Upgrading from v1.1" are only compared with each other' output
change docs/upgrade.md '6s/0038/0037/;7s/0029/0028/'
expect_stale 'docs/upgrade.md:6: SQLite 0037 does not match the first listed migration; expected 0038' \
    'docs/upgrade.md:7: PostgreSQL 0028 does not match the first listed migration; expected 0029'
change docs/upgrade.md '3s/0039, PostgreSQL 0030/0040, PostgreSQL 0031/'
expect_stale 'docs/upgrade.md:5: SQLite 0039 does not match the first listed migration; expected 0040' \
    'docs/upgrade.md:6: PostgreSQL 0030 does not match the first listed migration; expected 0031' \
    'docs/upgrade.md:6: SQLite 0038 does not match the first listed migration; expected 0039' \
    'docs/upgrade.md:7: PostgreSQL 0029 does not match the first listed migration; expected 0030' \
    'docs/upgrade.md:7: SQLite 0038 does not match the first listed migration; expected 0039' \
    'docs/upgrade.md:4: the listed migration is SQLite 0040; expected SQLite 0041' \
    'docs/upgrade.md:11: the listed migrations stop at SQLite 0038' \
    'CHANGELOG.md:4: SQLite 0039 does not match the first listed migration of docs/upgrade.md; expected 0040' \
    'CHANGELOG.md:4: PostgreSQL 0030 does not match the first listed migration of docs/upgrade.md; expected 0031'
# The changelog is compared with the upgrade path from the same release.
cp good docs/upgrade.md
cp CHANGELOG.md good
change CHANGELOG.md '4s/0039/0040/;4s/0030/0031/'
expect_stale 'CHANGELOG.md:4: SQLite 0040 does not match the first listed migration of docs/upgrade.md; expected 0039' \
    'CHANGELOG.md:4: PostgreSQL 0031 does not match the first listed migration of docs/upgrade.md; expected 0030'
# Without a list too, and without a number in the upgrade path.
printf '## Upgrading from v1.1\nUp to SQLite 0040 and PostgreSQL 0031\n' > docs/upgrade.md
change CHANGELOG.md '4s/$/ A store still at SQLite 0037 or PostgreSQL 0028 stays./'
expect_stale 'CHANGELOG.md:4: SQLite 0037 does not match SQLite 0039; expected 0038' \
    'CHANGELOG.md:4: PostgreSQL 0028 does not match SQLite 0039; expected 0029'
change CHANGELOG.md '4s/$/ A store still at SQLite 0038 or PostgreSQL 0029 stays./'
expect_ok
cp good CHANGELOG.md

# Every release before the current one has its upgrade path. Without the
# section, nothing would compare its numbers.
missing() { printf 'docs/upgrade.md: section "## Upgrading from %s" not found' "$1"; }
printf '## Upgrading from v1.2\nUp to SQLite 0040 and PostgreSQL 0031\n' > docs/upgrade.md
expect_stale "$(missing v1.1)"
printf '## Upgrading from v1.1\nUp to SQLite 0040 and PostgreSQL 0031\n' > docs/upgrade.md
expect_ok
printf '## [v1.0] - 2025-12-01\n' >> CHANGELOG.md
expect_stale "$(missing v1.0)"
# The release that was just cut is the current one until the next entry.
sed '2d;3s/$/ - 2026-01-02/' good > CHANGELOG.md
expect_ok
sed '2s/.*/A documentation fix./;3s/$/ - 2026-01-02/' good > CHANGELOG.md
expect_stale "$(missing v1.2)"
cp good CHANGELOG.md
# A release tag of this history counts without a section in the changelog. The
# tag of the current release and a tag of another history do not.
commit() { git -c user.name=test -c user.email=test@example.com commit-tree -m test "$@" "$(git write-tree)"; }
git update-ref refs/tags/v0.9 "$(commit -m "another history")"
git update-ref HEAD "$(commit)"
git update-ref refs/tags/v1.2 HEAD
git update-ref refs/tags/pkg/v0.8 HEAD
expect_ok
git update-ref refs/tags/v1.0 HEAD
git update-ref HEAD "$(commit -p HEAD)"
expect_stale "$(missing v1.0)"
printf '## [v1.0] - 2025-12-01\n' >> CHANGELOG.md
expect_stale "$(missing v1.0)"
printf '## Upgrading from v1.0\nUp to SQLite 0040 and PostgreSQL 0031\n' >> docs/upgrade.md
expect_ok

# A tag without migrations is an error, not a missing tag.
git update-ref refs/tags/v1.1 "$(git mktree </dev/null)"
expect_stale 'v1.1: no migrations found in internal/store/sqlite/migrations'

echo '## Rolling back' > docs/upgrade.md
expect_stale 'docs/upgrade.md: current release section not found' \
    'v1.1: no migrations found in internal/store/sqlite/migrations'
