#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
cd "$(dirname "$0")/../.."
export CLUSTER_NAME=${KIND_CLUSTER_NAME:-replacement-test}
work=$(mktemp -d)
export KUBECONFIG=${KIND_KUBECONFIG:-$work/config}
export EVIDENCE_DIR=${KIND_ARTIFACTS_DIR:-$work/evidence}
image_tag=${REPLACEMENT_IMAGE_TAG:-$CLUSTER_NAME}
# BUILD_IMAGES=0 takes this tree's images built before, as CI builds them once
# per run: OPERATOR_IMAGE and AGENT_IMAGE from build/Dockerfile, and
# REHEARSAL_CONTROLLER_IMAGE from the rehearsal-controller target of
# test/replacement/Dockerfile. The scenario's settings and the synthetic
# nvidia-smi go on top of them, as on the images it builds by default.
operator_from='' agent_from='' controller_from=''
case ${BUILD_IMAGES:-1} in
  1) ;;
  0) operator_from=${OPERATOR_IMAGE:?BUILD_IMAGES=0 needs OPERATOR_IMAGE}
    agent_from=${AGENT_IMAGE:?BUILD_IMAGES=0 needs AGENT_IMAGE}
    controller_from=${REHEARSAL_CONTROLLER_IMAGE:?BUILD_IMAGES=0 needs REHEARSAL_CONTROLLER_IMAGE}
    for image in "$operator_from" "$agent_from" "$controller_from"; do
      docker image inspect "$image" >/dev/null 2>&1 || { echo "BUILD_IMAGES=0 but local image is absent: $image" >&2; exit 2; }
    done ;;
  *) echo "BUILD_IMAGES must be 0 or 1" >&2; exit 2 ;;
esac
export AGENT_IMAGE="kubeneuron-agent:$image_tag" OPERATOR_IMAGE="kubeneuron-operator:$image_tag"
control="kubeneuron-controller:$image_tag"
base="kubeneuron-agent-base:$image_tag"
d=test/replacement
# shellcheck source=test/replacement/provider.sh
source "$d/provider.sh"
mkdir -p "$EVIDENCE_DIR"
# The rehearsal waits on wall-clock deadlines; a Mac that sleeps during the
# run fails it. Keep the Mac awake, for example with caffeinate on mains power.
if [[ $(uname) == Darwin ]] && ! pgrep -x caffeinate >/dev/null; then
  echo "warning: caffeinate is not running; if this Mac sleeps, the rehearsal fails" >&2
fi
clusters=$(kind get clusters)
if grep -Fxq "$CLUSTER_NAME" <<<"$clusters"; then echo "Cluster already exists: $CLUSTER_NAME" >&2; exit 1; fi
created=0
pf=
cleanup() {
  local status=$?
  # A failed rehearsal keeps the controller's pods, its log and the
  # incidents with their audit trail, read through the API while the
  # port-forward still runs, with its evidence.
  if [[ $status != 0 && $created == 1 ]]; then
    local kc=(kubectl --context "kind-$CLUSTER_NAME" -n rehearsal)
    "${kc[@]}" get pods -o wide >"$EVIDENCE_DIR/pods.txt" 2>&1 || true
    "${kc[@]}" logs deploy/rehearsal-controller --tail=-1 >"$EVIDENCE_DIR/controller.log" 2>&1 || true
    if [[ -n ${API_URL:-} ]]; then
      local ids incident
      ids=$(curl -fsS --max-time 5 -H "@$API_HEADER" "$API_URL/incidents" | tee "$EVIDENCE_DIR/incidents.json" | jq -r '.[].id') || true
      for incident in $ids; do
        curl -fsS --max-time 5 -H "@$API_HEADER" "$API_URL/incidents/$incident" >"$EVIDENCE_DIR/incident-$incident.json" 2>&1 || true
      done
    fi
  fi
  if [[ -n $pf ]]; then kill "$pf" 2>/dev/null || true; fi
  if [[ $created == 1 && ${KEEP_CLUSTER:-0} != 1 ]]; then kind delete cluster --name "$CLUSTER_NAME"; fi
  rm -f "$work/header" "$work/webhook-header"
}
trap cleanup EXIT
if [[ -n $agent_from ]]; then
  docker tag "$agent_from" "$base"
  docker tag "$operator_from" "$OPERATOR_IMAGE"
else
  docker build -f build/Dockerfile --target agent -t "$base" .
  docker build -f build/Dockerfile --target operator -t "$OPERATOR_IMAGE" .
fi
snapshot=
reuse=0
lose=
aws_leave=${REHEARSAL_AWS_LEAVE:-}
# On AKS the simulated pool answers in the order of the live AKS runs, except
# in the restart cases, which lose an answer at a fixed point instead.
aks_gate=
aks_grow=${REHEARSAL_AKS_GROW:-}
aks_delete=${REHEARSAL_AKS_DELETE:-}
deadline=
if [[ ${REPLACEMENT_PROVIDER:-aws} == aks && -z ${RESTART_SCENARIO:-} ]]; then aks_gate=/var/lib/kube-neuron/aks; fi
case ${TAG_SCENARIO:-} in
  "") ;;
  successor-tag-left | successor-tag-removed | replacing-tag-left) [[ -n $aks_gate ]] || exit 2
    deadline=1m; aks_grow=${aks_grow:-10s}; aks_delete=${aks_delete:-20s}
    go build -trimpath -o "$work/kubeneuronctl" ./cmd/kubeneuronctl
    export KUBENEURONCTL="$work/kubeneuronctl" ;;
  *) echo "Unknown tag scenario" >&2; exit 2 ;;
esac
# The GKE simulator refuses every new node for GPU quota.
gke_refuse=
# The GKE pool is under the cluster autoscaler, which adds these instances.
gke_autoscaler=
case ${CAPACITY_SCENARIO:-} in
  "") ;;
  quota-refused) [[ ${REPLACEMENT_PROVIDER:-aws} == gke && -z ${RESTART_SCENARIO:-} ]] || exit 2
    gke_refuse=quota
    go build -trimpath -o "$work/kubeneuronctl" ./cmd/kubeneuronctl
    export KUBENEURONCTL="$work/kubeneuronctl" ;;
  *) echo "Unknown capacity scenario" >&2; exit 2 ;;
esac
export AKS_ORDER=0
if [[ -n $aks_gate ]]; then AKS_ORDER=1; fi
case ${RESTART_SCENARIO:-} in
  "") ;;
  terminating) [[ ${REPLACEMENT_PROVIDER:-aws} == aws ]] || exit 2
    snapshot=/var/lib/kube-neuron/delete-snapshot.json; lose=terminate; aws_leave=${aws_leave:-2m} ;;
  resolved) snapshot=/var/lib/kube-neuron/delete-snapshot.json ;;
  lost-grow) [[ ${REPLACEMENT_PROVIDER:-aws} == aks ]] || exit 2
    snapshot=/var/lib/kube-neuron/delete-snapshot.json; lose=grow ;;
  lost-resize) [[ ${REPLACEMENT_PROVIDER:-aws} == gke ]] || exit 2
    snapshot=/var/lib/kube-neuron/delete-snapshot.json; lose=resize ;;
  lost-delete) [[ ${REPLACEMENT_PROVIDER:-aws} == gke ]] || exit 2
    snapshot=/var/lib/kube-neuron/delete-snapshot.json; lose=delete
    gke_autoscaler="$CLUSTER_NAME-successor,$CLUSTER_NAME-final" ;;
  identity-changed) [[ ${REPLACEMENT_PROVIDER:-aws} == aks ]] || exit 2
    snapshot=/var/lib/kube-neuron/delete-snapshot.json; reuse=1 ;;
  add-first-delete) [[ ${REPLACEMENT_PROVIDER:-aws} == aks ]] || exit 2
    snapshot=/var/lib/kube-neuron/delete-snapshot.json; lose=add-first-delete ;;
  *) echo "Unknown restart scenario" >&2; exit 2 ;;
esac
docker build ${controller_from:+--build-arg REHEARSAL_CONTROLLER_IMAGE="$controller_from"} --build-arg REHEARSAL_DELETE_SNAPSHOT="$snapshot" --build-arg REHEARSAL_REUSE_MACHINE="$reuse" --build-arg REHEARSAL_LOSE="$lose" --build-arg REHEARSAL_AWS_LEAVE="$aws_leave" --build-arg REHEARSAL_AWS_LAUNCH="${REHEARSAL_AWS_LAUNCH:-}" --build-arg REHEARSAL_FIRST_NODE="$CLUSTER_NAME-worker" \
  --build-arg REHEARSAL_AKS_GATE="$aks_gate" --build-arg REHEARSAL_AKS_GROW="$aks_grow" --build-arg REHEARSAL_AKS_DELETE="$aks_delete" \
  --build-arg REHEARSAL_REMOVE_FIRST_DEADLINE="$deadline" --build-arg REHEARSAL_GKE_REFUSE="$gke_refuse" --build-arg REHEARSAL_GKE_AUTOSCALER="$gke_autoscaler" -f "$d/Dockerfile" -t "$control" .
arch=$(docker image inspect "$base" --format '{{.Architecture}}')
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o "$work/nvidia-smi" "./$d/smi"
docker build --build-arg AGENT_IMAGE="$base" -f "$d/smi/Dockerfile" -t "$AGENT_IMAGE" "$work"
sed -e "s|POOL_LABEL|$POOL_LABEL|g" -e "s|INITIAL_ID|$INITIAL_ID|g" "$d/kind.yaml" >"$work/kind.yaml"
created=1
kind create cluster --name "$CLUSTER_NAME" --config "$work/kind.yaml" --kubeconfig "$KUBECONFIG" --image kindest/node:v1.33.12@sha256:3f5c8443c620245e4d355cfe09e96a91ead32ceaa569d3f1ca9edf0cb2fe2ff4
kind load docker-image --name "$CLUSTER_NAME" "$OPERATOR_IMAGE" "$control" "$AGENT_IMAGE"
"$d/install-operator.sh"
k=(kubectl --context "kind-$CLUSTER_NAME")
for secret in rehearsal-operator-api-token rehearsal-webhook-token; do
  openssl rand -hex 32 | tr -d '\n' | "${k[@]}" -n rehearsal create secret generic "$secret" --from-file=token=/dev/stdin
done
worker="$CLUSTER_NAME-worker"
if [[ -n ${ZONE_SCENARIO:-} ]]; then
  "${k[@]}" label node "$worker" topology.kubernetes.io/zone=us-east-1a
fi
"${k[@]}" cordon "$worker"
"${k[@]}" taint node "$CLUSTER_NAME-control-plane" node-role.kubernetes.io/control-plane:NoSchedule-
# With one remediation at a time, the next incident starts only once the one
# before it freed its slot.
sed "s|POOL_LABEL|$POOL_LABEL|g" "$d/installation.json" | jq --argjson cloud "$CLOUD_CONFIG" --arg agent "$AGENT_IMAGE" --arg controller "$control" --arg outside "${REMOVED_OUTSIDE:-}" '
  .spec.cloud=$cloud | .spec.agent.image=$agent | .spec.controller.image=$controller |
  if $outside != "" then .spec.safety.maxConcurrentRemediations=1 else . end' | "${k[@]}" apply -f -
"${k[@]}" kustomize config/cloud-policies | sed -e 's/kubeneuron-cloud-/rehearsal-cloud-/g' -e 's/kubeNeuronRef: kubeneuron$/kubeNeuronRef: rehearsal/' | "${k[@]}" apply -f -
"${k[@]}" -n rehearsal wait --for=create deploy/rehearsal-controller --timeout=2m
"${k[@]}" -n rehearsal rollout status deploy/rehearsal-controller --timeout=3m
"${k[@]}" uncordon "$worker"
"${k[@]}" patch node "$worker" --subresource=status --type=merge -p '{"status":{"capacity":{"nvidia.com/gpu":"1"},"allocatable":{"nvidia.com/gpu":"1"}}}'
"$d/check-profile.sh"
umask 077
export API_HEADER="$work/header"
{ printf 'Authorization: Bearer '; "${k[@]}" -n rehearsal get secret rehearsal-operator-api-token -o jsonpath='{.data.token}' | openssl base64 -d -A; printf '\n'; } >"$API_HEADER"
export WEBHOOK_HEADER="$work/webhook-header"
{ printf 'Authorization: Bearer '; "${k[@]}" -n rehearsal get secret rehearsal-webhook-token -o jsonpath='{.data.token}' | openssl base64 -d -A; printf '\n'; } >"$WEBHOOK_HEADER"
# The loop below can read the file before the port-forward has opened it.
: >"$work/forward"
"${k[@]}" -n rehearsal port-forward svc/rehearsal-controller :8080 >"$work/forward" 2>&1 &
pf=$!
for ((i=0;i<50;i++)); do
  port=$(sed -n 's/.*127\.0\.0\.1:\([0-9]*\) -> 8080.*/\1/p' "$work/forward" | head -1)
  [[ -z $port ]] || break
  sleep 1
done
export API_URL="http://127.0.0.1:${port:?port-forward failed}/api/v1"
"$d/run-scenarios.sh"
