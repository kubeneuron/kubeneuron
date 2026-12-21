#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Validate the 17 inputs before generating the checksum list and its signature.
set -euo pipefail
root=${1:?artifact directory required}
version=${2:?release version required}
expected=(images-dist/images.txt manifest-dist/install.sh
  "manifest-dist/install-${version}.sh" "manifest-dist/kubeneuron-install-${version}.yaml"
  "manifest-dist/kubeneuron-operator-grants-policy-${version}.yaml")
for arch in amd64 arm64; do
  for component in operator controller agent kubeneuronctl; do
    expected+=("images-dist/sbom-${component}-${version}-linux-${arch}.spdx.json")
  done
done

for arch in amd64 arm64; do
  for os in linux darwin; do
    expected+=("ctl-dist/kubeneuronctl-${version}-${os}-${arch}.tar.gz")
  done
done

for file in "${expected[@]}"; do
  if [[ ! -f "$root/$file" || ! -s "$root/$file" || -L "$root/$file" ]]; then
    echo "Missing or invalid release input: $file" >&2
    if [[ $file == ctl-dist/* ]]; then
      echo "Rerun the ctl job to restore ctl-dist." >&2
    else
      echo "Stop and consult a maintainer before rerunning images: rebuilding can move published image tags to new digests." >&2
    fi
    exit 1
  fi
done
# Also reject unexpected directories, files and hidden entries before flattening.
shopt -s nullglob dotglob
groups=("$root"/*)
files=("$root"/*/*)
if (( ${#groups[@]} != 3 || ${#files[@]} != ${#expected[@]} )); then
  echo "Unexpected release inputs in $root; expected three artifacts containing 17 files." >&2
  exit 1
fi

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
(cd "$repo_root" && python3 -I hack/check-module-tags.py)
