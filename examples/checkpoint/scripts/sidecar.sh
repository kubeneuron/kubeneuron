#!/bin/sh
# SPDX-License-Identifier: Apache-2.0

# The checkpoint sidecar: reads KubeNeuron's annotations off this Pod through
# the downward API and turns them into two signals to the trainer, which
# shares the Pod's process namespace (shareProcessNamespace: true):
#
#   advisory  -> SIGUSR1  "checkpoint when convenient; a disruption may follow"
#   request   -> SIGUSR2  "checkpoint now; the deadline is on the Pod"
#
# A request whose deadline has passed is ignored: nobody waits for it any
# more, and it can stay on the Pod after its incident. The node's clock
# decides, so a node whose clock is ahead by more than the wait ignores
# requests that are still open.
#
# After a request, the sidecar waits for the trainer to write its checkpoint
# marker and exit; the Pod leaving is the acknowledgement. It never patches
# anything and never asks for more time: there is nothing to ask.
set -eu

ANNOTATIONS=${ANNOTATIONS:-/etc/podinfo/annotations}
CKPT_DIR=${CKPT_DIR:-/ckpt}
POLL=${POLL:-2}

TRAINER_SCRIPT=${TRAINER_SCRIPT:-/scripts/trainer.sh}

trainer_pid() {
	# The trainer is the one other process in this Pod running TRAINER_SCRIPT.
	for pid in /proc/[0-9]*; do
		pid=${pid#/proc/}
		cmd=$(tr '\0' ' ' <"/proc/$pid/cmdline" 2>/dev/null || true)
		case "$cmd" in
		*"$TRAINER_SCRIPT"*) printf '%s' "$pid"; return 0 ;;
		esac
	done
	return 1
}

value() {
	# Downward API renders annotations as key="value" lines, one per line.
	# Keys hold slashes, hence the | delimiter.
	sed -n "s|^$1=\"\(.*\)\"\$|\1|p" "$ANNOTATIONS" 2>/dev/null | head -n1
}

seconds_of() {
	# 2026-08-05T11:10:13.5Z -> 20260805111013, a number to compare; nothing
	# for a value that is not a UTC RFC 3339 time, the form KubeNeuron writes.
	printf '%s\n' "$1" |
		sed -n 's/^\([0-9]\{4\}\)-\([0-9][0-9]\)-\([0-9][0-9]\)T\([0-9][0-9]\):\([0-9][0-9]\):\([0-9][0-9]\)\(\.[0-9]*\)\{0,1\}Z$/\1\2\3\4\5\6/p'
}

advised=""
ignored=""
while :; do
	incident_adv=$(value 'kubeneuron.io/checkpoint-advisory-incident')
	round=$(value 'kubeneuron.io/checkpoint-advisory-round')
	if [ -n "$incident_adv" ] && [ "$advised" != "$incident_adv/$round" ]; then
		advised="$incident_adv/$round"
		echo "sidecar: advisory for incident $incident_adv round $round (next: $(value 'kubeneuron.io/checkpoint-advisory-next-action')) - asking the trainer to checkpoint when convenient"
		if pid=$(trainer_pid); then kill -USR1 "$pid" || true; fi
	fi
	incident_req=$(value 'kubeneuron.io/checkpoint-incident')
	deadline=$(value 'kubeneuron.io/checkpoint-deadline-at')
	until=$(seconds_of "$deadline")
	if [ -n "$incident_req" ] && [ -n "$until" ] && [ "$until" -lt "$(date -u +%Y%m%d%H%M%S)" ]; then
		# Say it once; a later request has another deadline.
		if [ "$ignored" != "$incident_req/$deadline" ]; then
			ignored="$incident_req/$deadline"
			echo "sidecar: ignoring the request for incident $incident_req: its deadline $deadline has passed"
		fi
	elif [ -n "$incident_req" ] && [ -n "$until" ]; then
		echo "sidecar: request for incident $incident_req, deadline $deadline - asking the trainer to checkpoint now"
		if pid=$(trainer_pid); then kill -USR2 "$pid" || true; fi
		# Wait for the marker, then let the trainer finish; the Pod exiting is
		# the acknowledgement KubeNeuron reads.
		while [ ! -f "$CKPT_DIR/checkpoint.done" ]; do
			sleep 1
			if ! trainer_pid >/dev/null; then break; fi
		done
		# Say only what was seen: the marker, or a trainer that left without it.
		if [ -f "$CKPT_DIR/checkpoint.done" ]; then
			echo "sidecar: checkpoint written; exiting so the Pod can acknowledge by leaving"
		else
			echo "sidecar: trainer left without writing the checkpoint marker; exiting so the Pod can acknowledge by leaving"
		fi
		exit 0
	fi
	# When the trainer has finished on its own, there is nothing left to do.
	if ! trainer_pid >/dev/null && [ -f "$CKPT_DIR/trainer.exited" ]; then
		exit 0
	fi
	sleep "$POLL"
done
