# Troubleshooting

Symptom-first. `<ns>`/`<name>` are your installation namespace and root
object name.

## When an incident cannot identify the cloud instance

Run `kubeneuronctl incidents show <id>` and read the reason for
`provider-recovery-unavailable`. If no cloud provider is configured, set
`spec.cloud.provider` as described in the [installation guide](install.md).
If the incident has no matching instance, check the Kubernetes node's provider ID
and the controller's access to the Kubernetes Node. Before authorization, the controller checks
again in about a minute, or later when checks for other incidents come first, if it recorded the node UID when the incident opened.
A successful match to that same UID appears in the audit as
`cloud-instance-matched`; the boot ID is recorded at match time. The incident
continues under its original policy. If the node was re-created under the same
name after the incident opened, the incident ends by itself as `SUPERSEDED`
(audit action `node-recreated-outside`), and a fault reported again opens a new incident.
If the reason instead names the resolve command, the incident stays held
and KubeNeuron does not match it again by itself. This is so when the
incident has no node UID from its opening, and when it was authorized
before a match: KubeNeuron then cannot show that the machine it finds now
is the one that was approved. Read `kubeneuronctl incidents show <id>`,
check the machine with the cloud provider and repair it there if needed.
Run `kubeneuronctl resolve <id> --actor <who>` only after the fault and any
cloud work still under way for the machine are dealt with. A fault
reported after that can open a new incident, with a fresh lookup.

## The root KubeNeuron is not Ready

```sh
kubectl get kubeneuron <name> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

- `ConfigurationValid=False` — the message can name the offending object
  and field. When it ends `could not be validated. Check the operator log
  for details.` or says `Configuration validation failed. Check the
  operator log for details.`, the operator log has the error
  (`kubectl -n kube-neuron logs deployment/kubeneuron-operator`).
  Validation is deliberately fail-closed (unsupported modes, label
  matchers, credential refs, reboot without approval…). Fix the CR; the
  operator requeues automatically.
- A `Warning` Event with the reason `ReconcileConflict` for the KubeNeuron
  object, in the `default` namespace — the operator could not apply a
  change because of a write conflict on 20 passes in a row:
  `The operator could not apply a change because of a write conflict on 20 consecutive passes. It keeps retrying. Check the operator log for the last conflict.`
  The operator asks for this Event once for such a row of conflicts, and a
  pass without a conflict or a restart of the operator starts the count
  again. Kubernetes can drop an Event, so its absence does not say that
  there is no conflict.
- `Ready=False/ReconciliationFailed` with an ownership message — a
  pre-existing object with a managed name is not owned by this
  installation. The operator does not adopt it; rename or delete the
  collider. The one exception is the state PVC: an orphaned claim whose
  retain-state annotations name this installation is adopted by a new root
  of the same name.
- Readiness waits on the PVC: it must be Bound, at requested capacity, with
  no resize in flight — check `kubectl -n <ns> describe pvc`.
- `Ready=False/RuntimeUnavailable` and the controller Pod is in
  `CrashLoopBackOff`, with a controller log that says the notification webhook
  token file is empty when the controller starts: the Secret named in
  `spec.notifications.webhook` has a `token` key with no value. Put the token
  into the key, or remove the key if the receiver requires no token. No restart
  command is needed: the controller starts at its next restart, which
  Kubernetes delays with growing pauses of up to five minutes. If the key is
  emptied while the controller runs, it keeps sending the token it read before
  and logs a warning.

## The operator upgrade stalls or observability Pods stay Pending

For a stalled operator upgrade, use the namespace of the operator Deployment
for `<ns>`. For a pending observability Pod, use the installation's runtime
namespace. Take the Pod name from the `NAME` column in the first command,
then read the Events section in the second.

```sh
kubectl -n <ns> get pods --field-selector=status.phase=Pending
kubectl describe pod <pending-pod-name> -n <ns>
```

A `FailedScheduling` event that says `Too many pods` means a node the scheduler considered has reached its Pod
limit. This was seen once on an EKS cluster during an operator upgrade.

On EKS with the Amazon VPC CNI, the limit depends on the EC2 instance type
and networking configuration, as AWS documents. See
[Check Pod capacity on system nodes](cloud-aws.md#check-pod-capacity-on-system-nodes).
Choose an instance type with a higher Pod limit or add another untainted node
where the pending Pod can run. Allow room for the new operator Pod during
the rollout as described in the
[installation requirements](install.md#nodes-without-gpus-for-the-operator-and-the-controller).

## Agent pods are Running but not Ready

Readiness = a durable controller registration acknowledgment in the last
90 s. In order:

1. Controller up? `kubectl -n <ns> logs deploy/<name>-controller`
2. TLS: agent logs showing certificate verification errors → wrong CA
   bundle or an expired leaf.
3. `401` on registration → the token was not accepted: wrong audience, or
   not a valid projected token. `403` on registration → the certificate or
   the Pod binding was refused: a leaf valid for more than 100 days, a URI
   SAN that does not match
   `spiffe://kubeneuron.io/installation/<ROOT_UID>/agent` (did you recreate
   the root? the UID changed), an unexpected ServiceAccount, or a Pod that is
   not a running agent Pod of the installation's DaemonSet. The agent log
   shows only the status code, and the controller does not log which check
   failed; `kubeneuron_auth_failures_total{api="agent"}` counts the
   refusals.
4. A first `403` right after a rollout is normal (token projection racing
   the first heartbeat); it must clear within one 30 s retry.

## An agent Pod restarts with exit code 78 or 79

With host tooling set in `spec.agent.hostTooling` and node-level actions on,
the agent reads the GPUs with nvidia-smi from the host tooling. In the two
cases below it does not start, and the kubelet restarts it, with growing
pauses between restarts.

- Exit code 78 (`SMIMissing`): the agent could not find nvidia-smi in the
  host tooling, and the node's PCI bus shows an NVIDIA GPU or cannot be read.
  Check that nvidia-smi is on that node in the directory that
  `spec.agent.hostTooling.binDir` names (`/usr/bin` by default).
  The setting is the same for every node of the installation: if this node's
  image differs from the others, keep the agent off the node with
  `spec.agent.nodeSelector`; otherwise correct `spec.agent.hostTooling`.
- Exit code 79 (`DriverUnavailable`): the agent found nvidia-smi but could
  not read the NVIDIA GPUs with it. The agent starts once nvidia-smi can read
  the GPUs. If it keeps restarting, check the NVIDIA driver on the node.

Where it shows:

- `kubectl -n <ns> describe pod <agent-pod>`: the last state of the `agent`
  container, with the exit code and a one-line message of the agent. Agents
  of earlier releases write no message.
- `kubeneuronctl readiness <node>`: `Blocked` with `AgentStartRefused`, the
  required action `fix_host_tooling` or `check_nvidia_driver`, and the cause.
  The controller reads the exit codes at most once a minute.
- The panel and `kubeneuronctl`: the node's card on the Overview page and the
  **Agent last seen** column of the Fleet page say
  `agent does not start: no nvidia-smi in host tooling` (78) or
  `agent does not start: nvidia-smi could not read the GPUs` (79), with a
  link to the Readiness page, which says the same under the node's state and
  the cause in full, with what to do, among its reasons. `kubeneuronctl nodes`
  says it after the heartbeat age, and the `kubeneuronctl readiness` table
  after `AgentStartRefused`.
- The `GPUVisibility` condition: reason `SMIMissing` or
  `DriverUnavailable` and the number of nodes with that cause; `False`
  while other agents report GPUs, `Unknown` while no agent reports. Where agents on some nodes exit with 78 and on
  others with 79, it names `SMIMissing` and counts only those nodes.
- The nodes: the Pods of every agent DaemonSet, the journal variants
  included, carry the label `kubeneuron.io/agent=true`; those that restart,
  in `CrashLoopBackOff` or with a growing `RESTARTS` count, show their node
  in the `NODE` column of `kubectl -n <ns> get pods -l kubeneuron.io/agent=true -o wide`.
- `kubectl -n <ns> logs <agent-pod> --previous`: for code 78 the path where
  the agent looked for nvidia-smi, for code 79 the error of nvidia-smi.
- The `agent-down` incident that the `KubeNeuronAgentDown` alert opens for
  the node: its notification, its detail (`kubeneuronctl incidents show <id>`,
  the panel) and its hand-over when it keeps coming back say that the agent
  on this node does not start, with the cause and what to check. Its
  evidence names the cause, and its fault location stays `unknown`.
- Another incident's GPU step on the node that goes to a person: a reset
  held past the deadline for the device information says that the step did
  not run because the agent there does not start. A step whose answer was
  lost, or a verification that could not confirm recovery, gives the same
  cause as the reason.
- An incident whose playbook has a step that runs through the agent, on a
  node whose agent exits with code 78: the incident waits before that step
  and says so in its audit trail (`agent-start-held`), with the time when it
  goes to a person. Once the agent's Pod has not been ready for 15 minutes,
  and the kubelet has restarted the agent at least three times, the incident
  goes to a person (`NEEDS_HUMAN`) and does not move on to the next playbook:
  a replacement node from the same image would have the same host tooling.
  Before the first step nothing is cordoned or drained by the incident, so
  the node may stay schedulable with its fault until a person acts; at a later step the
  hand-over says what the incident's earlier steps did to the node. An agent
  that starts meanwhile lets the playbook go on. The global pause and a
  node's pause hold the incident first, and so does a maintenance window
  before an approval is asked; a playbook without
  agent steps, a dry-run incident and code 79 are handled as before, and so
  is a node whose agent Pods the controller cannot read, or which has none
  or two of them. Seen on a kind cluster before the first step: the wait,
  then the hand-over 15 minutes after the agent's Pod became not ready, with
  the node not cordoned.

Where the controller cannot read the exit codes, the texts of an incident
are as before. While an updated agent restarts, the agent update stops on the remaining
nodes of its DaemonSet (see [Agent updates](operations.md#agent-updates)).
Checked in unit tests; it has not run on a live cluster.

## An incident is stuck

`kubeneuronctl incidents show <id>` — the audit trail states the reason in
plain text. For a step that is held, a `waits:` line shows the latest hold
recorded and when it was recorded; it can be printed only while the incident
is in `OPEN` or `EVALUATING`, or waits in `AWAITING_APPROVAL` with a round
that was not rejected or, for a wait for the impact preview's turn, with no
numbered round yet, or, for a hold on a repeat of the delete or resize of a
replacement already under way, is in `EXECUTING`. The line can
stay for a time after its hold has ended; the recorded time shows how old the
entry is. Common holds (a check made in turns can wait for a later pass; a
running step can be waiting for the node or its agent, and the `NEEDS_HUMAN`
cases below wait for `kubeneuronctl resolve`):

| Stuck in | Likely hold |
|---|---|
| `OPEN` or `EVALUATING` with a `waits:` line | the line names the hold, such as the wait for the next report of the node's agent after a metric alert, the global pause, a per-node pause (`GPUNodeConfig`), an open maintenance window, a cooldown, a concurrency limit, accelerator health that is not read yet or another repairer's taint, a check on the node that cannot answer yet, or a wait of a cloud-interruption step |
| `EVALUATING` or `AWAITING_APPROVAL` with `waiting for its turn to prepare the impact preview` in the `waits:` line | KubeNeuron has not asked for approval of the step in a new round yet: there is no round to decide, `approve` and `reject` are refused, and no approval deadline runs. The request can be made on a later pass; this wait has no time limit. An approval of the round before stays recorded |
| `EVALUATING` or `AWAITING_APPROVAL` with `agent-start-held` | the node's agent does not start for missing nvidia-smi (exit code 78); see [An agent Pod restarts with exit code 78 or 79](#an-agent-pod-restarts-with-exit-code-78-or-79) |
| `AWAITING_APPROVAL` | nobody decided; check Slack/panel; a `waits:` line names a hold that was recorded for the step, and after an approval the controller checks the step again before it runs it; after the deadline check `NEEDS_HUMAN` for a node already changed, or `EXPIRED` for an untouched node |
| `AWAITING_APPROVAL` with an approved round | the step was approved and is held: the `approval:` line says that the round was approved and when, and by whom when the audit entry is found, says that the step has not started yet and names `kubeneuronctl resolve <id>`; the `waits:` line names the hold, which can be the wait for the impact preview's turn before a new round |
| `OBSERVING` | below the policy threshold — that's the design |
| `NEEDS_HUMAN` | ladder exhausted, flap quarantine, or a rejected approval; fix the node, then `kubeneuronctl resolve <id>` |
| `NEEDS_HUMAN` with the cause `agent_does_not_list_gpu`, `agent_lists_no_gpu`, `no_agent_report` or `alert_names_no_gpu` | only a metric alert reported the fault, and KubeNeuron could not check with the node's agent that the node has the GPU the alert names, or the alert names no GPU; this incident started no step. The notice says what to check and how to go on; then `kubeneuronctl resolve <id>` |
| `NEEDS_HUMAN` with `verify-evidence` | a real incident could not be verified: no fresh agent heartbeat arrived after the last step ended, or — on a node an `AcceleratorRuntimeProfile` selects — the agent never posted a fresh accelerator report stamped by the agent more than a minute after it (check its logs). A node **no** profile selects can verify without a report when its identity and its heartbeat pass. Fix the agent, then `kubeneuronctl resolve <id>`. With the cause `the node identity could not be confirmed`, the controller could not match the Node of that name, the agent's registration or its accelerator report to the node UID the incident recorded, or could not rule out that another incident's replacement accounts for the Node: check whether the node was registered again under the same name and check it for the fault yourself, then `kubeneuronctl resolve <id>` |
| `EXECUTING` for very long | a drain honoring PDBs, or (non-dry-run) an action waiting for the agent — check the actions queue and agent logs |

## Signals arrive but no incident opens

- Unknown XID / alertname: only cataloged codes open incidents; extend via
  `GPUSignalMapping`. The raw event is still archived in the `events`
  table.
- Alert path: node identity comes from `node`/`Hostname` labels (falling
  back to port-stripped `instance`); if these don't match agent-registered
  node names you get *two* incidents, not none — fix your relabeling.
- An incident opens and no step starts: a metric alert alone starts a step
  only after the next report of the node's agent lists the GPU that the
  alert's `UUID` label names. This also holds for an alert name that a
  `GPUSignalMapping` maps. Until that report the incident waits, about five
  minutes, and then goes to a person; the incident of an alert without a
  `UUID` label goes to a person at once. An incident whose playbook only
  observes is not checked in this way. See
  [An incident is stuck](#an-incident-is-stuck).
- Queue overflow: check `kubeneuron_signals_dropped_total` — critical
  signals wait briefly for space, others drop with a counted log line.

## Duplicate or missing remediation after restarts

The agent single-flights actions and records each one in a crash-safe
action journal: intent is persisted before a side effect starts and the
outcome before it is reported, so a crash between dispatch and result
recovers as a conservative *outcome unknown* rather than a second firing.
`executionMode: Enabled` remains off by default and confined by
`spec.safety.destructiveExecution`. Capture the incident audit trail and
agent logs to establish what actually ran on an outcome-unknown action.

## The agent exits because its action journal cannot be read

The agent records each node-level step that it receives, starts and finishes
in its action journal, `/var/lib/kube-neuron/actions.jsonl` on the node. When
it starts, it reads the whole journal, so that it does not run again a step
that an earlier run of the agent started. If a line cannot be read, or is not
a record that can follow the lines before it, the agent does not start. It
leaves the file as it is, and its log ends with a `fatal` error that names the
file and the line, at every start:

```text
opening action journal: line 3 of /var/lib/kube-neuron/actions.jsonl cannot be read: invalid character 'x' looking for beginning of value; see "The agent exits because its action journal cannot be read" in docs/troubleshooting.md
```

The kubelet keeps restarting the agent. Read the error in the log of its
previous start: `kubectl -n <ns> logs <agent-pod> --previous`, where
`kubectl -n <ns> get pods -l kubeneuron.io/agent=true --field-selector spec.nodeName=<node>`
names the agent Pod of the node.

After an upgrade from an earlier version, the agent may log `recovered action
journal lines` once, with line numbers: when a full disk cut a record short,
earlier versions wrote the next record on the same line. The agent reads such
a line, writes the journal again with one record per line and starts. A step
that was running when the agent stopped is reported to the controller as
outcome unknown and is not run again.

The agent does not guess what a line that it refuses held. Do not delete the
line. Without its journal, the agent runs again a step that the controller
gives it again. Move the file aside only when the controller no longer gives
the agent a step that it started:

1. List the incidents of the node: `kubeneuronctl incidents --node <node>`. Go
   on when each of them is `NEEDS_HUMAN`, `RESOLVED`, `EXPIRED` or
   `SUPERSEDED`: the controller does not give a step of such an incident to an
   agent again. An `agent-down` incident does not stop you either: it only
   says that the agent stopped, gives the agent no step, and closes by itself
   when the agent is back. A step of an incident in another state can be given
   to the agent again when its lease ends, while the incident still runs that
   step; an action of a step that the incident no longer runs is withdrawn, and
   the withdrawal is recorded in the audit trail. Wait until such an incident
   reaches one of these states, and do not move the file before that: a GPU
   reset that the agent does not answer, for example, goes to a person as
   `NEEDS_HUMAN` when the step's time runs out. Resolving an open incident also
   stops its steps, and KubeNeuron then no longer handles its fault; decide
   that for the incident itself, not to free the journal.
2. On the node, move the journal aside and keep it with the incident history:
   `sudo mv /var/lib/kube-neuron/actions.jsonl /var/lib/kube-neuron-actions.jsonl`.
   Restrict access to any copy of the journal: it can contain per-action lease
   tokens.

An incident that opens on the node after you listed them is a new one; its
steps are not repeats.

At its next start, the agent begins with an empty journal. The agent Pod
becomes Ready; check it with the `get pods` command above.

Checked in unit tests, on SQLite and PostgreSQL for which steps the controller
gives again. Seen on a kind cluster without NVIDIA GPUs, with the commands of
this section and the `mv` run as root: the agent's exit at each start on a line
that is not a record, an `agent-down` incident of the node, and after the move
the agent Pod Ready again and that incident closed by itself.

## Metrics/panel/CLI return 401 or 503

`503 operator API disabled` — the controller has no `-api-token-file`.
`401` — wrong token (constant-time compared; no partial match hints).
`/metrics` and `/healthz` never require tokens; operator API routes take the
API token, a panel session, or, with `-api-authn-kubernetes`, a Kubernetes
token checked by TokenReview and RBAC on the KubeNeuron object; the
Alertmanager webhook requires its distinct webhook token in
an operator-managed installation, and agent routes use mTLS plus Pod-bound
identity.

The controller keeps panel sessions in memory, so a restart of the
controller ends them all. See [Signing in to the panel](operations.md#signing-in-to-the-panel). Setting or removing
`spec.agent.hostTooling.dcgmiPath` restarts it, and so does giving or taking
back the operator permission for node-level actions while
`spec.safety.nodeLevelActions` is on. Seen on a kind cluster.

## A GPU health check fails, is blocked or times out

A Quick or Extended health check runs the DCGM diagnostic that you installed
on the node and records what came back. Its result is a record only: it does
not open or change an incident and does not start a repair. No outcome on this
page says that a GPU is faulty, and none says that a GPU has no fault.

### Read the result

`kubeneuronctl health-check show <id>` prints the record of a check as JSON.
`kubeneuronctl health-check list` prints the recorded checks, up to 10,000 of
them; when more remain, it says so on standard error. Read these fields:

- `state`: `completed`, `failed`, `blocked`, `timed_out`, `cancelled` or
  `queued`.
- `outcome`: KubeNeuron's own text about how the check ended.
- `decision.reason_codes`, `decision.explanation` and
  `decision.required_actions`: for a `blocked` check, why the request was
  refused and what to change.

`kubeneuronctl health-check <node> --profile Quick --reason <text>` asks for a
new check and prints its record in the same form. When it prints the record,
it exits 0, also for `failed`, `blocked` and `timed_out`, so a script reads
`state` and not the exit code. The panel's Health checks table shows the state
and the outcome; it does not show the reason codes or the required actions as
separate fields.

### `failed`: DCGM named a failed test

The outcome is `DCGM's <test> test failed`,
`DCGM tests failed: <a>, <b> and <c>`,
`DCGM tests failed: <a>, <b> and <n> more`, `a DCGM test failed` or
`<n> DCGM tests failed`. It says that DCGM's result names those tests as
failed in this run. It does not say which GPU, and it does not say that the
GPU is faulty. KubeNeuron names a test only when the name is on its own list;
otherwise it gives the count.

What to do next:

1. Look up the test in NVIDIA's DCGM documentation to see what it exercises.
2. See what else KubeNeuron reads from the node:
   `kubeneuronctl health --node <node>` and `kubeneuronctl readiness <node>`.
3. If you decide that the node needs a repair, send a manual signal:
   `kubeneuronctl remediate <node> --class <problem-class> --actor <who>`. The
   controller can open an incident from it, or add it to an open incident for
   the same node and problem class. KubeNeuron does not do this from a health
   check result.

If the outcome begins
`DCGM's software test failed: DCGM reported that persistence mode is disabled`,
or says that the diagnostic completed on a second run without DCGM's
persistence-mode requirement, read
[GPU persistence mode and DCGM's software test](operations.md#gpu-persistence-mode-and-dcgms-software-test).

### KubeNeuron has no reading of the diagnostic result

| Outcome begins | State | What it says |
|---|---|---|
| `diagnostic ended without an error, but KubeNeuron has no passing reading of its result` | `completed` | The diagnostic command ended without an error. It does not say that any DCGM test passed. |
| `diagnostic failed and its result could not be read: the DCGM client on this node has no JSON output for diagnostics` | `failed` | The DCGM client on the node answered `dcgmi diag --help` without listing `--json`, so the diagnostic ran without JSON output, and it failed. Use a DCGM version that has it, then run the check again. |
| `diagnostic failed and its result could not be read on this node` | `failed` | The diagnostic command failed, and its output could not be read as DCGM's result. |
| `diagnostic failed and its result could not be read; the agent's latest report shows DCGM reading persistence mode off` | `failed` | As the row above, on a node whose agent reports persistence mode off. It does not say that this caused the failure. See the persistence-mode section linked above. |
| `diagnostic action failed and KubeNeuron has no reading of its result` | `failed` | The agent reported a failure, refused the action or never learned how it ended. |
| `diagnostic capability is unsupported by the reporting agent` | `failed` | The agent's answer says that the diagnostic is not supported. See the agent's log as below. |
| `the DCGM diagnostic did not start: the agent has no DCGM client` | `failed` | Nothing ran. Set `spec.agent.hostTooling.dcgmiPath` as the outcome says. |

After their first sentence, the three outcomes that begin
`diagnostic failed and its result could not be read` say
`KubeNeuron could not identify the failed test.` This holds for Quick and
Extended health checks. It does not say that no test failed, and it is not
a finding about the GPU.

No KubeNeuron command or API route shows the raw output of a health check's
diagnostic. To see more, you need access to the node:

- The agent's log. The lines about a check carry its ID:
  `kubectl -n <namespace> logs <agent-pod> | grep <health-check-id>`, where
  `<agent-pod>` is the KubeNeuron agent Pod on that node.
- The agent's action journal on the node,
  `/var/lib/kube-neuron/actions.jsonl`, in the record whose action ID is the
  health check's ID. The file belongs to root and has mode 0600, and the
  agent's image has no shell, so read it as root on the node. The record can
  be absent, and what it holds is limited: see
  [the paragraph on raw output in Operations](operations.md#remediation-intelligence-and-autonomy)
  and [Data and privacy](data-and-privacy.md). The output can hold device
  identifiers, such as GPU UUIDs; treat a copy of it as you treat the node's
  logs.

### `timed_out`

- `The agent was not given this check before its deadline`: nothing ran on the
  node. Check that the agent reports, `kubeneuronctl health` or
  `kubeneuronctl nodes`, column `AGENT LAST SEEN`, then run the check again.
- `The controller issued this check but received no result before the deadline`:
  the agent took the check and sent no result in time. This does not say
  whether the diagnostic ran. Look in the agent's log as above.
- If the outcome goes on with
  `If the agent reports a result before <time>, it is kept with this check as late_result`,
  or with the same words and `while it still holds this check's action` in
  place of the time, the agent still holds the check. While it does, another
  Quick or Extended check for the node is `blocked` with
  `SharedOwnershipConflict`; the explanation names the check.

A result that the agent reports while it still holds the check is kept in the
check's `late_result` field. `kubeneuronctl health-check show <id>` prints the
field in its JSON and, on a terminal, also a line that begins `LATE RESULT:`;
the panel's Health checks table shows it under the outcome as
`Late result: …`. The check's state stays `timed_out`: a script that reads
`state` does not see a late result unless it also reads `late_result`.

### `blocked`: the request was refused before anything ran

The outcome names one reason code and gives its explanation. Only the first
reason that applies is given, so after you remove it the next request can be
refused for another one. The word before the reason code in the outcome can be
`Blocked`, `Unknown` or `ObservedOnly`; the check's state is `blocked` in each
case. A Passive check runs nothing on the node and is not `blocked`.

| Reason | What it means for a health check | What to do |
|---|---|---|
| `HealthCheckDryRun` | The installation is in DryRun. | The explanation names the setting that the check waits for. |
| `HealthCheckPaused`, `HealthCheckNodePaused` | Automation is paused, for the installation or for the node. | Follow the explanation. `kubeneuronctl status` shows whether the installation is paused. |
| `MaintenanceWindowClosed` | An Extended check runs only while a maintenance window is open for the node. | Run it while a window is open, or run a Quick check. |
| `SharedOwnershipConflict` | An earlier health check, an incident or an unfinished action holds the node. | The explanation names the earlier check when that is the holder; otherwise see `kubeneuronctl incidents --node <node>`. |
| `IncidentConflict` | An incident for the node is not closed: its state is not `RESOLVED`, `EXPIRED` or `SUPERSEDED`. | While that is so, KubeNeuron refuses a Quick or Extended check for the node. The output of the incident's own diagnostic steps is in `kubeneuronctl incidents show <id> --details`. |
| `RuntimeNotReady` | The agent's latest report does not show a GPU runtime and a DCGM client that the check can use, or the installation does not permit node-level actions, so the agent has no DCGM client. | Follow the explanation and the required action. |
| `NoHealthyAgent`, `EvidenceStale` | KubeNeuron has no current report from the node's agent. | Check the agent Pod on the node and its log. |
| `SnapshotIncomplete` | KubeNeuron has no full record of the node itself. | Follow the explanation. |
| `ProfileMismatch`, `DriverUnsupported` | No AcceleratorRuntimeProfile selects the node, more than one does, or the node does not match its profile; for `DriverUnsupported`, the profile does not allow the node's driver or runtime version. | Follow the explanation; see [Accelerator runtime profiles](accelerator-runtime-profiles.md). |
| `TopologyUnqualified` | A GPU on the node is partitioned, or KubeNeuron could not verify that it is not. The diagnostic needs a GPU that is not partitioned. | Follow the explanation. |

A check can be refused with a reason code that is not in this table. Each
refusal carries its explanation in `decision.explanation`.

### The command ends with an error and no check is recorded

The CLI exits with a nonzero code and prints the controller's refusal.
`diagnostic concurrency limit reached for node "<node>"` means that another
Quick or Extended check for that node is still `queued`: see
`kubeneuronctl health-check list`.
`fleet diagnostic concurrency limit reached (10)` means that ten checks are
`queued` in the installation. A `403` on an Extended check names the roles
that the check needs: see
[Roles for Extended health checks and autonomy approvals](operations.md#roles-for-extended-health-checks-and-autonomy-approvals).

### A diagnostic step of an incident failed

This section is about health checks that you ask for. A diagnostic step that a
playbook runs for an incident is not a health check: its record is in the
incident's audit trail, and `kubeneuronctl health-check list` does not print
it. `kubeneuronctl incidents show <id>` prints KubeNeuron's own sentence for
the step. `kubeneuronctl incidents show <id> --details` also prints any detail
that KubeNeuron saved for the step. For a step that failed, the detail can
say the same as that sentence. The error the controller received is then
in the controller log: search the log for the incident ID and the step
(fields `incident` and `step`). The line can name an account, a role or a
request ID, so read it before you share it. The `--details` option needs
the operator API token, or a
Kubernetes token with `get` on the subresource `kubeneurons/diagnostics` of
the installation: see
[Details in the audit trail](reference-api.md#details-in-the-audit-trail).

The outcomes on this page are checked in unit tests. Except for the
persistence-mode outcome described in
[GPU persistence mode and DCGM's software test](operations.md#gpu-persistence-mode-and-dcgms-software-test),
the failure outcomes have not been produced with a real DCGM on a real GPU.

## Collecting evidence for a bug report

```sh
kubectl -n <ns> logs deploy/<name>-controller --since=1h > controller.log
kubeneuronctl incidents show <id> > incident.txt
```

If the vendor asks for a SQLite snapshot, follow the
[online backup instructions](operations.md#sqlite-workflow-store-backup-and-restore)
to save it on your machine.

Include the root's `status.conditions`, the compiled config digest, and
binary versions (`--version`).

## Automatic replacement waits for profile qualification

Check the policy's `QualifiedProfilesResolved` condition and the REPLACEMENT column in `kubeneuronctl pools` for missing profile names. Create the referenced AcceleratorRuntimeProfile for the same installation or correct the policy. At incident time, exactly one profile must match the node labels and incident vendor, and the policy must list it in `spec.automatic.qualifiedProfiles`. Manual approval authorizes the current step. A later step may ask again. A ladder that restarts the node through the cloud API waits the same way.
