#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The installer on a cluster where every node has a GPU: it stops before it
# applies anything and says what to do; --allow-gpu-nodes applies the
# operator without its affinity and the installation with
# spec.controller.allowGPUNodes, and a re-run keeps that, but not from
# another installation that allows them, which keeps them allowed only for
# the shared operator; an operator that cannot be scheduled
# is explained, not left as a bare timeout; a node that a node provisioner
# made for the operator's affinity is not a GPU node; the summary says why
# host tooling is unset, names the page that sets up the cluster's cloud, and
# when the panel's address opens. Runs the installer against a kubectl
# stand-in, without a cluster.
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
export STAND_IN=$PWD/hack/install-stand-in.sh
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
source "$STAND_IN"
# The calls that change the cluster, a line each.
case " $* " in
*" --dry-run="*|*" --local "*) ;;
*" apply "*|*" create "*|*" replace "*|*" patch "*|*" annotate "*|*" label "*|*" delete "*) printf '%s\n' "${*//$'\n'/ }" >>"$T/writes" ;;
esac
case " $* " in
" get crd/"*".kubeneuron.io "*) echo True ;;
*" get --raw=/version "*) echo '{"gitVersion":"v1.33.0"}' ;;
# ALLOWED: spec.controller.allowGPUNodes of the installation kubeneuron, which
# exists when it is set. LISTED: that of every installation, a line each, as
# name, installation namespace and value, tab-separated, where install.sh
# reads the names too. NO_CRD: the KubeNeuron resource type is not there;
# CRD_RC and LIST_RC fail these reads.
*" get crd kubeneurons.kubeneuron.io --ignore-not-found -o name "*)
	[[ ${CRD_RC:-0} == 0 ]] || exit "$CRD_RC"
	[[ -n ${NO_CRD:-} ]] || echo customresourcedefinition.apiextensions.k8s.io/kubeneurons.kubeneuron.io ;;
" get kubeneurons -o json ")
	[[ ${LIST_RC:-0} == 0 ]] || exit "$LIST_RC"
	listed=${LISTED:-}
	[[ -n $listed || -z ${ALLOWED:-} ]] || listed=$'kubeneuron\t\t'$ALLOWED
	while IFS= read -r line; do
		[[ -z $line ]] || object "${line%%$'\t'*}" "" '($line | split("\t")) as [$_, $namespace, $value] |
			.spec.controller.allowGPUNodes = ($value | fromjson) | if $namespace == "" then . else .spec.namespace = $namespace end' --arg line "$line"
	done <<<"$listed" | list ;;
" get kubeneuron kubeneuron -o json ")
	[[ -n ${ALLOWED:-} || -e $T/root ]] || not_found kubeneurons.kubeneuron.io kubeneuron
	# API_SPEC: the installation's API token Secret, its key and its public
	# server Secret, as name|key|name. MODE: its execution mode.
	root '.spec.namespace = $installed | .spec.safety.executionMode = $mode | ($api | split("|")) as $api |
		if $api == [] then . else .spec.notifications.operatorAPIToken = {name: $api[0], key: $api[1]} |
			.spec.tls.publicServerSecretRef.name = $api[2] end' \
		--arg installed "${INSTALLED_NS:-kube-neuron}" --arg mode "${MODE:-DryRun}" --arg api "${API_SPEC:-}" ;;
# INSTALLED_NS: the namespace of the installation kubeneuron, as install.sh
# compares it with its own; INSTALLED_NS_RC fails the read.
*" get kubeneuron kubeneuron --ignore-not-found -o jsonpath={.spec.namespace} "*)
	[[ ${INSTALLED_NS_RC:-0} == 0 ]] || exit "$INSTALLED_NS_RC"
	printf '%s' "${INSTALLED_NS:-}" ;;
# The existing installation's node-level actions and host tooling, as
# true|{"binDir":...}; EXISTING_SPEC_RC fails the read.
*" get kubeneuron.kubeneuron.io/kubeneuron -o jsonpath={.spec.safety.nodeLevelActions}|{.spec.agent.hostTooling} "*)
	printf '%s' "${EXISTING_SPEC:-}"; exit "${EXISTING_SPEC_RC:-0}" ;;
# The operator Deployment. Its affinity: OPERATOR_AFFINITY, an affinity unless it is set, empty for
# none; NO_OPERATOR: there is no operator yet; OPERATOR_READ_FAILS: which of these reads fails, 1 for the first.
# Its arguments: OPERATOR_ARGS until install.sh applies its Deployment, then
# the node-level actions flag of what it applied, if any.
" -n kube-neuron get deployment kubeneuron-operator -o json ")
	echo read >>"$T/operator-reads"
	[[ $(wc -l <"$T/operator-reads" | tr -d ' ') != "${OPERATOR_READ_FAILS:-}" ]] || exit 1
	if grep -q '^  name: kubeneuron-operator$' "$T/applied.yaml"; then
		args=$(grep -o -- '--allow-node-level-actions[=a-z]*' "$T/applied.yaml") || true
	else
		[[ -z ${NO_OPERATOR:-} ]] || not_found deployments.apps kubeneuron-operator
		args=${OPERATOR_ARGS:-}
	fi
	deployment kubeneuron-operator kube-neuron '.spec.template.spec |= (.containers[0].args = ($args | split("\n")) |
		if $affinity == "" then . else .affinity = {($affinity): {}} end)' \
		--arg args "$args" --arg affinity "${OPERATOR_AFFINITY-nodeAffinity}" ;;
# PROVIDER_IDS_RC fails the read of the nodes' provider IDs; CLOUD_PROVIDER is
# the installation's spec.cloud.provider, CLOUD_PROVIDER_RC fails its read.
*" get nodes -o jsonpath={.items[*].spec.providerID} "*)
	[[ ${PROVIDER_IDS_RC:-0} == 0 ]] || exit "$PROVIDER_IDS_RC"
	printf '%s' "${PROVIDER_IDS:-}" ;;
*" get kubeneuron kubeneuron --ignore-not-found -o jsonpath={.spec.cloud.provider} "*)
	[[ ${CLOUD_PROVIDER_RC:-0} == 0 ]] || exit "$CLOUD_PROVIDER_RC"
	printf '%s' "${CLOUD_PROVIDER:-}" ;;
*" get nodes -o name "*) for node in ${NODES:-}; do echo "node/${node%%:*}"; done ;;
*" get nodes -l "*)
	# The nodes of NODES, name:key=value,..., that the selector matches, with
	# its terms key, !key, key!=value and key=value as kubectl reads them. With
	# a go-template, as install.sh reads the GPU nodes for the agent's profile,
	# a node's line is arch|OS image|driver label, from its entries
	# kubernetes.io/arch, os-image (_ for a space) and nvidia.com/gpu.deploy.driver.
	# With a jsonpath, as install.sh reads the taints of AKS GPU nodes, it is
	# the name, the value of each label the jsonpath names, in its order, and
	# the taints as key:effect from the entry taints (_ between two taints),
	# tab-separated. With a jsonpath that reads allocatable resources, as
	# install.sh reads the other signs of GPU nodes, it is the values of
	# kubernetes.azure.com/accelerator, karpenter.azure.com/sku-gpu-name and
	# the entry allocatable/nvidia.com/gpu, joined; SIGNS_RC fails that read,
	# and TEMPLATE_RC the read with a go-template.
	selector= previous= output= jsonpath=
	for arg; do
		[[ $previous != -l ]] || selector=$arg
		[[ $arg != go-template=* ]] || output=template
		[[ $arg != jsonpath=* ]] || output=jsonpath jsonpath=$arg
		[[ $arg != jsonpath=*'.status.allocatable.'* ]] || output=signs
		previous=$arg
	done
	[[ $output != signs || ${SIGNS_RC:-0} == 0 ]] || exit "$SIGNS_RC"
	[[ $output != template || ${TEMPLATE_RC:-0} == 0 ]] || exit "$TEMPLATE_RC"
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
			row=${node%%:*} path=$jsonpath
			while [[ $path == *'{.metadata.labels.'* ]]; do
				path=${path#*'{.metadata.labels.'}
				key=${path%%\}*}
				row+=$'\t'$(value "${key//\\./.}" '')
			done
			effects=$(value taints '')
			printf '%s\t%s\n' "$row" "${effects//_/ }" ;;
		signs)
			echo "$(value kubernetes.azure.com/accelerator '')$(value karpenter.azure.com/sku-gpu-name '')$(value allocatable/nvidia.com/gpu '')" ;;
		*) echo "node/${node%%:*}" ;;
		esac
	done ;;
*" apply -f - "*|*" create --save-config -f - "*) { read_apply; echo ---; } >>"$T/applied.yaml" ;;
*" apply -f "*) { cat "$3"; echo ---; } >>"$T/applied.yaml" ;;
*" apply "*) ;;
*" rollout status "*) exit "${ROLLOUT_RC:-0}" ;;
# SCHEDULING: the scheduler's message for the operator's Pod, printed as
# urlquery, the test's function, writes it.
*" get pods -l app.kubernetes.io/name=kube-neuron,app.kubernetes.io/component=operator "*)
	[[ -z ${SCHEDULING:-} ]] || printf '%s\n' "$(urlquery "$SCHEDULING")" ;;
*"range \$i,\$c := "*) printf 0 ;;
*" patch kubeneuron "*) echo "$*" >>"$T/patches" ;;
*) cluster_answer "$@" ;;
esac
exit 0
MOCK
chmod +x "$tmp/bin/kubectl"
# The tokens and passwords that the installer generates carry a mark, so that
# its output can be searched for them.
real_openssl=$(command -v openssl)
cat >"$tmp/bin/openssl" <<MOCK
#!/usr/bin/env bash
[[ \$1 != rand ]] || { echo "generated-secret-\$RANDOM"; exit 0; }
exec "$real_openssl" "\$@"
MOCK
chmod +x "$tmp/bin/openssl"
export T=$tmp NAMESPACES="kube-neuron ml"

# A message as kubectl's go-template function urlquery prints it: a letter, a
# digit and -_.~ as they are, a space as +, and every other byte as %XX.
urlquery() {
	local LC_ALL=C s=$1 c i n out=""
	for ((i = 0; i < ${#s}; i++)); do
		c=${s:i:1}
		case $c in
		[a-zA-Z0-9_.~-]) out+=$c ;;
		' ') out+=+ ;;
		*) printf -v n %d "'$c"; printf -v c %%%02X $((n & 255)); out+=$c ;;
		esac
	done
	printf '%s' "$out"
}
export -f urlquery

install() { # $@ = flags; the environment sets the cluster
	rm -f "$tmp/applied.yaml" "$tmp/patches" "$tmp/writes" "$tmp/root" "$tmp/operator-reads"
	touch "$tmp/applied.yaml" "$tmp/patches" "$tmp/writes"
	PATH="$tmp/bin:$PATH" bash deploy/install.sh "$@" >"$tmp/out" 2>&1
}
fail() { echo "$1" >&2; cat "$tmp/out" >&2; exit 1; }
operator() { yq 'select(.kind == "Deployment" and .metadata.name == "kubeneuron-operator") | .spec.template.spec.affinity' "$tmp/applied.yaml"; }

advice="Add a node without a GPU, or allow GPU nodes: run install.sh again with --allow-gpu-nodes"
# A node with any one of these labels has a GPU.
gpu_labels=(nvidia.com/gpu.present=true cloud.google.com/gke-accelerator=nvidia-tesla-t4
	eks.amazonaws.com/instance-gpu-count=1 karpenter.azure.com/sku-gpu-manufacturer=nvidia
	nvidia.com/gpu=true neuron.amazonaws.com/present=true)
gpu_cluster="a:nvidia.com/gpu.present=true b:eks.amazonaws.com/instance-gpu-count=1"
mixed_cluster="a:nvidia.com/gpu.present=true b:nvidia.com/gpu.present=false,kubernetes.io/os=linux"

# Every node has a GPU, whichever of the labels says so: nothing is applied.
for label in "${gpu_labels[@]}"; do
	if NODES="a:nvidia.com/gpu.present=true b:$label" install; then fail "the installer went on without a node for the operator ($label)"; fi
	grep -Fq "Every node of this cluster has a GPU, and the operator and the controller do not run on GPU nodes by default. $advice" "$tmp/out" ||
		fail "no advice for a cluster where every node has a GPU ($label)"
	[[ ! -s $tmp/applied.yaml ]] || fail "the installer applied objects before it stopped ($label)"
done

# An existing installation is updated only in its own namespace: with another
# one, given or by default, or when the read fails, the run stops before it
# writes anything, also with --allow-gpu-nodes.
cpu_cluster="a:kubernetes.io/os=linux"
for flags in "" "--namespace other" "--allow-gpu-nodes"; do
	run_ns=kube-neuron
	[[ $flags != *other* ]] || run_ns=other
	# shellcheck disable=SC2086 # the flags are separate words
	if ALLOWED=false INSTALLED_NS=ml NODES=$cpu_cluster install $flags; then fail "the installer went on for an installation in another namespace ($flags)"; fi
	grep -Fq "KubeNeuron kubeneuron is in namespace ml, not $run_ns, so this run changed nothing. To update it, run install.sh again with --namespace ml" "$tmp/out" ||
		fail "the installer does not name the installation's namespace ($flags)"
	[[ ! -s $tmp/writes ]] || fail "the installer wrote before it stopped for the namespace ($flags)"
done
if ALLOWED=false INSTALLED_NS_RC=1 NODES=$cpu_cluster install; then fail "the installer went on without the namespace of the installation"; fi
grep -Fq "could not read KubeNeuron kubeneuron to check its namespace, so this run changed nothing." "$tmp/out" ||
	fail "no word on the failed read of the installation's namespace"
[[ ! -s $tmp/writes ]] || fail "the installer wrote after the failed read of the installation's namespace"
# In the installation's own namespace, by default or given, the run updates
# it; without that installation, it makes one in the namespace given.
ALLOWED=false INSTALLED_NS=kube-neuron NODES=$cpu_cluster install || fail "the installer stopped for an installation in its own namespace"
grep -q 'patch kubeneuron kubeneuron' "$tmp/writes" || fail "the installation in the default namespace is not updated"
ALLOWED=false INSTALLED_NS=ml NODES=$cpu_cluster install --namespace ml || fail "the installer stopped for the namespace of the installation"
grep -q 'patch kubeneuron kubeneuron' "$tmp/writes" || fail "the installation in the given namespace is not updated"
NODES=$cpu_cluster install --namespace ml || fail "the installer stopped a new installation"
[[ $(yq 'select(.kind == "KubeNeuron") | .spec.namespace' "$tmp/applied.yaml") == ml ]] || fail "the new installation is not in the given namespace"
# A cluster without the KubeNeuron resource type has nothing to compare.
NO_CRD=1 INSTALLED_NS_RC=1 NODES=$cpu_cluster install || fail "the installer read an installation without its resource type"

# The label AKS puts on its GPU nodes does not count: the operator's affinity
# does not exclude such a node, as AKS node auto-provisioning makes no node
# for a Pod that requires it. A taint keeps the Pods off such a node.
NODES="a:nvidia.com/gpu.present=true b:kubernetes.azure.com/accelerator=nvidia" install ||
	fail "the installer stopped on a cluster with a node the operator's affinity allows"
# A CPU node of AKS node auto-provisioning has karpenter.azure.com/sku-gpu-count=0
# and no maker of GPUs: the operator can run on it.
NODES="a:nvidia.com/gpu.present=true b:karpenter.azure.com/sku-gpu-count=0,karpenter.sh/nodepool=cpu" install ||
	fail "the installer stopped on a cluster whose node without a GPU is one of node auto-provisioning"

# The installer warns about the AKS GPU nodes that no NoSchedule or NoExecute
# taint keeps the operator's Pods off, by pool, and continues. The GPU nodes
# of AKS node auto-provisioning have karpenter.azure.com/sku-gpu-name instead
# of the AKS label, an empty pool label and their NodePool in
# karpenter.sh/nodepool; they are listed by NodePool, and each kind of line
# gets its own advice. Node auto-provisioning is named only when a NodePool is
# listed. A node that the affinity excludes is left out: one with
# nvidia.com/gpu.present=true, or with the maker of its GPUs in
# karpenter.azure.com/sku-gpu-manufacturer, as the GPU nodes of node
# auto-provisioning had. A taint that goes away again does not count: one
# that Kubernetes or Karpenter set itself, as on a cordoned node, or
# node.cilium.io/agent-not-ready, which a node has until Cilium runs on it.
aks="kubernetes.azure.com/accelerator=nvidia,kubernetes.azure.com/agentpool"
nap="karpenter.azure.com/sku-gpu-count=1,karpenter.azure.com/sku-gpu-name=T4,kubernetes.azure.com/agentpool=,karpenter.sh/nodepool"
nap_maker="karpenter.azure.com/sku-gpu-manufacturer=nvidia,$nap"
aks_cluster="a:kubernetes.io/os=linux g1:$aks=gpu1 g2:$aks=gpu1,taints=x:PreferNoSchedule
	g3:$aks=gpu2,taints=sku:NoSchedule g4:$aks=gpu3,taints=y:NoExecute g5:$aks=gpu4,taints=x:PreferNoSchedule_sku:NoSchedule
	g6:$aks=gpu5,nvidia.com/gpu.present=true g7:$aks=gpu6 g8:kubernetes.azure.com/accelerator=nvidia
	g9:$aks=gpu7,taints=node.kubernetes.io/unschedulable:NoSchedule
	g10:$aks=gpu1,taints=node.kubernetes.io/not-ready:NoSchedule_node.kubernetes.io/not-ready:NoExecute
	g11:$aks=gpu8,taints=node.kubernetes.io/unschedulable:NoSchedule_sku:NoSchedule
	g12:$aks=gpu9,taints=node.cloudprovider.kubernetes.io/uninitialized:NoSchedule
	g13:$aks=gpu10,taints=node.cilium.io/agent-not-ready:NoSchedule g14:$aks=gpu11,taints=node.cilium.io/other:NoSchedule"
nap_cluster="a:kubernetes.io/os=linux n1:$nap=gpunap
	n2:$nap=gpunap,taints=node.cilium.io/agent-not-ready:NoSchedule_karpenter.sh/unregistered:NoExecute
	n3:$nap=tainted,taints=sku:NoSchedule n4:$nap=both,kubernetes.azure.com/accelerator=nvidia
	n5:karpenter.azure.com/sku-gpu-count=0,kubernetes.azure.com/agentpool=,karpenter.sh/nodepool=cpu
	n6:$nap=present,nvidia.com/gpu.present=true n7:$nap=disrupted,taints=karpenter.sh/disrupted:NoSchedule
	n8:$nap_maker=maker n9:$nap_maker=maker,kubernetes.azure.com/accelerator=nvidia"
plain() { sed $'s/\e\\[[0-9;]*m//g' "$tmp/out"; }
# warning_text ON IN: the text after the list, for a taint on ON and a
# toleration IN.
warning_text() {
	echo "The operator, the controller and the observability Pods can be scheduled on these nodes: KubeNeuron keeps them only off nodes labelled nvidia.com/gpu.present=true, nvidia.com/gpu=true, cloud.google.com/gke-accelerator, eks.amazonaws.com/instance-gpu-count, neuron.amazonaws.com/present=true or karpenter.azure.com/sku-gpu-manufacturer, and these nodes have none of those labels. Taints that Kubernetes or Karpenter set themselves, as on a cordoned node, and node.cilium.io/agent-not-ready, which a node has until Cilium runs on it, do not count. The kubelet of a node can read the Secrets of the Pods on it. To keep these Pods off, put a taint on $1 above. GPU workloads $2 then need a toleration for it; the agents installed by install.sh already tolerate every taint. install.sh sees only the nodes that exist now. A GPU pool that has no nodes at the moment needs the taint too, and a pool you add later needs it when you create it. Look at the taints the pool already has before you change them."
}
header="WARNING: AKS GPU nodes (label kubernetes.azure.com/accelerator) without a NoSchedule or NoExecute taint:"
nap_header="WARNING: AKS GPU nodes without a NoSchedule or NoExecute taint (label kubernetes.azure.com/accelerator, or karpenter.azure.com/sku-gpu-name on nodes of node auto-provisioning):"
node_pool_advice="For a NodePool of node auto-provisioning, add the taint in its spec.template.spec.taints; the nodes it creates from then on get it:
  kubectl edit nodepool <name>"
pool_advice="Microsoft documents this command for an existing pool, with sku=gpu:NoSchedule as an example:
  az aks nodepool update --resource-group <group> --cluster-name <cluster> --name <pool> --node-taints sku=gpu:NoSchedule"
pools="  pool gpu1: 3 node(s)
  pool gpu6: 1 node(s)
  node g8
  pool gpu7: 1 node(s)
  pool gpu9: 1 node(s)
  pool gpu10: 1 node(s)"

NODES=$aks_cluster install || fail "the installer stopped on a cluster with AKS GPU nodes without a taint"
warning="$header
$pools
$(warning_text "each pool" "in the pool") $pool_advice"
[[ $(plain) == *"$warning"$'\n'* ]] || fail "no warning, or another one, about the AKS GPU nodes without a taint"
[[ $(plain) != *"node auto-provisioning"* ]] || fail "the warning speaks of node auto-provisioning on a cluster without its GPU nodes"
[[ $(plain) == *"  pool gpu7: 1 node(s)"* ]] || fail "a cordoned AKS GPU node without a taint of its own is not listed"
# A node without a pool label gets the advice for a pool too.
NODES="a:kubernetes.io/os=linux g8:kubernetes.azure.com/accelerator=nvidia" install || fail "the installer stopped on a cluster with an AKS GPU node without a pool label"
warning="$header
  node g8
$(warning_text "each pool" "in the pool") $pool_advice"
[[ $(plain) == *"$warning"$'\n'* ]] || fail "no warning, or another one, about an AKS GPU node without a pool label"
NODES="a:kubernetes.io/os=linux g8:kubernetes.azure.com/accelerator=nvidia n1:$nap=gpunap" install ||
	fail "the installer stopped on a cluster with an AKS GPU node without a pool label and one of node auto-provisioning"
warning="$nap_header
  node g8
  NodePool gpunap: 1 node(s)
$(warning_text "each pool and NodePool" "in the pool or NodePool") $node_pool_advice
For a pool, $pool_advice"
[[ $(plain) == *"$warning"$'\n'* ]] || fail "no warning, or another one, about an AKS GPU node without a pool label next to a NodePool"

NODES=$nap_cluster install || fail "the installer stopped on a cluster with GPU nodes of node auto-provisioning without a taint"
warning="$nap_header
  NodePool both: 1 node(s)
  NodePool gpunap: 2 node(s)
  NodePool disrupted: 1 node(s)
$(warning_text "each NodePool" "in the NodePool") $node_pool_advice"
[[ $(plain) == *"$warning"$'\n'* ]] || fail "no warning, or another one, about the GPU nodes of node auto-provisioning without a taint"
[[ $(plain) != *"az aks nodepool update"* ]] || fail "advice for a pool on a cluster with only GPU nodes of node auto-provisioning"

NODES="$aks_cluster ${nap_cluster#a:kubernetes.io/os=linux }" install || fail "the installer stopped on a cluster with both kinds of AKS GPU nodes"
warning="$nap_header
$pools
  NodePool both: 1 node(s)
  NodePool gpunap: 2 node(s)
  NodePool disrupted: 1 node(s)
$(warning_text "each pool and NodePool" "in the pool or NodePool") $node_pool_advice
For a pool, $pool_advice"
[[ $(plain) == *"$warning"$'\n'* ]] || fail "no warning, or another one, about both kinds of AKS GPU nodes without a taint"

NODES="a:kubernetes.io/os=linux g3:$aks=gpu2,taints=sku:NoSchedule g4:$aks=gpu3,taints=y:NoExecute g6:$aks=gpu5,nvidia.com/gpu.present=true
	g11:$aks=gpu8,taints=node.kubernetes.io/unschedulable:NoSchedule_sku:NoSchedule g14:$aks=gpu11,taints=node.cilium.io/other:NoSchedule
	n3:$nap=tainted,taints=sku:NoSchedule n5:karpenter.azure.com/sku-gpu-count=0,kubernetes.azure.com/agentpool=,karpenter.sh/nodepool=cpu
	n6:$nap=present,nvidia.com/gpu.present=true n8:$nap_maker=maker n9:$nap_maker=maker,kubernetes.azure.com/accelerator=nvidia" install ||
	fail "install on a cluster with tainted AKS GPU nodes failed"
if grep -q 'AKS GPU nodes' "$tmp/out"; then fail "a warning about AKS GPU nodes that have a taint"; fi
# GPU nodes allowed, by the flag or by the installation: no warning.
NODES="$aks_cluster $nap_cluster" install --allow-gpu-nodes || fail "install with --allow-gpu-nodes on AKS GPU nodes failed"
if grep -q 'AKS GPU nodes' "$tmp/out"; then fail "a warning about AKS GPU nodes with --allow-gpu-nodes"; fi
ALLOWED=true NODES="$aks_cluster $nap_cluster" install || fail "a re-run after --allow-gpu-nodes on AKS GPU nodes failed"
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
grep -Fxq "==> GPU nodes stay allowed for the operator and the controller: KubeNeuron kubeneuron has spec.controller.allowGPUNodes: true" <(plain) ||
	fail "a re-run did not say that the installation keeps GPU nodes allowed"
# Another installation that allows GPU nodes does not carry over to the
# controller of the one a re-run updates: on a cluster where every node has a
# GPU, the re-run stops as a new installation does, and elsewhere it leaves
# allowGPUNodes unset. The operator, which the installations share, stays
# allowed on GPU nodes, and the re-run names the installations that allow them.
if ALLOWED=false LISTED=$'gpu-pool\t\ttrue\nkubeneuron\t\tfalse' NODES=$gpu_cluster install; then
	fail "a re-run went on where only another installation allows GPU nodes"
fi
grep -Fq "Every node of this cluster has a GPU, and the controller of kubeneuron does not run on GPU nodes: spec.controller.allowGPUNodes of another KubeNeuron does not apply to it. $advice" "$tmp/out" ||
	fail "a re-run where only another installation allows GPU nodes did not say that its setting does not apply"
if grep -Fq "is applied without its affinity" "$tmp/out"; then fail "a re-run that stops said it applies the operator"; fi
[[ ! -s $tmp/applied.yaml && ! -s $tmp/patches ]] || fail "a re-run changed objects where only another installation allows GPU nodes"
ALLOWED=false LISTED=$'gpu-pool\t\ttrue\nkubeneuron\t\tfalse\ntraining\tml\ttrue' NODES=$mixed_cluster install ||
	fail "a re-run on a cluster with a node without a GPU failed where another installation allows GPU nodes"
[[ -s $tmp/patches ]] || fail "the re-run did not update the installation"
if grep -q allowGPUNodes "$tmp/patches"; then fail "a re-run set allowGPUNodes because another installation allows GPU nodes"; fi
[[ $(operator) == null ]] || fail "a re-run gave the shared operator its affinity while another installation allows GPU nodes"
grep -Fxq "==> The operator, which the installations of this cluster share, is applied without its affinity and can run on GPU nodes: spec.controller.allowGPUNodes is true on KubeNeuron gpu-pool, training (namespace ml). The controller of kubeneuron is still kept off GPU nodes." <(plain) ||
	fail "a re-run did not name the installations that keep GPU nodes allowed for the operator"
if grep -q 'allowed for the operator and the controller' "$tmp/out"; then fail "a re-run said GPU nodes stay allowed for its controller because another installation allows them"; fi
# An installation whose name only starts with the name of the one the re-run
# updates is another one.
ALLOWED=false LISTED=$'kubeneuron-ml\t\ttrue\nkubeneuron\t\tfalse' NODES=$mixed_cluster install || fail "a re-run failed where an installation with a longer name allows GPU nodes"
if grep -q allowGPUNodes "$tmp/patches"; then fail "a re-run took allowGPUNodes from an installation with a longer name"; fi
# Where no installation allows GPU nodes, or the resource type is not there
# yet, the operator keeps its affinity.
ALLOWED=false LISTED=$'gpu-pool\t\tfalse\nkubeneuron\t\tfalse' NODES=$mixed_cluster install || fail "a re-run where no installation allows GPU nodes failed"
[[ $(operator) != null ]] || fail "a re-run removed the operator's affinity where no installation allows GPU nodes"
NO_CRD=1 NODES=$mixed_cluster install || fail "a first installation without the KubeNeuron resource type failed"
[[ $(operator) != null ]] || fail "a first installation applied the operator without its affinity"
# A read that fails stops the run before it changes anything, instead of
# moving the operator.
for read in CRD_RC LIST_RC; do
	if (export "$read=1"; ALLOWED=true NODES=$mixed_cluster install); then fail "a re-run went on although it could not read whether GPU nodes are allowed ($read)"; fi
	grep -Fq "so this run changed nothing" "$tmp/out" || fail "no explanation when the read of allowGPUNodes fails ($read)"
	[[ $read == CRD_RC ]] || grep -Fq "could not read the KubeNeuron resources of the cluster to see whether one allows GPU nodes, so this run changed nothing." "$tmp/out" ||
		fail "the stop does not name the KubeNeuron resources it could not read"
	[[ ! -s $tmp/applied.yaml && ! -s $tmp/patches ]] || fail "a re-run changed objects although it could not read whether GPU nodes are allowed ($read)"
done

# An operator that runs without an affinity, as another installation that
# allowed GPU nodes or an earlier version left it, gets its affinity where none
# allows them, and the re-run says so, as the operator can move. One with its
# affinity, or none yet, is not mentioned.
given="==> The operator, which the installations of this cluster share, is applied with its affinity: no KubeNeuron has spec.controller.allowGPUNodes: true."
ALLOWED=false LISTED=$'gpu-pool\t\tfalse\nkubeneuron\t\tfalse' OPERATOR_AFFINITY='' NODES=$mixed_cluster install ||
	fail "a re-run that gives the operator its affinity failed"
[[ $(operator) != null ]] || fail "a re-run did not give the operator its affinity where no installation allows GPU nodes"
grep -Fxq "$given" <(plain) || fail "a re-run did not say that the operator gets its affinity"
for operator in "" NO_OPERATOR; do
	(if [[ -n $operator ]]; then export "$operator=1"; fi; ALLOWED=false NODES=$mixed_cluster install) || fail "a re-run failed (${operator:-affinity})"
	if grep -Fq "is applied with its affinity:" "$tmp/out"; then fail "a re-run said the operator gets its affinity where it has it (${operator:-affinity})"; fi
done
ALLOWED=true OPERATOR_AFFINITY='' NODES=$gpu_cluster install || fail "a re-run after --allow-gpu-nodes failed"
if grep -Fq "is applied with its affinity:" "$tmp/out"; then fail "a re-run said the operator gets its affinity where its installation allows GPU nodes"; fi
# A read of the operator that fails stops the run, as one of allowGPUNodes does.
while IFS='|' read -r number expected; do
	if OPERATOR_READ_FAILS=$number ALLOWED=false NODES=$mixed_cluster install; then fail "a re-run went on although it could not read the operator (read $number)"; fi
	grep -Fq "$expected" "$tmp/out" || fail "no explanation when the read of the operator fails (read $number)"
	[[ ! -s $tmp/applied.yaml && ! -s $tmp/patches && ! -s $tmp/writes ]] || fail "a re-run changed objects although it could not read the operator (read $number)"
done <<'CASES'
1|Install stopped: could not read Deployment kube-neuron/kubeneuron-operator. This run changed nothing.
2|could not read the operator Deployment in namespace kube-neuron, so this run changed nothing
CASES

# The operator cannot be scheduled, as on a cluster whose nodes without a GPU have taints.
message="0/2 nodes are available: 1 node(s) didn't match Pod's node affinity/selector, 1 node(s) had untolerated taint {dedicated: system}."
if ROLLOUT_RC=1 SCHEDULING=$message NODES=$mixed_cluster install; then fail "the installer went on without the operator"; fi
grep -Fq "The operator Pod cannot be scheduled: $message By default the operator runs only on nodes without a GPU label (nvidia.com/gpu.present=true, nvidia.com/gpu=true, cloud.google.com/gke-accelerator, eks.amazonaws.com/instance-gpu-count, neuron.amazonaws.com/present=true or karpenter.azure.com/sku-gpu-manufacturer), and no such node accepts it, for example because of taints. Add a node without a GPU that accepts the Pod, or allow GPU nodes: run install.sh again with --allow-gpu-nodes" "$tmp/out" ||
	fail "no explanation of the operator that cannot be scheduled"
# A message of several lines with an escape sequence is one line of plain text.
if ROLLOUT_RC=1 SCHEDULING=$'0/2 nodes are available:\e[2J 1 node(s) didn\'t match Pod\'s node affinity/selector,\n  1 node(s) had untolerated taint {dedicated: system}.\n' NODES=$mixed_cluster install; then
	fail "the installer went on without the operator"
fi
grep -Fq "The operator Pod cannot be scheduled: 0/2 nodes are available:[2J 1 node(s) didn't match Pod's node affinity/selector, 1 node(s) had untolerated taint {dedicated: system}. By default the operator runs only" "$tmp/out" ||
	fail "the scheduler's message of several lines for the operator is not one line of plain text"
if grep -q $'\e\\[2J' "$tmp/out"; then fail "an escape sequence of the scheduler's message reached the terminal"; fi
if ROLLOUT_RC=1 NODES=$mixed_cluster install; then fail "the installer went on without the operator"; fi
grep -Fq "the operator did not become ready within 180s" "$tmp/out" || fail "no message for an operator that is not ready"
# Host tooling left unset is explained by its reason; an explicit --profile
# none keeps the plain line. Host tooling is not needed only where no node has
# a GPU: none with a GPU label, nvidia.com/gpu.present=true among them, or
# that advertises nvidia.com/gpu. A Neuron node, which the operator's affinity
# also excludes, is not a GPU node here.
no_gpu="==> NVIDIA host tooling: not needed, no node has a GPU label or advertises nvidia.com/gpu. This is not an error: KubeNeuron runs without GPU nodes."
for nodes in "a:kubernetes.io/os=linux" "a:nvidia.com/gpu.present=false b:kubernetes.io/os=linux" \
	"a:neuron.amazonaws.com/present=true b:kubernetes.io/os=linux"; do
	NODES=$nodes install || fail "install on a cluster without GPU nodes failed ($nodes)"
	grep -Fxq "$no_gpu" <(plain) || fail "no explanation of host tooling on a cluster without GPU nodes ($nodes)"
done
runtime="By default the agent reads the GPUs through the NVIDIA container runtime; see docs/quickstart.md#check-gpu-visibility"
# The layouts are for GPU nodes labelled nvidia.com/gpu.present=true. GPU
# nodes without it, whichever other label or resource shows them, leave host
# tooling unset, and the line says why. On GKE with the NVIDIA driver that
# GKE installs, where the agent does not see the GPUs through the runtime, it
# says what to do there instead of the runtime's sentence.
unlabelled="==> NVIDIA host tooling: not set, the installer selects it only for GPU nodes labelled nvidia.com/gpu.present=true, and the GPU nodes of this cluster do not have that label."
gke="On GKE with the NVIDIA driver that GKE installs, the agent does not see the GPUs through the container runtime. To see them, set host tooling and allow node-level actions; see docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset"
gke_cluster="a:cloud.google.com/gke-accelerator=nvidia-tesla-t4 b:kubernetes.io/os=linux"
NODES=$gke_cluster install || fail "install on a GKE cluster with a GPU node failed"
grep -Fxq "$unlabelled $gke" <(plain) || fail "no explanation of host tooling on a GKE cluster with a GPU node"
if grep -Fq -e "runs without GPU nodes" -e "$runtime" "$tmp/out"; then fail "the line on a GKE cluster with a GPU node says it has none, or names the runtime"; fi
for nodes in "a:eks.amazonaws.com/instance-gpu-count=1 b:kubernetes.io/os=linux" \
	"a:karpenter.azure.com/sku-gpu-manufacturer=nvidia b:kubernetes.io/os=linux" \
	"a:kubernetes.azure.com/accelerator=nvidia b:kubernetes.io/os=linux" \
	"a:karpenter.azure.com/sku-gpu-name=T4 b:kubernetes.io/os=linux" \
	"a:allocatable/nvidia.com/gpu=1 b:kubernetes.io/os=linux" \
	"a:allocatable/nvidia.com/gpu=0 b:kubernetes.io/os=linux" \
	"a:nvidia.com/gpu=true b:kubernetes.io/os=linux"; do
	NODES=$nodes install || fail "install on a cluster with GPU nodes without the label failed ($nodes)"
	grep -Fxq "$unlabelled $runtime" <(plain) || fail "no explanation of host tooling on a cluster with GPU nodes without the label ($nodes)"
done
# Where the installer cannot read the nodes, the GPU nodes with the label or
# their other signs, the line claims neither: it names the label it looks for
# and what the user can set.
unread="==> NVIDIA host tooling: not set. The installer could not read the cluster's nodes, so it did not look for GPU nodes with the label nvidia.com/gpu.present=true."
unread_set="If the cluster has NVIDIA GPU nodes and the agent does not see their GPUs, set host tooling for their node image and allow node-level actions: docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset"
for knob in SIGNS_RC TEMPLATE_RC; do
	export "$knob=1"
	NODES=$gke_cluster install || fail "install that cannot read the nodes failed ($knob)"
	unset "$knob"
	grep -Fxq "$unread $unread_set" <(plain) || fail "no line naming the label on nodes that could not be read ($knob)"
	if grep -Fq -e "runs without GPU nodes" -e "do not have that label" -e "host tooling profile:" "$tmp/out"; then
		fail "the line on nodes that could not be read claims what the nodes have ($knob)"
	fi
done
# GPU nodes that differ in architecture, OS image or driver label have mixed
# layouts; GPU nodes that do not have one layout, which the installer does not
# recognise: one node, two, or two that are not x86-64.
for nodes in "a:nvidia.com/gpu.present=true,os-image=Ubuntu_24.04_LTS b:nvidia.com/gpu.present=true c:kubernetes.io/os=linux" \
	"a:nvidia.com/gpu.present=true,kubernetes.io/arch=arm64 b:nvidia.com/gpu.present=true c:kubernetes.io/os=linux" \
	"a:nvidia.com/gpu.present=true,os-image=Ubuntu_24.04_LTS,nvidia.com/gpu.deploy.driver=true b:nvidia.com/gpu.present=true,os-image=Ubuntu_24.04_LTS c:kubernetes.io/os=linux"; do
	NODES=$nodes install || fail "install on a cluster with mixed GPU node layouts failed ($nodes)"
	grep -Fxq "==> NVIDIA host tooling: not set, the GPU nodes have mixed layouts. $runtime" <(plain) ||
		fail "no explanation of host tooling on a cluster with mixed GPU node layouts ($nodes)"
done
for nodes in "a:nvidia.com/gpu.present=true,os-image=Ubuntu_24.04_LTS c:kubernetes.io/os=linux" \
	"a:nvidia.com/gpu.present=true,os-image=Ubuntu_24.04_LTS b:nvidia.com/gpu.present=true,os-image=Ubuntu_24.04_LTS c:kubernetes.io/os=linux" \
	"a:nvidia.com/gpu.present=true,kubernetes.io/arch=arm64 b:nvidia.com/gpu.present=true,kubernetes.io/arch=arm64 c:kubernetes.io/os=linux"; do
	NODES=$nodes install || fail "install on a cluster with one unrecognised GPU node layout failed ($nodes)"
	grep -Fxq "==> NVIDIA host tooling: not set, the GPU nodes have a layout the installer does not recognise. $runtime" <(plain) ||
		fail "no explanation of host tooling on a cluster with one unrecognised GPU node layout ($nodes)"
done
grep -Fxq "## Check GPU visibility" docs/quickstart.md || fail "docs/quickstart.md has no section Check GPU visibility"
NODES="a:kubernetes.io/os=linux" install --profile none || fail "install with --profile none failed"
grep -Fxq "==> NVIDIA host tooling profile: none (see docs/quickstart.md)" <(plain) || fail "--profile none changed its line"
# A new bare-metal-alpha installation turns node-level actions on, and with
# them the agent reads NVIDIA GPUs only through host tooling. Where it leaves
# host tooling unset on a cluster with GPU nodes, or with --profile none, the
# installer says what the GPUVisibility condition says, in the same words. A
# recognised layout and a cluster without GPU nodes keep their lines.
hint=$(sed -n 's/^.*return "\(Node-level actions are on (spec\.safety\.nodeLevelActions)\. .*\)"$/\1/p' internal/inventory/summary.go)
[[ -n $hint ]] || fail "internal/inventory/summary.go has no text for HostToolingNotConfigured"
mixed_layouts="a:nvidia.com/gpu.present=true,os-image=Ubuntu_24.04_LTS b:nvidia.com/gpu.present=true c:kubernetes.io/os=linux"
NODES=$mixed_layouts install --policy-pack bare-metal-alpha || fail "bare-metal-alpha install on a cluster with mixed GPU node layouts failed"
grep -Fxq "==> NVIDIA host tooling: not set, the GPU nodes have mixed layouts. $hint" <(plain) ||
	fail "no host tooling hint for node-level actions on a cluster with mixed GPU node layouts"
NODES="a:nvidia.com/gpu.present=true,os-image=Ubuntu_24.04_LTS c:kubernetes.io/os=linux" install --policy-pack bare-metal-alpha ||
	fail "bare-metal-alpha install on a cluster with one unrecognised GPU node layout failed"
grep -Fxq "==> NVIDIA host tooling: not set, the GPU nodes have a layout the installer does not recognise. $hint" <(plain) ||
	fail "no host tooling hint for node-level actions on a cluster with one unrecognised GPU node layout"
if grep -Fq "reads the GPUs through the NVIDIA container runtime" "$tmp/out"; then fail "bare-metal-alpha says that the runtime gives the agent the GPUs"; fi
if grep -Fq generated-secret "$tmp/out"; then fail "the installer printed a generated token or password"; fi
NODES=$gke_cluster install --policy-pack bare-metal-alpha || fail "bare-metal-alpha install on a GKE cluster with a GPU node failed"
grep -Fxq "$unlabelled $hint" <(plain) || fail "no host tooling hint for node-level actions on a GKE cluster with a GPU node"
SIGNS_RC=1 NODES=$gke_cluster install --policy-pack bare-metal-alpha || fail "bare-metal-alpha install that cannot read the nodes failed"
grep -Fxq "$unread $hint" <(plain) || fail "no host tooling hint for node-level actions on nodes that could not be read"
NODES="a:kubernetes.io/os=linux" install --policy-pack bare-metal-alpha --profile none || fail "bare-metal-alpha install with --profile none failed"
grep -Fxq "==> NVIDIA host tooling profile: none. $hint" <(plain) || fail "no host tooling hint for node-level actions with --profile none"
if grep -Fq generated-secret "$tmp/out"; then fail "the installer printed a generated token or password"; fi
NODES="a:kubernetes.io/os=linux" install --policy-pack bare-metal-alpha || fail "bare-metal-alpha install on a cluster without GPU nodes failed"
grep -Fxq "$no_gpu" <(plain) || fail "bare-metal-alpha changed the line of a cluster without GPU nodes"
NODES="a:nvidia.com/gpu.present=true c:kubernetes.io/os=linux" install --policy-pack bare-metal-alpha || fail "bare-metal-alpha install on Amazon Linux 2023 GPU nodes failed"
grep -Fxq "==> NVIDIA host tooling profile: host-al2023 (see docs/quickstart.md)" <(plain) || fail "bare-metal-alpha changed the line of a recognised layout"
# A re-run changes neither host tooling nor node-level actions: unless no node
# has a GPU, its line is about the host tooling of the existing installation,
# whatever the layout and --profile. Not set, with node-level actions on in
# the installation and in the operator, it is said in the words of the
# GPUVisibility condition; with them off, with the runtime's sentence, or on
# GKE with the one for GKE. Set, the line says so; if the installation cannot
# be read, it claims neither and names the condition.
rerun() { # $1 = node-level actions|host tooling of the installation, $2 = operator arguments, $3 = nodes, then flags
	local spec=$1 args=$2 nodes=$3
	shift 3
	ALLOWED=true EXISTING_SPEC=$spec OPERATOR_ARGS=$args NODES=$nodes install "$@"
}
existing="==> NVIDIA host tooling of the existing installation, which a re-run does not change:"
al2023_layout="a:nvidia.com/gpu.present=true c:kubernetes.io/os=linux"
for run in "$mixed_layouts|--policy-pack bare-metal-alpha" "$al2023_layout|--policy-pack bare-metal-alpha" "$mixed_layouts|--profile host-al2023"; do
	read -ra flags <<<"${run#*|}"
	rerun 'true|' --allow-node-level-actions=true "${run%%|*}" "${flags[@]}" || fail "a re-run with node-level actions on failed (${run#*|})"
	grep -Fxq "$existing not set. $hint" <(plain) ||
		fail "no host tooling hint on a re-run with node-level actions on and host tooling not set (${run%%|*}, ${run#*|})"
	if grep -Fq "$runtime" "$tmp/out"; then fail "a re-run with node-level actions on says that the runtime gives the agent the GPUs"; fi
	if grep -Eq 'hostTooling|safety' "$tmp/patches"; then fail "a re-run changed host tooling or node-level actions: $(cat "$tmp/patches")"; fi
done
rerun 'false|' --allow-node-level-actions=true "$mixed_layouts" || fail "a re-run with node-level actions off failed"
grep -Fxq "$existing not set. $runtime" <(plain) || fail "no runtime line on a re-run with node-level actions off"
rerun 'true|' "" "$mixed_layouts" --policy-pack bare-metal-alpha || fail "a re-run without the operator's permission failed"
grep -Fxq "$existing not set. $runtime" <(plain) || fail "no runtime line on a re-run whose operator does not permit node-level actions"
# An operator manifest that permits node-level actions counts too.
awk '{ print } /^            - --leader-elect=true$/ { print "            - --allow-node-level-actions=true" }' \
	config/default/operator_deployment.yaml >"$tmp/permitting.yaml"
grep -Fq -- --allow-node-level-actions=true "$tmp/permitting.yaml" || fail "config/default/operator_deployment.yaml has no --leader-elect=true"
rerun 'true|' "" "$mixed_layouts" --manifest "$tmp/permitting.yaml" || fail "a re-run with a manifest that permits node-level actions failed"
grep -Fxq "$existing not set. $hint" <(plain) || fail "no host tooling hint on a re-run whose operator manifest permits node-level actions"
rerun 'true|{"binDir":"/usr/bin","libDirs":["/usr/lib64"]}' --allow-node-level-actions=true "$mixed_layouts" || fail "a re-run with host tooling failed"
grep -Fxq "$existing set in spec.agent.hostTooling (see docs/quickstart.md#check-gpu-visibility)" <(plain) || fail "no line for the host tooling of a re-run"
EXISTING_SPEC_RC=1 rerun 'true|' --allow-node-level-actions=true "$mixed_layouts" || fail "a re-run that cannot read the installation failed"
grep -Fxq "$existing it could not be read. See the GPUVisibility condition of the installation: docs/quickstart.md#check-gpu-visibility" <(plain) ||
	fail "no line for a re-run that cannot read the installation"
if grep -Fq -e "Node-level actions are on" -e "$runtime" "$tmp/out"; then fail "a re-run that cannot read the installation says how the agent reads the GPUs"; fi
rerun 'true|' --allow-node-level-actions=true "a:kubernetes.io/os=linux" || fail "a re-run on a cluster without GPU nodes failed"
grep -Fxq "$no_gpu" <(plain) || fail "a re-run changed the line of a cluster without GPU nodes"
rerun 'true|' --allow-node-level-actions=true "$gke_cluster" || fail "a re-run on a GKE cluster with a GPU node failed"
grep -Fxq "$existing not set. $hint" <(plain) || fail "no host tooling hint on a re-run on a GKE cluster with a GPU node"
rerun 'false|' --allow-node-level-actions=true "$gke_cluster" || fail "a re-run with node-level actions off on a GKE cluster with a GPU node failed"
grep -Fxq "$existing not set. $gke" <(plain) || fail "no line for GKE on a re-run with node-level actions off on a GKE cluster with a GPU node"
rerun 'false|' --allow-node-level-actions=true "a:allocatable/nvidia.com/gpu=1 b:kubernetes.io/os=linux" ||
	fail "a re-run with node-level actions off on a cluster with a GPU node without the label failed"
grep -Fxq "$existing not set. $runtime" <(plain) || fail "no runtime line on a re-run on a cluster with a GPU node without the label"

# The cloud pack's note names the page that sets up the cloud of the nodes.
for cloud in "aws:EKS, follow docs/cloud-aws.md, section Give the controller an AWS role" \
	"azure:AKS, follow docs/cloud-azure.md, section Setup" "gce:GKE, follow docs/cloud-gcp.md, section Setup"; do
	PROVIDER_IDS="${cloud%%:*}:///one ${cloud%%:*}:///two" NODES="a:kubernetes.io/os=linux" install || fail "install on ${cloud%%:*} failed"
	grep -Fxq "==> To configure it on ${cloud#*:}." <(plain) || fail "no setup page for ${cloud%%:*}"
done
# Nodes that name more than one, or that cannot be read, get all three pages.
pages="==> To configure a provider, see docs/cloud-aws.md, docs/cloud-azure.md or docs/cloud-gcp.md."
none="==> No node of this cluster names AWS, Azure or Google Cloud in its provider ID; KubeNeuron has a cloud provider only for these three."
unset_note="==> This installation has no cloud provider set: KubeNeuron detects faults and opens incidents, and an incident whose recovery replaces or restarts the node waits with the reason \`provider-not-configured\`."
PROVIDER_IDS="aws:///one azure:///two" NODES="a:kubernetes.io/os=linux" install || fail "install with two clouds failed"
grep -Fxq "$pages" <(plain) || fail "no list of setup pages for nodes of two clouds"
if grep -Fq -e "$none" -e "$unset_note" <(plain); then fail "nodes of two clouds get the note for no cloud"; fi
PROVIDER_IDS_RC=1 PROVIDER_IDS="aws:///one" NODES="a:kubernetes.io/os=linux" install || fail "install that cannot read the provider IDs failed"
grep -Fxq "$pages" <(plain) || fail "no list of setup pages for nodes that cannot be read"
if grep -Fq -e "$none" -e "$unset_note" <(plain); then fail "nodes that cannot be read get the note for no cloud"; fi
# Nodes that name none of the three: the note says so and, only where the
# installation has no provider set, or it cannot be read, what KubeNeuron does
# without one.
for ids in "" "kind://docker/x/y" "/no-scheme"; do
	PROVIDER_IDS=$ids NODES="a:kubernetes.io/os=linux" install || fail "install with provider IDs '$ids' failed"
	diff <(grep -F -e "$none" -e "$unset_note" -e "$pages" <(plain)) <(printf '%s\n' "$none" "$unset_note") >/dev/null ||
		fail "no note for no cloud with provider IDs '$ids'"
done
for knob in CLOUD_PROVIDER=aws CLOUD_PROVIDER_RC=1; do
	declare -x "${knob?}"
	PROVIDER_IDS="kind://docker/x/y" NODES="a:kubernetes.io/os=linux" install || fail "install with $knob failed"
	unset "${knob%%=*}"
	diff <(grep -F -e "$none" -e "$unset_note" -e "$pages" <(plain)) <(printf '%s\n' "$none") >/dev/null ||
		fail "the note for no cloud says no provider is set ($knob)"
done
# Every page and section the installer names exists.
grep -o 'docs/cloud-[a-z]*\.md, section [A-Z][A-Za-z ]*[a-z]' deploy/install.sh | sort -u | while IFS= read -r ref; do
	grep -Fxq "## ${ref#*, section }" "${ref%%, section *}" || fail "${ref%%, section *} has no section ${ref#*, section }"
done

grep -Fxq "  Panel / API   http://127.0.0.1:8080 once the port-forward under Next steps is running" <(plain) ||
	fail "the panel's address does not say it needs the port-forward"
grep -Fxq "Next steps" <(plain) || fail "the summary has no Next steps"
# A new installation's token Secret and http, as the kind run pins them.
MODE=DryRun NODES="a:kubernetes.io/os=linux" install || fail "install in DryRun failed"
default_lines="  API token     stored in Secret kubeneuron-operator-api-token; the status command below loads it.
  Back in the first terminal, load the API token from the Kubernetes Secret and check the controller's status.
  KUBENEURONCTL_TOKEN=\$(kubectl -n kube-neuron get secret kubeneuron-operator-api-token -o jsonpath='{.data.token}' | base64 -d) && export KUBENEURONCTL_TOKEN && kubeneuronctl --server http://127.0.0.1:8080 status
  kubeneuronctl --server http://127.0.0.1:8080 remediate <node> --class xid-app"
while IFS= read -r line; do
	grep -Fxq -- "$line" <(plain) || fail "a new installation does not print: $line"
done <<<"$default_lines"
# The mode is the one the installation has, and only DryRun gets the command
# that opens an incident.
grep -Fxq "  Mode          DryRun — detection, workflows, approvals, audit; no node action is performed." <(plain) ||
	fail "an installation in DryRun does not say its mode"
MODE=Paused NODES="a:kubernetes.io/os=linux" install || fail "install in Paused failed"
grep -Fxq "  Mode          Paused (kept from the existing installation)" <(plain) || fail "an installation in Paused does not say its mode"
! grep -Fq -e DryRun -e ' remediate ' <(plain) || fail "an installation in Paused names DryRun or prints the command that opens an incident"
# An installation whose spec names another token Secret and key, and a
# public server Secret: the commands name those, and https with its CA.
API_SPEC='ops-token|api.key|ops-tls' MODE=DryRun NODES="a:kubernetes.io/os=linux" install || fail "install with another token Secret failed"
custom_lines="  Panel / API   https://127.0.0.1:8080 once the port-forward under Next steps is running
  API token     stored in Secret ops-token, key api.key; the status command below loads it.
  kubectl -n kube-neuron get secret ops-tls -o jsonpath='{.data.ca\.crt}' | base64 -d > kubeneuron-ca.crt
  KUBENEURONCTL_TOKEN=\$(kubectl -n kube-neuron get secret ops-token -o jsonpath='{.data.api\.key}' | base64 -d) && export KUBENEURONCTL_TOKEN && kubeneuronctl --server https://127.0.0.1:8080 --ca-file kubeneuron-ca.crt status
  kubeneuronctl --server https://127.0.0.1:8080 --ca-file kubeneuron-ca.crt remediate <node> --class xid-app"
while IFS= read -r line; do
	grep -Fxq -- "$line" <(plain) || fail "an installation with another token Secret does not print: $line"
done <<<"$custom_lines"
grep -Fq 'If the Secret has no ca.crt, the file is empty' <(plain) || fail "an installation with https does not say what to do without ca.crt"
! grep -Fq -e 'kubeneuron-operator-api-token' -e 'http://' <(plain) || fail "an installation with another token Secret names the default one or http"
grep -Fq generated-secret- <(plain) && fail "the summary carries a generated secret"
echo "install on GPU nodes: OK"
