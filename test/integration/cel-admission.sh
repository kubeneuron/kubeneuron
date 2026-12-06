#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

# shellcheck disable=SC2016 # Single-quoted jq programs expand jq, not shell, variables.
set -euo pipefail

# Exercises the KubeNeuron CRD CEL rules against a real Kubernetes API server.
# The caller must install config/crd first, provide KUBECONFIG, and explicitly
# acknowledge that the script creates and deletes a cluster-scoped fixture.
# This test intentionally does not install or exercise the KubeNeuron operator.

KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
JQ_BIN=${JQ_BIN:-jq}
FIXTURE_NAME=${CEL_FIXTURE_NAME:-cel-integration}

passed=0
fixture_created=0

log() {
	printf 'CEL: %s\n' "$*"
}

fail() {
	printf 'CEL FAIL: %s\n' "$*" >&2
	exit 1
}

pass() {
	passed=$((passed + 1))
	printf 'CEL PASS [%02d] %s\n' "$passed" "$1"
}

cleanup() {
	if ((fixture_created)); then
		"$KUBECTL_BIN" delete kubeneuron "$FIXTURE_NAME" \
			--ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1 || true
	fi
}
trap cleanup EXIT

for command in "$KUBECTL_BIN" "$JQ_BIN"; do
	command -v "$command" >/dev/null 2>&1 || fail "required command not found: $command"
done
[[ -n ${KUBECONFIG:-} ]] || fail "KUBECONFIG must point at the integration cluster"
[[ ${CEL_ALLOW_CLUSTER_MUTATION:-0} == 1 ]] || \
	fail "set CEL_ALLOW_CLUSTER_MUTATION=1 for the dedicated integration cluster"

server_json=$("$KUBECTL_BIN" version -o json)
server_version=$("$JQ_BIN" -r '.serverVersion.gitVersion' <<<"$server_json")
server_minor=$("$JQ_BIN" -r '.serverVersion.minor | sub("[^0-9].*$"; "") | tonumber' <<<"$server_json")
((server_minor >= 29)) || fail "Kubernetes 1.29 or newer is required; server is $server_version"

"$KUBECTL_BIN" get crd/kubeneurons.kubeneuron.io >/dev/null 2>&1 || \
	fail "KubeNeuron CRDs are not installed"
if "$KUBECTL_BIN" get kubeneuron "$FIXTURE_NAME" >/dev/null 2>&1; then
	fail "refusing to replace existing KubeNeuron fixture $FIXTURE_NAME"
fi

BASE=$("$JQ_BIN" -cn --arg name "$FIXTURE_NAME" '{
  apiVersion: "kubeneuron.io/v1alpha1",
  kind: "KubeNeuron",
  metadata: {name: $name},
  spec: {
    namespace: "cel-target",
    controller: {image: "example.invalid/controller:test"},
    agent: {image: "example.invalid/agent:test"},
    safety: {executionMode: "DryRun"},
    workflowStore: {type: "SQLite", sqlite: {}},
	    notifications: {operatorAPIToken: {name: "cel-api-token"}, webhookToken: {name: "cel-webhook-token"}},
	    observability: {
	      victoriaMetrics: {mode: "External", endpoint: "http://vm.invalid"},
	      alertmanager: {mode: "External", endpoint: "http://am.invalid"}
	    },
	    tls: {
	      serverSecretRef: {name: "controller-tls"},
	      clientCASecretRef: {name: "agent-client-ca"},
	      clientSecretRef: {name: "agent-tls"},
	      serverCASecretRef: {name: "controller-server-ca"}
	    }
	  }
	}')

check_root() {
	local label=$1
	local expected=$2
	local filter=$3
	local unwanted=${4:-}
	local document output rc
	document=$("$JQ_BIN" -c "$filter" <<<"$BASE")
	set +e
	output=$(printf '%s\n' "$document" | "$KUBECTL_BIN" apply --dry-run=server -f - 2>&1)
	rc=$?
	set -e
	if [[ -z $expected ]]; then
		((rc == 0)) || fail "$label unexpectedly rejected: $output"
		pass "$label accepted"
		return
	fi
	((rc != 0)) || fail "$label unexpectedly accepted"
	grep -Fq "$expected" <<<"$output" || \
		fail "$label rejected without expected message '$expected': $output"
	if [[ -n $unwanted ]] && grep -Fq "$unwanted" <<<"$output"; then
		fail "$label rejected with '$unwanted' beside '$expected': $output"
	fi
	pass "$label rejected: $expected"
}

check_document() {
	local label=$1
	local expected=$2
	local document=$3
	local output rc
	set +e
	output=$(printf '%s\n' "$document" | "$KUBECTL_BIN" apply --dry-run=server -f - 2>&1)
	rc=$?
	set -e
	if [[ -z $expected ]]; then
		((rc == 0)) || fail "$label unexpectedly rejected: $output"
		pass "$label accepted"
		return
	fi
	((rc != 0)) || fail "$label unexpectedly accepted"
	grep -Fq "$expected" <<<"$output" || \
		fail "$label rejected without expected message '$expected': $output"
	pass "$label rejected: $expected"
}

check_patch() {
	local label=$1
	local expected=$2
	local patch=$3
	local output rc
	set +e
	output=$("$KUBECTL_BIN" patch kubeneuron "$FIXTURE_NAME" \
		--type=merge --dry-run=server -p "$patch" 2>&1)
	rc=$?
	set -e
	if [[ -z $expected ]]; then
		((rc == 0)) || fail "$label unexpectedly rejected: $output"
		pass "$label accepted"
		return
	fi
	((rc != 0)) || fail "$label unexpectedly accepted"
	grep -Fq "$expected" <<<"$output" || \
		fail "$label rejected without expected message '$expected': $output"
	pass "$label rejected: $expected"
}

printf '%s\n' "$BASE" | "$KUBECTL_BIN" apply -f - >/dev/null
fixture_created=1
pass "valid SQLite root persisted"

stored_size=$("$KUBECTL_BIN" get kubeneuron "$FIXTURE_NAME" \
	-o jsonpath='{.spec.workflowStore.sqlite.size}')
[[ $stored_size == 5Gi ]] || fail "sqlite.size default was '$stored_size', want 5Gi"
pass "sqlite.size default persisted as 5Gi"

check_root "SQLite without sqlite settings" \
	"sqlite settings are required for SQLite" \
	'.metadata.name="cel-no-sqlite" | del(.spec.workflowStore.sqlite)'
check_root "zero SQLite quantity" \
	"size must be a positive Kubernetes quantity" \
	'.metadata.name="cel-zero" | .spec.workflowStore.sqlite.size="0"'
check_root "malformed SQLite quantity" \
	"size must be a positive Kubernetes quantity" \
	'.metadata.name="cel-bogus" | .spec.workflowStore.sqlite.size="bogus"'
check_root "External VictoriaMetrics without endpoint" \
	"External dependencies require an endpoint" \
	'.metadata.name="cel-no-endpoint" | del(.spec.observability.victoriaMetrics.endpoint)'
check_root "external ClickHouse archive" \
	"clickHouse currently supports only Disabled mode" \
	'.metadata.name="cel-clickhouse-external" | .spec.archive.clickHouse={mode:"External",endpoint:"http://clickhouse.invalid"}'
check_root "disabled ClickHouse archive" "" \
	'.metadata.name="cel-clickhouse-disabled" | .spec.archive.clickHouse={mode:"Disabled"}'
check_root "structurally valid Postgres store" "" \
	'.metadata.name="cel-postgres" | .spec.workflowStore={type:"Postgres",secretRef:{name:"pg"}}'
check_root "Postgres store without a DSN secret" \
	"secretRef is required for Postgres" \
	'.metadata.name="cel-postgres-nosecret" | .spec.workflowStore={type:"Postgres"}'
check_root "cross-namespace Postgres DSN secret" \
	"the Postgres DSN Secret must omit namespace" \
	'.metadata.name="cel-postgres-ns" | .spec.workflowStore={type:"Postgres",secretRef:{name:"pg",namespace:"other"}}'
# Store retention: each window is optional and a duration of at least 24h; a
# value in days gets a hint in hours, not the 24h minimum.
check_root "store retention of a day and of 90 days" "" \
	'.metadata.name="cel-retention" | .spec.workflowStore.retention={incidents: "24h", events: "2160h"}'
check_root "Postgres store retention of a year" "" \
	'.metadata.name="cel-retention-postgres" | .spec.workflowStore={type:"Postgres",secretRef:{name:"pg"},retention:{incidents:"8760h"}}'
check_root "incidents retention under a day" \
	"incidents must be at least 24h" \
	'.metadata.name="cel-retention-short" | .spec.workflowStore.retention={incidents: "23h"}'
check_root "events retention of zero hours" \
	"events must be at least 24h" \
	'.metadata.name="cel-retention-zero-hours" | .spec.workflowStore.retention={events: "0h"}'
check_root "incidents retention of a bare zero" \
	"should match" \
	'.metadata.name="cel-retention-zero" | .spec.workflowStore.retention={incidents: "0"}'
check_root "events retention in days" \
	"use hours, for example 720h for 30 days" \
	'.metadata.name="cel-retention-days" | .spec.workflowStore.retention={events: "90d"}' \
	"must be at least 24h"
check_root "negative incidents retention" \
	"should match" \
	'.metadata.name="cel-retention-negative" | .spec.workflowStore.retention={incidents: "-1h"}'
check_root "missing TLS configuration" \
	"tls: Required value" \
	'.metadata.name="cel-no-tls" | del(.spec.tls)'
check_root "incomplete TLS references" \
	"clientSecretRef: Required value" \
	'.metadata.name="cel-tls-incomplete" | del(.spec.tls.clientSecretRef)'
check_root "key-pair TLS key selector" \
	"TLS key-pair Secret references cannot select one key" \
	'.metadata.name="cel-tls-key" | .spec.tls.serverSecretRef.key="tls.crt"'
check_root "client key-pair TLS key selector" \
	"TLS key-pair Secret references cannot select one key" \
	'.metadata.name="cel-tls-client-key" | .spec.tls.clientSecretRef.key="tls.crt"'
check_root "cross-namespace server TLS reference" \
	"TLS Secret references must omit namespace and use spec.namespace" \
	'.metadata.name="cel-tls-server-namespace" | .spec.tls.serverSecretRef.namespace="other"'
check_root "cross-namespace client CA reference" \
	"TLS Secret references must omit namespace and use spec.namespace" \
	'.metadata.name="cel-tls-client-ca-namespace" | .spec.tls.clientCASecretRef.namespace="other"'
check_root "cross-namespace client TLS reference" \
	"TLS Secret references must omit namespace and use spec.namespace" \
	'.metadata.name="cel-tls-client-namespace" | .spec.tls.clientSecretRef.namespace="other"'
check_root "cross-namespace server CA reference" \
	"TLS Secret references must omit namespace and use spec.namespace" \
	'.metadata.name="cel-tls-server-ca-namespace" | .spec.tls.serverCASecretRef.namespace="other"'
check_root "custom CA bundle keys" "" \
	'.metadata.name="cel-tls-ca-keys" | .spec.tls.clientCASecretRef.key="clients.pem" | .spec.tls.serverCASecretRef.key="servers.pem"'
check_root "optional public TLS reference" "" \
	'.metadata.name="cel-tls-public" | .spec.tls.publicServerSecretRef={name:"public-tls"}'
check_root "public TLS key selector" \
	"TLS key-pair Secret references cannot select one key" \
	'.metadata.name="cel-tls-public-key" | .spec.tls.publicServerSecretRef={name:"public-tls",key:"tls.crt"}'
check_root "cross-namespace public TLS reference" \
	"TLS Secret references must omit namespace and use spec.namespace" \
	'.metadata.name="cel-tls-public-namespace" | .spec.tls.publicServerSecretRef={name:"public-tls",namespace:"other"}'
# Enabled is admitted only alongside a destructiveExecution block that names the
# nodes and carries the acknowledgement verbatim. Every half-configured shape
# below must be rejected: a partially filled block must never resolve to "the
# whole fleet".
check_root "Enabled without a destructive-execution block" \
	"executionMode Enabled requires spec.safety.destructiveExecution" \
	'.metadata.name="cel-enabled-bare" | .spec.safety.executionMode="Enabled"'
check_root "Enabled with a notifier but no destructive-execution block" \
	"executionMode Enabled requires spec.safety.destructiveExecution" \
	'.metadata.name="cel-enabled-notifier" | .spec.safety.executionMode="Enabled" | .spec.notifications.slack={name:"slack-webhook"}'
check_root "Enabled with an empty node selector" \
	"should have at least 1 properties" \
	'.metadata.name="cel-enabled-empty-selector" | .spec.safety.executionMode="Enabled" | .spec.safety.destructiveExecution={nodeSelector:{},acknowledgement:"I understand these nodes may be reset, rebooted, or destroyed"}'
check_root "Enabled with a mistyped acknowledgement" \
	"acknowledgement text must match exactly" \
	'.metadata.name="cel-enabled-bad-ack" | .spec.safety.executionMode="Enabled" | .spec.safety.destructiveExecution={nodeSelector:{"kubeneuron/lab":"true"},acknowledgement:"I understand"}'
check_root "Enabled with named nodes and the exact acknowledgement" "" \
	'.metadata.name="cel-enabled-declared" | .spec.safety.executionMode="Enabled" | .spec.safety.destructiveExecution={nodeSelector:{"kubeneuron/lab":"true"},acknowledgement:"I understand these nodes may be reset, rebooted, or destroyed"}'
check_root "missing authenticated Alertmanager webhook" \
	"notifications.webhookToken is required" \
	'.metadata.name="cel-no-webhook-token" | del(.spec.notifications.webhookToken)'
check_root "Paused without authenticated operator API" \
	"notifications.operatorAPIToken is required" \
	'.metadata.name="cel-paused-no-api-token" | .spec.safety.executionMode="Paused" | del(.spec.notifications.operatorAPIToken)'
check_root "cross-namespace Slack reference" \
	"notification Secret references must omit namespace and use spec.namespace" \
	'.metadata.name="cel-slack-namespace" | .spec.notifications.slack={name:"slack-webhook",namespace:"other"}'
check_root "cross-namespace API token reference" \
	"notification Secret references must omit namespace and use spec.namespace" \
	'.metadata.name="cel-api-token-namespace" | .spec.notifications.operatorAPIToken.namespace="other"'
check_root "cross-namespace webhook token reference" \
	"notification Secret references must omit namespace and use spec.namespace" \
	'.metadata.name="cel-webhook-token-namespace" | .spec.notifications.webhookToken.namespace="other"'
check_root "floating :latest controller image" \
	"image must not use the floating :latest tag" \
	'.metadata.name="cel-controller-latest" | .spec.controller.image="example.invalid/controller:latest"'
check_root "floating :latest agent image" \
	"image must not use the floating :latest tag" \
	'.metadata.name="cel-agent-latest" | .spec.agent.image="example.invalid/agent:latest"'
check_root "untagged controller image" \
	"image must be pinned by an explicit tag or digest" \
	'.metadata.name="cel-controller-untagged" | .spec.controller.image="example.invalid/controller"'
check_root "digest-pinned agent image" "" \
	'.metadata.name="cel-agent-digest" | .spec.agent.image="example.invalid/agent@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"'
check_root "host tooling with defaults" "" \
	'.metadata.name="cel-host-tooling" | .spec.agent.hostTooling={}'
check_root "relative host tooling binDir" \
	"binDir must be an absolute host path" \
	'.metadata.name="cel-host-tooling-bin" | .spec.agent.hostTooling={binDir: "usr/bin"}'
check_root "host tooling libDir with colon" \
	"libDirs entries must be absolute host paths" \
	'.metadata.name="cel-host-tooling-lib" | .spec.agent.hostTooling={libDirs: ["/usr/lib64", "/opt:/evil"]}'
check_root "relative host tooling scriptsDir" \
	"scriptsDir must be an absolute host path" \
	'.metadata.name="cel-host-tooling-scripts" | .spec.agent.hostTooling={scriptsDir: "scripts"}'
check_root "notification webhook channel" "" \
	'.metadata.name="cel-notify-webhook" | .spec.notifications.webhook={name: "notify-hook"} | .spec.notifications.pagerduty={name: "pd-key"}'
check_root "cross-namespace notification webhook reference" \
	"notification Secret references must omit namespace" \
	'.metadata.name="cel-notify-webhook-ns" | .spec.notifications.webhook={name: "notify-hook", namespace: "other"}'
check_root "cross-namespace PagerDuty reference" \
	"notification Secret references must omit namespace" \
	'.metadata.name="cel-notify-pd-ns" | .spec.notifications.pagerduty={name: "pd-key", namespace: "other"}'
check_root "auth with users and OIDC" "" \
	'.metadata.name="cel-auth" | .spec.auth={users: {name: "panel-users"}, oidc: {issuerURL: "https://sso.example.com", clientID: "kn", clientSecretRef: {name: "oidc-client"}, redirectURL: "https://panel.example.com/api/v1/auth/oidc/callback"}}'
check_root "cross-namespace auth users Secret" \
	"auth Secret references must omit namespace" \
	'.metadata.name="cel-auth-users-ns" | .spec.auth={users: {name: "panel-users", namespace: "other"}}'
check_root "Enabled without a destructive-execution block" \
	"executionMode Enabled requires spec.safety.destructiveExecution" \
	'.metadata.name="cel-enabled-bare" | .spec.safety.executionMode="Enabled"'
check_root "Enabled with declared destructive nodes" "" \
	'.metadata.name="cel-enabled-declared" | .spec.safety.executionMode="Enabled" | .spec.safety.destructiveExecution={nodeSelector: {"kubeneuron.io/destructive": "true"}, acknowledgement: "I understand these nodes may be reset, rebooted, or destroyed"}'
check_root "destructive execution with an empty selector" \
	"should have at least 1 propert" \
	'.metadata.name="cel-enabled-noselector" | .spec.safety.executionMode="Enabled" | .spec.safety.destructiveExecution={nodeSelector: {}, acknowledgement: "I understand these nodes may be reset, rebooted, or destroyed"}'
check_root "destructive execution with a sloppy acknowledgement" \
	"acknowledgement text must match exactly" \
	'.metadata.name="cel-enabled-badack" | .spec.safety.executionMode="Enabled" | .spec.safety.destructiveExecution={nodeSelector: {"lab": "true"}, acknowledgement: "yes"}'
check_root "plain-http OIDC issuer" \
	"issuerURL must be https" \
	'.metadata.name="cel-auth-oidc-http" | .spec.auth={oidc: {issuerURL: "http://sso.example.com", clientID: "kn", clientSecretRef: {name: "oidc-client"}, redirectURL: "https://panel.example.com/cb"}}'
# Checkpoint coordination is default-off and, when enabled, bounded by the
# CRD before any controller sees it: an enabled block must name the namespaces
# allowed to opt in, and the waits must be ordered and under the 30m ceiling.
check_root "checkpoint coordination enabled without a namespaces allowlist" \
	"checkpointCoordination.enabled requires a non-empty namespaces allowlist" \
	'.metadata.name="cel-checkpoint-no-namespaces" | .spec.safety.checkpointCoordination={enabled: true}'
check_root "checkpoint coordination defaultWait above maxWait" \
	"defaultWait must not exceed maxWait" \
	'.metadata.name="cel-checkpoint-default-over-max" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training"], defaultWait: "10m", maxWait: "5m"}'
check_root "checkpoint coordination maxWait above the 30m ceiling" \
	"maxWait must be a positive duration of at most 30m" \
	'.metadata.name="cel-checkpoint-max-over-ceiling" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training"], defaultWait: "5m", maxWait: "45m"}'
check_root "checkpoint coordination enabled with an allowlist and ordered waits" "" \
	'.metadata.name="cel-checkpoint-enabled" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training", "ml-research"], defaultWait: "5m", maxWait: "15m"}'
# Workload-safe blocks: each is optional and off; an advisory or a group
# block needs coordination enabled, the budgets and sizes are bounded, and
# requireForApproval needs the preview enabled — all refused by the CRD before
# any controller sees them.
check_root "checkpoint advisory enabled inside a disabled coordination block" \
	"checkpointCoordination.advisory.enabled requires checkpointCoordination.enabled" \
	'.metadata.name="cel-advisory-without-coordination" | .spec.safety.checkpointCoordination={enabled: false, advisory: {enabled: true}}'
check_root "checkpoint advisory budget above the 60s ceiling" \
	"advisory.budget must be a positive duration of at most 60s" \
	'.metadata.name="cel-advisory-budget-over" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training"], advisory: {enabled: true, budget: "2m"}}'
check_root "checkpoint advisory with a zero budget" \
	"advisory.budget must be a positive duration of at most 60s" \
	'.metadata.name="cel-advisory-budget-zero" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training"], advisory: {enabled: true, budget: "0s"}}'
check_root "checkpoint advisory enabled inside an enabled coordination block" "" \
	'.metadata.name="cel-advisory-enabled" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training"], advisory: {enabled: true, budget: "10s"}}'
check_root "checkpoint groups enabled inside a disabled coordination block" \
	"checkpointCoordination.groups.enabled requires checkpointCoordination.enabled" \
	'.metadata.name="cel-groups-without-coordination" | .spec.safety.checkpointCoordination={enabled: false, groups: {enabled: true}}'
check_root "checkpoint groups maxGroupSize above 512" \
	"maxGroupSize" \
	'.metadata.name="cel-groups-size-over" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training"], groups: {enabled: true, maxGroupSize: 600}}'
check_root "checkpoint groups maxGroupSize of zero" \
	"maxGroupSize" \
	'.metadata.name="cel-groups-size-zero" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training"], groups: {enabled: true, maxGroupSize: 0}}'
check_root "checkpoint groups enabled with crossNode inside an enabled coordination block" "" \
	'.metadata.name="cel-groups-enabled" | .spec.safety.checkpointCoordination={enabled: true, namespaces: ["ml-training"], groups: {enabled: true, maxGroupSize: 8, crossNode: true}}'
check_root "impact preview requireForApproval without the preview enabled" \
	"impactPreview.requireForApproval requires impactPreview.enabled" \
	'.metadata.name="cel-impact-require-without-enabled" | .spec.safety.impactPreview={enabled: false, requireForApproval: true}'
check_root "impact preview budget above the 60s ceiling" \
	"impactPreview.budget must be a positive duration of at most 60s" \
	'.metadata.name="cel-impact-budget-over" | .spec.safety.impactPreview={enabled: true, budget: "90s"}'
check_root "impact preview maxItems below 10" \
	"maxItems" \
	'.metadata.name="cel-impact-items-low" | .spec.safety.impactPreview={enabled: true, maxItems: 5}'
check_root "impact preview maxItems above 1000" \
	"maxItems" \
	'.metadata.name="cel-impact-items-high" | .spec.safety.impactPreview={enabled: true, maxItems: 5000}'
check_root "impact preview enabled with context resolvers" "" \
	'.metadata.name="cel-impact-enabled" | .spec.safety.impactPreview={enabled: true, budget: "15s", maxItems: 200, requireForApproval: true, workloadContext: {batchJobs: true, kueue: true, kuberay: true}}'
check_root "topology classifier DRA opt-in" "" \
	'.metadata.name="cel-topology-dra" | .spec.safety.topologyClassifier={dra: {enabled: true}}'

"$KUBECTL_BIN" patch kubeneuron "$FIXTURE_NAME" --type=merge \
	-p '{"spec":{"workflowStore":{"sqlite":{"size":"6Gi"}}}}' >/dev/null
grown_size=$("$KUBECTL_BIN" get kubeneuron "$FIXTURE_NAME" \
	-o jsonpath='{.spec.workflowStore.sqlite.size}')
[[ $grown_size == 6Gi ]] || fail "accepted grow stored '$grown_size', want 6Gi"
pass "SQLite quantity growth from 5Gi to 6Gi persisted"

check_patch "SQLite shrink" "size cannot decrease" \
	'{"spec":{"workflowStore":{"sqlite":{"size":"4Gi"}}}}'
check_patch "SQLite size removal/default bypass" "size cannot decrease" \
	'{"spec":{"workflowStore":{"sqlite":{"size":null}}}}'
check_patch "storageClassName presence change" "storageClassName is immutable" \
	'{"spec":{"workflowStore":{"sqlite":{"storageClassName":"fast"}}}}'
check_patch "workflow store type change" "workflow store type is immutable" \
	'{"spec":{"workflowStore":{"type":"Postgres","sqlite":null,"secretRef":{"name":"pg"}}}}'
check_patch "target namespace change" "namespace is immutable" \
	'{"spec":{"namespace":"cel-other"}}'

SIGNAL_VALID=$("$JQ_BIN" -cn '{
  apiVersion:"kubeneuron.io/v1alpha1",
  kind:"GPUSignalMapping",
  metadata:{name:"cel-signal"},
  spec:{kubeNeuronRef:"no-such",source:"xid",xidCodes:[79],class:"xid-79",severity:"warning"}
}')
check_document "single xidCodes signal matcher" "" "$SIGNAL_VALID"
check_document "both signal matchers" \
	"exactly one of xidCodes, alertName, or faults must be set" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-both" | .spec.alertName="GPUXidError"' <<<"$SIGNAL_VALID")"
check_document "no signal matcher" \
	"exactly one of xidCodes, alertName, or faults must be set" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-neither" | del(.spec.xidCodes)' <<<"$SIGNAL_VALID")"
check_document "single faults signal matcher" "" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-fault" | del(.spec.xidCodes) | .spec.source="fault" | .spec.faults=[{vendor:"nvidia",code:"ecc-dbe"}]' <<<"$SIGNAL_VALID")"
check_document "faults beside xidCodes" \
	"exactly one of xidCodes, alertName, or faults must be set" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-fault-and-xid" | .spec.faults=[{vendor:"nvidia",code:"ecc-dbe"}]' <<<"$SIGNAL_VALID")"
check_document "fault entry missing code" \
	"should be at least 1 chars long" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-fault-nocode" | del(.spec.xidCodes) | .spec.faults=[{vendor:"nvidia",code:""}]' <<<"$SIGNAL_VALID")"
check_document "single alertName signal matcher" "" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-alert" | del(.spec.xidCodes) | .spec.source="alertmanager" | .spec.alertName="GPUXidError"' <<<"$SIGNAL_VALID")"
check_document "unknown signal source" \
	'supported values: "xid", "alertmanager", "fault"' \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-dcgm" | .spec.source="dcgm"' <<<"$SIGNAL_VALID")"
check_document "source xid with alertName" \
	"source xid needs xidCodes, source alertmanager needs alertName, and source fault needs faults" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-xid-alert" | del(.spec.xidCodes) | .spec.alertName="GPUXidError"' <<<"$SIGNAL_VALID")"
check_document "source alertmanager with xidCodes" \
	"source xid needs xidCodes, source alertmanager needs alertName, and source fault needs faults" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-alert-xid" | .spec.source="alertmanager"' <<<"$SIGNAL_VALID")"
check_document "source fault with xidCodes" \
	"source xid needs xidCodes, source alertmanager needs alertName, and source fault needs faults" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-fault-xid" | .spec.source="fault"' <<<"$SIGNAL_VALID")"
check_document "signal mapping with label matchers" \
	"labels is not supported: remove it (label matchers are not implemented)" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-labels" | .spec.labels={gpu:"a100"}' <<<"$SIGNAL_VALID")"
check_document "signal mapping with an empty labels map" "" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-nolabels" | .spec.labels={}' <<<"$SIGNAL_VALID")"

# An object stored before a rule: with ratcheting (Kubernetes 1.30+) its
# metadata and status stay writable while its spec is unchanged, and a spec
# change must satisfy the rules; on 1.29 every write is refused, also the
# status write the operator makes, except where STATUS_129 says the status
# write is accepted there. Ratcheting is per field: when the rule is on the
# field itself, a change of another field of the spec is accepted too. Either way one change that follows the
# rules is accepted and the object can be deleted. The rule is taken out of
# the CRD for the create and put back, as an older CRD would have it. The API
# server picks up a CRD change within seconds, hence the bounded retries.
stored_crd=""
stored_resource=""
stored_name=""
restore_stored_crd() {
	[[ -n $stored_crd ]] || return 0
	printf '%s\n' "$stored_crd" | "$KUBECTL_BIN" replace -f - >/dev/null
}
cleanup_stored() {
	restore_stored_crd || true
	if [[ -n $stored_name ]]; then
		"$KUBECTL_BIN" delete "$stored_resource" "$stored_name" --ignore-not-found >/dev/null 2>&1 || true
	fi
	cleanup
}

# check_stored LABEL RESOURCE CRD STRIP OBJECT SPEC_PATCH REFUSAL FIX_PATCH [OTHER_PATCH [STATUS_129]]
# STRIP is a jq filter on the CRD's spec schema that removes the rule.
# SPEC_PATCH breaks the rule; OTHER_PATCH, for a rule on one field, changes
# another field of the spec. STATUS_129 is refused (the default) or accepted.
check_stored() {
	local label=$1 resource=$2 crd=$3 strip=$4 object=$5 spec_patch=$6 refusal=$7 fix_patch=$8 other_patch=${9:-} status_129=${10:-refused}
	local name out rc label_out label_rc status_out status_rc other_out other_rc
	name=$("$JQ_BIN" -r '.metadata.name' <<<"$object")
	stored_crd=$("$KUBECTL_BIN" get crd "$crd" -o json | "$JQ_BIN" -c 'del(.metadata.resourceVersion, .metadata.uid, .metadata.creationTimestamp, .metadata.generation, .metadata.managedFields, .status)')
	stored_resource=$resource
	stored_name=$name
	trap cleanup_stored EXIT
	"$JQ_BIN" -c ".spec.versions[].schema.openAPIV3Schema.properties.spec |= ($strip)" <<<"$stored_crd" |
		"$KUBECTL_BIN" replace -f - >/dev/null
	for _ in $(seq 1 30); do
		printf '%s\n' "$object" | "$KUBECTL_BIN" create -f - >/dev/null 2>&1 && break
		sleep 1
	done
	"$KUBECTL_BIN" get "$resource" "$name" >/dev/null 2>&1 || fail "could not store $label under the CRD without the rule"
	restore_stored_crd
	out=""
	for _ in $(seq 1 30); do
		set +e
		out=$("$KUBECTL_BIN" patch "$resource" "$name" --type=merge --dry-run=server -p "$spec_patch" 2>&1)
		rc=$?
		set -e
		((rc != 0)) && break
		sleep 1
	done
	grep -Eq "$refusal" <<<"$out" || fail "spec change of $label was not rejected: $out"
	pass "$label: a spec change must satisfy the new rules"
	set +e
	label_out=$("$KUBECTL_BIN" label "$resource" "$name" kubeneuron.io/cel-ratchet=1 --dry-run=server 2>&1)
	label_rc=$?
	status_out=$("$KUBECTL_BIN" patch "$resource" "$name" --subresource=status --type=merge --dry-run=server -p '{"status":{"observedGeneration":1}}' 2>&1)
	status_rc=$?
	if [[ -n $other_patch ]]; then
		other_out=$("$KUBECTL_BIN" patch "$resource" "$name" --type=merge --dry-run=server -p "$other_patch" 2>&1)
		other_rc=$?
	fi
	set -e
	if ((server_minor >= 30)); then
		((label_rc == 0)) || fail "metadata change of $label with an unchanged spec was rejected: $label_out"
		pass "$label: metadata stays writable"
		((status_rc == 0)) || fail "status change of $label with an unchanged spec was rejected: $status_out"
		pass "$label: status stays writable"
		if [[ -n $other_patch ]]; then
			((other_rc == 0)) || fail "change of another field of $label was rejected: $other_out"
			pass "$label: another field of the spec stays writable"
		fi
	else
		if ((label_rc == 0)) || ! grep -Eq "$refusal" <<<"$label_out"; then
			fail "metadata change of $label was not rejected without ratcheting: $label_out"
		fi
		pass "$label without ratcheting: metadata change rejected"
		if [[ $status_129 == accepted ]]; then
			((status_rc == 0)) || fail "status change of $label was rejected without ratcheting: $status_out"
			pass "$label without ratcheting: status change accepted"
		else
			if ((status_rc == 0)) || ! grep -Eq "$refusal" <<<"$status_out"; then
				fail "status change of $label was not rejected without ratcheting: $status_out"
			fi
			pass "$label without ratcheting: status change rejected"
		fi
		if [[ -n $other_patch ]]; then
			if ((other_rc == 0)) || ! grep -Eq "$refusal" <<<"$other_out"; then
				fail "change of another field of $label was not rejected without ratcheting: $other_out"
			fi
			pass "$label without ratcheting: change of another field rejected"
		fi
	fi
	"$KUBECTL_BIN" patch "$resource" "$name" --type=merge --dry-run=server -p "$fix_patch" >/dev/null || \
		fail "one change that makes $label follow the rules was rejected"
	pass "$label: one change that follows the rules is accepted"
	"$KUBECTL_BIN" delete "$resource" "$name" --wait=true --timeout=60s >/dev/null || fail "$label could not be deleted"
	if "$KUBECTL_BIN" get "$resource" "$name" >/dev/null 2>&1; then
		fail "$label is still there after its deletion"
	fi
	pass "$label: deleted"
	stored_crd=""
	stored_name=""
	trap cleanup EXIT
}

# A mapping with a source and labels the rules reject. Without ratcheting the
# source enum fails first and the API server skips the CEL rules.
check_stored "stored mapping" gpusignalmappings gpusignalmappings.kubeneuron.io \
	'del(.["x-kubernetes-validations"]) | del(.properties.source.enum)' \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-old" | .spec.source="dcgm" | .spec.labels={gpu:"a100"}' <<<"$SIGNAL_VALID")" \
	'{"spec":{"class":"xid-80"}}' \
	'labels is not supported|Unsupported value: "dcgm"' \
	'{"spec":{"source":"xid","labels":null}}'
check_document "mapping class with a slash" "should match" \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-slash" | .spec.class="xid/79"' <<<"$SIGNAL_VALID")"
check_stored "stored mapping with an old class" gpusignalmappings gpusignalmappings.kubeneuron.io \
	'.properties.class |= del(.pattern, .maxLength)' \
	"$("$JQ_BIN" -c '.metadata.name="cel-signal-class" | .spec.class="xid/79"' <<<"$SIGNAL_VALID")" \
	'{"spec":{"class":"xid/80"}}' \
	'class in body should match' \
	'{"spec":{"class":"XID-79"}}' \
	'{"spec":{"severity":"critical"}}' \
	accepted

MAINTENANCE_VALID=$("$JQ_BIN" -cn '{
  apiVersion:"kubeneuron.io/v1alpha1",
  kind:"GPUMaintenanceWindow",
  metadata:{name:"cel-maintenance"},
  spec:{
    kubeNeuronRef:"no-such",
    nodeSelector:{},
    startsAt:"2026-07-12T00:00:00Z",
    endsAt:"2026-07-12T01:00:00Z",
    pauseAutomation:true
  }
}')
check_document "ordered maintenance window" "" "$MAINTENANCE_VALID"
check_document "maintenance window with selector expressions" \
	"nodeSelector.matchExpressions is not supported for maintenance windows" \
	"$("$JQ_BIN" -c '.spec.nodeSelector.matchExpressions=[{key:"maintenance",operator:"Exists"}]' <<<"$MAINTENANCE_VALID")"
check_document "maintenance window with empty selector expressions" "" \
	"$("$JQ_BIN" -c '.spec.nodeSelector.matchExpressions=[]' <<<"$MAINTENANCE_VALID")"
check_document "maintenance window without the pause" \
	"pauseAutomation must be true" \
	"$("$JQ_BIN" -c '.metadata.name="cel-maintenance-nopause" | .spec.pauseAutomation=false' <<<"$MAINTENANCE_VALID")"
check_document "reversed maintenance window" \
	"startsAt must be before endsAt" \
	"$("$JQ_BIN" -c '.metadata.name="cel-maintenance-reversed" | .spec.endsAt="2026-07-11T23:00:00Z"' <<<"$MAINTENANCE_VALID")"

check_stored "stored maintenance window with selector expressions" gpumaintenancewindows gpumaintenancewindows.kubeneuron.io \
	'.["x-kubernetes-validations"] |= map(select(.rule | contains("matchExpressions") | not))' \
	"$("$JQ_BIN" -c '.metadata.name="cel-maintenance-old" | .spec.nodeSelector.matchExpressions=[{key:"maintenance",operator:"Exists"}]' <<<"$MAINTENANCE_VALID")" \
	'{"spec":{"endsAt":"2026-07-12T02:00:00Z"}}' \
	'matchExpressions is not supported for maintenance windows' \
	'{"spec":{"nodeSelector":{"matchExpressions":null,"matchLabels":{"maintenance":"true"}}}}'
check_stored "stored maintenance window without the pause" gpumaintenancewindows gpumaintenancewindows.kubeneuron.io \
	'.["x-kubernetes-validations"] |= map(select(.rule | contains("pauseAutomation") | not))' \
	"$("$JQ_BIN" -c '.metadata.name="cel-maintenance-nopause-old" | .spec.pauseAutomation=false' <<<"$MAINTENANCE_VALID")" \
	'{"spec":{"endsAt":"2026-07-12T02:00:00Z"}}' \
	'pauseAutomation must be true' \
	'{"spec":{"pauseAutomation":true}}'

POLICY_VALID=$("$JQ_BIN" -cn '{
  apiVersion:"kubeneuron.io/v1alpha1",
  kind:"GPURemediationPolicy",
  metadata:{name:"cel-policy"},
  spec:{kubeNeuronRef:"no-such",priority:10,match:{class:"xid-79"},playbookRef:"drain-and-reset"}
}')
check_document "class-only policy match" "" "$POLICY_VALID"
check_document "policy with unsupported severity match" \
	"match fields source/severity/nodeSelector are not supported" \
	"$("$JQ_BIN" -c '.metadata.name="cel-policy-severity" | .spec.match.severity="critical"' <<<"$POLICY_VALID")"

PLAYBOOK_VALID=$("$JQ_BIN" -cn '{
  apiVersion:"kubeneuron.io/v1alpha1",
  kind:"GPUPlaybook",
  metadata:{name:"cel-playbook"},
  spec:{
    kubeNeuronRef:"no-such",
    target:"Node",
    cooldown:"6h",
    steps:[
      {name:"drain",action:"Drain",timeout:"10m"},
      {name:"reboot",action:"Reboot",approval:"Required"}
    ]
  }
}')
check_document "reboot playbook with required approval" "" "$PLAYBOOK_VALID"
check_document "reboot step without approval" \
	"Reboot, RecycleNode and ReplaceNode steps require approval Required" \
	"$("$JQ_BIN" -c '.metadata.name="cel-playbook-noapproval" | .spec.steps[1].approval="None"' <<<"$PLAYBOOK_VALID")"
check_document "recycle step without approval" \
	"Reboot, RecycleNode and ReplaceNode steps require approval Required" \
	"$("$JQ_BIN" -c '.metadata.name="cel-playbook-recycle" | .spec.steps[1]={name:"recycle",action:"RecycleNode",approval:"None"}' <<<"$PLAYBOOK_VALID")"
check_document "replace step without approval" \
	"Reboot, RecycleNode and ReplaceNode steps require approval Required" \
	"$("$JQ_BIN" -c '.metadata.name="cel-playbook-replace" | .spec.steps[1]={name:"replace",action:"ReplaceNode"}' <<<"$PLAYBOOK_VALID")"
check_document "replace step with required approval" "" \
	"$("$JQ_BIN" -c '.metadata.name="cel-playbook-replace-ok" | .spec.steps[1]={name:"replace",action:"ReplaceNode",approval:"Required"}' <<<"$PLAYBOOK_VALID")"
check_document "malformed playbook cooldown" \
	"should match" \
	"$("$JQ_BIN" -c '.metadata.name="cel-playbook-cooldown" | .spec.cooldown="6 hours"' <<<"$PLAYBOOK_VALID")"

check_document "policy class with a slash" "should match" \
	"$("$JQ_BIN" -c '.metadata.name="cel-policy-slash" | .spec.match.class="xid/79"' <<<"$POLICY_VALID")"
check_document "policy class of 64 characters" "Too long" \
	"$("$JQ_BIN" -c '.metadata.name="cel-policy-long" | .spec.match.class=("a" * 64)' <<<"$POLICY_VALID")"
check_document "policy class of 63 characters" "" \
	"$("$JQ_BIN" -c '.metadata.name="cel-policy-63" | .spec.match.class=("a" * 63)' <<<"$POLICY_VALID")"
check_stored "stored policy with an old class" gpuremediationpolicies gpuremediationpolicies.kubeneuron.io \
	'.properties.match.properties.class |= del(.pattern, .maxLength)' \
	"$("$JQ_BIN" -c '.metadata.name="cel-policy-old" | .spec.match.class="xid/79"' <<<"$POLICY_VALID")" \
	'{"spec":{"match":{"class":"xid/80"}}}' \
	'class in body should match' \
	'{"spec":{"match":{"class":"XID-79"}}}' \
	'{"spec":{"priority":11}}' \
	accepted
check_stored "stored playbook with a recycle step without approval" gpuplaybooks gpuplaybooks.kubeneuron.io \
	'.["x-kubernetes-validations"] |= map(select(.rule | contains("RecycleNode") | not))' \
	"$("$JQ_BIN" -c '.metadata.name="cel-playbook-old" | .spec.steps[1]={name:"recycle",action:"RecycleNode",approval:"None"}' <<<"$PLAYBOOK_VALID")" \
	'{"spec":{"cooldown":"7h"}}' \
	'require approval Required' \
	'{"spec":{"steps":[{"name":"drain","action":"Drain","timeout":"10m"},{"name":"recycle","action":"RecycleNode","approval":"Required"}]}}'
check_stored "stored playbook with a reboot step without approval" gpuplaybooks gpuplaybooks.kubeneuron.io \
	'.["x-kubernetes-validations"] |= map(select(.rule | contains("Reboot") | not))' \
	"$("$JQ_BIN" -c '.metadata.name="cel-playbook-reboot" | .spec.steps[1]={name:"reboot",action:"Reboot",approval:"None"}' <<<"$PLAYBOOK_VALID")" \
	'{"spec":{"cooldown":"7h"}}' \
	'require approval Required' \
	'{"spec":{"steps":[{"name":"drain","action":"Drain","timeout":"10m"},{"name":"reboot","action":"Reboot","approval":"Required"}]}}'

check_patch "checkpoint skip class with a slash" "should match" \
	'{"spec":{"safety":{"checkpointCoordination":{"skipClasses":["xid/79"]}}}}'
check_patch "checkpoint skip class in capitals" "" \
	'{"spec":{"safety":{"checkpointCoordination":{"skipClasses":["XID-79"]}}}}'
check_stored "stored installation with an old skip class" kubeneurons kubeneurons.kubeneuron.io \
	'.properties.safety.properties.checkpointCoordination.properties.skipClasses.items |= del(.pattern, .maxLength)' \
	"$("$JQ_BIN" -c '.metadata.name="cel-root-old" | .spec.safety.checkpointCoordination={skipClasses:["xid/79"]}' <<<"$BASE")" \
	'{"spec":{"safety":{"checkpointCoordination":{"skipClasses":["xid/80"]}}}}' \
	'skipClasses\[0\] in body should match' \
	'{"spec":{"safety":{"checkpointCoordination":{"skipClasses":["XID-79"]}}}}' \
	'{"spec":{"agent":{"image":"example.invalid/agent:other"}}}' \
	accepted

NODECONFIG_VALID=$("$JQ_BIN" -cn '{
  apiVersion:"kubeneuron.io/v1alpha1",
  kind:"GPUNodeConfig",
  metadata:{name:"cel-nodeconfig"},
  spec:{kubeNeuronRef:"no-such",nodeName:"n1",paused:true}
}')
check_document "paused node config" "" "$NODECONFIG_VALID"
check_document "node config with SSH credentials" \
	"sshSecretRef/bmcSecretRef are not supported" \
	"$("$JQ_BIN" -c '.metadata.name="cel-nodeconfig-ssh" | .spec.sshSecretRef={name:"ssh-key"}' <<<"$NODECONFIG_VALID")"

# GPUAutonomyPlan: the envelope's CEL rules are the first line of the
# fail-closed contract, so every rule is driven once from a shape that mirrors
# the shipped Draft sample. Creating the valid plan never enables an action.
AUTONOMY_VALID=$("$JQ_BIN" -cn '{
  apiVersion:"kubeneuron.io/v1alpha1",
  kind:"GPUAutonomyPlan",
  metadata:{name:"cel-autonomy"},
  spec:{
    selector:{matchLabels:{"accelerator-pool":"cel-canary"}},
    policyRef:"ecc-reset@sha256:0123456789abcdef",
    profileRef:"nvidia-a100#7",
    allowedActions:["reset-device"],
    evidence:{maxAge:"5m",requiredSources:["agent","controller","dcgm"]},
    guardrails:{maintenanceWindows:["gpu-maintenance-weekly"],maxConcurrentNodes:2,maxActionsPerHour:1,errorBudget:0,noActiveIncident:true},
    rollout:{canaryNodes:1,bakeDuration:"30m",expansionSteps:[2,4]},
    approvals:{requiredRoles:["platform-approver","safety-approver"],distinctSubjects:true},
    expiresAt:"2099-01-01T00:00:00Z"
  }
}')
check_document "draft autonomy plan with immutable references" "" "$AUTONOMY_VALID"
check_document "autonomy plan without matchLabels" \
	"selector.matchLabels is required and cannot select every node" \
	"$("$JQ_BIN" -c '.metadata.name="cel-autonomy-nolabels" | .spec.selector={matchLabels:{}}' <<<"$AUTONOMY_VALID")"
check_document "autonomy plan with matchExpressions" \
	"selector supports matchLabels only" \
	"$("$JQ_BIN" -c '.metadata.name="cel-autonomy-expr" | .spec.selector.matchExpressions=[{key:"accelerator-pool",operator:"Exists"}]' <<<"$AUTONOMY_VALID")"
check_document "autonomy plan with mutable policyRef" \
	"policyRef must name an immutable revision" \
	"$("$JQ_BIN" -c '.metadata.name="cel-autonomy-policy" | .spec.policyRef="ecc-reset"' <<<"$AUTONOMY_VALID")"
check_document "autonomy plan with mutable profileRef" \
	"profileRef must name an immutable revision" \
	"$("$JQ_BIN" -c '.metadata.name="cel-autonomy-profile" | .spec.profileRef="nvidia-a100"' <<<"$AUTONOMY_VALID")"
check_document "autonomy plan allowing an active incident" \
	"guardrails.noActiveIncident must be true" \
	"$("$JQ_BIN" -c '.metadata.name="cel-autonomy-incident" | .spec.guardrails.noActiveIncident=false' <<<"$AUTONOMY_VALID")"
check_document "autonomy plan canary wider than its concurrency cap" \
	"canaryNodes cannot exceed maxConcurrentNodes" \
	"$("$JQ_BIN" -c '.metadata.name="cel-autonomy-canary" | .spec.rollout.canaryNodes=3' <<<"$AUTONOMY_VALID")"
check_document "autonomy plan without distinct approvers" \
	"GPUAutonomyPlan requires distinctSubjects=true" \
	"$("$JQ_BIN" -c '.metadata.name="cel-autonomy-approvers" | .spec.approvals.distinctSubjects=false' <<<"$AUTONOMY_VALID")"

"$KUBECTL_BIN" delete kubeneuron "$FIXTURE_NAME" --wait=true --timeout=60s >/dev/null
fixture_created=0
if "$KUBECTL_BIN" get kubeneuron "$FIXTURE_NAME" >/dev/null 2>&1; then
	fail "CEL fixture cleanup left $FIXTURE_NAME behind"
fi
pass "persisted CEL fixture cleaned up"

((passed == 168)) || fail "internal check count is $passed, want 168"
log "admission matrix complete: $passed checks passed on server $server_version"
