#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The installer on a cluster where every node has a GPU: it stops before it
# applies anything and says what to do; --allow-gpu-nodes applies the
# operator without its affinity and the installation with
# spec.controller.allowGPUNodes, and a re-run keeps that; an operator that
# cannot be scheduled is explained, not left as a bare timeout; a node that a
# node provisioner made for the operator's affinity is not a GPU node. Runs
# the installer against a kubectl stand-in, without a cluster.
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
	# its terms key, !key, key!=value and key=value as kubectl reads them. With
	# a go-template, as install.sh reads the GPU nodes for the agent's profile,
	# a node's line is arch|OS image|driver label, from its entries
	# kubernetes.io/arch, os-image (_ for a space) and nvidia.com/gpu.deploy.driver.
	# With a jsonpath, as install.sh reads the taints of AKS GPU nodes, it is
	# name, pool label and taints as key:effect, tab-separated, from the
	# entries kubernetes.azure.com/agentpool and taints (_ between two taints).
	selector= previous= output=
	for arg; do
		[[ $previous != -l ]] || selector=$arg
		[[ $arg != go-template=* ]] || output=template
		[[ $arg != jsonpath=* ]] || output=jsonpath
		previous=$arg
	done
	IFS=, read -ra terms <<<"$selector"
	value() { # $1 = key, $2 = the value of a node without it
		if [[ $labels == *",$1="* ]]; then
			local v=${labels#*,"$1"=}
			echo "${v%%,*}"
		else
			echo "$2"
		fi
	}
	for node in ${NODES:-}; do
		labels=",${node#*:}," match=1
		for term in "${terms[@]}"; do
			case $term in
			'!'*) [[ $labels != *",${term#!}="* ]] || match=0 ;;
			*'!='*) [[ $labels != *",${term%%!=*}=${term#*!=},"* ]] || match=0 ;;
			*=*) [[ $labels == *",$term,"* ]] || match=0 ;;
			*[!a-z0-9./-]*) echo "kubectl stand-in: no support for the selector term $term" >&2; exit 1 ;;
			*) [[ $labels == *",$term="* ]] || match=0 ;;
			esac
		done
		((match == 1)) || continue
		case $output in
		template)
			image=$(value os-image Amazon_Linux_2023)
			echo "$(value kubernetes.io/arch amd64)|${image//_/ }|$(value nvidia.com/gpu.deploy.driver '<no value>')" ;;
		jsonpath)
			effects=$(value taints '')
			printf '%s\t%s\t%s\n' "${node%%:*}" "$(value kubernetes.azure.com/agentpool '')" "${effects//_/ }" ;;
		*) echo "node/${node%%:*}" ;;
		esac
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
	eks.amazonaws.com/instance-gpu-count=1)
gpu_cluster="a:nvidia.com/gpu.present=true b:eks.amazonaws.com/instance-gpu-count=1"
mixed_cluster="a:nvidia.com/gpu.present=true b:nvidia.com/gpu.present=false,kubernetes.io/os=linux"

# Every node has a GPU, whichever of the labels says so: nothing is applied.
for label in "${gpu_labels[@]}"; do
	if NODES="a:nvidia.com/gpu.present=true b:$label" install; then fail "the installer went on without a node for the operator ($label)"; fi
	grep -Fq "Every node of this cluster has a GPU, and the operator and the controller do not run on GPU nodes by default. $advice" "$tmp/out" ||
		fail "no advice for a cluster where every node has a GPU ($label)"
	[[ ! -s $tmp/applied.yaml ]] || fail "the installer applied objects before it stopped ($label)"
done

# The label AKS puts on its GPU nodes does not count: the operator's affinity
# does not exclude such a node, as AKS node auto-provisioning makes no node
# for a Pod that requires it. A taint keeps the Pods off such a node.
NODES="a:nvidia.com/gpu.present=true b:kubernetes.azure.com/accelerator=nvidia" install ||
	fail "the installer stopped on a cluster with a node the operator's affinity allows"

# The installer warns about the AKS GPU nodes that no NoSchedule or NoExecute
# taint keeps the operator's Pods off, by pool, and goes on. A node with
# nvidia.com/gpu.present=true is left out: the affinity excludes it. A taint
# that Kubernetes sets itself, as on a cordoned node, goes away again and
# does not count.
aks="kubernetes.azure.com/accelerator=nvidia,kubernetes.azure.com/agentpool"
aks_cluster="a:kubernetes.io/os=linux g1:$aks=gpu1 g2:$aks=gpu1,taints=x:PreferNoSchedule
	g3:$aks=gpu2,taints=sku:NoSchedule g4:$aks=gpu3,taints=y:NoExecute g5:$aks=gpu4,taints=x:PreferNoSchedule_sku:NoSchedule
	g6:$aks=gpu5,nvidia.com/gpu.present=true g7:$aks=gpu6 g8:kubernetes.azure.com/accelerator=nvidia
	g9:$aks=gpu7,taints=node.kubernetes.io/unschedulable:NoSchedule
	g10:$aks=gpu1,taints=node.kubernetes.io/not-ready:NoSchedule_node.kubernetes.io/not-ready:NoExecute
	g11:$aks=gpu8,taints=node.kubernetes.io/unschedulable:NoSchedule_sku:NoSchedule
	g12:$aks=gpu9,taints=node.cloudprovider.kubernetes.io/uninitialized:NoSchedule"
plain() { sed $'s/\e\\[[0-9;]*m//g' "$tmp/out"; }
NODES=$aks_cluster install || fail "the installer stopped on a cluster with AKS GPU nodes without a taint"
warning="WARNING: AKS GPU nodes (label kubernetes.azure.com/accelerator) without a NoSchedule or NoExecute taint:
  pool gpu1: 3 node(s)
  pool gpu6: 1 node(s)
  node g8
  pool gpu7: 1 node(s)
  pool gpu9: 1 node(s)
The operator, the controller and the observability Pods can be scheduled on these nodes: KubeNeuron keeps them only off nodes labelled nvidia.com/gpu.present=true or cloud.google.com/gke-accelerator or eks.amazonaws.com/instance-gpu-count, and these nodes have none of those labels. Taints that Kubernetes sets itself, as on a cordoned node, do not count. The kubelet of a node can read the Secrets of the Pods on it. To keep these Pods off, put a taint on each pool above. GPU workloads in the pool then need a toleration for it; the agents installed by install.sh already tolerate every taint. install.sh sees only the nodes that exist now. A GPU pool that has no nodes at the moment needs the taint too, and a pool you add later needs it when you create it. Look at the taints the pool already has before you change them. Microsoft documents this command for an existing pool, with sku=gpu:NoSchedule as an example:
  az aks nodepool update --resource-group <group> --cluster-name <cluster> --name <pool> --node-taints sku=gpu:NoSchedule"
[[ $(plain) == *"$warning"* ]] || fail "no warning, or another one, about the AKS GPU nodes without a taint"
[[ $(plain) == *"  pool gpu7: 1 node(s)"* ]] || fail "a cordoned AKS GPU node without a taint of its own is not listed"
NODES="a:kubernetes.io/os=linux g3:$aks=gpu2,taints=sku:NoSchedule g4:$aks=gpu3,taints=y:NoExecute g6:$aks=gpu5,nvidia.com/gpu.present=true
	g11:$aks=gpu8,taints=node.kubernetes.io/unschedulable:NoSchedule_sku:NoSchedule" install ||
	fail "install on a cluster with tainted AKS GPU nodes failed"
if grep -q 'AKS GPU nodes' "$tmp/out"; then fail "a warning about AKS GPU nodes that have a taint"; fi
# GPU nodes allowed, by the flag or by the installation: no warning.
NODES=$aks_cluster install --allow-gpu-nodes || fail "install with --allow-gpu-nodes on AKS GPU nodes failed"
if grep -q 'AKS GPU nodes' "$tmp/out"; then fail "a warning about AKS GPU nodes with --allow-gpu-nodes"; fi
ALLOWED=true NODES=$aks_cluster install || fail "a re-run after --allow-gpu-nodes on AKS GPU nodes failed"
if grep -q 'AKS GPU nodes' "$tmp/out"; then fail "a warning about AKS GPU nodes on a re-run after --allow-gpu-nodes"; fi

# A node that a node provisioner made for the operator's affinity has
# nvidia.com/gpu.present with a value of its own, as AKS node auto-provisioning
# gave it. It is a node without a GPU, also for the agent's profile, which
# follows the GPU node alone.
NODES="a:nvidia.com/gpu.present=true b:nvidia.com/gpu.present=8418458133146279445,os-image=Ubuntu_24.04_LTS" install ||
	fail "the installer stopped on a cluster with a node from a node provisioner"
grep -Fq "NVIDIA host tooling profile: host-al2023" "$tmp/out" || fail "the agent's profile counted the node from a node provisioner as a GPU node"

# A node without a GPU: the operator keeps its affinity, with every label.
NODES=$mixed_cluster install || fail "install on a cluster with a node without a GPU failed"
for label in "${gpu_labels[@]}"; do
	[[ $(operator) == *"key: ${label%%=*}"* ]] || fail "the operator's affinity lacks ${label%%=*}: $(operator)"
done
[[ $(operator) != *kubernetes.azure.com/accelerator* ]] || fail "the operator's affinity names the label of AKS GPU nodes: $(operator)"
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
grep -Fq "The operator Pod cannot be scheduled: $message By default the operator runs only on nodes without a GPU label (nvidia.com/gpu.present=true, cloud.google.com/gke-accelerator or eks.amazonaws.com/instance-gpu-count), and no such node accepts it, for example because of taints. Add a node without a GPU that accepts the Pod, or allow GPU nodes: run install.sh again with --allow-gpu-nodes" "$tmp/out" ||
	fail "no explanation of the operator that cannot be scheduled"
if ROLLOUT_RC=1 NODES=$mixed_cluster install; then fail "the installer went on without the operator"; fi
grep -Fq "the operator did not become ready within 180s" "$tmp/out" || fail "no message for an operator that is not ready"
echo "install on GPU nodes: OK"
