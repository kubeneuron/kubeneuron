# kubeneuronctl reference

The operator CLI is a thin client over the [REST API](reference-api.md).

## Connection

Commands that connect to the controller accept these options.

| Flag | Default | Meaning |
|---|---|---|
| `--server` | `http://localhost:8080` | controller public URL (use `https://` with `spec.tls.publicServerSecretRef`) |
| `--token` / `--token-file` / `KUBENEURONCTL_TOKEN` | — | operator API bearer token (prefer the file or env form); when more than one is set, `--token-file` is used, then `--token`, then `KUBENEURONCTL_TOKEN` |
| `--ca-file` / `KUBENEURONCTL_CA_FILE` | — | PEM file with the CA that signed the controller's `https://` certificate; added to the system roots, not replacing them |

In-cluster, port-forward first:
`kubectl -n <ns> port-forward svc/<name>-controller 8080:8080`.

If the HTTPS endpoint in `--server` uses a private CA, pass its PEM certificate with `--ca-file kubeneuron-ca.crt` or set `KUBENEURONCTL_CA_FILE` to the file path. The CLI trusts this CA in addition to the system roots. If the Secret named by `spec.tls.publicServerSecretRef` includes the issuing CA in `ca.crt`, copy it with the command below. Otherwise, obtain the CA certificate from whoever manages TLS for that endpoint. kubeneuronctl has no option to skip certificate verification.

```sh
(
  ca_tmp=$(mktemp ./kubeneuron-ca.crt.XXXXXX) || exit 1
  trap 'rm -f "$ca_tmp"' 0
  kubectl -n <namespace> get secret <secret-name> \
    -o go-template='{{with index .data "ca.crt"}}{{. | base64decode}}{{end}}' > "$ca_tmp" || exit 1
  if [ ! -s "$ca_tmp" ]; then
    echo "The Secret has no CA in ca.crt. Obtain the issuing CA from your TLS administrator." >&2
    exit 1
  fi
  mv -f "$ca_tmp" kubeneuron-ca.crt
)
```

## Commands

For the published rc.2 CLI, see the [version-matched reference](https://github.com/kubeneuron/kubeneuron/blob/v1.0.0-rc.2/docs/reference-cli.md).
On kind with rc.2, `health` accepted a node via `--node` and the incident
list accepted the state filter. Fleet `readiness` printed `NODE`, `STATE`
and `REASONS`. Single-node `readiness` printed JSON.

On the same controller, a locally built pre-release CLI also accepted a positional
node for `health`, node and class filters for incidents, and the
`readiness --json` flag. It added the fleet `PROFILE` column and a store
retention section to `status`. To see the retention periods and the pause
actor and time, use a controller that reports them. The rc.2 controller
omitted them.

With nothing to list, `kubeneuronctl nodes`, `pools`, `readiness` and `runtime-contracts coverage` print one line that says so instead of a bare header. When no node has GPUs, `readiness` prints only its line about nodes with no GPUs.

A command that reads one object from the controller refuses an answer that is empty, is `null` or lacks that object: it prints `<METHOD> <path>: the answer holds no <object>; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered` as an error and nothing else. `<path>` is the path of the request without its query string. We know of no case where a KubeNeuron controller answers these commands that way; a proxy or another server at the controller's address can. `status` does not refuse a version answer that is empty, `null` or `{}`: it prints `controller: version not reported`. A list command refuses, with the same error, an empty answer and an answer of another shape than it reads. It reads `null` as an empty list, and `{}` as an empty list where the answer is an object that holds the list; `health` refuses both. It skips a `null` entry in a list. `audit-events` and `runtime-qualifications list` print the answer as it came and end with `EOF` on an empty one; `readiness --json`, `candidates list`, `health-check list`, `simulate list` and `autonomy list` print a `null` entry as it came.

The errors of `kubeneuronctl` that name a request — an error answer of the controller, the `cause:` line and a transport error — name its path or URL without the query string, which can carry the actor's name and the values of other flags, and without a user name given in `--server`.

| Command | Purpose |
|---|---|
| `kubeneuronctl status` | fleet health summary: controller version, pause state, holds, lost notifications, incident counts, store retention, GPU inventory; see [Status output](#status-output) |
| `kubeneuronctl pools [--json]` | Show replacement policy, replacement availability and add-first availability for each accelerator pool on AKS, EKS and GKE before an incident, as a `POOL`, `CLOUD`, `ACCELERATOR NODES`, `REPLACEMENT POLICY`, `CHECKED (UTC)`, `REPLACEMENT`, `ADD-FIRST` table: `ACCELERATOR NODES` is the number of accelerator nodes in the pool and `CHECKED (UTC)` the time of the last check, or `—` before the first. REPLACEMENT: whether KubeNeuron can replace a node in this pool at all; ADD-FIRST: whether it can add the new node before removing the old one. A reason that holds every replacement, such as EKS node auto repair, a permission or a missing provider, appears in REPLACEMENT, and ADD-FIRST shows `see REPLACEMENT`. Availability reflects the pool configuration at its last check. REPLACEMENT also reports why Automatic would wait for approval. No note here means these checks found nothing; the incident's class is checked only when an incident opens. JSON exposes missing profile names in `missing_qualified_profiles` and qualification reasons in `automatic_qualification_reasons`. For EKS and AKS, JSON includes `zones` when the provider check reads the configured zones, including zones with no current nodes. On multi-zone GKE Standard pools, use RemoveFirst. For EKS and AKS, multi-zone add-first requires every applicable AddFirst policy to select `AnyPoolZone`. The cloud determines capacity for the extra node when it receives the request. ADD-FIRST shows the last request for a new node that the cloud refused for lack of capacity or quota in the last 7 days, with its time and reason (JSON: `last_capacity_refusal`, with `reason` and `at`); a later replacement in the pool that succeeds clears it, and it does not mean that the next request is refused too. The leader checks a pool again ten minutes after its last check, so a change made outside KubeNeuron can take that long to show; JSON `checked_at` gives the time of the last check. A pass of the leader starts every ten seconds and checks at most four pools; a pool beyond those four waits for a later pass. On AKS, the leader checks a pool sooner while it shows a tag no replacement owns, after a replacement there ends, and when a replacement there finds the pool's tags otherwise than the table shows them (see [When a pool needs an operator](cloud-azure.md#when-a-pool-needs-an-operator)). On AKS, when the last check could not read the pool's tags, REPLACEMENT shows `tags: unknown` and why, until the next check (JSON: `tags_read: false` and `tags_unread_reason`). A read failure shows `unknown` with a reason. A confirmed restriction shows `unavailable`. A pool with policy `none` shows `not applicable — no remediation policy replaces these nodes`. A missing provider shows `unknown — no cloud provider configured` in REPLACEMENT. With `RemoveFirst` the add-first check is `not required`; REPLACEMENT is still checked. With policy `none`, REPLACEMENT shows `—`. REPLACEMENT also shows each remove-first replacement in the pool whose resize is held, from its incident record (JSON: `replacement_held`). With `mixed`, applicable policies use different replacement orders depending on fault class and accelerator vendor, so the row includes the add-first assessment. |
| `kubeneuronctl nodes` | registered nodes as a `NAME`, `PLATFORM`, `GPUS`, `PAUSED`, `AGENT LAST SEEN` table: `GPUS` is the number of GPUs the controller knows on the node, `PAUSED` is `true` while automatic actions on the node are paused for maintenance, and `AGENT LAST SEEN` is the heartbeat age, for example `42s ago`, or `never`; where the controller names why a node's agent does not start, `AGENT LAST SEEN` says so after the heartbeat age: `(agent does not start: no nvidia-smi in host tooling)` or `(agent does not start: nvidia-smi could not read the GPUs)`. A controller of v1.0.0-rc.2 or earlier names no cause |
| `kubeneuronctl nodes topology <node> [--json]` | one node's read-only device topology classification (`GET /api/v1/nodes/{node}/topology`): a two-column list with one line each for `NODE`, `TOPOLOGY`, `DEVICE ACTIONS`, `ATTRIBUTION`, `REASONS`, `DRA`, `OBSERVED AT`, `INPUTS DIGEST` and `VERSION`, the label and then its value, or the full `topology-classification/v1` document with `--json`. `TOPOLOGY` is one of `whole-device`, `mig`, `time-sliced`, `dra-managed`, `mixed`, `unknown`, `none` (a node with no accelerator detected); `DEVICE ACTIONS` is `eligible`, `refused` or `not-applicable` (for `none`); `DRA` shows the observation state with its stable reason when not observed. It writes nothing and changes nothing in admission. A `503` is the controller refusing to assess (no classifier wired, or a store that cannot retain accelerator reports), not a classification (see the [REST API reference](reference-api.md#device-topology-read-only)) |
| `kubeneuronctl nodes gpus <node> [--json]` | the GPUs that the node's agent reported (`GET /api/v1/nodes/{node}`), as an `INDEX`, `UUID`, `MODEL` table sorted by index, or as a JSON array of `index`, `uuid` and `model` with `--json`; `UUID` is the value that `kubeneuronctl remediate --gpu-uuid` takes. A node whose agent reported no GPUs, or whose agent has not registered, gets one line that says so and no table; with `--json` it is an empty array. It writes nothing |
| `kubeneuronctl health [--node <node>] [--json]` | the controller's last read of every accelerator health source (`GET /api/v1/accelerator-health`): a `NODE`, `SOURCE`, `PROFILE`, `RULE`, `CLASS`, `DEVICE`, `STATE`, `REASON`, `READ`, `WHY` table (`CLASS` is the incident class a fault on the row opens), or the view as JSON. A node whose agent found no accelerator is one line after the table. For a single node, run `kubeneuronctl health <node>` or use `--node <node>`. When the controller has no agent report, or its last report is stale, the command shows how to check the agent Pod on that node. `(all)` in `NODE` is a source row about every node, such as `not-read-this-term`. See [accelerator health](accelerator-health.md#seeing-what-was-read) |
| `kubeneuronctl incidents [--state ...] [--node <node>] [--class <class>]` | list incidents as an `ID`, `STATE`, `CLASS`, `NODE`, `GPU`, `PLAYBOOK`, `SIGNALS`, `AGE`, `Step mode so far` table (`GPU` is the GPU UUID of a device incident, `PLAYBOOK` is `none` without one, `SIGNALS` the number of signals seen, `AGE` the time since the incident opened; `Step mode so far` sums up the step results recorded for the incident, over all its attempts. A result of a simulated step counts as simulated. A result of a step that ran for real counts as real, and so does a result that leaves the outcome of a real step unknown. A step start alone and a result that says the step was not started count as neither. The value is `dry run` when only simulated results are recorded, `live` when only real ones are, `partly dry run` when both are, `not recorded` when neither is, which is so before the first step has a result, and `could not be read` when reading the results failed; `live` does not say that a step succeeded; a value this `kubeneuronctl` does not know is printed as it came; with `not recorded` the cell adds `· Mode at open ·` and `live` or `dry run`, the execution mode at the moment the incident opened; the cell adds `· Recovery not checked` for a resolved incident that KubeNeuron closed without checking recovery; none of these words says how the next step will run): `--state` takes a comma-separated list of states, `--node` the exact name of a node and `--class` an incident class, such as `ecc-dbe-history`; the controller filters by state and node, and the command by class. With a filter that matches nothing, it says which, for example `No incidents for node gpu-7.` |
| `kubeneuronctl incidents --kept-machines` | requires the rc.3 CLI and controller. Against a controller without the filter, the command fails with `this controller does not support --kept-machines; upgrade the controller`. With matching rc.3 versions, lists the replacement machines that KubeNeuron added and left running for an operator, and that are not settled yet (`GET /api/v1/incidents?kept_machines=true`): incident and state, machine, pool, since when, and notice, or `No kept machines.`; it cannot be combined with `--state`, `--node` or `--class`; see [Kept machines](operations.md#kept-machines) |
| `kubeneuronctl incidents show <id> [--details]` | one incident with its full audit trail; after the playbook it prints the line `Step mode so far · ` with one of the values described for the list, and the line `Mode at open · ` with `live` or `dry run`, which it leaves out when the step mode could not be read; the `state:` line of a resolved incident that KubeNeuron closed without checking recovery ends with `· Recovery not checked`; the details kept with its records are left out, with a line that says so, unless `--details` is given: the output of a step that succeeded, KubeNeuron's explanation of a failure, which can repeat the result that is shown, and, in records written by an earlier version, error text from a cloud provider, Kubernetes or an agent; step output and that error text can name cloud accounts, roles, node addresses or GPU serials; `--details` needs the operator API token or `get` on the subresource `kubeneurons/diagnostics` (see [Details in the audit trail](reference-api.md#details-in-the-audit-trail)); while it is `AWAITING_APPROVAL`, an `approval:` line names the current round to pass as `--round`, and names `incidents impact` only when the round has an impact preview; otherwise it says why there is none: previews are off (they are on by default in an operator-managed installation; `spec.safety.impactPreview.enabled: false` turns them off) or the reason the round's preview could not be computed; when the round was withdrawn, the `approval:` line says so and why, and that no decision is needed, and names no `--round`; for an incident a metric alert opened, an `opened by:` line names the alert; when the round is already decided, the `approval:` line says how it was decided and when, names no `--round` and names `kubeneuronctl resolve <id>`; for a held step a `waits:` line shows the latest hold recorded and the time it was recorded, and can be printed only while the incident is in `OPEN` or `EVALUATING`, or waits in `AWAITING_APPROVAL` with a round that was not rejected, or, for an entry whose `held_for` is `repeat-readiness` or `replacement-repeat`, is in `EXECUTING`; the hold of a wait for the impact preview's turn is printed in `AWAITING_APPROVAL` only while the incident has no numbered round yet or its round was approved or withdrawn, and no `--round` is named then (see [An incident is stuck](troubleshooting.md#an-incident-is-stuck)) |
| `kubeneuronctl incidents impact <id> [--round <n>] [--json]` | the approval round's impact preview (`GET /api/v1/incidents/{id}/impact-preview`): node and topology, the pending step and the disruptions downstream, workload counts and who can checkpoint, groups, warnings, and the `DIGEST` an approve binds to, then the workloads on the node by `namespace/name` (the first 12, as in the panel; the rest are counted); `--json` prints the `impact-preview/v1` document |
| `kubeneuronctl report [--since <window>] [--json]` | recovery report for the window `--since` names, `7d` by default (a Go duration, or days or weeks such as `30d` or `4w`, at most 366 days): degraded, recovered and saved (estimate) hours and the cost equivalent (estimate) for each accelerator resource and in total, incidents recovered and the share recovered without a human, time to recover, problem classes, and incidents still open. See [Recovery report](#recovery-report) |
| `kubeneuronctl approve <incident-id> --actor <who> [--round <n>] [--impact-digest <sha256:…>]` | approve the pending risky step; `--round` (from the notification or `incidents show`) is refused if the request changed since it was displayed, `--impact-digest` (also from the notification, or from `incidents impact`) is refused if the round's preview changed since it was read. With `--round` and no `--impact-digest`, the command reads the round's current preview and, when one is computed, prints it and **stops** with the exact bound command to re-run — it never binds an approve to a preview the human did not read. If the preview cannot be read (no answer from the controller, an error status other than 404, or an answer that is not a preview), the command sends nothing and exits non-zero; read the preview with `incidents impact` and approve with its digest, or try again. With `--round`, the approve goes out without a digest only against a controller without the preview route or for a round without a computed preview, and the command then prints one line saying so. Without `--round` and `--impact-digest`, the command reads no preview and the approve goes to the incident's current round without a digest. Before it sends the approval, `approve` reads the incident once more. The approval is sent after that read has ended, so a slow read delays it. When that read shows a current `recovery-held` entry on a round that has no decision yet, `approve` prints one more line after `Approval recorded. The controller will check the step again before it runs it.`: `waits:     <hold> (recorded <time>, read before the approval was sent)`. The hold can have ended by the time the line is printed. When the read fails, the approval is still sent and no such line is printed. `reject` makes no such read. |
| `kubeneuronctl reject <incident-id> --actor <who> [--round <n>] [--impact-digest <sha256:…>]` | reject the pending risky step; `--impact-digest` is recorded with the rejection when it is the round's current preview, and a stale one does not stop the rejection. A reject never reads the preview |
| `kubeneuronctl acknowledge <incident-id> --actor <who> [--reason "<why>"] [--resource-version <n>]` | record custody of an active incident without changing its state; `--reason` is recorded in the audit |
| `kubeneuronctl resolve <incident-id> --actor <who> [--resource-version <n>]` | manually resolve an incident. For repeated requests see [Exit codes](#exit-codes) |
| `kubeneuronctl resolve <owner-incident-id> --cloud-operation-settled --reason "<what you found>"` | record that the operator verified the replacement finished or was canceled in the cloud provider, and release the node for other repairs |
| `kubeneuronctl remediate <node> --class <problem-class> --actor <who>` | manually open an incident for a node |
| `kubeneuronctl passwd [--cost <n>]` | read a password from standard input, without echo when it is a terminal, and print its bcrypt hash; `--cost` sets the bcrypt cost, `12` by default. An empty password or one longer than 72 bytes is refused. Runs locally without an API token or connection |
| `kubeneuronctl pause` / `kubeneuronctl resume` | global automation pause (big red button) |
| `kubeneuronctl completion bash|zsh|fish|powershell [--no-descriptions]` | print the shell completion script for that shell; `--no-descriptions` leaves the descriptions out of the completions. Runs locally without an API token or connection |
| `kubeneuronctl --version` | print the CLI's version as `kubeneuronctl version <version>`; `-v` is the short form. A build without a release version prints `kubeneuronctl version dev`. Runs locally without an API token or connection |

`--actor` defaults to `$USER`. Use a real, attributable identity, not a
shared team name. With the shared
operator token the audit records this name as `token:<name>`. It is the name
the client sent, by default the local user name of the workstation, and the
controller does not verify it: anyone who holds the token can send any name.
With a Kubernetes bearer token the audit records the identity that Kubernetes
verified, and `--actor` is ignored. Decision commands
also take `--reason`, recorded alongside the decision. `incidents` filters
with `--state/-s` and shows detail via `incidents show <id>`; `remediate` targets one GPU with `--gpu-uuid`, and the whole node without it; `--gpu` may be added and must then be that GPU's index, and `--gpu` without `--gpu-uuid` is refused. Take the UUID from `kubeneuronctl nodes gpus <node>`.

### Status output

`kubeneuronctl status` prints, in this order:

- The controller's version. When the CLI and the controller report different
  versions, a line after it says so and, when the controller's version is a
  release, links to that release. A development build of the CLI, or a
  controller that reports no version, gets no such line.
- The pause state, `automation paused: true` or `false`, and, while automation
  is paused, who paused it and when, for example
  `paused by startup at 2026-11-30T09:00:05Z`, or `paused at <time>` when the
  controller names no one.
- When the controller paused automation because the workflow store is older
  than the one it last used, lines that say so and how to check the incidents
  waiting for approval and the cordons before `kubeneuronctl resume`.
- When the controller has not loaded a configuration published more than five
  minutes ago, a line that says so, for example
  `configuration published 12m0s ago is not loaded by the controller`.
- For an incident that waits in `OPEN` or `EVALUATING`, or in `AWAITING_APPROVAL` with a round that was not rejected or, for a wait for the impact preview's turn, with no numbered round yet, and whose audit trail has a current `recovery-held` entry: `incident <id> waits: ` and that entry's text, the one `kubeneuronctl incidents show <id>` prints in its `waits:` line. An incident in `EXECUTING` with a replacement under way gets the line only for an entry whose `held_for` is `repeat-readiness` or `replacement-repeat`. `status` makes one more request for each incident in `OPEN`, in `EVALUATING`, in `AWAITING_APPROVAL` or in `EXECUTING` with a replacement under way, in the order of the list. An incident that has no such entry and one that changed between the two requests get no line. When the detail of an incident could not be read, it gets no line either, and one line after these says how many there are, for example `wait reasons of 3 incidents could not be read; run kubeneuronctl incidents show <id> for one of them`; the exit status of `status` stays 0. A controller of v1.0.0-rc.2 writes such entries for fewer kinds of hold, so fewer lines can appear with it; read from its code, not run against it.
- A line for a remove-first replacement whose resize is held while its pool,
  as last read, is below its planned size, or while the pool's size could not
  be read, with the node count, when the size could be read, and what the
  resize waits for; while a failed reload of the configuration files is not
confirmed yet and is what holds the resize, the line says that the
replacement is waiting for `a successful configuration reload` (see
  [Remove-first on a fixed-size pool](cloud-gcp.md#remove-first-on-a-fixed-size-pool)).
- A line for a fixed-size AKS pool that is held because the cloud provider
  refused the deletion of the old machine after the pool had grown:
  `pool <pool>: ` and what KubeNeuron read right after the refusal (see
  [What KubeNeuron does on AKS](cloud-azure.md#what-kubeneuron-does-on-aks)).
- A line per kind of hold that keeps incidents waiting because the cloud
  provider does not let KubeNeuron take the node out of service: how many, why
  and what to do.
- When notifications were lost since the controller started, a block that
  counts them by cause, `no room in queue` and `delivery failed after retries`, with
  the approval requests among them and the time and channel of the last loss,
  and says what to check.
- The incident counts by state. An `ecc-dbe-history` incident in `OBSERVING`
  is not in the incident counts: a line after them says how many GPUs have one
  and how to list them, for example `2 GPUs have a history of double-bit ECC errors (observed, no action), not counted above. To list their incidents, run: kubeneuronctl incidents --class ecc-dbe-history --state OBSERVING`.
- How long the workflow store keeps incidents and events: the period that
  applies and, when the controller applies a longer period than the configured
  one, the configured period and the reason, for example
  `incidents: 72h (raised from 24h: policy gpu-repair has nodeCooldown 72h)`,
  and how the last retention pass stands, for example
  `last pass: finished 2026-11-25T09:15:00Z`.
- The GPU inventory, for example
  `GPU inventory: 8 GPUs across 2 reporting nodes`, or
  `GPU inventory unknown:` and why, or that agents report zero GPUs; a line
  with the number of nodes with GPUs outside `spec.agent.nodeSelector`, which
  no agent watches; and `Reset attested on at least one GPU` or, unless
  node-level actions are disabled,
  `Reset unconfirmed: no fresh DCGM reset attestation.` with a pointer to
  [Check GPU visibility](quickstart.md#check-gpu-visibility).

A line with `unknown:` and an error means the controller did not answer that
part, and so does `GPU inventory unknown: controller summary unavailable`,
which shows no error; `GPU inventory unknown: no fresh agent reports` is an
answer.

## Remediation intelligence commands

The CLI generates a fresh `Idempotency-Key` each time you invoke a mutation
in this section. Rerunning it after a lost response can create a second
operation. Before trying again, check the relevant list and the operational
audit (`kubeneuronctl audit-events`) for the first attempt. Keep the resource
ID when you receive it. If you use the REST API directly, retain the key you
sent and reuse it with the identical request when retrying.

For mutations that accept `--resource-version`, `0` means “read current”.
Scripts should use the version returned by `show`.

| Command | Purpose |
|---|---|
| `kubeneuronctl readiness [node] [--json]` | fleet table or full node decision snapshot/evidence explanation; the fleet table has the columns `NODE`, `STATE`, `PROFILE` and `REASONS`, where `PROFILE` names the AcceleratorRuntimeProfile that selects the node, as the **Profile** column of the panel's Readiness page does, or is `-` where readiness names no profile, for example where no profile selects the node or more than one does; for a node whose agent does not start, `REASONS` says why after `AgentStartRefused`, in the words of `kubeneuronctl nodes`; under the fleet table, what each decision says beyond its reason codes: a text that several nodes share once, with its codes and the number of nodes, any other after its node's name; then one line with the number of nodes with no GPUs detected, which are not rows of the table, the names of the first ten and, if no agent reports from some of them, how many: `(N without a reporting agent)`; `--json` prints the fleet as JSON, up to 10000 nodes: the command reads every page of the API. At that ceiling it says on stderr that more remain, keeps `next_cursor` in the JSON, and exits 0; the single-node JSON also carries the additive `topology` object when the controller has the device topology classifier wired, which explains and never changes the `decision` beside it; the field is omitted only by a controller without the classifier, and a classifier that cannot assess the node fails the whole single-node request with a `503` rather than dropping the field |
| `kubeneuronctl candidates upload <file> [--tenant … --cluster … --expires-at …]` | strict candidate upload; it never applies the file to Kubernetes. `--expires-at` is an RFC3339 time in the future; without it the candidate expires 24 hours after upload |
| `kubeneuronctl candidates list`, `show <id>`, `revoke <id> --reason …` | inspect or logically revoke retained candidate configurations; `list` reads every page, up to 10000 entries, as `readiness` does |
| `kubeneuronctl preview <candidate-id>` | capture inventory and create a deterministic policy-impact preview. A preview requires fresh, complete inventory. Incomplete or stale inventory returns HTTP 422, and a revoked candidate returns HTTP 409. The JSON includes a per-node `runtime_contract_impact` (`assessment: "PreDeployStatic"`) that states whether the candidate replaces the runtime profile set, how the candidate profiles statically select the node, and the post-deploy attestation requirement (`FreshRequired`, `NotRequired`, or `NotApplicable`). Static selection uses only the candidate profiles, the captured node name and labels, and the vendor identity recorded in the captured report, or, for a node that has never reported, that of the GPUs its agent registered; the report's attestation content, observation time, and the agent heartbeat never prove a candidate. A candidate profile that selects a node, even one identical to the live profile, therefore shows an `after` decision that fails closed with `FreshRequired`. A policy-only candidate reports `NoProfileChange` and keeps the live profile decision. The command has no apply, deploy, promote, or approve mode |
| `kubeneuronctl health-check <node> --profile Quick --reason … [--device-id …]` | Choose `Passive`, `Quick` or `Extended`; without `--profile` the check is `Passive`. `--reason` is required. `device_id` (`--device-id`) must be a device from one of the node's accelerator reports; a node with no report takes a health check only without it. The diagnostic runs on the whole node; the record names the device asked for, not a device diagnosed. For a Quick or Extended check KubeNeuron does not check that the GPUs are idle and does not cordon the node: workloads on the node keep running while the diagnostic runs. Quick and Extended do not run in DryRun, while automation is paused, or on a node that a `GPUNodeConfig` pauses. Passive reads existing evidence in each of these cases. Scripts must read the returned record's `state`, even when the command exits 0. On a kind cluster with v1.0.0-rc.2 in DryRun, Passive returned `completed` and Quick returned `blocked`. Both commands exited 0. When the error stream is a terminal, `health-check` and `health-check show` also print one line there with the id, the `state` and, when the record has a one-line outcome text, that text. For a check that ended `timed_out` and got a result afterwards, it also prints a `LATE RESULT` line; the check's state stays `timed_out`. Turning execution on also lets recovery policies act. Extended requires a Kubernetes token whose identity holds both roles, `diagnostics-extended` and `disruption-budget-approver`, plus a live maintenance window; see `docs/operations.md` for how a role is granted. The client never sends authorization grants. A Quick check needs no maintenance window, and a window that is open for the node does not block it. |
| `kubeneuronctl health-check list`, `show <run-id>`, `cancel <run-id>` | inspect or cancel durable diagnostic work; `list` reads every page, up to 10000 entries, as `readiness` does |
| `kubeneuronctl simulate <node> --class … --rationale … [--action … --scope … --device-id …]` | create a no-side-effect frozen remediation graph |
| `kubeneuronctl simulate list`, `show <id>`, `incident <id> --rationale …` | inspect simulations or make a permitted one an incident with an auditable rationale; `list` reads every page, up to 10000 entries, as `readiness` does |
| `kubeneuronctl autonomy create <json-file>`, `list`, `show <plan-id>` | create/read a bounded autonomy plan in the controller's store, not the `GPUAutonomyPlan` custom resource (see the [draft request example](reference-api.md#gpuautonomyplan)); `list` reads every page, up to 10000 entries, as `readiness` does |
| `kubeneuronctl autonomy attach-simulation <plan-id> <simulation-id>` | bind a permitted matching simulation to a draft plan |
| `kubeneuronctl autonomy approve|pause|resume|rollback <plan-id> …` | role-bound approval (`approve` requires `--role`) and explicitly reasoned lifecycle transitions (`pause`, `resume` and `rollback` require `--reason`) |
| `kubeneuronctl autonomy rollout <plan-id>` | inspect canary, bake, expansion, decision, and effect observations |
| `kubeneuronctl audit-events [--kind … --tenant … --cluster … --actor … --request-id … --resource-id … --decision-id … --action … --since … --until … --cursor …]` | query the operational audit. `--since` and `--until` take RFC3339 timestamps. Pass its opaque cursor to read the next page. `--actor` matches the recorded name exactly: a request made with the shared operator token that names an actor is recorded as `token:<name>`, so search for `token:<name>`; a backup download made with the shared operator token is recorded as `operator-api-token`. `--actor` is sent in the request header `X-KubeNeuron-Audit-Actor`, not in the request URL. To read the next page of a search with `--actor`, pass `--actor` again together with `--cursor`. When a search with a nonblank `--actor` gets a successful answer that does not confirm that the filter was applied, the command prints no events and no cursor, exits with status 1 and prints on standard error: `error: The response did not confirm the actor filter. No events or cursor were printed for this page. Check that --server points to the controller. A controller that does not know the actor filter header does not confirm it: upgrade the controller before you retry. If a proxy is in between, make sure it passes the filter header and its confirmation unchanged.` |
| `kubeneuronctl runtime-contracts coverage <node> --vendor <v>` | print one node's read-only `runtime-contract-coverage/v1` assessment as JSON: `selection`, `attestation`, `verification_depth`, the selected profile identity for `Exact`, reason codes, and the observed heartbeat/report timestamps. `--vendor` is required. Built-in IDs are `nvidia`, `amd`, `intel` and `google`. Valid custom IDs are accepted. Check the spelling if you get an unexpected `Uncovered`. Nothing is written and nothing in admission changes |
| `kubeneuronctl runtime-contracts coverage --vendor <v> [--tenant … --cluster … --limit … --cursor …]` | fleet coverage table (`NODE SELECTION ATTESTATION VERIFICATION PROFILE REASONS`) in stable node-name order, `--limit` 1–500; when a page continues, the command prints the `--cursor` value to pass back. The page fails as a whole if any node's coverage cannot be built, so a row is never silently missing. `coverage` is the only subcommand |
| `kubeneuronctl runtime-qualifications create --nodes … --vendor … --min-samples … --min-duration … --expires-at … [--tenant … --cluster … --actor …]` | freeze an explicit node cohort against its runtime profile and start an evidence-only qualification. For each node, check that `kubeneuronctl runtime-contracts coverage <node> --vendor <v>` reports `selection` as `Exact` for the chosen vendor. Creation returns HTTP 409 for an uncovered node. `--min-duration` is a Go duration, `--expires-at` is RFC3339 |
| `kubeneuronctl runtime-qualifications list [--state … --tenant … --cluster … --since … --until … --cursor … --limit … --include-expired=…]`, `show <id>` | inspect qualifications as JSON; read `effective_state` and `ready_for_approval`, which are computed at read time, rather than the stored `state`, because a qualification past `expires_at` stays stored as `ReadyForApproval` until an observation records `Expired` |
| `kubeneuronctl runtime-qualifications observe <id> [--resource-version … --actor …]` | record one fresh observation of the frozen cohort with idempotency/version fencing. There is no approve, promote, apply, enable, or delete subcommand: a ready qualification is evidence for a separate human decision, not authority |

For `audit-events`, fleet runtime contract coverage and the qualification list, pass a page size from 1 to 500 with `--limit`. Omitting it requests the default of 100. The rc.2 audit help shows a maximum of 1000, but the rc.2 API accepts at most 500.

`runtime-contracts`, the `runtime_contract_impact` block in `preview` output,
and `runtime-qualifications` describe the GPU runtime contract lifecycle. They are unit-tested and
the CPU-only kind integration harness runs them against a real controller
with synthetic accelerator evidence. That harness runs `runtime-contracts
coverage` for one node, not the fleet table (`--vendor` without a node,
`--cursor`), which is unit-tested. No GPU hardware run has called them.
They are
evidence-only views; none of them changes what the controller admits.

The installed controller has no default hardware autonomy executor. A plan can
therefore advance visibly through a `simulation-only` canary, but the CLI does
not claim that a device action happened unless the rollout reports a
hardware-qualified effect reference. See the [REST API reference](reference-api.md#gpuautonomyplan)
for the exact plan contract and safety gates.

## Recovery report

Run `kubeneuronctl report --since 7d` for the trailing week. The controller
uses its incident store and returns the exact window boundaries. Use
`--json` for the API representation. The panel's Overview uses the same
endpoint. Both list each incident with its node, vendor when known, state and
time to recover. The panel also shows each incident's degraded GPU-hours; the
text of `kubeneuronctl report` shows them only for a window whose incidents
are all of one GPU resource (see [Per accelerator resource](#per-accelerator-resource)).
An empty window displays “No incidents in this window.” Interruptions
announced by the cloud are left out of every number, and both say how many
there were, in the dry-run simulation too. Incidents of `ecc-dbe-history`, a
lifetime count of double-bit ECC errors on a GPU that keeps serving, are left
out of every number as well, without a count.

### How we count

**Recovered GPU-hours** sums the degraded GPU-hours of incidents that the
controller resolved from `VERIFYING` and whose history records a live remediation step. Overlapping
intervals on one GPU count once. Manual closures and observe-only incidents
are excluded. It measures the degraded time of those incidents, not
capacity confirmed available again. To count an incident as recovered the report reads no health-check record. An incident that the controller closed with the audit action `resolve-unchecked` is not counted as recovered; the report can count it under `would recover` when the incident opened in dry run and a remediation step of it was simulated. Where the controller checks recovery before it resolves an incident (see [Playbook authoring](playbook-authoring.md)), it resolves a replacement from `VERIFYING` only after it confirms the new node at the depth available for its accelerator; the resolution of each incident says which.

**Degraded GPU-hours** sums each incident's time within the selected window
multiplied by its affected GPU count. A degraded GPU may still serve work.
**Time to recover** shows the median (`p50`), the 90th percentile (`p90`) and
the mean of the full duration from open to resolution, with the number of
incidents counted (`n=`), for incidents counted as recovered that ended in
the window. `-` in place of a value means no
incident was counted. Observations that close without a remediation contribute degraded time.
**GPU-hours saved (estimate)** counts the time from the resolution of an incident counted as recovered until
the incident's opening time plus the manual baseline, for each affected GPU
with a known count. A resolution at or after that deadline contributes zero.
Overlapping intervals on the same GPU count once, including overlaps between
node-wide and device incidents. DryRun uses the same calculation separately.
The baseline is the
team's estimate of manual recovery time. Set `spec.manualRecoveryBaseline`
on the installation or `manual_recovery_baseline` in controller file
configuration using a duration such as `4h`. There is no default. The report
shows the configured baseline beside the estimate. Where a node's GPU count
is missing, the report flags its one-GPU assumption for degraded time and
omits that incident from the savings calculation.

### Per accelerator resource

The report also counts the window per accelerator resource, each in its own
unit: **GPU-hours** for `nvidia.com/gpu` and `amd.com/gpu` (one row each, never
added together), **TPU chip-hours** for `google.com/tpu`, and **AWS Neuron
device-hours** for `aws.amazon.com/neuron`. AWS Neuron devices are the
accelerators (AWS Trainium and AWS Inferentia) that the `aws.amazon.com/neuron`
resource counts. KubeNeuron is not affiliated with AWS and is unrelated to the
AWS Neuron SDK. Hours of different resources are never added up, in the
report, the API or the panel. A resource with no incident in the window is not
shown.

Each row has degraded, recovered and saved (estimate) hours, counted with the
rules above; overlapping intervals count once within the resource. The device
count is the one the incident recorded when it opened, from the node's
inventory at that moment: the agent's GPUs where it registered, otherwise the
devices the Kubernetes Node advertises, and one device for a device-scoped
incident. TPU chip-hours count chips, not nodes or slices. An incident whose
count was not recorded (one opened before this was recorded, a node whose
devices are not known, a TPU node that lists no chips) is not guessed: it is
counted apart as **node-hours (device count unknown)**, with the number of
incidents, and carries no cost.

The GPU-hour numbers above (`degraded_gpu_hours`, `recovered_gpu_hours`,
`savings_estimate` and the rest) count `nvidia.com/gpu` and `amd.com/gpu` only:
GPU only; use `accelerator_groups` for the other accelerators. They count an
incident with the GPUs it recorded when it opened, the same count as
`accelerator_groups`; only an incident with no record is counted from the
node's inventory when the report is read.

In the text of `kubeneuronctl report`, the GPU-hour lines (recovered, saved,
degraded, per class, per incident and in the simulated block) are printed only
for a window whose incidents are all of one GPU resource with a recorded
device count. For any other window, hours are shown only in the table per
resource and in the node-hours block; the other lines show counts and times.
Under the problem classes, such a window lists each class's hours per
resource, in the resource's unit, and in node-hours where no device count was
recorded; there is no saved estimate or cost per class. The incident list
shows, for an incident with no GPU vendor, the resources it recorded when it
opened (for example `google.com/tpu`).

**Cost equivalent (estimate).** Set `spec.recoveryCostRates` to show the saved
hours of a resource as a cost:

```yaml
recoveryCostRates:
  currency: USD
  perDeviceHour:
    nvidia.com/gpu: "4.00"
    aws.amazon.com/neuron: "1.50"
```

The rates in this example are placeholders. A rate is your own figure for what
a device-hour costs you; KubeNeuron does not read prices or bills from the
cloud, and the result is not an invoice or a forecast of one.

There are no default rates. A resource without a rate shows its hours and
"rate not set". The rate and the manual baseline are shown beside every cost,
which is always an estimate. A total cost is shown only when every resource
shown has a rate; otherwise the report names the resources without one.
Without a manual baseline there is no saved estimate and no cost: the report
says "Manual recovery baseline not set". The baseline is one for the
installation, not one per resource.

DryRun appears separately. The “would have been saved” estimate assumes the
simulated decision time would equal the actual recovery time. Neither this
estimate nor a completed infrastructure remediation establishes that a
training job resumed or that a cloud bill decreased.

## Exit codes

The CLI exits 0 on success. When the controller refuses a `resolve` because the incident is already `RESOLVED`, the CLI prints `Incident <incident-id> is already RESOLVED. Nothing was changed.` and exits 0 only if the command had none of `--actor` (even with the default name), `--reason`, `--cloud-operation-settled` and a nonzero `--resource-version`; with any of them the same message is an error and the CLI exits 1. A `resolve` refused because the incident is `EXPIRED` or `SUPERSEDED` always exits 1, with the same message naming that state. A `--resource-version` that no longer matches exits 1 with the HTTP 409 diagnostic. On kind with the published rc.2 controller, a plain repeat returned HTTP 400 and exit 1. Use `kubeneuronctl incidents show <id>` to check the recorded state and audit.

`kubeneuronctl health-check` exits 0 whenever the controller recorded the check, also when the check's state is `failed`, `blocked` or `timed_out`. A script reads the state from the command's output, not from the exit code. The exit code is nonzero when the controller refused the request or did not answer, or when the CLI could not send the request.

HTTP or connection failures produce a nonzero exit code. The diagnostic includes the HTTP status when the controller replied, for example 401 for a wrong token or 409 for a decision on an incident that is not awaiting approval.
