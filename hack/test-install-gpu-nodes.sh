#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The installer on a cluster where every node has a GPU: it stops before it
# applies anything and says what to do; --allow-gpu-nodes applies the
# operator without its affinity and the installation with
# spec.controller.allowGPUNodes, and a re-run keeps that; an operator that
# cannot be scheduled is explained, not left as a bare timeout. Runs the
# installer against a kubectl stand-in, without a cluster.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
case " $* " in
*" version -o json "*) echo '{"serverVersion":{"minor":"33"}}' ;;
*" get kubeneurons -o jsonpath="*) printf '%s' "${ALLOWED:-}" ;;
*" get kubeneuron kubeneuron --ignore-not-found -o name "*) [[ -z ${ALLOWED:-} ]] || echo kubeneuron.kubeneuron.io/kubeneuron ;;
*" get nodes -o name "*) for node in ${NODES:-}; do echo "node/${node%%:*}"; done ;;
*" get nodes -l "*)
	# The nodes of NODES, name:key=value,..., that the selector matches, with
	# its terms !key and key!=value as kubectl reads them.
	selector= previous=
	for arg; do [[ $previous != -l ]] || selector=$arg; previous=$arg; done
	IFS=, read -ra terms <<<"$selector"
	for node in ${NODES:-}; do
		labels=",${node#*:}," match=1
		for term in "${terms[@]}"; do
			case $term in
			'!'*) [[ $labels != *",${term#!}="* ]] || match=0 ;;
			*'!='*) [[ $labels != *",${term%%!=*}=${term#*!=},"* ]] || match=0 ;;
			*) echo "kubectl stand-in: no support for the selector term $term" >&2; exit 1 ;;
			esac
		done
		((match == 0)) || echo "node/${node%%:*}"
	done ;;
*" apply -f - "*) { cat; echo ---; } >>"$T/applied.yaml" ;;
*" apply -f "*) { cat "$3"; echo ---; } >>"$T/applied.yaml" ;;
*" apply "*) ;;
*" rollout status "*) exit "${ROLLOUT_RC:-0}" ;;
*" get pods -l app.kubernetes.io/name=kube-neuron,app.kubernetes.io/component=operator "*) printf '%s\n' "${SCHEDULING:-}" ;;
*"range \$i,\$c := "*) printf 0 ;;
*" get storageclass "*) echo '"storageclass.kubernetes.io/is-default-class": "true"' ;;
*" patch kubeneuron "*) echo "$*" >>"$T/patches" ;;
*'(@.type=="Ready")'*) echo '1 1 True' ;;
*"{.status.availableReplicas}"*) echo '1 1 1 1 1 1' ;;
esac
exit 0
MOCK
chmod +x "$tmp/bin/kubectl"
export T=$tmp

install() { # $@ = flags; the environment sets the cluster
	rm -f "$tmp/applied.yaml" "$tmp/patches"
	touch "$tmp/applied.yaml" "$tmp/patches"
	PATH="$tmp/bin:$PATH" bash deploy/install.sh "$@" >"$tmp/out" 2>&1
}
fail() { echo "$1" >&2; cat "$tmp/out" >&2; exit 1; }
operator() { yq 'select(.kind == "Deployment" and .metadata.name == "kubeneuron-operator") | .spec.template.spec.affinity' "$tmp/applied.yaml"; }

advice="Add a node without a GPU, or allow GPU nodes: run install.sh again with --allow-gpu-nodes"
# A node with any one of these labels has a GPU.
gpu_labels=(nvidia.com/gpu.present=true cloud.google.com/gke-accelerator=nvidia-tesla-t4
	kubernetes.azure.com/accelerator=nvidia eks.amazonaws.com/instance-gpu-count=1)
gpu_cluster="a:nvidia.com/gpu.present=true b:eks.amazonaws.com/instance-gpu-count=1"
mixed_cluster="a:nvidia.com/gpu.present=true b:nvidia.com/gpu.present=false,kubernetes.io/os=linux"

# Every node has a GPU, whichever of the labels says so: nothing is applied.
for label in "${gpu_labels[@]}"; do
	if NODES="a:nvidia.com/gpu.present=true b:$label" install; then fail "the installer went on without a node for the operator ($label)"; fi
	grep -Fq "Every node of this cluster has a GPU, and the operator and the controller do not run on GPU nodes by default. $advice" "$tmp/out" ||
		fail "no advice for a cluster where every node has a GPU ($label)"
	[[ ! -s $tmp/applied.yaml ]] || fail "the installer applied objects before it stopped ($label)"
done

# A node without a GPU: the operator keeps its affinity, with every label.
NODES=$mixed_cluster install || fail "install on a cluster with a node without a GPU failed"
for label in "${gpu_labels[@]}"; do
	[[ $(operator) == *"key: ${label%%=*}"* ]] || fail "the operator's affinity lacks ${label%%=*}: $(operator)"
done
if grep -q allowGPUNodes "$tmp/applied.yaml"; then fail "allowGPUNodes set without --allow-gpu-nodes"; fi

# --allow-gpu-nodes: no affinity in what is applied, allowGPUNodes in the installation.
NODES=$gpu_cluster install --allow-gpu-nodes || fail "install with --allow-gpu-nodes failed"
[[ $(operator) == null ]] || fail "the operator was applied with its affinity: $(operator)"
grep -Fxq "    allowGPUNodes: true" "$tmp/applied.yaml" || fail "the installation does not allow GPU nodes"

# A re-run without the flag keeps it.
ALLOWED=true NODES=$gpu_cluster install || fail "a re-run after --allow-gpu-nodes failed"
[[ $(operator) == null ]] || fail "a re-run put the affinity back"
grep -Fq '"allowGPUNodes":true' "$tmp/patches" || fail "a re-run did not keep allowGPUNodes"

# The operator cannot be scheduled, as on a cluster whose nodes without a GPU have taints.
message="0/2 nodes are available: 1 node(s) didn't match Pod's node affinity/selector, 1 node(s) had untolerated taint {dedicated: system}."
if ROLLOUT_RC=1 SCHEDULING=$message NODES=$mixed_cluster install; then fail "the installer went on without the operator"; fi
grep -Fq "The operator Pod cannot be scheduled: $message By default the operator runs only on nodes without a GPU label (nvidia.com/gpu.present=true, cloud.google.com/gke-accelerator, kubernetes.azure.com/accelerator or eks.amazonaws.com/instance-gpu-count), and no such node accepts it, for example because of taints. Add a node without a GPU that accepts the Pod, or allow GPU nodes: run install.sh again with --allow-gpu-nodes" "$tmp/out" ||
	fail "no explanation of the operator that cannot be scheduled"
if ROLLOUT_RC=1 NODES=$mixed_cluster install; then fail "the installer went on without the operator"; fi
grep -Fq "the operator did not become ready within 180s" "$tmp/out" || fail "no message for an operator that is not ready"
echo "install on GPU nodes: OK"
