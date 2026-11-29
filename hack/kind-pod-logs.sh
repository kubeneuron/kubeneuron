#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Writes the logs of every KubeNeuron Pod in the cluster, in any namespace,
# to <out-dir>/logs/<namespace>/<pod>.log, and the previous run of a Pod
# that restarted to <pod>.previous.log. The Pods are found by their label,
# so a suite installed under any name or namespace is covered, and every
# Pod of a DaemonSet gets its own file. Uses $KUBECTL (default kubectl) with
# the current KUBECONFIG; never fails the caller.
set -uo pipefail
out=${1:?usage: kind-pod-logs.sh <out-dir>}
kubectl=${KUBECTL:-kubectl}
pods=$("$kubectl" get pods --all-namespaces -l app.kubernetes.io/name=kube-neuron -o json 2>&1) || {
  mkdir -p "$out/logs" && printf '%s\n' "$pods" >"$out/logs/error.txt"
  exit 0
}
jq -r '.items[] | [.metadata.namespace, .metadata.name, ([.status.containerStatuses[]?.restartCount] | add // 0)] | @tsv' <<<"$pods" |
  while IFS=$'\t' read -r ns pod restarts; do
    mkdir -p "$out/logs/$ns"
    "$kubectl" -n "$ns" logs "$pod" --all-containers --prefix --tail=-1 >"$out/logs/$ns/$pod.log" 2>&1
    if ((restarts > 0)); then
      "$kubectl" -n "$ns" logs "$pod" --all-containers --prefix --previous --tail=-1 >"$out/logs/$ns/$pod.previous.log" 2>&1
    fi
  done
exit 0
