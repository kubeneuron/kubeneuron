#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
fixture=$(mktemp)
trap 'rm -f "$fixture"' EXIT
cat >"$fixture" <<'EOF'
kubectl -n wrong-namespace scale deploy/kubeneuron-operator --replicas=0
kubectl -n kube-neuron wait --for=delete pod \
  -l app.kubernetes.io/name=kubeneuron-operator
kubectl rollout status deployment/unknown
kubectl get pods --selector="app.kubernetes.io/component=absent"
kubectl -n research get secret kubeneuron-operator-api-token
EOF
if output=$(python3 hack/verify-kubectl-docs.py "$fixture" 2>&1); then
    echo "expected invalid kubectl examples to fail" >&2
    exit 1
fi
for location in '1: namespace' '3: unknown pod selector' '4: unknown Deployment' '5: unknown pod selector' '6: namespace'; do
    if ! grep -F "$fixture:$location" <<<"$output" >/dev/null; then
        printf 'Missing diagnostic %s:%s\n%s\n' "$fixture" "$location" "$output" >&2
        exit 1
    fi
done
cat >"$fixture" <<'EOF'
kubectl -n kube-system rollout status deployment/coredns
kubeneuronctl --token "$(kubectl create token sre-bot -n ops)" status
kubectl create serviceaccount sre-approver -n ops
KUBENEURONCTL_TOKEN=$(kubectl -n ops create token sre-approver) || exit 1
kubectl -n research create rolebinding kubeneuron-operator-namespace \
  --clusterrole=kubeneuron-operator-namespace --serviceaccount=kube-neuron:kubeneuron-operator
kubectl -n default delete role,rolebinding kubeneuron-operator-node-events --ignore-not-found
kubectl -n kube-system delete role,rolebinding kubeneuron-operator-autoscaler-status --ignore-not-found
kubectl -n <operator-namespace> delete lease kubeneuron-operator.kubeneuron.io
EOF
python3 -I -S hack/verify-kubectl-docs.py "$fixture"
