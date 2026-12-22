#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

# verify-docs.sh — mechanical guards against documentation rot.
#
# 1. Forbidden claims: every pattern in hack/stale-claims.txt is a status
#    claim that was once true and went false; any match in a published doc
#    fails the build. CHANGELOG.md is exempt (it records history).
# 2. Derived facts: the store migration heads stated in docs must equal the
#    highest migration files actually present, so a new migration cannot
#    silently outrun the docs.
# 3. Derived facts: the per-vendor capability matrix must agree with the
#    filesystem in BOTH directions — a vendor implementation that lands while
#    the matrix still says seam-only is stale, and a matrix that claims shipped
#    support with no implementation behind it is optimistic.
# 4. Generated docs: docs/reference-gpu-metrics.md is rendered from
#    internal/gpucatalog; a hand edit or a catalog change without
#    `make generate-gpucatalog` is drift, and this gate must see it.
set -euo pipefail

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
cd "$repo_root"

fail=0

# --- generated docs: the GPU metric catalog ---------------------------------
# `make verify-gpucatalog` is the non-writing check (`go run ./hack/gpucatalog
# -check`): it re-renders in memory and compares, never touches the tree.
# This ran first in the plan's wording but not in this script; a deliberately
# corrupted reference-gpu-metrics.md passed verify-docs, so the catalog
# acceptance test was inert until this block existed. A missing Go toolchain
# is a failure, not a skip — a check that silently passes when it cannot run
# is the defect this file exists to prevent.
go_bin=${GO:-}
if [[ -z $go_bin ]]; then
	if command -v go >/dev/null 2>&1; then
		go_bin=go
	elif [[ -x /usr/local/go/bin/go ]]; then
		go_bin=/usr/local/go/bin/go
	fi
fi
if [[ -z $go_bin ]]; then
	echo "GENERATED CATALOG: no Go toolchain found (set GO=/path/to/go); cannot verify docs/reference-gpu-metrics.md against internal/gpucatalog" >&2
	fail=1
elif ! make -s verify-gpucatalog GO="$go_bin"; then
	echo "GENERATED CATALOG STALE: docs/reference-gpu-metrics.md or config/gpu-metrics/ does not match internal/gpucatalog; run 'make generate-gpucatalog' (never edit the generated files by hand)" >&2
	fail=1
fi

# --- forbidden claims -------------------------------------------------------
# CHANGELOG records history; private operational checkpoints and release plans
# never reach the public mirror.
mapfile -t doc_files < <(git ls-files '*.md' |
	grep -v -E '^(CHANGELOG\.md|AGENT_SESSION_STATE\.md|TRANSFER_HANDOFF\.md|blocker\.md|main\.md|main-codex\.md|V0\.4\.0_RELEASE_PLAN\.md|V0\.5\.0_RELEASE_PLAN\.md|V0\.6\.0_RELEASE_PLAN\.md|V0\.7\.0_RELEASE_PLAN\.md|V0\.8\.0_RELEASE_PLAN\.md|docs/discovery-d0-record\.md|docs/pilot-p1-record\.md|PRODUCT_PLAN\.md|PRODUCTION_READINESS_PLAN\.md|ROADMAP\.md|docs/one-pager\.md|docs/pilot-checklist\.md|docs/definition-plan\.md|docs/security-review-v[^/]*\.md)$')
while IFS= read -r pattern; do
	[[ -z $pattern || $pattern == \#* ]] && continue
	if hits=$(grep -nE -- "$pattern" "${doc_files[@]}" 2>/dev/null); then
		echo "FORBIDDEN CLAIM (pattern: $pattern):" >&2
		echo "$hits" >&2
		fail=1
	fi
done < hack/stale-claims.txt

# Check kubectl examples against the installed workloads.
if ! python3 hack/verify-kubectl-docs.py || ! bash hack/test-verify-kubectl-docs.sh; then
    fail=1
fi

# The backup templates must follow the installation the documented sed sets.
if ! python3 -I hack/verify-backup-templates.py; then
    fail=1
fi

# The uninstall guide must name the Secrets install.sh deletes and keeps.
if ! python3 -I hack/verify-uninstall-secrets.py || ! bash hack/test-verify-uninstall-secrets.sh; then
    fail=1
fi

# A link to a renamed section still opens the page, so only a check sees it.
if ! python3 -I hack/verify-doc-anchors.py || ! bash hack/test-verify-doc-anchors.sh; then
	fail=1
fi

# --- derived facts: migration heads ----------------------------------------
head_of() {
	local f head=""
	for f in "$1"/[0-9][0-9][0-9][0-9]_*.sql; do
		f=$(basename "$f")
		head=${f:0:4}
	done
	printf '%s' "$head"
}
sqlite_head=$(head_of internal/store/sqlite/migrations)
pg_head=$(head_of internal/store/postgres/migrations)
if ! python3 -I hack/verify-schema-numbers.py "$sqlite_head" "$pg_head" ||
   ! bash hack/test-verify-schema-numbers.sh; then
	fail=1
fi
doc=docs/design.md
if grep -qE 'sqlite [0-9]{4} / (postgres|pg) [0-9]{4}' "$doc"; then
		if ! grep -qE "sqlite ${sqlite_head} / (postgres|pg) ${pg_head}" "$doc"; then
			echo "STALE MIGRATION HEADS in $doc: filesystem says sqlite ${sqlite_head} / postgres ${pg_head}" >&2
			fail=1
		fi
	fi

# --- derived facts: the per-vendor capability matrix ------------------------
# Table 1 of docs/reference-capabilities.md is the honest per-vendor statement,
# delimited by HTML comment markers so this check never reads another table.
# Column 4 is AMD, column 5 is Intel (field 1 is the empty span before the
# leading pipe). A vendor implementation would land in internal/agent/<vendor>*
# or internal/accelerator/<vendor>*; that is also where the matrix says to put
# it, so the two cannot be changed independently without failing here.
matrix=docs/reference-capabilities.md
matrix_column() {
	awk -F'|' -v col="$1" '
		/vendor-matrix:start/ { inside = 1; next }
		/vendor-matrix:end/   { inside = 0 }
		inside && /^\|/ && NF >= 6 { print $col }
	' "$matrix"
}
vendor_impl_files() {
	git ls-files "internal/agent/$1*" "internal/accelerator/$1*"
}
check_vendor_column() {
	local vendor=$1 column=$2 cells impl
	cells=$(matrix_column "$column")
	if [[ -z ${cells//[[:space:]]/} ]]; then
		echo "CAPABILITY MATRIX: no ${vendor} column rows found in $matrix (markers or table shape changed)" >&2
		fail=1
		return
	fi
	impl=$(vendor_impl_files "$vendor")
	if [[ -n $impl ]] && ! grep -q 'shipped' <<<"$cells"; then
		echo "CAPABILITY MATRIX STALE: ${vendor} implementation exists but every ${vendor} cell in $matrix is seam-only/not-applicable:" >&2
		echo "$impl" >&2
		fail=1
	fi
	if [[ -z $impl ]] && grep -q 'shipped' <<<"$cells"; then
		echo "CAPABILITY MATRIX OPTIMISTIC: $matrix claims shipped ${vendor} support, but no internal/agent/${vendor}* or internal/accelerator/${vendor}* package exists" >&2
		fail=1
	fi
}
if [[ -f $matrix ]]; then
	check_vendor_column amd 4
	check_vendor_column intel 5
else
	echo "CAPABILITY MATRIX MISSING: $matrix is the per-vendor source of truth and must exist" >&2
	fail=1
fi

# --- derived facts: the neutral fault catalog's AMD row count ---------------
# The capability matrix states how many AMD rows internal/detect/fault.go
# carries. That number is the only thing in the matrix a reader can check
# against the product's actual vendor coverage, so it must not be a number
# somebody typed once. A new (vendor, code) row that the matrix does not know
# about is exactly the drift this file exists to catch.
# Every vendor, not only AMD: a count that is checked for one vendor and typed
# by hand for the next is the same defect with a longer fuse.
check_vendor_rows() {
	local vendor=$1 label=$2 rows stated
	rows=$(grep -cE "^\s*\{Vendor: \"${vendor}\", Code: \"[^\"]+\"\}:" internal/detect/fault.go || true)
	if ! grep -qE "\([0-9]+ ${label} rows;" "$matrix"; then
		echo "CAPABILITY MATRIX: no ${label} fault-row count found in $matrix (the neutral fault catalog row changed shape)" >&2
		fail=1
		return
	fi
	stated=$(grep -oE "\([0-9]+ ${label} rows;" "$matrix" | grep -oE '[0-9]+' | head -1)
	if [[ $stated != "$rows" ]]; then
		echo "CAPABILITY MATRIX STALE: $matrix says ${stated} ${label} fault rows, internal/detect/fault.go has ${rows}" >&2
		fail=1
	fi
}
check_vendor_rows nvidia NVIDIA
check_vendor_rows amd AMD

# A vendor whose implementation exists must not be described as emitting
# nothing. This catches the specific paragraph that went stale for two rounds:
# prose claiming no non-NVIDIA source emits a fault, three screens below a
# table saying two of them do.
for vendor in amd intel; do
	if [[ -n $(git ls-files "internal/agent/${vendor}*" "internal/accelerator/${vendor}*") ]]; then
		if grep -qiE "no source emits a non-NVIDIA fault|no non-NVIDIA source" "$matrix"; then
			echo "CAPABILITY MATRIX CONTRADICTS ITSELF: $matrix claims no non-NVIDIA source emits a fault, but internal/agent/${vendor}* exists" >&2
			fail=1
			break
		fi
	fi
done

# --- derived facts: every spec.* path a doc names must exist in a CRD -------
# An invented field is the most expensive documentation defect: it reads as
# authoritative, an operator acts on it, and the action silently does nothing.
# docs/upgrade.md named `spec.execution.confinement` twice — in the section
# written specifically to make a blast-radius change safe to upgrade through —
# and every other check here passed.
if ! python3 hack/verify-spec-paths.py; then
	fail=1
fi

# --- derived facts: the Helm chart's pinned image tag ------------------------
# The chart pins its own tag, and it had rotted two minor releases behind the
# CHANGELOG: `helm install` with no explicit --set deployed last quarter's
# operator. The release pipeline stamps it now; this catches the window where
# a release has been cut and the chart has not caught up, which is precisely
# how it rotted the first time.
# A release tag, pre-releases included (v1.0.0-rc.1).
tag_re='v[0-9][0-9.]*(-[0-9A-Za-z.]+)?'
chart_tag=$(sed -En "s|^  tag: ($tag_re)\$|\1|p" deploy/helm/kubeneuron/values.yaml | head -1)
changelog_tag=$(sed -En "s|^## \[($tag_re)\].*|\1|p" CHANGELOG.md | head -1)
kust_tag=$(sed -En "s|.*image: ghcr.io/kubeneuron/kubeneuron/operator:($tag_re)\$|\1|p" config/default/operator_deployment.yaml | head -1)
# Check every literal release reference, including multiple pins on a command line.
if ! python3 - "$changelog_tag" docs/quickstart.md docs/install.md <<'PYTHON'
import re
import sys
from pathlib import Path

expected = sys.argv[1]
tag = r"v[0-9]+(?:\.[0-9]+){2}(?:-[0-9A-Za-z.-]+)?"
patterns = (
    re.compile(r"releases/download/(" + tag + r")/"),
    re.compile(r"kubeneuronctl-(" + tag + r")-(?:linux|darwin)-"),
    re.compile(r"checksums-(" + tag + r")\.txt"),
)
valid = True
for filename in sys.argv[2:]:
    for number, line in enumerate(Path(filename).read_text().splitlines(), 1):
        for pattern in patterns:
            for match in pattern.finditer(line):
                if match[1] != expected:
                    print(f"{filename}:{number}: found {match[1]}, expected {expected}", file=sys.stderr)
                    valid = False
sys.exit(0 if valid else 1)
PYTHON
then
	fail=1
fi
if [[ -n $chart_tag && -n $changelog_tag && $chart_tag != "$changelog_tag" ]]; then
	echo "STALE HELM CHART: deploy/helm/kubeneuron/values.yaml pins ${chart_tag}, CHANGELOG's newest release is ${changelog_tag}" >&2
	fail=1
fi
if [[ -n $kust_tag && -n $chart_tag && $kust_tag != "$chart_tag" ]]; then
	# CI asserts the chart and the kustomize base deploy an identical
	# Deployment. Fixing one pin and not the other breaks that check at the
	# release gate rather than here, which is the slower place to learn it.
	echo "PIN DIVERGENCE: kustomize pins ${kust_tag}, the Helm chart pins ${chart_tag}" >&2
	fail=1
fi

# --- derived facts: the minimum Kubernetes version ---------------------------
# The Helm chart's kubeVersion is the source. install.sh and every minimum the
# install pages state must name the same minor, so a change to one cannot
# leave the others promising a version the release does not install on. Only
# the pages that state the install minimum are read; a feature may need a
# newer one, and the one such line on these pages is named here.
newer_feature='On Kubernetes 1.30 or later, also apply the ValidatingAdmissionPolicy'
min_minor=$(sed -n 's/^kubeVersion: *">=1\.\([0-9]*\)\..*/\1/p' deploy/helm/kubeneuron/Chart.yaml)
if [[ -z $min_minor ]]; then
	echo "MINIMUM KUBERNETES: cannot read kubeVersion from deploy/helm/kubeneuron/Chart.yaml" >&2
	fail=1
else
	if ! grep -q "server_minor -ge ${min_minor} \]\]" deploy/install.sh ||
		! grep -q "kubectl (>=1\.${min_minor} server)" deploy/install.sh; then
		echo "MINIMUM KUBERNETES: deploy/install.sh does not check the chart's minimum 1.${min_minor}" >&2
		fail=1
	fi
	while IFS=: read -r file line text; do
		[[ $(sed -n "${line}p" "$file") == "$newer_feature" ]] && continue
		echo "MINIMUM KUBERNETES: ${file}:${line} states a minimum other than the chart's 1.${min_minor}: ${text}" >&2
		fail=1
	done < <(grep -nEo 'Kubernetes \**1\.[0-9]+(\+|\** or newer|\** or later| minimum)' \
		README.md docs/install.md docs/quickstart.md docs/design.md |
		grep -v "1\.${min_minor}[^0-9]" || true)
	# The optional CI job on the oldest version runs this image.
	oldest_minor=$(sed -n "s/^OLDEST_NODE_IMAGE='kindest\/node:v1\.\([0-9]*\)\..*/\1/p" hack/kind-integration.sh)
	if [[ $oldest_minor != "$min_minor" ]]; then
		echo "MINIMUM KUBERNETES: hack/kind-integration.sh OLDEST_NODE_IMAGE is 1.${oldest_minor:-?}, the chart's minimum is 1.${min_minor}" >&2
		fail=1
	fi
fi

if ((fail)); then
	echo "verify-docs: FAILED — fix the claims above (or, if a claim became true again, remove its pattern)" >&2
	exit 1
fi
echo "verify-docs: OK (claims clean; migration heads sqlite ${sqlite_head} / postgres ${pg_head})"
