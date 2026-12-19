#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

# An agent and a controller of different releases, without Kubernetes. The
# agent binary of EARLIER (default v1.0.0-rc.2), built from git, and the
# agent of this tree each run against the agent routes and store of this
# tree's controller, in tests of internal/controller built with the
# agentskew tag:
#
#   - registration, heartbeat, the GPU report, one action that succeeds and
#     one that is refused (TestAgentSkewWire);
#   - a reboot on a node that is not armed, a reboot that runs and changes
#     the boot ID, and a DCGM diagnostic without a DCGM client, through the
#     controller's step (TestAgentSkewRefusedReboot, TestAgentSkewReboot,
#     TestAgentSkewDiagnosticWithoutDCGM);
#   - the kernel log after the earlier agent is replaced by this tree's in
#     the same boot (TestAgentSkewKernelLogAfterUpgrade).
#
# The agent of this tree also runs against the controller of EARLIER,
# TestAgentSkewWire only: the documented upgrade replaces the controller
# first, so that mix exists only on a rollback.
#
# The tests run in one privileged Linux container: the agent reads its boot
# ID from /proc/sys/kernel/random/boot_id, and the container binds a file
# over it that the tests write. Writes to /dev/kmsg go to the kernel log of
# the container's host: agents of a kind cluster on the same Docker host read
# them as faults of their nodes. Do not run it next to kind clusters; the
# script refuses to start while a kind node container runs, unless
# SKEW_WITH_KIND=1.
#
# Env:
#   EARLIER     release tag whose agent and controller are tested (default
#               v1.0.0-rc.2)
#   OUT_DIR     where the test output and agent logs go (default
#               bin/agent-skew, which git ignores)
#   SKEW_WITH_KIND  1 to run next to kind clusters anyway
#   GO_BIN, DOCKER_BIN

EARLIER=${EARLIER:-v1.0.0-rc.2}
GO_BIN=${GO_BIN:-go}
DOCKER_BIN=${DOCKER_BIN:-docker}
# The Alpine image of build/Dockerfile.
IMAGE=alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

root=$(git rev-parse --show-toplevel)
OUT_DIR=${OUT_DIR:-$root/bin/agent-skew}
work=$(mktemp -d "${TMPDIR:-/tmp}/agent-skew.XXXXXX")
# The container hands its files back to this user, but a file left behind
# must not fail a run whose tests passed.
trap 'rm -rf "${work:?}" 2>/dev/null || echo "agent-skew: could not remove $work" >&2' EXIT

die() {
	echo "agent-skew: $*" >&2
	exit 1
}

arch=$("$DOCKER_BIN" version --format '{{.Server.Arch}}') || die "docker is not available"
if [[ ${SKEW_WITH_KIND:-} != 1 ]] && [[ -n $("$DOCKER_BIN" ps -q --filter label=io.x-k8s.kind.cluster) ]]; then
	die "a kind cluster runs on this Docker host, and its agents would read the test's faults from the kernel log; stop it or set SKEW_WITH_KIND=1"
fi
mkdir -p "$work/bin" "$work/earlier"
git -C "$root" archive "$EARLIER" | tar -x -C "$work/earlier" || die "cannot read $EARLIER from git"

build() { (cd "$1" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch "$GO_BIN" "${@:2}"); }
echo "agent-skew: building the agent and the controller tests of $EARLIER and of this tree for linux/$arch"
build "$root" build -o "$work/bin/agent-current" ./cmd/kubeneuron-agent
build "$work/earlier" build -o "$work/bin/agent-earlier" ./cmd/kubeneuron-agent
build "$root" test -c -tags agentskew -o "$work/bin/controller-current.test" ./internal/controller
# The earlier tree gets only the wire test: the step tests use what that
# release's controller does not have.
cp "$root/internal/controller/agent_skew_test.go" "$work/earlier/internal/controller/"
build "$work/earlier" test -c -tags agentskew -o "$work/bin/controller-earlier.test" ./internal/controller
cp "$root/hack/agent-skew/nvidia-smi" "$root/hack/agent-skew/reboot" "$work/bin/"

# One run: controller, agent, its release, the refusal code that controller
# reads for a reboot on a node that is not armed, and the tests. Each test
# starts with a node whose agent has no state.
cat >"$work/run.sh" <<'EOF'
#!/bin/sh
set -eu
# The tests run as root; what they write is handed back to the user who runs
# the script, whatever the outcome.
trap 'status=$?; chown -R "$SKEW_OWNER" /skew || true; exit $status' EXIT
touch /skew/boot_id
mount --bind /skew/boot_id /proc/sys/kernel/random/boot_id
failed=0
run() {
	controller=$1 agent=$2 release=$3 refusal=$4
	shift 4
	for test in "$@"; do
		rm -rf /var/lib/kube-neuron && mkdir -p /var/lib/kube-neuron
		name="$controller-controller.$agent-agent.$test"
		echo "== $name"
		mkdir -p "/skew/out/$name"
		if ! SKEW_AGENT=/skew/bin/agent-$agent SKEW_AGENT_EARLIER=/skew/bin/agent-earlier \
			SKEW_AGENT_RELEASE=$release SKEW_WANT_REFUSAL=$refusal \
			SKEW_SMI=/skew/bin/nvidia-smi SKEW_REBOOT=/skew/bin/reboot \
			SKEW_BOOT_FILE=/skew/boot_id SKEW_LOG_DIR=/skew/out/$name \
			/skew/bin/controller-$controller.test -test.run "^$test\$" -test.v -test.count=1 \
			>"/skew/out/$name.log" 2>&1; then
			failed=1
			echo "FAIL $name"
		fi
		grep -E '^(--- |    agent_skew|ok|PASS|FAIL)' "/skew/out/$name.log" || true
	done
}
steps="TestAgentSkewWire TestAgentSkewRefusedReboot TestAgentSkewReboot TestAgentSkewDiagnosticWithoutDCGM"
# shellcheck disable=SC2086 # The test names are words.
run current earlier earlier "" $steps
# shellcheck disable=SC2086
run current current current not_started $steps TestAgentSkewKernelLogAfterUpgrade
run earlier current current "" TestAgentSkewWire
exit $failed
EOF
mkdir -p "$work/out"
status=0
"$DOCKER_BIN" run --rm --privileged -e SKEW_OWNER="$(id -u):$(id -g)" -v "$work:/skew" "$IMAGE" sh /skew/run.sh || status=$?
rm -rf "${OUT_DIR:?}" && mkdir -p "$OUT_DIR" && cp -R "$work"/out/. "$OUT_DIR"/
echo "agent-skew: output in $OUT_DIR"
[[ $status -eq 0 ]] || die "a test failed"
echo "agent-skew: OK"
