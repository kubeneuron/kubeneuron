# REST API reference

The controller serves two listeners. Everything here is the **public
listener** (default `:8080`; plain HTTP unless
`spec.tls.publicServerSecretRef` is set). The **agent listener** (`:8443`,
TLS 1.3 with mandatory client certificates plus a projected Pod-bound token)
carries only agent registration, events, action polling, and accelerator
reports; it has no human-facing routes and is not documented for direct use.

For routes that require operator authentication, use an `Authorization: Bearer`
credential or a signed-in panel session. The route determines the permissions
required. The Alertmanager and vmalert ingestion routes both require the
separate webhook bearer token. The development-only controller flag
`-allow-insecure-webhook` turns that requirement off; do not set it on a
cluster others can reach.

- **Kubernetes credential (recommended on managed installations).** The API
  server can verify a ServiceAccount token or an OIDC user token. The
  controller resolves the caller with `TokenReview` and checks access with
  `SubjectAccessReview`. Ordinary reads require RBAC `get` and mutations
  require `update` on this installation's `kubeneurons.kubeneuron.io`
  object. Audit rows use the Kubernetes username returned by `TokenReview`,
  including the ServiceAccount name when its token is used, even if the
  caller supplies an `actor` label.
- **Shared static operator token (break-glass).** For requests that require
  an actor, supply your own label. The audit records that claim as
  `token:<actor>`. Most such requests take `actor` in the JSON body.
  Resuming automation and uploading a candidate take it in the request
  header `X-KubeNeuron-Actor`.

Before sign-in, `GET /api/v1/session` returns `authenticated: false` and
two flags, `basic` and `sso`, for the available sign-in methods. After a
password sign-in, the same route returns the session's actor and sign-in
method. Seen on a kind cluster with v1.0.0-rc.2.

For a password session the audit actor is `user:<username>`. For OIDC it is
the provider's verified email address, or its subject when the email is
absent. Read from the code.

For help choosing how to sign in, see [Signing in to the panel](operations.md#signing-in-to-the-panel).

Two interactive sign-ins issue server-side sessions instead of a bearer
header: **password users** declared in `spec.auth.users`
(`POST /api/v1/login`) and **OIDC**
(`GET /api/v1/auth/oidc/login` → provider →
`GET /api/v1/auth/oidc/callback`). `GET /api/v1/session` returns the
current session's identity; audit rows record the verified user. A request
that carries more than one session cookie is treated as signed out. A
session from a password or SSO sign-in lasts 12 hours. A password session
also ends when that user's password hash changes. The
controller holds at most 16 sessions per user and 4096 in all: a user's
sign-in past 16 ends that user's oldest session, and past 4096 a sign-in is
refused with `503` and `Retry-After` until a session ends or expires.

Both need the operator API, which `spec.notifications.operatorAPIToken` enables; without it sign-in and every operator API call are refused, and the `KubeNeuron` reports `SignInActive=False`.

The panel's token sign-in, `POST /api/v1/session/token` with
`{"token": "…"}`, exchanges an operator token for a session too, so the page
keeps no token where its scripts can read it:

- With the shared static token, the session keeps only the token's SHA-256
  digest. Each request compares it with the token the controller reads now,
  so rotating the token ends the session. A request that requires an actor
  still has to name one, in the `actor` body field or, for a resume and a
  candidate upload, in the request header `X-KubeNeuron-Actor`; it is
  recorded as `token:<actor>`. The static token's sessions
  count together, up to 256: a sign-in past 256 ends the oldest of them.
- With a Kubernetes token, the controller runs `TokenReview` once and keeps
  who the token belongs to (user, UID, groups, extra), not the token. Each
  request runs a `SubjectAccessReview` for that identity, with the groups the
  token had at sign-in and the request's verb, so an RBAC change applies to
  the next request. Until the session ends, it does not see that the token
  itself expired or was revoked, or that the user's groups changed after
  sign-in. It ends after 1 hour; then sign in again. The session does not open
  the actions that require a role, see below.

The request must come from the panel's own origin, as below. A session cookie
is `HttpOnly` and `SameSite=Strict`, and `Secure` when the request arrived
over HTTPS.

Over HTTPS the session cookie is `__Host-kn_session`, and the state of a
single sign-on under way is kept in `__Host-kn_oidc_state`. Browsers accept a
cookie with the `__Host-` name prefix only from the panel's own host, and
over HTTPS the controller reads no session or state cookie under another
name. Over plain HTTP the cookies are `kn_session` and `kn_oidc_state`. The
controller takes a request as HTTPS when it serves TLS itself
(`spec.tls.publicServerSecretRef`) or, when it serves plain HTTP, when the
first value of the request's `X-Forwarded-Proto` header is `https`, as a
TLS-terminating proxy sets it. Behind a proxy that ends TLS without setting
that header, the cookies have no prefix, and the panel should be served on a
host that has no sibling subdomains whose pages someone else controls. With
the controller serving HTTPS itself, a headless browser refused the prefixed
cookies that a page on another subdomain tried to set, and the controller
ignored the cookie without the prefix that the page set. Signing out ends the
sessions of both session cookies and clears both.

A state-changing request authenticated by the session cookie (every operator
`POST` and `DELETE`), and `POST /api/v1/logout` with or without the cookie,
must come from the panel's own origin: a `Sec-Fetch-Site` other than `same-origin`, or an
`Origin` (or, without one, `Referer`) whose host is not the host the request
was sent to, is refused with `403`; a request with none of the three is
refused too. Behind a reverse proxy the host is also matched against
`X-Forwarded-Host` when proxy headers are trusted. Its body must be
`application/json` or a YAML type (`application/yaml`,
`application/x-yaml`, `text/yaml`; the candidate upload reads YAML),
otherwise `415`. Bearer-token requests are not affected.

The password sign-in, `POST /api/v1/login`, is held to the same origin test:
the controller refuses a sign-in that a page on another origin sent, and
accepts a request with none of the three headers, as a command-line client
sends it. Its body must be `application/json`, otherwise `415`.

The body of `POST /api/v1/login` has `username` and `password` and that of
`POST /api/v1/session/token` has `token`; a body with any other field is
refused with `400`. JSON field names match in any letter case.

Critical operations additionally require a role: the Kubernetes right `use` on
`kubeneurons/role-<role>`, which the server checks with a SubjectAccessReview
on each such request. A browser session, including one signed in with a
Kubernetes token, and the shared static token hold no role and cannot approve
an autonomy plan or request Extended diagnostics. A session is answered `403`
with the `kubeneuronctl` command that does the same with the caller's own
token.

Without a configured operator token the operator API is disabled entirely
(fail closed).

A standby Pod answers every operator route with `503`, reads included,
except the sign-in routes `POST /api/v1/login`, `POST /api/v1/session/token`,
`POST /api/v1/logout`,
`GET /api/v1/session` and the two OIDC routes: its pause, configuration and
caches are its own, not the leader's.

When a `503` means the request went to a standby Pod or the operator API is
disabled, the response carries `KubeNeuron-Unavailable: standby` or
`KubeNeuron-Unavailable: operator-api-disabled`, so a client can tell the two
apart without parsing the error text.

`KubeNeuron-Unavailable: workflow-store-unusable` is on a `503` from a route
that needs the workflow store while the store has no `schema_version` table
that the controller's connection can see, or is at another schema version
than the controller started with. `GET /api/v1/version`,
`GET /api/v1/pause`, `GET /api/v1/runtime-config` and the sign-in routes do
not read the store and answer as before; the pause that `GET /api/v1/pause`
shows is the one the controller holds in memory.

An error text is KubeNeuron's own sentence. When an error comes from
Kubernetes, the workflow store or a cloud provider, the remediation
intelligence routes, the impact preview routes, the published configuration
in `GET /api/v1/runtime-config`, approve, reject, resolve, acknowledge and
the backup download answer a fixed text, such as
`invalid request; the controller log has the error`, and the controller log
keeps the error.

A route that reads a JSON body with the controller's common decoder answers
a body it cannot read with a prefix (`bad request` for requests to the
operator API, `bad payload` for the two alert webhooks), a colon and one of
these explanations: `invalid JSON body`, `incomplete JSON body`,
`unknown field in JSON body`, `a JSON value has the wrong type`,
`multiple JSON values`, `the request body could not be read`, with `400`,
or `request body too large`, with `413`. The explanation does not repeat a
key or a value of the body. Sign-in and `POST /api/v1/candidates` have
their own texts, and a field with its own rule can have its own error.
`POST /api/v1/incidents` answers a node name that Kubernetes would not
accept with
`node is not the name of a Kubernetes node: use a lowercase DNS subdomain`.
`POST /api/v1/candidates` answers YAML it cannot read with
`candidate schema: check the YAML syntax, field names and value types`.
When Kubernetes has deleted the Node object a request names, the node
routes, `POST /api/v1/health-checks`, `POST /api/v1/simulations` and
`POST /api/v1/incidents/from-simulation` can answer `404` with a text that
names the node and ends `is gone: Kubernetes deleted its Node object`. In
a case the controller does not recognise, the text is
`Kubernetes deleted its Node object; the controller log has the error`.
Status codes did not change with these texts.

Plain-text guidance that the controller writes through its common error
path carries the header `KubeNeuron-Error: v1` and the media type
`text/plain`. Other error answers can lack the header, among them answers
about a session's origin, single sign-on, webhook authentication and an
unknown route. The panel shows the body of an error answer only when the
body is not empty and the answer has that header and media type. Otherwise
it shows `HTTP <status>`, or `no answer from the controller` when no answer
came; a `401` that asks for a session ends the panel's session instead.
The header is a convention between the controller and the panel. It is not
a proof of where an answer came from: a proxy that keeps the header and
puts in its own text can still have that text shown.

Response headers: the panel page (`GET /`, `GET /ui/`) is served with a
`Content-Security-Policy` that lets the browser run only the page's own
inline script and apply only its own inline stylesheet, both named by their
SHA-256 digests, and no style attributes; it allows requests only to the same
origin, images only from the same origin or `data:` URLs, and no framing,
`<base>` or form posts to another origin. Browsers that do not enforce the
header ignore it. The page also gets `Cross-Origin-Opener-Policy: same-origin`
and `X-Frame-Options: DENY`. Every other response gets
`Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`. All
responses carry `X-Content-Type-Options: nosniff` and
`Referrer-Policy: no-referrer`.

## Health and metrics

| Route | Auth | Purpose |
|---|---|---|
| `GET /healthz` | none | liveness («ok») |
| `GET /readyz` | none | readiness probe. Returns `200` and plain text when the Pod is ready. A ready leader includes its loaded configuration digest in the text when available. |
| `GET /metrics` | none | Prometheus metrics (see the [metrics reference](reference-metrics.md)) |
| `GET /`, `GET /ui/` | none (static) | embedded control panel. Its operator API calls can use the signed-in session. |

## Ingestion

For vmalert, use `/api/v1/webhooks/vmalert` as the notifier base URL.
vmalert appends `/api/v2/alerts` and sends an Alertmanager API v2 JSON
array to `POST /api/v1/webhooks/vmalert/api/v2/alerts` with the webhook
token. The receiver returns `200` for an accepted array.

The Alertmanager receiver below takes a JSON object with an `alerts` array
and returns `202` for an accepted batch. On a kind cluster with
v1.0.0-rc.2, both receivers accepted an alert naming a node absent from
inventory without opening an incident.

| Route | Auth | Purpose |
|---|---|---|
| `POST /api/v1/webhooks/alertmanager` | webhook token | Alertmanager `webhook_config` receiver; firing alerts become signals. An alert whose node is not in the controller's inventory is dropped. So is one whose node's record carries `deleted_at`, with one exception: an alert for a node whose machine an incident's replacement has removed can be recorded, once per fault class and device, in that incident's audit trail as `replaced-node-signal` while the incident is open and for two hours after it ended or went to `NEEDS_HUMAN`, and so can an alert for a node whose machine an incident's remove-first replacement is removing, while that incident is open and the deletion is not confirmed; without the operator API there is no inventory, and an alert whose node label cannot be the name of a Kubernetes node (it is not a DNS-1123 subdomain) is dropped. An alert alone does not place a fault on the node ([incident evidence](#incident-evidence)), and it starts a step only after the node's agent lists the GPU it names ([Check an incoming Alertmanager alert](#check-an-incoming-alertmanager-alert)). The signal's evidence keeps the `alertname` label and the `summary`, `description` and `runbook_url` annotations, each cut to 512 bytes; other annotations are dropped |

### Check an incoming Alertmanager alert

HTTP `202` acknowledges the batch. A `503` with `signal persistence unavailable` says that the controller could not read the node of an alert from its store, or could not store the alert: the alerts before it in the batch are recorded, that alert and those after it are not, and when the batch is sent again with the same labels the recorded ones join the incidents they opened, while those incidents are open, and send no second notice of the opening. With the operator API enabled, the
controller drops alerts for nodes outside its inventory and for nodes
whose record carries `deleted_at`. The exception is a node whose machine an
incident's replacement has removed: while that incident is open and for two
hours after it ended or went to `NEEDS_HUMAN`, the alert can be recorded,
once per fault class and device, in the incident's audit trail as
`replaced-node-signal`, and opens no incident of its own. The same holds for
a node whose machine an incident's remove-first replacement is removing,
while that incident is open and the deletion is not confirmed. An
`agent-down` alert that arrives once the Node is gone can be dropped without
an entry (see [KubeNeuronAgentDown](runbooks.md#kubeneuronagentdown)). For a
missing incident, check the node name with `kubeneuronctl nodes` and look
for `dropping Alertmanager alert for unknown node` and `refusing an alert batch: the node of an alert could not be looked up` in the controller log.

Before each step that the node's agent runs, or runs a part of, the controller
compares the GPU index of an incident that has a GPU UUID with the list of GPUs
the agent last sent. When the agent has reported in the last five minutes and
its list names that UUID exactly once, at another index, the incident takes
that index and its audit trail gets a `gpu-index-updated` entry with the
parameters `gpu_uuid`, `gpu_index` and `previous_gpu_index`; the state does not
change. The audit trail gets the same entry when the node's own signal first
confirms an incident that a metric alert opened, the signal names the
incident's GPU UUID, no step is running and the incident takes another index
then: the index the signal names or, when it names none, the index at which the
agent's list names the UUID when it names it exactly once and with an index.
The five-minute condition does not apply there. The entry is in `audit[]` of
`GET /api/v1/incidents/{id}` and in the panel's timeline of the incident;
`kubeneuronctl incidents show` prints its text without the parameters. No
Slack, PagerDuty or webhook notice is sent because of it; a later record of the
incident on the generic webhook carries the index the incident then has. A step
that is running keeps the index it was sent with. The agent refuses
`gpu_reset`, `idle_check`, `wait_idle` and `quiesce_accelerator_host` before
they start when the GPU with the UUID is not at the index of the request on the
node.

An incident that a signal of the node's own agent did not open has no vendor at
first. The first signal of the node's agent that names a vendor and joins such
an incident gives it that vendor, and the audit trail gets a
`vendor-identified` entry with the parameter `vendor`, the same string as the
incident's `vendor` field; its actor is `system` and the state does not change.
An incident has the entry at most once: the first vendor stays, and an incident
that opened with a vendor has no such entry. The entry is in `audit[]` of `GET
/api/v1/incidents/{id}` and in the panel's timeline of the incident;
`kubeneuronctl incidents show` prints its text without the parameter. No Slack,
PagerDuty or webhook notice is sent because of it. An incident that took its
vendor before the upgrade gets no entry afterwards.

An incident that only a metric alert opened starts a step only after
KubeNeuron has checked the alert against the node's agent: the next report of
that agent, stored after the incident opened, must list the GPU that the
alert's `UUID` label names. Both routes follow this rule, and so do alert
names that a `GPUSignalMapping` maps. While KubeNeuron waits for that report
the incident has a `recovery-held` entry and stays in `OPEN` or `EVALUATING`,
or in `AWAITING_APPROVAL` when an earlier release had already asked for the
approval of its first step. The wait is about five minutes from the first such
entry; a node pause or a maintenance window holds first, so it can be longer.
When the report lists other GPUs or none, when there is no current report
after that time, or when the alert names no GPU, the incident goes to
`NEEDS_HUMAN` with the cause `agent_does_not_list_gpu`, `agent_lists_no_gpu`,
`no_agent_report` or `alert_names_no_gpu`, and no step runs. When the report
lists the GPU, the audit trail gets an `alert-matched` entry and the steps
start as the policy says. The incident then takes the index at which the
report lists the GPU, and the entry carries it as `gpu_index` next to
`gpu_uuid`, when the list names the GPU exactly once and with an index. The check is not made for an incident whose playbook
only observes, for one that the agent or the node's health profile reported
for the same class on the node, for an incident opened by
`kubeneuronctl remediate` or by a cloud interruption notice, or for one that
had already started a step. The example below uses `GpuThermalThrottle`, which
opens an incident that is only observed.

To check the route on a default **DryRun** installation, start the
[Quickstart port-forward](quickstart.md#install-in-dryrun-mode). Save this
example as `alert.json`, replacing `<node>` with a name from
`kubeneuronctl nodes`.

```json
{"alerts":[{"status":"firing","labels":{"alertname":"GpuThermalThrottle","node":"<node>"}}]}
```

Send the alert using the webhook token in the default installation's
Secret. Curl reads the Authorization header from standard input.

```sh
kubectl -n kube-neuron get secret kubeneuron-webhook-token \
  -o go-template='Authorization: Bearer {{index .data "token" | base64decode}}{{"\n"}}' |
  curl -fsS -H @- -H 'Content-Type: application/json' --data-binary @alert.json \
    --write-out '%{http_code}\n' http://127.0.0.1:8080/api/v1/webhooks/alertmanager
```

HTTP `401` means webhook authentication failed. After a `202`, run
`kubeneuronctl incidents` with your operator credentials to find the
`thermal` incident for the inventoried node. Use `kubeneuronctl incidents
show <id>` to see its audit.

## Incidents

| Route | Purpose |
|---|---|
| `GET /api/v1/incidents` | list; filters `?state=OPEN,EXECUTING&node=<node>&limit=<n>`. A state matches in any letter case and with spaces around it; a value that is not one of the ten incident states is refused with `400`, which lists them. `limit` has no upper bound, and `0` or none lists every match. Or `?kept_machines=true` alone for the [machines kept for an operator](operations.md#kept-machines) (with any other filter `400`; a value that is not a boolean `400`). An incident whose remove-first replacement waits carries `remove_first_held`, the line `kubeneuronctl status` prints for it. An `ecc-dbe-history` incident in `OBSERVING` carries `observed_lifetime_count: true`: `kubeneuronctl status` and the panel's Overview do not count it with the other incidents |
| `GET /api/v1/incidents/{id}` | detail including the audit trail, the latest observed Kubernetes node conditions and the [incident evidence](#incident-evidence). Both provide context only and cannot trigger or authorize recovery. The audit trail leaves out the details kept with its records (see [Details in the audit trail](#details-in-the-audit-trail)). While the incident waits in `AWAITING_APPROVAL` with an approval round, the route reads that round's decision. When the decision cannot be read, the answer is `503` with the body `could not read the decision for this approval round` and no detail; a round that has no decision yet is not such a failure. The incident list does not read decisions and still lists the incident |
| `GET /api/v1/incidents/{id}/diagnostics` | the same detail with what that route leaves out. Needs the operator API token, or a Kubernetes token whose RBAC grants `get` on the subresource `kubeneurons/diagnostics` of this installation; `get` on the object alone is refused with `403` naming that rule. A panel session gets `403`. It answers the same `503` when the round's decision cannot be read |
| `POST /api/v1/incidents` | manual remediation trigger; body `{"node","class","actor?","gpu_uuid?","gpu_index?"}` — `node` and `class` are required; a `node` that cannot be the name of a Kubernetes node (it is not a DNS-1123 subdomain) is refused with `400`, and so is a `class` with a character other than the letters a–z and A–Z, digits, `-`, `_` and `.`, one that does not start with a letter or a digit, or one longer than 63 characters; `actor` only with the static token; `gpu_uuid` names one GPU, at the index its node's agent last reported; `gpu_index` may be left out and, when sent, must be that index. `gpu_index` without `gpu_uuid`, a UUID that is not among the GPUs the agent reported, and a `gpu_uuid` on a node whose agent has not registered are refused with `400`; with neither, the incident is for the whole node. The UUID of a MIG instance and the ID of an AWS Neuron device are refused: use the UUID of the GPU, or leave `gpu_uuid` out for the whole node. A `node` that is not a node of the cluster, or one that is gone from it, is refused with `400`. |
| `POST /api/v1/incidents/{id}/approve` | approve the pending step; body `{"actor","reason?","park_epoch?","impact_digest?"}` |
| `POST /api/v1/incidents/{id}/reject` | reject the pending step; body `{"actor","reason?","park_epoch?","impact_digest?"}` |
| `GET /api/v1/incidents/{id}/impact-preview[?round=N]` | the newest `impact-preview/v1` document of one approval round (the current round by default) — what the pending step and the disruptions downstream of it would touch (see below) |
| `POST /api/v1/incidents/{id}/impact-preview/recompute` | recompute the current round's preview; body `{"actor"}` and `Idempotency-Key` required, any other body field `400`; answers the new document |
| `POST /api/v1/incidents/{id}/acknowledge` | record operator custody without changing remediation state; body `{"actor","reason?","resource_version?"}` and `Idempotency-Key` required |
| `POST /api/v1/incidents/{id}/resolve` | manually resolve with an `Idempotency-Key`. The JSON body takes `actor`, an optional `resource_version` and an optional `reason`. For cloud settlement, set `cloud_operation_settled` to `true` and give a `reason` describing what you verified with the provider. See the [cloud settlement procedure](operations.md#when-two-incidents-need-to-repair-the-same-node). |

Decisions return `204 No Content`. `park_epoch` pins the decision to the
approval round shown to the human; a decision against a superseded round
is refused. `impact_digest` pins an approve to the impact
preview the human read: an approve whose digest is not the round's current
preview is refused with `409`, and under
`spec.safety.impactPreview.requireForApproval` an approve without a digest,
or while the round's preview is unavailable, is refused the same way. A
reject is never held back by the preview. The detail response carries
`impact_preview_digest` (and `impact_preview_unavailable` with its reason)
for the current round when a preview exists. For an incident with an
add-first successor it carries `successor_facts`, the labelled lines
`kubeneuronctl incidents show` prints about it. For a halted incident whose
cloud operation has no recorded outcome it carries `cloud_settlement`, with
`blocked` (why the node's repair is held), `check` (what to check in the cloud
provider) and `command` (how to record the outcome once verified). Use
`kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you verified>"`.
For a remove-first replacement whose hand-over was told by a
`remove_first_handover` notification it carries `remove_first_notice`, the text
of the `notice:` line of `kubeneuronctl incidents show` for it. The response
omits each field when its condition does not apply. For
an incident that ended in a verified replacement it carries `replacement`,
the text of the `replaced:` line of `kubeneuronctl incidents show`: the new
node, its UID and how it was tied to the replacement.

Incident detail can include `node_conditions_unavailable` with the reason
that conditions could not be read. In that case the `node_conditions`
object is omitted. The `affected_jobs` array can be `null`.

The v1.0.0-rc.3 controller adds `remove_first_held` and
`observed_lifetime_count` to list entries and `successor_facts`,
`cloud_settlement`, `replacement` and `remove_first_notice` to incident detail
when their conditions apply. The v1.0.0-rc.2 response types omit all six fields. Read from the controller code for both versions.

An incident in the list, in incident detail and in the reply to acknowledge, to resolve and to resolve with `cloud_operation_settled`, also when the reply repeats an earlier request, carries `step_mode`, which sums up the step results recorded for the incident, over all its attempts. A result of a simulated step counts as simulated. A result of a step that ran for real counts as real, and so does a result that leaves the outcome of a real step unknown. A step start alone and a result that says the step was not started count as neither. The value is `dry_run` when only simulated results are recorded, `live` when only real ones are, `mixed` when both are, `not_recorded` when neither is, and `unreadable` when the controller could not read the results. `live` does not say that a step succeeded. A later version can add values; show a value you do not know as text and never as live. `recovery_not_checked` is `true` only on a resolved incident whose latest close is the controller's `resolve-unchecked`, and is omitted otherwise, also when the results could not be read. The existing `dry_run` field of an incident in these replies is the execution mode at the moment the incident opened and does not change later; it does not say how a step ran. When the read fails after an acknowledge or a resolve took effect, the reply still reports success and carries `step_mode` `unreadable`. Incident detail answers `404` when it cannot read the audit trail. The v1.0.0-rc.2 response types omit both fields.

In an audit entry, `dry_run` depends on the kind of entry. On the start of a step written by this version it is the execution mode in which the step was admitted; on a step start written by an earlier version, `true` means that the incident opened in dry run. On a step result, `true` means that the step was simulated; `false` is also written when the outcome of a real step is unknown and when the step was not started. On the completion of a step that succeeded it says how the step ran. On a resolution that the controller writes at the end of the quiet window it is `false` with the action `resolve` and `true` with the action `resolve-unchecked`. Other kinds of entry follow no single rule, and some carry `false` whatever the mode was, for example entries about an incident taken up again after a controller start, about a wait for a repair or its release, and about a cloud operation. For the execution mode at the moment the incident opened, read `dry_run` of the incident. Entries written by an earlier version stay as they were written.
On `GET /api/v1/incidents/{id}` a v1.0.0-rc.2 controller answers `200` and leaves `decision` out when it cannot read the decision of the round; read from its code.

A refused decision answers `409`
with the header `X-Approval-Conflict`: `request-changed` when the round or its
preview changed (read the incident again and decide again), or
`already-decided` when the round already has a decision, which is final. An
`already-decided` answer names that decision in `X-Approval-Decision` and, in
headers added next to it, `X-Approval-Actor` (the operator identifier recorded
in the incident's audit trail), `X-Approval-Channel` (both percent-encoded)
and, when recorded, `X-Approval-Decided-At` (RFC 3339, UTC). Only an
authenticated caller receives them.
Before a decision is recorded, the decision the round already has is read. When that read fails, the answer is `409` with the body `the decision was not recorded; the controller log has the error` and without `X-Approval-Conflict`; no decision and no audit record is written, and the same request can be sent again.
A decision on an incident that is not awaiting approval also answers `409`,
with the incident's state in the body and, for a closed incident, the header
`X-Incident-Terminal-State`.
A decision is written with its audit record in one transaction. When that
write fails, the decision is not recorded: the answer is `503` with the
header `KubeNeuron-Unavailable: decision-not-recorded` and a body that says
so, and the round stays open, so make the decision again.
With a Kubernetes credential the audit
actor is the authenticated principal and the body `actor` is ignored; with
the static token the claim is recorded as `token:<actor>`.

### Details in the audit trail

An audit record's `result` is KubeNeuron's own sentence. For a step that succeeded, the output the agent reported, after the
action's rule for serial numbers, is in the record's
`params["kubeneuron.detail"]`. For a step that failed, a recovery that was
held and a handover, a record written by this release holds in
`params["kubeneuron.detail"]` or `params.cause` the stage and KubeNeuron's
explanation or guidance; the record of a failed step can hold only that
explanation, and the record of a result that arrived late only the
outcome. That text can name a field, an action or a machine, it can be the
same as the `result`, and either param can be absent. The error from the
cloud provider, Kubernetes or the workflow store is not in such a record.
It is in the controller log, in a line with the field `incident` and, for
a step, the field `step`; a hold that is not part of a step has no `step`.
The log keeps the line only as long as your log collection, level and
rotation do. A record written by an earlier version is not rewritten: it
can hold an error from a cloud provider, Kubernetes or an agent, which can
name a cloud account, a role, a provider ID, a node address or a GPU
serial.

When KubeNeuron recognises the dependency's error, the `result` of the
failed step, its detail and the escalation notification can use one of
these sentences: `the request was refused. Check credentials and
permissions`, `the request exceeded a quota or the required capacity was
unavailable`, `the requested resource was not found`,
`the step did not finish in time`, `the service was unavailable`. More
specific guidance can stand in their place or beside them. For an error it
does not recognise, the `result` and the detail can say
`the step returned an error`, and the escalation notification can give
only the stage and the command that prints the details. KubeNeuron
recognises an error by its type, a structured reason, a code, a status or
a time-out indication, never by the text of its message, so a cause
reported without one of these gets the general sentence. A `429` answer
alone is not read as a quota failure. A playbook step cannot have a
param whose name starts with `kubeneuron.`. `GET /api/v1/incidents/{id}`
leaves out `params["kubeneuron.detail"]` and `params.cause`, and it and the
incident list leave such text out of the incident's own fields. A record
written by an earlier release can have no `params["kubeneuron.detail"]`;
when it has none and its kind can carry such text in its `result`, the
result is replaced with
`details withheld: …`. These kinds are a failed step, the end of a step or
the controller's own move out of a step, an escalation, a policy's or a cloud
provider's hold of a recovery (`recovery-unavailable`,
`provider-recovery-unavailable`), and the records of an add-first or
remove-first replacement that kept an error. Each record that lost something
carries `"details_withheld": true`, also when the text left out says the
same as the `result`, and `recovery_availability` is read from
the records as sent, so its `reason` is withheld with them. The panel and
`kubeneuronctl incidents show` print the own sentences and say how to read the
rest: `kubeneuronctl incidents show <id> --details`, which reads
`GET /api/v1/incidents/{id}/diagnostics`.

The lists of a pool's machines that a replacement plan keeps
(`successor.state.members`, `remove_first.state.members` and
`remove_first.state.members_elsewhere`) are left out of `GET
/api/v1/incidents`, `GET /api/v1/incidents/{id}` and the generic
webhook, without a `details_withheld` mark for them. `GET
/api/v1/incidents/{id}/diagnostics` includes them. The same holds for
the key `successor.state.leaving`: the name of an added GKE machine,
which KubeNeuron can save while it cleans up after giving an add-first
replacement up, when a read shows that machine being deleted or
abandoned in its instance group.


The reason saved with an add-first or remove-first replacement
(`successor.reason`, `remove_first.reason`) is replaced with
`details withheld: …` in `GET /api/v1/incidents`, `GET
/api/v1/incidents/{id}` and the generic webhook when the replacement has
ended and its record does not carry `own_reason: true`. KubeNeuron saves
that field beside a reason that it writes when a replacement ends; these
reads return it and the webhook's body carries it, and it is absent when
it is not set. The field says that KubeNeuron wrote the sentence, which
can name the node, the pool and the machine. A replacement that an
earlier release ended has no such field, so its reason is withheld also
when it was KubeNeuron's own sentence. The reason of a replacement with
the outcome `settled-by-operator` is what the operator typed, and this
rule does not withhold it. There is no `details_withheld` mark for a
withheld reason. `GET /api/v1/incidents/{id}/diagnostics` returns the
saved reason.

### Incident evidence

When an incident opens, KubeNeuron reads the node and the pods on it from the
Kubernetes API (no command runs on the node) and records an `evidence` row in
the audit trail. The incident detail returns the latest one as `evidence`:

| Field | Values | Meaning |
|---|---|---|
| `fault_location.location` | `this-node`, `shared`, `unknown` | an estimate by rule of where the fault is, not a diagnosis |
| `fault_location.rule`, `.evidence` | text | the rule that placed it (for example "evidence points to this node: …" or "shared: 3 nodes, same class, within 10 min"), and the node names it saw |
| `fault_location.group`, `.members` | incident IDs | for `shared`: the incident that started the group, fixed once set, and the incidents of the group within the window |
| `vendor_software.state` | `ok`, `degraded`, `unknown` | the accelerator resource the node advertises against what is allocatable, and the vendor's component pods on the node |
| `vendor_software.resources[]`, `.components[]` | `name`, `capacity`, `allocatable`; `name`, `state` (`running`, `not-ready`, `missing`) | the observations behind the state; pod names are not recorded |
| `network_resource.state` | `present`, `missing`, `unknown` | whether the node advertises its high-performance network resource (`vpc.amazonaws.com/efa`, `rdma/*`), with its device plugin pod in `.plugin`; not a fabric diagnosis |

Fault location, per class:

- the same class on another node within 10 minutes: `shared`. The incidents
  stay separate, one per node, and each names the same group: the group a
  member already belongs to, else the earliest incident, and it does not
  change when that incident closes. The earlier members get a later row with
  the new location;
- a device fault the node's accelerator reports (ECC, row remapping, NVLink,
  fell off the bus, GSP, thermal, power, PCIe, driver hang, diagnostic
  failure): `this-node`;
- a lost GPU: `this-node` only while the vendor software is `ok`. When the
  device plugin is not running or fewer devices are allocatable than the
  node has, pods cannot see a device that may well be healthy: that is shown
  as a software state and the location is `unknown`;
- an application XID, a silent agent or exporter, any other class: `unknown`.
- an incident opened by a manual signal (`kubeneuronctl remediate` or a
  simulation) whose class would place the fault on this node: `unknown`,
  with the rule `a manual signal names the class but does not locate a fault
  on the node`. The evidence is recorded when the incident opens, so a
  detector signal that joins it later does not change the location; a manual signal that joins an incident a
  detector opened does not change it either.
- an incident opened by a metric alert (the Alertmanager webhook) whose class
  would place the fault on this node: `unknown`, with the rule `a metric
  alert alone does not place the fault on the node; neither the agent nor the
  node's health profile has reported this class there`. When a signal of the
  agent or of the node's health profile for the same class on the same node
  joins the incident, the location is `this-node`, whether it comes before or
  after the evidence is recorded; the audit trail then has a `node-confirmed`
  row, and the incident is not held for the check of the alert against the
  agent's report
  ([Check an incoming Alertmanager alert](#check-an-incoming-alertmanager-alert)).
  Further alerts do not change the location. An incident the agent
  opened, which an alert joins later, is unchanged. If the step already waits
  for approval only because of this rule, the request is withdrawn: the round
  is closed with the decision `withdrawn` by `system`, the audit trail has an
  `approval-withdrawn` row naming the source that confirmed, the channels
  that received the request get a notice, and the policy re-evaluates the
  step. A step that waits for any other reason stays with the person. Of a
  withdrawal and a person's approve or reject, the first recorded closes the
  round, and the other is answered that the round is already decided. When
  the policy then holds the step at one of its limits, the incident stays
  `AWAITING_APPROVAL` with the withdrawn round until the limit clears: it
  shows no pending request but the limit the step waits for, the approval TTL does not expire it, and approve
  or reject is answered `409` saying that the round was withdrawn. Only
  approve and reject are a person's decisions; another decision is answered
  `400`.

Vendor software is `ok` only when every accelerator resource is fully
allocatable, a device plugin pod is recognised on the node and running, and
every recognised GPU Operator component (driver, container toolkit, device
plugin, feature discovery, DCGM, DCGM exporter, validator) is running and
ready. A node or pod list that cannot be read, or no recognised device plugin,
is `unknown`. Network is `present` when the resource is allocatable, `missing`
when its capacity shows but none is allocatable or its plugin runs without
it, and otherwise `unknown`: a node with neither may have no such network.

A device plugin pod is recognised by its `app`, `name`, `k8s-app` or
`app.kubernetes.io/name` label:

| Cluster | Device plugin | Recognised label values |
| --- | --- | --- |
| EKS | NVIDIA device plugin (Helm chart or GPU Operator), AWS Neuron device plugin | `nvidia-device-plugin`, `nvidia-device-plugin-daemonset`; `neuron-device-plugin`, `neuron-device-plugin-ds` |
| AKS | NVIDIA device plugin DaemonSet from the AKS GPU guide, GPU Operator, AMD GPU device plugin | `nvidia-device-plugin-ds`, `nvidia-device-plugin-daemonset`; `amdgpu-device-plugin`, `amdgpu-dp-ds` |
| GKE | GKE-managed NVIDIA device plugin and driver installer in `kube-system`, or GPU Operator | `nvidia-gpu-device-plugin` (driver: `nvidia-driver-installer`); `nvidia-device-plugin-daemonset` |
| Any | Intel GPU device plugin | `intel-gpu-plugin` |

A node whose device plugin carries none of these values reads `unknown`.

Evidence is shown in `kubeneuronctl incidents show <id>`, the panel and
`kubeneuron_incident_evidence_total`, and never starts or authorises a step.
A missing observation reads `unknown`, never healthy. An automatic policy
replaces a node without approval only when the fault location is
`this-node` and the node's profile is listed in
`spec.automatic.qualifiedProfiles`; see [automatic mode](playbook-authoring.md).

## Fleet

| Route | Purpose |
|---|---|
| `GET /api/v1/pools` | Read the leader’s cached accelerator pool assessments before an incident; the [CLI reference](reference-cli.md) says, under `kubeneuronctl pools`, when the leader checks a pool again. The response contains a `pools` array with pool name, cloud, accelerator node count, replacement policy, capability flag, and assessment. When present, `checked_at` gives the UTC assessment time, `reason_code` and `reason` explain the status, and `action` gives the operator a next step. On AKS, `tags_read` says whether the last check read the pool's replacement tags; when it is `false`, `tags_unread_reason` is `read-failed` (the check could not read the tags from Azure) or `node-machine-unknown` (the check could not find the cloud machine of the pool's node). Both are absent on EKS and GKE, for policy `none`, and before the first check. `last_capacity_refusal` gives the `reason` and the UTC time `at` of the last add-first request for a new node in the pool that the cloud refused for lack of capacity or quota in the last 7 days; it is absent when a later replacement in the pool succeeded, and for `RemoveFirst` and `none`. An explicit `RemoveFirst` policy omits the assessment status. Reads require operator authentication. A standby returns `503`. |
| `GET /api/v1/nodes` | registered nodes with GPU inventory and the `agent_last_seen` timestamp, from which the client can calculate heartbeat age; on Kubernetes, only records matching a node name and UID in the latest successful inventory. The SSH and BMC addresses of a bare-metal node are left out. A node whose agent does not start carries `agent_start_refusal`, `SMIMissing` or `DriverUnavailable`, from the reading of the agent Pods that readiness names the cause from (see `AgentStartRefused` below); any other node, and every node of a controller of v1.0.0-rc.2 or earlier, has no such field. Every node carries `agent_reporting`: `true` while its agent reported within the last three minutes, the bound by which the inventory summary counts reporting nodes; the panel shows the GPUs of a node without it as last known. A node that `spec.agent.nodeSelector` does not select, so no agent runs there, carries `outside_agent_selector: true`; the field is absent when the selector is unset or the node's labels could not be read |
| `GET /api/v1/nodes/{node}` | one retained node record by name, including optional `deleted_at` when the controller observed its disappearance; without the SSH and BMC addresses. The record goes when the controller deletes it, as [data and privacy](data-and-privacy.md#deletion-and-access) describes; then the route answers `404` |
| `GET /api/v1/nodes/{node}/accelerators` | latest per-vendor accelerator runtime reports |
| `GET /api/v1/accelerator-health?node=<node>` | the elected leader's last read of every accelerator health source, one row per node, source, profile, rule and device (state `healthy`, `fault`, `unknown`, `ignored`, `no-signal`, `not-read-this-term`, or `available` for an agent's source, and `no-accelerator` for a node whose agent found no accelerator), at most 5000 rows with `truncated`; `node` is an exact name; a standby answers `503`. See [accelerator health](accelerator-health.md#seeing-what-was-read) |
| `GET /api/v1/targets?port=<p>` | Prometheus `http_sd` target groups for the same nodes returned by the node list; `port` is 1–65535, `9400` when left out, anything else `400` |
| `GET /api/v1/report/recovery?window=<Go duration>` | recovery report aggregated from the incident store over a trailing window (default `168h`, max `8784h`): degraded GPU-hours, time to recover, incident details and optional savings estimates with the manual baseline. `accelerator_groups` counts the window per accelerator resource in its own unit (`saved_estimate` with `cost_estimate` where `spec.recoveryCostRates` sets a rate, `saved_cost_estimate_total`), and `device_count_unknown` the node-hours of incidents with no recorded device count (`classes[]` carry the same two per class, without saved estimate or cost; `incident_details[].accelerators` is what each incident recorded when it opened); the `*_gpu_hours` fields count `nvidia.com/gpu` and `amd.com/gpu` only. See [`kubeneuronctl report`](reference-cli.md#recovery-report) for what each number counts. A controller that cannot compute it answers `500` (`recovery report failed; the controller log has the error`), never an empty report |

Pool entries on v1.0.0-rc.2 omit `tags_read`, `tags_unread_reason` and
`last_capacity_refusal`. That version also lacks the `no-accelerator` state
in accelerator health. Read from the v1.0.0-rc.2 and v1.0.0-rc.3 controller code.

## Control

On a kind cluster with v1.0.0-rc.2, `GET /api/v1/store-retention`,
`GET /api/v1/notification-drops` and `GET /api/v1/provider-holds` each
returned `404`. The controller this guide describes registers all three
routes. Read from the code.

| Route | Purpose |
|---|---|
| `GET /api/v1/inventory-summary` | requires operator read access. Returns a JSON object with string-valued counts, including `reportingNodes` and `gpuCount`, and timestamps. |
| `GET /api/v1/runtime-config` | requires operator read access. Returns a JSON summary of the loaded configuration, including its load time, execution mode and policy and playbook counts; `reload_failed_at` is present once two polls in a row have failed to load the configuration files, and is the time of the first failed poll since the last good load; the error is in the controller log only. `reload_failure` is returned only when the last try read the configuration files but could not write the node pause set to the store; its value is then `pause_set_not_written`. It is absent when the last try failed to load the files and when nothing failed. `pause_set_not_written_since` is returned with leader election only: it is present once the leader has failed twice in a row to write the node pause set to the store while the configuration files themselves load, and is the time of the first failed try since the last good write. It is absent from the first poll that fails to load the files, so never together with `reload_failed_at`. The [Quickstart](quickstart.md) compares `source_digest` with `published.config_digest` after a configuration change. |
| `GET /api/v1/version` | responding leader's build version as `{"version":"<tag>"}`; requires operator authentication, returns 503 on standby |
| `GET /api/v1/store-retention` | how long the workflow store keeps records: for `incidents` and `events`, the period configured and the period the next retention pass applies (`configured_seconds`, `applied_seconds`; `0` keeps records until the store is deleted), and, at the top level, the history that raises a shorter period (`floor_seconds`, `floor_reason`); on the leader, while a period is set, how the last retention pass stands (`last_pass`: `state` is `running`, `finished`, `interrupted` (the controller stopped or no longer leads), `failed` (a statement failed; the controller log says why), or `none` before the first pass since this controller became the leader, `at` is when it started running or when it ended, and `events_seconds` and `incidents_seconds` are the periods it applied); requires operator authentication |
| `GET /api/v1/notification-drops` | the notifications the leader's channels lost since the controller started: `since`, and for `queue_full` (dropped because a channel's queue had no room for it, which for a message other than an approval request can be before the queue is full) and `dead_letter` (dead-lettered after the last delivery attempt failed) the `count`, the `approval_requests` among them, and the time and channel of the last loss (`last_at`, `last_channel`; absent while `count` is `0`). Only counts, times and channel names: no channel address and nothing a notification said. Requires operator authentication, returns 503 on standby |
| `GET /api/v1/provider-holds` | the incidents that wait because their cloud provider does not let KubeNeuron take the node out of service, as `holds`: one entry for each reason code, one for the node pool's codes together and one for the waits without a code, each with `line` (the line `kubeneuronctl status` prints: how many incidents wait, why, what to do, up to five of the incidents and the reason codes), `incidents` (the IDs of all of them) and `codes` (their reason codes, absent for the waits without a code); an empty list when none waits. The leader counts an incident while its last check was at most two minutes ago or it is waiting for its turn for the next check. A line can therefore show a wait whose cause has already gone, until that incident's next check. After a restart of the controller or a change of leader, an incident is counted from its first check, which comes later when checks for other incidents come first. See [Incidents that wait for the cloud provider](operations.md#incidents-that-wait-for-the-cloud-provider). Requires operator authentication, returns 503 on standby |
| `GET /api/v1/pause` | current global pause state as `paused`; `changed_at` (UTC) says when the last pause or resume was made, and `actor` says who made the pause in force; `actor` is absent after a resume, and both are absent while the controller knows of no such change; `store_older` is `true` when the pause includes the controller's own pause for a store older than the one it last used; `store_other` is `true` when it includes the controller's own pause for a store that is not the one it last used |
| `POST /api/v1/pause` | Pause automated remediation. Body `{"actor?","reason?"}`, any other field `400`. With the shared token, send `{"actor":"<label>"}` in the JSON body. When the body has no `actor`, or a blank one, the actor is read from the request header `X-KubeNeuron-Actor`, encoded as for `DELETE /api/v1/pause`, and, without the header or with a blank one, from `?actor=<label>`, as older clients send it; a header that is not validly encoded is then refused with `400`. `reason?` is recorded in the audit event of the pause as `params.operator_reason`, and only when the request pauses: a pause sent while automation is already paused writes no event, so its reason is not kept. It is stored as sent and is read back only from the audit events, by everyone who can read them: put no secret or personal data in it. Repeating a pause keeps the first pause and cancels undelivered actions again without writing another audit event. See [Pausing automation](operations.md#pausing-automation). |
| `DELETE /api/v1/pause` | Resume automation. With the shared token, send the actor in the request header `X-KubeNeuron-Actor: <label>`, percent-encoded as in a URL path; a header that is not validly encoded is refused with `400`. Without the header, or with a blank one, the actor is read from `?actor=<label>`, as older clients send it. The request body is not read. Repeating a resume leaves queued actions and the audit unchanged. |

Seen on a kind cluster with v1.0.0-rc.2. With the shared token, pausing
with a JSON actor returned `204`. Resuming with the actor only in JSON returned
`400` and left automation paused. Resuming with the query actor returned
`204` and cleared the pause.

On a kind cluster with v1.0.0-rc.2, `GET /api/v1/pause` returned only
`paused` after each pause and resume. The rc.2 response can also include
`store_older`. The v1.0.0-rc.3 controller adds `actor` and `changed_at`.
Read from the controller code.

## Remediation intelligence

The operational paths use one side-effect-free, versioned decision
evaluator. A response that contains a decision also contains its evaluator
version, configuration digest, explicit expiry, reason codes, limits, and
redacted evidence references. A snapshot is immutable once captured: a newer
agent report or policy produces another snapshot instead of changing an old
preview, simulation, incident, or audit result.

A decision's `human_summary` names its state and reason codes. Where the
reasons need more words, it goes on after `" — "` with what happened and
what to check, and `explanation` carries that text on its own.
`explanation` is absent when the reason codes say it all, and in a decision
that an earlier controller recorded; there the text after `" — "` in
`human_summary` is the explanation, which is how the panel and
`kubeneuronctl readiness` read it.

Every mutable route in this section requires an `Idempotency-Key` header
(1–256 bytes). Reusing a key with different input returns `409`; a successful
retry returns the same durable resource and sets `Idempotent-Replay: true`.
Mutations of an existing resource also take `resource_version` from the last
GET; `409` means reread rather than overwrite a newer lifecycle state.

The controller applies a per-source, per-operation quota as a last-resort
direct-access guard (`20/min` for upload/preview/plan creation, `30/min` for
diagnostics and simulation, `60/min` for small lifecycle operations). A
deployment may impose a stricter gateway policy. A quota response is `429`
with `Retry-After`.

Three surfaces below — runtime contract coverage, the candidate runtime
contract impact inside previews, and runtime contract qualifications — form
the **GPU Runtime Contract Lifecycle** interface. They are unit-tested and driven by the
CPU-only kind integration harness against a real controller with synthetic
accelerator evidence. That harness reads coverage for one node, not the fleet
page `GET /api/v1/runtime-contracts/coverage`, which is unit-tested. No GPU
hardware run has called them. All three are statements
about evidence: none of them is read by admission, incidents, action dispatch,
verification before resolve, or `GPUAutonomyPlan`, and none adds a CRD, RBAC
rule, or store migration.

### Readiness and evidence

| Route | Purpose |
|---|---|
| `GET /api/v1/readiness` | stable node-name ordered fleet page with `items`, optional opaque `next_cursor`, and evaluator version |
| `GET /api/v1/nodes/{node}/readiness` | one live explainability response: snapshot (without the node's SSH and BMC addresses), typed decision, reason codes, limits, evidence references and effective digest; plus an additive `topology` object (the device topology classification below) when the controller classifies device topology |
| `GET /api/v1/nodes/{node}/topology` | one live, read-only `topology-classification/v1` document: the node's device layout and whether device-scoped actions are eligible on it |
| `GET /api/v1/nodes/{node}/evidence` | redacted evidence-reference timeline for the current node decision |

A node whose record carries `deleted_at` is answered `404` with the text
`node "<name>" is gone: Kubernetes deleted its Node object` by the topology and
evidence routes of that node, by `GET /api/v1/nodes/{node}/runtime-contract`
and by `POST /api/v1/incidents/from-simulation` for that node. The readiness
route of the node, `POST /api/v1/health-checks` and `POST /api/v1/simulations`
answer the same way, unless the cluster has a node of that name again: then the
node is judged as a node with no registered agent, the stored record and the
accelerator reports of the deleted node are not used, and readiness comes
without the `topology` object. When the cluster cannot be read, these three
answer `503` with `node inventory unavailable`. `POST /api/v1/incidents` takes
such a node for the whole node only: with a `gpu_uuid` it is refused with
`400`. `GET /api/v1/nodes/{node}` still returns the record. A node of that name
registered again with another UID is answered as before. The controller's own
work on open incidents of the node does not go through these routes and is not
changed by this answer.

Fleet readiness accepts `limit` (1–500), opaque `cursor`, `state`
(`Eligible`, `ObservedOnly`, `Blocked`, `Unknown`, `NotApplicable`), `vendor`, `profile`,
`tenant`, `cluster`, and `stale=true`. Tenant and cluster filters map to the
node labels `kubeneuron.io/tenant` and `kubeneuron.io/cluster`; they are a
filtering contract, not a substitute for Kubernetes RBAC on the API itself.
KubeNeuron does not set or protect these labels; see
[qualification](#runtime-contract-qualifications-evidence-only).

On a kind cluster with v1.0.0-rc.2, the filter `state=NotApplicable`
returned `400`. That controller accepts the first four states above.
The v1.0.0-rc.3 controller also accepts `NotApplicable`. Read from its code.

The `profile` of a snapshot has the keys `name`, `node_selector`, `vendor`,
`profile_digest`, `driver_version`, `runtime_version`, `profile_uid`,
`profile_generation`, `max_report_age` and `allowed_actions`, and each
allowed action has `action`, `scopes` and
`require_verified_unpartitioned_topology`. `max_report_age` is an integer of
nanoseconds. An earlier controller wrote these keys as Go field names, such
as `DriverVersion`.

A node with no GPUs detected is `NotApplicable` with reason `NoAccelerators`
and no required action for an `observe` request, which readiness and
candidate previews make, whether or not its agent still reports. On such a
node the agent registered no GPU when it last reported, the node has never
sent an accelerator report, and the Kubernetes Node advertises no
accelerator resource, at any count, and carries none of the labels that
KubeNeuron checks for as signs of a GPU or TPU: `nvidia.com/gpu.present`,
`cloud.google.com/gke-accelerator`, `cloud.google.com/gke-tpu-accelerator`,
`eks.amazonaws.com/instance-gpu-count`, `karpenter.k8s.aws/instance-gpu-count`,
`karpenter.k8s.aws/instance-accelerator-count`, `k8s.amazonaws.com/accelerator`,
`kubernetes.azure.com/accelerator`, `karpenter.azure.com/sku-gpu-manufacturer`
and `karpenter.azure.com/sku-gpu-name`, whatever their value, and a Node
Feature Discovery `feature.node.kubernetes.io/pci-….present` label of an
NVIDIA or AMD device. The snapshot says so in `accelerator_presence`: `none`;
it is absent otherwise. Where the agent no longer reports, the snapshot also
carries `agent_silent_since`: the time, in UTC, of the agent's last
registration, at which it registered no GPU; it is absent otherwise. The
explanation says that no GPUs were detected and, if the node has a GPU, to
check that its driver and device plugin are installed; where the agent no
longer reports, it says instead when, in UTC, the agent last reported and
found none, that no KubeNeuron agent has reported from the node since, and,
if the agent was not removed on purpose, to check the agent pod on the node.
Nothing is assessed on the node and no action is permitted on it; a
`diagnostic` request with no accelerator action, which is what a Quick or
Extended health check sends, gets the same decision, whether or not the
agent still reports, except in the two cases named below; any other request
finds no evidence there: `Unknown` with `EvidenceStale`, or with
`NoHealthyAgent` where the agent no longer reports. A node that may
have an accelerator stays `Unknown` until its first report, with
`EvidenceStale`, or with `NoHealthyAgent` where its agent no longer reports:
one that advertises an accelerator resource or carries such a label, one
that reported before, and one whose Node the controller cannot read; a node
whose agent registered GPUs, and one whose last report names the profile that
selected it then, can be `ObservedOnly` instead while its agent reports, as
the next paragraph says. Fleet readiness returns a node with no
GPUs detected for `state=NotApplicable`, and not for `state=Unknown` or
`stale=true`; `kubeneuronctl readiness` and the panel name such nodes under
their table rather than in it, and say how many of them have no agent that
reports. A candidate preview lists the node as unchanged unless the
candidate changes its decision. A snapshot captured by an earlier controller
has no `accelerator_presence` and is evaluated as before. This is checked in
unit tests; it has not run on a live cluster.

A GPU node that has never sent an accelerator report is `ObservedOnly` with
reason `ProfileMismatch` and required action `review_runtime_profile` for an
`observe` request when no `AcceleratorRuntimeProfile` selects it for the
vendor of the GPUs its agent registered, or more than one does: the
operator-managed NVIDIA agent sends no report until exactly one profile
selects its node. The agent registers the GPUs that nvidia-smi lists, so that
vendor is NVIDIA. The snapshot says which case it is in `profile_selection`,
and the explanation and the panel are those of such a node that reported
(see `profile_selection` below). A node that exactly one profile selects
stays `Unknown` with `EvidenceStale` until its first report. For an `observe`
request, the snapshot of a node
that one profile selects carries that profile in `profile` and says
`first_report_due`: `true`, which is absent otherwise, so fleet readiness
returns the node for `profile=<name>`; the explanation says that a runtime
profile selects the node and its agent has not sent the first accelerator
report yet, and to check the agent's Pod on the node and its log if that
does not change in a few minutes. A `diagnostic` request with no accelerator
action gets the same decision, required action and explanation, except in
the two cases named below. Any other request on such a node finds no
evidence there, as before. A candidate preview assesses a candidate profile
on such a node for the same vendor (see
[Candidate runtime contract impact](#candidate-runtime-contract-impact-pre-deploy-static-non-authorizing)).
A node that reported before is `Unknown` with `EvidenceStale` once its last
report is old, unless no profile, or more than one, selects it for the vendor
of that report and the report names the profile that selected the node when
the agent sent it, as the NVIDIA reports of the operator-managed agent do.
That agent sends no report then either, so such a node, for example after its
profile was removed, is `ObservedOnly` with `ProfileMismatch` for an
`observe` request while its agent reports, whatever the age of its report:
fleet readiness returns it for `state=ObservedOnly` and not for `stale=true`,
and a candidate preview includes it. Any other request on it finds its report
stale. This is checked in unit tests; it has not run on a live cluster.

A node that shows NVIDIA GPUs, whose agent reports and registered none, and
that has never sent an accelerator report stays `Unknown` with
`EvidenceStale` for an `observe` request, but its required action is
`check_agent_gpu_access`, not `refresh_evidence`. The node shows NVIDIA GPUs
when its Kubernetes Node carries the label `nvidia.com/gpu.present` or
advertises the resource `nvidia.com/gpu` or one whose name after
`nvidia.com/` begins with `gpu-`, `gpu.` or `mig-` or ends with
`_monitoring`; another `nvidia.com/` label or resource is not such a sign.
The snapshot says so in `accelerator_presence`:
`unseen`. Where the arguments of the agent DaemonSet say why its agents read
no NVIDIA GPU, the snapshot carries that reason in `gpu_visibility_reason`,
as the `GPUVisibility` condition and `kubeneuronctl status` name it:
`HostToolingNotConfigured`, `RuntimeDidNotExposeGPUs` or
`DeviceAccessDisabled`; the controller reads the DaemonSet for it at most
once a minute. The explanation says that the node shows NVIDIA GPUs but its
agent registered none and has sent no accelerator report, followed by the
text of that reason or, without one, what to check. Fleet readiness returns
the node for `state=Unknown` and `stale=true`, as before. Where the agent no
longer reports, the node is `Unknown` with `NoHealthyAgent`, as before, and
its snapshot carries neither field. A `diagnostic` request with no
accelerator action gets the same decision, required action and explanation,
except in the two cases named below. Any other request on such a node finds
no evidence there, as before. A snapshot captured by an earlier controller
has neither field and is evaluated as before. The status, the required
action, the two snapshot fields, the explanation and a silent agent's status
are checked in unit tests. That fleet readiness lists such a node, that the
DaemonSet is read at most once a minute and that a silent agent's snapshot
has no `gpu_visibility_reason` are read from the code. None of it has run on
a live cluster.

For an active diagnostic request the snapshot can carry `health_check_stop_reason`.
`HealthCheckPaused` means automation is paused. `HealthCheckDryRun` means the
installation is in DryRun. `HealthCheckNodePaused` means a `GPUNodeConfig`
pauses the node; the explanation names the node. Each of these reasons
blocks Quick and Extended checks, and a check that is queued and not yet
given to the agent is cancelled with the same explanation. Automation paused
goes before DryRun, and both go before a node pause. Passive checks read
existing evidence and omit this field.

A request that would be `Blocked` with `MaintenanceWindowClosed` or
`MaintenanceWindowOpen` is `Blocked` with `ConfigurationNotLoaded` and the
required action `check_configuration_load` while the configuration that the
operator published is not the one the controller has loaded; see "When a
configuration change takes effect" in `docs/operations.md`. Whatever is decided
before a maintenance window is decided before this too, as before. A candidate
preview's snapshots do not get this reason. Checked in unit tests; not run on a
live cluster. A snapshot that gets this reason carries
`published_config_not_loaded` as `true`; in every other snapshot the field is
left out.

The readiness snapshot also records how the installation configures host tooling.
`host_tooling_disabled` is true when node-level actions are disabled in the
controller configuration. Where permission is denied, `node_level_denial`
names the missing permission (`OperatorPermissionRequired` or
`InstallationOptInRequired`). `dcgmi_path_set` is true when the installation
specifies `spec.agent.hostTooling.dcgmiPath`. It does not confirm that the
binary exists on the node. False booleans and empty reasons are omitted.
Snapshots from earlier controllers omit all three fields.

With `node_level_denial` set, the agent runs without the host tooling
mounts, so it has no DCGM client and may send no newer accelerator report.
On a node that a profile selects, a `diagnostic` request with no accelerator
action is then `Blocked` with `RuntimeNotReady` and required action
`allow_node_level_actions`, whatever the node's last report says, where the
node has sent one: a Quick or Extended health check is blocked at once and
nothing is queued. An `observe` request whose report is stale is `Unknown`
with `EvidenceStale`, as before, but its required action is
`allow_node_level_actions`, not `refresh_evidence`. In each case, and after
the `ResetUnavailable` text of a report that is still fresh, the explanation
is the text of the missing permission that `kubeneuronctl status` shows. A
`diagnostic` request on a node that no profile selects, or more than one
does, and whose last report is fresh or names the profile that selected the
node then, gets the decision that an `observe` request gets there:
`ObservedOnly` with `ProfileMismatch`, not `Unknown` with `EvidenceStale`.
Where the last report is stale and names no profile, a `diagnostic` request
is `Unknown` with `EvidenceStale` where no other reason comes first. A node
that has never sent an accelerator report is decided as the paragraphs
below say.

On a node whose agent reports and that has sent no accelerator report, a
`diagnostic` request with no accelerator action gets the decision of an
`observe` request: state, reasons, required action and explanation. A Quick
or Extended health check there is `blocked` and nothing is queued. Where the
agent no longer reports, the request gets the `observe` decision only on a
node with no GPUs detected, as above; on any other such node it is `Unknown`
with `NoHealthyAgent`, as before. There are two exceptions. A node whose
snapshot carries `agent_start_refusal` is decided as before: where no other
reason comes first, a `diagnostic` request there is `Unknown` with
`EvidenceStale` while the agent reports in, and `Unknown` with
`NoHealthyAgent` once it no longer does. On a node whose
agent reports and that a profile selects while `node_level_denial` is set,
the `diagnostic` request does not get the `observe` decision: it is
`Blocked` with `RuntimeNotReady` and the required action
`allow_node_level_actions`, as on a node that has sent a report, while the
`observe` request stays `Unknown` with `EvidenceStale`; where no GPUs are
detected on that node, both requests are `NotApplicable` with
`NoAccelerators`. Where the agent registered no GPUs and the Kubernetes Node
shows an accelerator sign that is not NVIDIA's, or its signs cannot be read,
both requests are `Unknown` with `EvidenceStale`, and the explanation says
that the agent reports in but registered no GPUs and has sent no accelerator
report. This is checked in unit tests; it has not run on a live cluster.

A node that the cluster lists and of which KubeNeuron has no current record
is `Unknown` with `SnapshotIncomplete`, with no required action, for an
`observe` and for a `diagnostic` request. This is a node on which no agent
has registered and whose Kubernetes Node advertises no accelerator resource;
one that advertises one, until the controller has recorded it; and a node
that left the cluster and whose name the cluster lists again, until its new
agent registers. The explanation says that no KubeNeuron agent has
registered from the node since it joined the cluster and gives the `kubectl`
command that lists the agent Pod on it; it does not say whether an agent Pod
runs there. A Passive health check completes on such a node. This is checked
in unit tests; it has not run on a live cluster.

When no healthy agent runs on a node, an `observe` request is `Unknown` with
reason `NoHealthyAgent`, as before, and the explanation says which case it
is: that no KubeNeuron agent runs on the node, and that the node selector and
tolerations of the agent DaemonSet decide where it runs; or when, in UTC, the
agent on the node last reported. In the second case it then says that if
`spec.agent.nodeSelector` no longer selects the node, no agent runs on it and
the selector must match the node's labels for KubeNeuron to watch the node
again, and otherwise to check the agent's Pod and log; it does not say which
of the two applies. This is checked in unit tests; it has not run on a live
cluster. Other requests carry no such explanation. An `observe` request on a
node with no GPUs detected is `NotApplicable` instead, as above, whether or
not its agent still reports.

When the agent on a node last exited with code 78 or 79 and the kubelet
restarts it, an `observe` request is `Blocked` with reason
`AgentStartRefused`, whatever the node's last report says and whether or not
its agent ever registered. A global stop, a paused node and an active
maintenance window still go first, as for any request, and a node of which
KubeNeuron has no current record stays `Unknown` with `SnapshotIncomplete`,
as above.
The agent exits so only with host tooling set in `spec.agent.hostTooling`
and node-level actions on. The snapshot names the cause in
`agent_start_refusal`. `SMIMissing` is code 78: the agent could not find
nvidia-smi in the host tooling, and the node's PCI bus shows an NVIDIA GPU
or cannot be read. Its required action is `fix_host_tooling`.
`DriverUnavailable` is code 79: the agent found nvidia-smi but could not
read the NVIDIA GPUs with it. Its required action is `check_nvidia_driver`.
The explanation says the cause, that KubeNeuron runs no step on the node
that needs the agent, and what to do. The controller reads the exit codes
from the status of the agent Pods of every agent DaemonSet of the
installation, the journal variants included, at most once a minute for all
nodes; the text comes from the controller, not from the agent. The last exit
code counts also while the restarted agent runs and is not ready yet, for up
to a minute after its start: the agent checks nvidia-smi before it can be
ready, and gives nvidia-smi at most ten seconds to answer (read from the
code). Once the agent is ready, or has run longer, the node is decided as
before at the next reading. When the Pods cannot be read, no node gets this
reason until the next reading. Other requests carry the same field but are
decided as before, so where the agent no longer reports, or never registered
on a node whose Kubernetes Node advertises an accelerator resource, they are
`Unknown` with `NoHealthyAgent`, as for any node whose agent does not
report; a node of which KubeNeuron has no current record is `Unknown` with
`SnapshotIncomplete`, as above. Where such a request is not `Eligible`, its
explanation starts with the explanation of the `observe` request; its state,
reasons and required actions do not change. The snapshot that the live reset
admission records has no such field: the admission does not read the agent
Pods. A snapshot captured by an earlier controller has no such field.
A client that checks reason codes against a closed list must accept
`AgentStartRefused`. This is checked in unit tests; it has not run on a live
cluster.

### Device topology (read-only)

`GET /api/v1/nodes/{node}/topology` classifies one node's device layout from
the evidence the controller already holds and says whether a device-scoped
action (a GPU reset) is eligible on it. The same document is embedded
additively as `topology` in `GET /api/v1/nodes/{node}/readiness`; fleet
readiness pages do not carry it. The only case in which the single-node
readiness response omits the field is a controller with no classifier wired
(older wiring); when a classifier is wired and its build fails, the whole
readiness request fails with the error below rather than silently dropping
`topology`. It explains; it never changes the readiness `decision` beside
it. The route is a read behind the ordinary operator `get` authorization: no
`Idempotency-Key` or per-source quota, nothing persisted,
nothing in admission changed by asking. The classifier can only narrow: a
reset the existing evidence gate refuses stays refused, and a `refused`
classification holds a reset that gate would have admitted.

An unknown node is `404`. A `503` is "could not assess", never a
classification: the workflow store cannot retain accelerator reports (it
does not implement the report store, checked before any read, so a known and
an unknown node answer the same `503`), the node or report read fails, or
`GET /api/v1/nodes/{node}/topology` has no classifier wired. A report store
that simply holds no NVIDIA report for the node is not an error: that is
ordinary evidence, classified `unknown`/`refused` with `ReportMissing`.
This is what a node shows until its agent posts its first device report: right after an installation, or while no runtime profile selects the node. An impact preview computed in that time shows the `unknown` layout with device actions refused. Cordon, drain and replacement do not depend on the layout.

The same classification is also captured into every decision snapshot built
for a `reset-device` request with `physical-device` scope, whichever adapter
asked for it: a `POST /api/v1/simulations` with that action and scope, and
the shared-evaluator snapshot the live reset admission records (an incident
or autonomy-executed reset) before the reset gate's own narrowing step. The
snapshot carries it as `topology`, and a `refused` classification turns the
decision `Blocked` with reason `TopologyUnqualified` and required action
`review_device_topology`. It is consulted last and only narrows: it cannot
unblock a decision that any other check blocked, and node-scoped resets,
reboots, observe-class and diagnostic requests carry no classification and
are evaluated exactly as before.

When the report matches the profile but is not `ready`, the decision names
why. `ResetUnavailable` (required action `replace_node_to_repair`): the report
is degraded only because the node offers no reset for its GPUs, as on the
EKS and GKE VMs in our runs. On the AKS VM in our run the agent reported that a GPU reset is available. A GPU reset has not run on a live cluster, so whether it works there is unknown. `TopologyUnqualified`: the reset is withheld because the topology
is partitioned or unknown. `RuntimeNotReady` (required action
`check_node_runtime`): any other reason, such as a DCGM that does not answer
the agent. A report that names no runtime version because DCGM did not
answer the agent is read the same way, not as `DriverUnsupported`; that
reason stays for a runtime version the agent attested and the profile does
not pin. A `diagnostic` request with no accelerator action is `Eligible`
on a `ResetUnavailable` report with `verified-unpartitioned` topology; every
request for an accelerator action stays `Blocked`. An `observe` request on
that report, which readiness and candidate previews make, is `ObservedOnly`
with the same reason, not `Blocked`: no accelerator action can pass on it
either way.

An agent with no DCGM client, which is the default, says that DCGM is not
available to it; an agent whose DCGM does not answer says which DCGM probe
failed, as an agent older than v1.0.0-rc.2 also does without a client.
Where starting the configured client fails with an error other than a
missing client file, or the client exits with status 126 or 127, the agent
says for the runtime version probe or the discovery probe that the DCGM
client did not start, and the explanation names
`spec.agent.hostTooling.dcgmiPath` and `spec.agent.hostTooling.libDirs`. A
client that exits with another status gives a failed probe.
On a
report that is degraded only because the GPUs cannot be reset and the agent
has no DCGM client, with `verified-unpartitioned` topology, an `observe`
request is `ObservedOnly` with reason `ResetUnavailable` too, and the
explanation says that DCGM diagnostics are not set up and how to set them up.
A `diagnostic` request there is `Blocked` with reason `RuntimeNotReady` and
says that the agent has no DCGM client, and a request for an accelerator
action is `Blocked` with reason `ResetUnavailable`. Where the GPUs can be
reset, a report from an agent with no DCGM client is `RuntimeNotReady` for
every request. Unit tests check these states and reasons; for an accelerator
action other than a reset of one GPU they check the state only. None of it
has run on a live cluster.

A node that no `AcceleratorRuntimeProfile` selects is `ObservedOnly` with
reason `ProfileMismatch` and required action `review_runtime_profile` for
every request while its report is fresh, as a node that more than one profile
selects is; a GPU node that has never sent an accelerator report, or whose
last report is old and names the profile that selected it then, is so only
for an `observe` request, as [Readiness and evidence](#readiness-and-evidence)
says. The snapshot
says which in `profile_selection`: `none` where no profile selects the node
and `ambiguous` where more than one does; it is absent otherwise. On `none`
the explanation says that KubeNeuron runs no GPU reset and no DCGM diagnostic
on the node, that observation and node replacement do not need a profile,
and how to add one, and the panel shows the node in grey as having no
runtime profile. On `ambiguous` it says that KubeNeuron applies none of them
and that their selectors must be changed so that only one selects the node;
the panel shows that node as one that needs attention, as before. The After
decision of a candidate preview says the same of the candidate's profiles. A
snapshot captured by an earlier controller has no such field and is
explained as before. This is checked in unit tests; it has not run on a live
cluster.

A node whose report matches its profile and is `ready` is `ObservedOnly`
with reason `NoGPUActionAllowed` and required action `review_runtime_profile`
for an `observe` request when the profile allows none of the actions that
the agent reports, at the scopes it reports them. The usual case is a profile
with an empty `allowedActions`, as in the example of
[Accelerator runtime profiles](accelerator-runtime-profiles.md), on a node
whose agent reports that it can reset its GPUs; where it cannot, the report
is not `ready` and the reason is `ResetUnavailable`, as above. The
explanation names the profile and says that it allows none of the GPU
actions that the agent reports on the node, so KubeNeuron runs no GPU reset
there; where the agent reports `reset-device` and the profile does not list
it, it also says to add `reset-device` to `spec.allowedActions` of the
profile and names
[Allow actions on a GPU node](accelerator-runtime-profiles.md#allow-actions-on-a-gpu-node).
Where the agent reports no action at all, the explanation says so instead.
The panel shows the node in grey with "no GPU action allowed". An earlier
controller gave this decision no reason code. Other requests are decided as
before. This is checked in unit tests; it has not run on a live cluster.

Where the profile has no `reset-device` entry, a playbook with a GPU reset
step does not start on such a node: before the first step the incident goes
to a person, and the node is not cordoned or drained. The handover names the
profile and says to add `reset-device` to its `spec.allowedActions`. A
dry-run incident is not stopped. The same holds for a node-recovery step
whose action the profile does not allow; a node that no profile selects is
not checked for those steps. See "A GPU reset needs a runtime profile
that allows it" in the
[Operations guide](operations.md#resetting-a-gpu-means-stopping-nvidias-own-monitoring).
This is checked in unit tests, and was run once on a kind cluster without
NVIDIA GPUs with a profile that has `allowedActions: []`; it has not run on a
live cluster.

| Field | Values | Meaning |
|---|---|---|
| `version` | `topology-classification/v1` | document version |
| `topology` | `whole-device`, `mig`, `time-sliced`, `dra-managed`, `mixed`, `unknown`, `none` | the layout found; only `whole-device` can be eligible. `none` is a node with no accelerator detected, the same node that readiness shows as `NotApplicable` with `NoAccelerators`: its agent found no GPU, it shows no accelerator resource or label, and no NVIDIA report or advertisement says otherwise; there is no layout to classify. `dra-managed` is DRA in use (a slice or a claim for the node) with no device-plugin facet beside it; DRA beside a whole-GPU, MIG or time-slicing advertisement is `mixed`, as is MIG beside time-slicing or beside a whole-GPU advertisement under any `mig.strategy` other than `single`. `unknown` is missing, implausible or contradictory input and is always refused. Readiness never decides the layout, only the verdict: a `whole-device` layout whose agent report is fresh, verified-unpartitioned and inventoried but not `ready` stays `whole-device` with `per-pod` attribution and is `refused` with exactly `ReportNotReady` — the agent established the layout and cannot stand behind a device action, seen on an EKS cluster with one NVIDIA T4 (the guest had no PCI reset for the device, so the agent degraded its report; see the operations guide) |
| `device_actions` | `eligible`, `refused`, `not-applicable` | the verdict on device-scoped actions; `not-applicable` is exactly `none`, which has no device to act on and is not eligible; `eligible` is exactly `whole-device` with no reasons, and `ReportNotReady` is the one reason that can stand beside a `whole-device` layout |
| `attribution` | `per-pod`, `device-wide`, `unknown` | how a fault on a device maps to workloads; `device-wide` under time-slicing, where every pod on the GPU is hit |
| `reasons` | stable codes in canonical order | `ReplicasLabelInvalid`, `MigStrategyLabelInvalid`, `MigPartitioned`, `TimeSliced`, `DraManaged`, `DraObservationInvalid`, `MixedTopology`, `ReportMissing`, `ReportStale`, `ReportNotReady`, `ReportNoPhysicalDevices`, `WholeDeviceCountMismatch`, `NoAccelerators`, `TopologyUnknown`; empty when eligible. `NoAccelerators` is the one reason of `none`. `WholeDeviceCountMismatch` is a node whose `nvidia.com/gpu` advertisement counts a different number of devices than the fresh, ready, verified-unpartitioned report counts physical GPUs, with no partition, sharing or DRA facet beside it to explain the difference (the shape a time-slicing device plugin leaves on a node without GPU Feature Discovery labels: physical x replicas under the whole-GPU name and nothing else). It is refused as `unknown`; the cause is not inferred, so it is never reported as `TimeSliced` |
| `evidence` | | the normalized inputs: `resource_source` says where the advertisement came from and is `node` (the node object's own `nvidia.com/gpu`, `nvidia.com/mig-*` and `nvidia.com/gpu.shared` capacity and allocatable, counted beside it), `not-applicable` (the platform explicitly says it has no device-plugin advertisement, so the agent report is the whole of the evidence) or empty (unobserved: no observer, an unreadable or absent node, or an observer answering without a known source; always refused); then the GPU Feature Discovery label values the classifier reads (trimmed and bounded, never raw), and the NVIDIA agent report's observation time, topology safety, readiness, physical device and partition counts and freshness |
| `dra` | `state` is `disabled`, `not-observed` or `observed` | the Dynamic Resource Allocation observation, below |
| `summary`, `observed_at`, `inputs_digest`, `node`, `node_uid` | | a human rendering, the evaluation time, and a SHA-256 over the canonical normalized inputs (not the time), so identical evidence shares a digest and any changed input changes it |

DRA is opt-in through `spec.safety.topologyClassifier.dra.enabled` and off by
default: `dra.state` is then `disabled`, DRA is not consulted, and the
classification says so. When enabled the controller lists
`resource.k8s.io/v1` ResourceSlices (that version only, list only, bounded to
five seconds; beta versions are never consulted) and inspects the
`resourceClaims` entries in the Pod spec of the Pods scheduled on the node
through the core Pod list it already holds. DRA discovery reads no
ResourceClaim object and writes nothing in the group, so its conditional RBAC
grant is `resourceslices` list alone. ResourceClaims are read only to decide
whether a pod holds a GPU, by the `EvictGPUWorkload` step, the impact
preview, the checkpoint advisory before that step and its dry run, with
`get`, for the pods on the node that reference a claim, through a rule every
installation holds; of each claim only
`status.allocation.devices.results[].driver` is used (see
[Writing playbooks](playbook-authoring.md)). `observed` carries `api_version`, bounded
`resource_slices` and `devices` counts for slices published for this node by
`spec.nodeName`, `drivers` (the sorted list of distinct validated driver
names across those slices, at most eight, not a count), `pods_inspected:
true`, and `claim_pods`, `direct_claims` and `template_claims`; any slice or
claim reference for the node classifies it `dra-managed` (or `mixed` beside
a device-plugin facet). `not-observed` carries a short stable `reason` and
is always refused, because the configuration says DRA may be in use and
nothing proved otherwise. The reasons the Kubernetes platform currently
emits include `api-unavailable` (the apiserver answered the v1 list with
not-found, so it serves no DRA or only a beta version), `forbidden`,
`timeout`, `list-failed`, `pods-forbidden`, `pods-list-failed`,
`locality-unsupported` (a slice scoped by nodeSelector, allNodes or
perDeviceNodeSelection, which this version does not evaluate),
`locality-invalid`, `driver-invalid`, `malformed-object`,
`malformed-claim-reference`, `bounds-exceeded`, and
`dynamic-client-unavailable` or `platform-cannot-observe` for a controller
that cannot read the group at all; the list is not a closed set and the
reason is a bounded token, so read it as explanation rather than matching
on it. The classifier also re-checks every observation it is handed: an
`observed` answer from a version other than `resource.k8s.io/v1`, without
`pods_inspected`, with counts out of bounds or not adding up, or with too
many or invalid driver names, and a `disabled` answer carrying data, are
rendered as `not-observed` with the failed check as the reason (for example
`api-version-invalid`, `pods-not-inspected`, `slice-counts-inconsistent`)
and add `DraObservationInvalid` to `reasons`; the raw observation is never
rendered or digested.

No GPU hardware run on record has called this route (`GET /api/v1/nodes/{node}/topology`). The layouts seen on GPU hardware were computed by the impact preview; see [Live cloud evidence](reference-capabilities.md#live-cloud-evidence).

### Impact preview

With `spec.safety.impactPreview.enabled` (the default), every park and re-park for
approval, once it has its turn (a park can wait for it on later passes),
computes, under the policy `budget` (default 15s, at most 60s; the budget
covers the computation, not the wait for the turn and not the saving of the
audit entry after it), a
durable `impact-preview/v1` record for `(incident, round)`: the node and its
[device topology classification](#device-topology-read-only),
the pending step and the coordinating disruptions downstream of it
(`platform.drain`, `platform.evict_gpu_workload`), the workloads on the node
— `total`, `gpu_holders`, `namespaces`, `eligible_for_checkpoint`, and
`ineligible` by stable code (`not-opted-in`, `namespace-not-allowed`,
`drain-excluded`, `not-gpu-holder`, `class-skipped`, `policy-disabled`,
`group-invalid`, `group-too-large`, `no-disruption` when no coordinating
step lies downstream) — up to `maxItems` itemised workloads with their
checkpoint verdict and effective wait (the wait the downstream step would
actually grant: the policy grant bounded by that step's coordination
budget), checkpoint groups (`members_on_node`, `members_total` with
`members_total_known`: a group the controller could not list keeps the
on-node count as a lower bound and is flagged, never shown as a total),
device counts and attribution, the effective checkpoint policy, `limits`,
`warnings` (`TimeSlicedAttributionDeviceWide`, `DeviceActionsRefused`,
`ItemsTruncated`, `WorkloadContextNotResolved`, `GroupTooLarge`,
`GroupTotalUnknown`, `CheckpointReceiptsUnavailable` when the checkpoint
receipts could not be read, `ResourceClaimUnreadable` when a resource claim
of a workload could not be read, `TopologyUnavailable` when the node's device
topology could not be classified, and, when the zone constraints of the
pods on the node could not be read, the sentence "The replacement may join
another zone of this pool. Zone constraints of the pods on this node could
not be read."), and either `unavailable:
null` or `unavailable: {reason}` when it could not be computed
(`WorkloadListingFailed`, `WorkloadListingTimeout`, `NoPendingStep`,
`PayloadTooLarge`). `affected_jobs` lists the affected training jobs and is
not limited by `maxItems`: per job, `namespace`, `owner` (`api_version`,
`kind`, `name`, `uid`; absent for a worker whose owner is not resolved, which
has its own entry), `last_checkpoint` (`received_at`, `age_seconds`,
`source`), `recovery` (`progress_status`, `infrastructure_ready_at`,
`progress_confirmed_at`, `checkpoint_age_at_decision_seconds`,
`steps_after_checkpoint`, `confirmed_repeated_steps`) and `workers`, each with
`source`, `observed_at`, `worker_recreation`, `completion_index`,
`controller_state`, `namespace`, `pod`, `pod_uid`, `owners` (`api_version`,
`kind`, `name`, `uid`) and `owner_unknown_reason`. When the incident's
training workers could not be read from the workflow store,
`affected_jobs_unavailable` is `SnapshotReadFailed` and `affected_jobs` is
null. `zone_constraints` (`zone`, `pods`, `persistent_volumes`) is present
only when the replacement record counted pods bound to the node's zone. `digest` is `sha256:` over the canonical document with an
empty digest field; a recompute is a new record with a new digest, and the
newest by `computed_at` is the round's current one. The preview counts only
what it listed: it never estimates lost or saved training progress.
Every caller with the operator `get` permission receives the whole record,
including workload namespaces, Pod names and owner names.

A workload counts in `gpu_holders`, and its item has `uses_gpu` true, by the
rule `EvictGPUWorkload` uses (see [Writing playbooks](playbook-authoring.md)).
After its other reads, the preview reads the ResourceClaims of each Pod that
references one and is not otherwise counted, one claim at a time, each read
bounded to five seconds and all of them within the preview's `budget`. A
claim that cannot be read does not make the preview unavailable: the
workload is counted as using a GPU, its item carries `claim_unreadable` with
the reason (`forbidden`, `not-found`, `timeout`, `read-failed`,
`not-created` or `dynamic-client-unavailable`; a read the budget cuts short
is `timeout`), and the preview warns `ResourceClaimUnreadable`. Such a
workload is shown as using a GPU although it may not be. The API's error
text is not in the record.

Each itemised workload may carry `owner_chain` (its controller references
as `Kind/name`) and a `context` object filled by the **read-only context
resolvers** selected under `spec.safety.impactPreview.workloadContext`:
`batch_job` (the owning `batch/v1` Job: `completions`, `parallelism`,
`completion_mode`, `indexed`, `suspend`, `active`), `kueue` (the
`kueue.x-k8s.io` Workload admitting it: `workload`, `local_queue`,
`cluster_queue`, `priority`, `admitted_at`, `active`), and `ray` (the Pod's
`ray.io` labels: `cluster`, `node_type`, `group`, `ray_job`, and whether the
RayCluster object was found). A resolver answers one question — whose Pod
this is — through get/list only; it never writes, and exactly while the
resolver is selected the controller may read that group: get, list and
watch on batch Jobs or on RayClusters and RayJobs, list on Kueue Workloads.
A CRD group the cluster does not serve, a refused read or a timeout is
reported as not observed, and the preview carries
`WorkloadContextNotResolved` among its warnings rather than failing. The
resolvers attribute nothing by name alone: a Job whose UID is not the Pod's
owner UID (a Job re-created under the same name) is `owner-replaced`, not
described; the Kueue Workload is looked up only by the Pod's controller
owner UID, and a queue-labelled Pod with no controller owner names its
queue with `workload_lookup: no-owner` rather than the namespace's first
Workload. None of
this is a claim that Kueue, KubeRay or any framework integrates with
KubeNeuron.

`GET …/impact-preview` is a read behind the operator `get` authorization;
`404` is a round with no preview, `503` a controller or store that retains
none. `POST …/impact-preview/recompute` is an operational mutation (operator
`update`, leader fencing, a per-source quota, `Idempotency-Key`); a replay
answers the same record with `Idempotent-Replay: true`. Both are audited on
the incident (`impact-preview-computed`, `impact-preview-unavailable`,
`impact-preview-recompute`). The notification channels carry a three-line
summary and the digest beside the round.

On a kind cluster with v1.0.0-rc.2, reading and recomputing an impact
preview both returned `200`. Submitting the reviewed round and digest
returned `204` for both approval and rejection. The incident audit recorded
each decision.
The v1.0.0-rc.1 controller also registers both preview routes and accepts
`impact_digest` on decisions (read from its code).

### Runtime contract coverage (read-only)

| Route | Purpose |
|---|---|
| `GET /api/v1/nodes/{node}/runtime-contract?vendor=<v>` | one live `runtime-contract-coverage/v1` assessment of how the configured `AcceleratorRuntimeProfile` set covers this node for one vendor |
| `GET /api/v1/runtime-contracts/coverage?vendor=<v>` | stable node-name ordered fleet page of the same assessment: `items`, `coverage_version`, optional opaque `next_cursor` |

Both routes require a `vendor` ID of 1–32 lowercase ASCII letters, digits
or hyphens, starting and ending with a letter or digit. The built-in IDs
are `nvidia`, `amd`, `intel` and `google`. Both routes also accept other
well-formed IDs. Both returned `200` for a custom ID and `400` for a
missing or malformed ID. The node assessment reported `Uncovered` when
no profile matched. Seen on a kind cluster with v1.0.0-rc.2. If you
expected a match, check the spelling of the vendor ID against the
configured profile.
The fleet route also accepts `limit` (1–500, default 100),
the opaque `cursor` from a previous page, and the `tenant`/`cluster` label
filters used by fleet readiness. Both routes require only the ordinary
operator `get` authorization: no `Idempotency-Key` or
per-source, per-operation quota applies to them, because that quota guards
mutations. Like every operator route, they answer `503` on a standby replica. A missing or malformed vendor ID, a bad `limit`, or an invalid
cursor returns `400`. An unknown node returns `404`, and so does a node whose record carries `deleted_at`, with the text given under [readiness and evidence](#readiness-and-evidence). An inventory entry
without a name fails the whole fleet page with `422`; a controller whose store cannot retain
accelerator reports, or whose node or report read fails, answers `503` rather
than presenting a node as assessed. A fleet page also fails as a whole when
any one node's coverage cannot be built; a row is never silently omitted.

The result is a pure function of live evidence — evaluation time, node
identity (name and UID), node labels, vendor, agent heartbeat, the latest
retained (node, vendor) accelerator report, and the compiled profiles — and
the same input always yields the same result. Nothing is persisted and
nothing in admission changes.

| Field | Values | Meaning |
|---|---|---|
| `selection` | `Exact`, `Uncovered`, `Ambiguous`, `Invalid` | how the configured profiles select this node and vendor: exactly one, none, more than one, or a profile/input that cannot be evaluated |
| `attestation` | `FreshCompatible`, `Missing`, `Stale`, `Mismatch`, `NotApplicable` | whether the retained report attests the selected profile; `NotApplicable` whenever selection is not `Exact` |
| `verification_depth` | `Full`, `Reduced`, `Unavailable` | how much of the runtime contract can be verified right now; an observation about evidence, never an authorization |
| `profile_name`, `profile_uid`, `profile_generation`, `profile_digest` | | identity of the selected profile; present only when `selection` is `Exact` |
| `config_digest`, `evaluated_at`, `node_name`, `node_uid`, `vendor` | | the compiled configuration and the exact node identity the report was matched against; `node_uid` is always present, even when blank |
| `agent_last_seen`, `report_observed_at` | | the timestamps the assessment observed; omitted when zero |
| `reasons`, `summary` | | stable codes in canonical order and a human rendering; a `Full` result has no reasons |

Verification depth follows from the other two axes and the agent heartbeat.
The heartbeat bound is the same five-minute evidence bound that verification
before resolve uses; report freshness is the selected profile's
`max_report_age`.

- `Exact` selection, a `FreshCompatible` report, and a usable heartbeat is
  `Full`.
- `Exact` selection with a `FreshCompatible` report but a heartbeat that is
  stale or in the future is `Unavailable`: the evidence contradicts itself,
  so it is not downgraded to `Reduced`.
- `Exact` selection without a fresh compatible report, or `Uncovered`
  selection, is `Reduced` while the heartbeat is usable and `Unavailable`
  otherwise. A missing report is ordinary evidence (`Missing`), not an error.
- `Ambiguous` or `Invalid` selection is always `Unavailable`.

Reason codes, in the order results list them: `EvaluationTimeMissing`,
`NodeIdentityMissing`, `VendorInvalid`, `ProfileInvalid`, `ProfileOverlap`,
`ProfileNotFound`, `ReportMissing`, `ReportInvalid`, `ReportNodeMismatch`,
`ReportVendorMismatch`, `ReportProfileDigestMismatch`,
`ReportProfileRevisionMismatch`, `ReportDriverVersionMismatch`,
`ReportRuntimeVersionMismatch`, `ReportObservedInFuture`, `ReportStale`,
`ReportNotReady`, `ReportRejected`, `AgentNeverSeen`,
`AgentHeartbeatInFuture`, `AgentHeartbeatStale`. Attestation records every
observable discrepancy rather than the first one, then defers to the
profile's own `CheckReport` gate before reporting `FreshCompatible`. Node
identity is compared with the same exact-equality rule as reset admission: a
report from a previous Node object that reused the name does not attest the
current node.

### Candidate configurations and policy impact

| Route | Purpose |
|---|---|
| `POST /api/v1/candidates` | upload one strict `CandidateConfiguration`, `AcceleratorRuntimeProfile`, or `GPURemediationPolicy` document without applying it to Kubernetes |
| `GET /api/v1/candidates`, `GET /api/v1/candidates/{id}` | list/get normalized immutable candidate metadata and compiler result |
| `DELETE /api/v1/candidates/{id}` | logical revocation; preserves normalized bytes and audit history, but blocks new previews |
| `POST /api/v1/candidates/{id}/preview` | evaluate the candidate against one captured fleet inventory snapshot |
| `GET /api/v1/candidates/{id}/preview`, `GET /api/v1/previews`, `GET /api/v1/previews/{id}` | retrieve deterministic, reviewable deltas |

With the shared token, upload to `POST /api/v1/candidates` and send the
actor in the request header `X-KubeNeuron-Actor: <label>`, percent-encoded
as in a URL path; a header that is not validly encoded is refused with
`400`. Without the header, or with a blank one, the actor is read from
`?actor=<label>`, as older clients send it. Send the candidate document
itself as the request body and supply an `Idempotency-Key` header.
v1.0.0-rc.1 and v1.0.0-rc.2 read the actor of an upload only from the query,
by reading their code. Seen on a kind cluster with v1.0.0-rc.2. With the
shared token, uploading a policy without the query actor returned `400`.
Uploading the same document with the query actor returned `201`.

Upload uses `application/yaml`, `application/x-yaml`, `text/yaml`, or
`application/json`, is limited to 1 MiB, rejects unknown schema fields and
multiple YAML documents, and has no Kubernetes write path. It stores the
original and normalized digests, compiler version, actor, expiry and optional
tenant/cluster scope. The `tenant` and `cluster` query values are stored as
sent, trimmed; they are not checked against node labels. `expires_at` on
upload is RFC3339 and must be in the future, with no upper bound; omitted
means a 24-hour candidate lifetime. The candidate compiler has no Kubernetes client or
write credential; deployments needing content scanning should put their
malware/content scanner in front of this endpoint.

A candidate's `profiles` and `policies` are the runtime profiles and the
policies it compiles to. A profile has the keys of a snapshot's `profile`
(see [Readiness and evidence](#readiness-and-evidence)). A policy has `name`,
`match` (`class`, `vendor`), `playbook`, `params`, `mode`, `automatic`,
`replacement` (`strategy`, `successor_zone`, `successor_timeout`), `recycle`
(`enabled`) and `interruption` (`lead`). `automatic` has `node_selector`,
`pool_label`, `max_concurrent_nodes`, `max_concurrent_nodes_per_pool`,
`checkpoint_wait`, `node_cooldown`, `max_unhealthy_percent`,
`min_unhealthy_nodes`, `max_checkpoint_age_minutes`,
`allow_unknown_checkpoint`, `qualified_profiles`, `enabled_by`, `enabled_at`,
`generation` and `acknowledgement`. Durations are integers of nanoseconds.
`normalized` is a JSON object containing the compiled candidate.
For `compiler_version` `v2`, its profiles and policies appear under
`accelerator_profiles` and `policies`. `normalized_digest` is the SHA-256
digest of the canonical JSON bytes emitted by the compiler.

A candidate uploaded to an earlier controller keeps its `normalized` object,
its `normalized_digest` and `compiler_version` `v1`. In that object the
profiles and policies have Go field names as keys, such as `DriverVersion`,
and `automatic` has camelCase keys, such as `nodeCooldown`. Its `profiles`
and `policies` have the keys above, and it can still be previewed and
revoked. The same document uploaded again gives `compiler_version` `v2` and
another `normalized_digest`. This is checked in unit tests; it has not run
on a live cluster.

Durable resource list routes (candidates, previews, health checks,
simulations, autonomy plans, and runtime contract qualifications) accept
`limit`, opaque `cursor`, `state`, `tenant`, `cluster`, `since`, `until`, and
`include_expired`. `state` matches in any letter case and with spaces around
it; a state the list does not hold is refused with `400`, which lists the
states it does. `tenant` and `cluster` are trimmed. A cursor holds only the
position after the last item of its page, not the filters: send it with the
filters of the page it came from.
`since`/`until` are RFC3339 creation-time bounds. A preview records the
candidate digest, inventory snapshot ID, evaluator version, and per-node
before/after reason/limit deltas; stale or incomplete inventory fails with
`422` rather than returning a plausible partial change.

#### Candidate runtime contract impact (pre-deploy, static, non-authorizing)

Every per-node delta in `newly_eligible`, `newly_blocked`,
`changed_observed_only`, and `unchanged` carries a `runtime_contract_impact`
object, and the preview carries `runtime_contract_impact_version`
(`candidate-runtime-contract-impact/v1`) and `runtime_contract_profile_change`.
Both are absent on previews persisted before this field existed. The impact is a pure function of
the candidate profile set and the captured node name, labels, and vendor
identity. That vendor identity is taken from the captured report, and it is
the **only** thing the captured report contributes: the report's attestation
content (profile digest and revision, driver and runtime versions,
readiness), its observation time, and the agent heartbeat are not inputs and
never prove a candidate. For a node that has never sent an accelerator
report, the vendor is that of the GPUs its agent registered, which is the
vendor its agent asks a profile for before its first report; a node with
neither has no vendor (`Invalid`, reason `VendorUnknown`). A GPU node that
has never reported and that no live profile selects is `ObservedOnly` before
the candidate, and so is one whose last report is old and names the profile
that selected it then, so a candidate profile that selects either lists it in
`changed_observed_only`. This is checked in unit tests; it has not run on a
live cluster. The impact never states that a candidate is
deployed, attested, or qualified: `assessment` is always `PreDeployStatic`.
It distinguishes two different things by design — the **static pre-deploy
selection** the candidate profile set would make, which can be computed now,
and the **fresh post-deploy attestation** only a report produced after
deployment can supply, which cannot.

| Field | Values | Meaning |
|---|---|---|
| `profile_change` | `NoProfileChange`, `ProfileSetReplaced` | whether the candidate contains any accelerator runtime profile |
| `static_selection` | `NotEvaluated`, `Exact`, `Uncovered`, `Ambiguous`, `Invalid` | how the candidate profile set alone selects this node and vendor; `NotEvaluated` only for `NoProfileChange` |
| `candidate_profile_name`, `candidate_profile_uid`, `candidate_profile_generation`, `candidate_profile_digest` | | identity of the selected candidate profile; present only when `static_selection` is `Exact` |
| `post_deploy_attestation` | `FreshRequired`, `NotRequired`, `NotApplicable` | the attestation the node would need after deployment; a requirement, never a status |
| `captured_report_usable_as_candidate_attestation` | always `false` | a report captured before deployment cannot attest a candidate profile, even when UID, digest, and versions match the live profile |
| `after_decision_evidence` | `LiveProfileWithCapturedReport`, `CandidateProfileWithoutReport`, `NoProfileWithCapturedReport` | exactly which profile and report the hypothetical `after` decision was evaluated from |
| `reasons`, `summary` | | stable codes in canonical order (`NoCandidateProfiles`, `CandidateProfilesPresent`, `VendorUnknown`, `ProfileInvalid`, `ProfileOverlap`, `ProfileNotFound`, `CapturedReportPredatesCandidate`) and a human rendering |

The `after` decision follows the impact:

- `NoProfileChange` (a policy-only candidate) keeps the live profile and the
  captured report, so the policy-impact decision is the live decision under
  the candidate digest. `post_deploy_attestation` is `NotRequired`.
- `Exact` selection evaluates the candidate profile with the captured report
  withheld. The `after` decision therefore fails closed (`Unknown` with
  `EvidenceStale`) and can never be `Eligible` from pre-deploy evidence; a
  candidate profile identical to the live profile still lands in
  `newly_blocked` with `post_deploy_attestation: "FreshRequired"`. This is the
  one case where an `Unknown` `after` answer is a deliberate candidate result
  rather than a `422` incomplete inventory.
- `Uncovered`, `Ambiguous`, or `Invalid` selection keeps the captured report
  but no profile: the existing observation-only fallback, which reads
  `ObservedOnly` and lists no allowed actions. `post_deploy_attestation` is
  `NotApplicable`; the impact never claims `FreshCompatible` or `Full`.

None of this touches live admission, runtime contract coverage, or
qualifications, and there is no route that deploys, applies, promotes, or
approves a candidate.

### Diagnostics, simulation, and incidents

| Route | Purpose |
|---|---|
| `POST /api/v1/health-checks` | create a durable `Passive`, `Quick`, or `Extended` health check. A `tenant` or `cluster` left out is taken from the node's `kubeneuron.io/tenant` or `kubeneuron.io/cluster` label, the same for `POST /api/v1/simulations`. `device_id` (`--device-id`) must be a device from one of the node's accelerator reports; a node with no report takes a health check only without it. The diagnostic runs on the whole node; the record names the device asked for, not a device diagnosed. |
| `GET /api/v1/health-checks`, `GET /api/v1/health-checks/{id}`, `GET /api/v1/nodes/{node}/health-checks` | inspect bounded diagnostic runs and outcomes |
| `POST /api/v1/health-checks/{id}/cancel` | cancel an unleased diagnostic action with idempotency/version fencing |
| `POST /api/v1/simulations`, `GET /api/v1/simulations`, `GET /api/v1/simulations/{id}` | create and inspect a no-side-effect frozen remediation graph; `POST` refuses a `class` outside the rule of `POST /api/v1/incidents` with `400` |
| `POST /api/v1/incidents/from-simulation` | create/attach the durable incident using the frozen simulation, rationale, decision snapshot and evidence links |

`Passive` captures existing evidence and never queues device work. For a
Passive check, decision is the readiness of the node when the check ran, not a
verdict on the check: a Passive check completes whatever it says. `Quick` is
bounded to 10 minutes and needs no maintenance window: a window that is open
for the node does not block it. `Extended` is bounded to 30 minutes and
requires an open maintenance window plus a Kubernetes token whose identity
holds both roles, `diagnostics-extended` and `disruption-budget-approver`. The
server asks the cluster whether the identity holds them; request JSON cannot
assert them, and a static token or browser session receives `403`. A `403` for
missing roles carries the header `KubeNeuron-Refusal: roles`; its body names
the roles the request needs and, for a Kubernetes token, those the token
lacks, and no group or name of the token. If the cluster cannot be asked, the
answer is `503`. Queued runs use the existing durable agent action queue, so
loss, timeout, cancellation, a global pause, a switch to DryRun or a node
pause while the run waits for an agent, and unsupported work end in an
explicit auditable state rather than an implicit success. A run whose action
used up its lease retry budget, or whose action is no longer in the action
queue, ends `failed`. Generic health-check
responses contain a safe summary plus an evidence digest, never raw agent
command output.

A `403` for a Kubernetes identity that lacks `get` (a read) or `update` (a
change) on the KubeNeuron object carries the header
`KubeNeuron-Refusal: object-right`. It is answered on every operator API route
except the two named below, to a bearer token and to a panel session signed in
with a Kubernetes token alike, and on the panel's token sign-in. Its body names
the right and the RBAC rule to grant, and no group or name of the token. The
refusals for the workflow-store backup and for an incident's details name
their subresource instead and carry no such header.

A check that ended `timed_out` can carry `late_result` (`state`: `completed`
or `failed`; `outcome`; `evidence_digest`; `received_at`): the result that the
agent reported after the deadline, while it still held the check's action.
The check's `state` stays `timed_out`, and the field is absent when no such
result arrived. A result that arrives after the agent's hold has ended is
refused and not recorded. `late_result` never changes the check's `state` or
`outcome`.

Simulation never calls an executor or writes a Kubernetes resource. Its
ordered steps show locks, dependencies, expected evidence, and every gate that
would block the requested effect. A simulation-to-incident request records the
operator rationale and can be retried safely with its idempotency key.

### GPUAutonomyPlan

| Route | Purpose |
|---|---|
| `POST /api/v1/autonomy/plans`, `GET /api/v1/autonomy/plans`, `GET /api/v1/autonomy/plans/{id}` | create/list/read a time-bounded autonomy envelope |
| `POST /api/v1/autonomy/plans/{id}/simulation` | attach the exact permitted simulation before approvals; body `{"actor","simulation_id","resource_version?"}` |
| `POST /api/v1/autonomy/plans/{id}/approve` | add one role-bound approval; required roles must be distinct subjects; body `{"actor","role","reason?","resource_version?"}`. `reason?` is recorded in `params.reason` of the approval's audit event; the same idempotency key with another reason is refused as a conflict. It is stored as sent and is read back only from the audit events, by everyone who can read them: put no secret or personal data in it. |
| `POST /api/v1/autonomy/plans/{id}/pause`, `/resume`, `/rollback` | first-class fenced lifecycle transitions with a reason; body `{"actor","reason","resource_version?"}` |
| `GET /api/v1/autonomy/plans/{id}/rollout` | canary/bake/expansion observations and effect references |

A body field the mutation route does not list above is refused with `400`.

These routes create and read autonomy plans in the controller's store. They
are separate from the `GPUAutonomyPlan` custom resource: applying that
resource creates no plan here, and a plan created here creates no resource.
The stock controller has no executor for autonomy effects: a plan's canary is
recorded as `simulation-only` and no device is touched.

A plan has a non-empty selector, one action class, immutable `policy_ref` and
`profile_ref` (`name@sha256:…` or `name#generation`), fresh required sources,
positive quotas, `no_active_incident=true`, two distinct approval roles, and an
expiry. REST defaults a missing expiry to 24 hours; the Kubernetes CRD requires
one explicitly. The attached simulation must be permitted **and** match the
plan action, target scope, tenant/cluster scope and configuration digest. A plan matches
nodes by the same `kubeneuron.io/tenant` and `kubeneuron.io/cluster` node
labels, which KubeNeuron does not set or protect.
The live canary evaluator also compares the current captured digest to that
binding; `ConfigurationChanged` blocks an effect instead of reusing a prior
approval after a policy/profile revision.

To create a draft with `kubeneuronctl autonomy create plan.json`, save this
request as `plan.json`. Set the selector and revision names for your test
pool, and replace `<expiry>` with the end of your review window as a future
RFC3339 timestamp. The request takes `approvals`. The resulting draft
reports those roles and the distinct-subject requirement in
`approval_requirements`.

```json
{
  "selector": {"pool": "test-gpus"},
  "policy_ref": "test-policy#1",
  "profile_ref": "test-profile#1",
  "allowed_actions": ["verify-health"],
  "evidence": {"max_age": "5m", "required_sources": ["agent"]},
  "guardrails": {"max_concurrent_nodes": 1, "max_actions_per_hour": 1, "no_active_incident": true},
  "rollout": {"canary_nodes": 1, "bake_duration": "1m"},
  "approvals": {"required_roles": ["platform", "safety"], "distinct_subjects": true},
  "expires_at": "<expiry>"
}
```

For `POST .../approve`, the JSON `role` selects one already-required plan
role; it never grants that role. The caller must use a Kubernetes bearer
credential whose identity holds that role, the right `use` on
`kubeneurons/role-<role>` for the installation, and the stored actor is the
verified TokenReview subject rather than the JSON `actor`. Shared tokens and
browser sessions cannot approve. Device-scoped autonomy
freezes the target device ID from the permitted simulation, retains each
deterministic effect record through plan expiry, and considers a
hardware-qualified bake successful only after fresh post-effect evidence passes
the shared evaluator.

Before each canary or expansion effect the controller captures and evaluates a
new snapshot. Expansion is one bounded batch followed by its bake period, not
a shortcut from a green canary to all selected nodes. Pause, expiry, missing
evidence, global stop, an incident/ownership conflict, failed effect, or an
error-budget breach prevents a later effect in that reconciliation cycle.

The stock controller intentionally has no hardware autonomy executor. Its
rollout is visibly `simulation-only`; it records would-be effects but never
touches a device. A production hardware effect requires an explicitly wired,
hardware-qualified adapter that accepts the persisted deterministic effect ID
as its idempotency key. The REST/CRD contract does not itself certify any
driver/runtime combination.

### Runtime contract qualifications (evidence only)

| Route | Purpose |
|---|---|
| `POST /api/v1/runtime-contract-qualifications` | freeze an explicit node cohort against its currently selected accelerator runtime profile and start observing it |
| `GET /api/v1/runtime-contract-qualifications`, `GET /api/v1/runtime-contract-qualifications/{id}` | list/read qualifications with their frozen bindings, bounded observation history, and read-time effective state |
| `POST /api/v1/runtime-contract-qualifications/{id}/observe` | re-read inventory and coverage for the frozen cohort and record one observation |

Create strict-decodes `{"actor","nodes":[…],"vendor","tenant?","cluster?",
"requirements":{"min_samples","min_duration"},"expires_at"}`. `min_duration`
is a positive Go duration string (`30m`, `12h`); `expires_at` is RFC3339 and
must leave at least five minutes after the earliest instant the qualification
could become ready. The cohort is at most 32 nodes, every member must be
`Exact` against the same profile and compiled configuration and carry the
same tenant and cluster. The tenant and cluster are read from the node labels
`kubeneuron.io/tenant` and `kubeneuron.io/cluster`, never copied from the
request. KubeNeuron does not set or protect these labels: whoever may label Nodes decides them,
and by default that includes each node's kubelet for its own Node. A request whose `tenant` or `cluster` differs from a
node's labels, or a cohort whose nodes differ among themselves, is refused
with `409`. Observe strict-decodes only `{"actor","resource_version?"}`;
the controller captures all evidence itself. Both mutations require an
`Idempotency-Key`, are fenced to the elected leader, and share the
per-source quotas above (`20/min` create, `30/min` observe).

Each observation re-runs the runtime contract coverage assessment above for
every frozen member. A sample counts only when **every** node is `Exact`
against the frozen profile, `FreshCompatible`, and `Full`; the initial
coverage recorded at creation is not a sample. The qualification becomes
`ReadyForApproval` once `successful_samples` reaches `min_samples` **and**
`min_duration` has elapsed since the first successful sample. The lifecycle
is `Observing` → `ReadyForApproval`, ending in `Invalidated`
(any binding drift, or a non-Full observation after readiness) or `Expired`.
`ReadyForApproval` is evidence a human may consider in a separate, later
workflow: there is deliberately no approve, promote, apply, enable, or delete
route, and nothing in admission, incidents, actions, or `GPUAutonomyPlan`
reads a qualification.

Expiry is decided by the wall clock but persisted only by an observation, so a
qualification can be stored as `ReadyForApproval` after its window closed.
Every read therefore adds `evaluated_at`, `effective_state`, `expired`,
`expiry_pending`, and `ready_for_approval`, computed at read time without a
write: past `expires_at` a stored `ReadyForApproval` reads
`effective_state: "Expired"` and `ready_for_approval: false`, and
`expiry_pending: true` says the next observation will record it. Read
`ready_for_approval`, never `state`, to decide whether evidence is current.
Responses present `requirements.min_duration` as a duration string.

### Audit explorer and backup

| Route | Purpose |
|---|---|
| `GET /api/v1/audit-events` | globally ordered, opaque-cursor-paged append-only audit events; filters `kind`, `resource_id`, `tenant`, `cluster`, `actor`, `request_id`, `decision_id`, `action`, `since`, `until`; filter values are trimmed. Send the `actor` filter in the request header `X-KubeNeuron-Audit-Actor: <name>`, percent-encoded as in a URL path; a header that is not validly encoded is refused with `400`. Without the header, or with a blank one, the filter is read from `?actor=<name>`, as older clients send it. A successful answer to a search filtered by the header carries the response header `X-KubeNeuron-Actor-Filter: applied`, also when no event matches; a search filtered by the query gets no such header. v1.0.0-rc.1 and v1.0.0-rc.2, by reading their code, do not read the request header: they answer such a search without the actor filter and without the confirmation. A client that sends the header should therefore use the events and the cursor only when the answer carries `applied`. The confirmation says that a filter from the header was applied, not which value arrived. A successful answer carries `Cache-Control: no-store` and `Vary: X-KubeNeuron-Audit-Actor`. |
| `GET /api/v1/backup` | streams a transactionally consistent SQLite snapshot (`VACUUM INTO`); one at a time: while one is in progress, `503` with `Retry-After: 30`. Needs the operator API token, or a Kubernetes token whose RBAC grants `get` on the subresource `kubeneurons/backup` of this installation; `get` on the object alone is not enough. A panel session gets `403`. Each download is recorded in the operational audit (kind `workflow-store-backup`, action `download`) with the actor, the time and the sign-in method; if that record cannot be written, the answer is `500` and no snapshot is sent. The snapshot is the whole workflow store, including incidents, their audit trails, approvals with the names of the operators who decided them, and the operational audit. Grant that right only to people who may see this data. The route exists only on a controller with a SQLite workflow store; with PostgreSQL there is no such route; see [operations](operations.md#postgresql-workflow-store-ha-installations) for its backups. For SQLite, see [operations](operations.md#sqlite-workflow-store-backup-and-restore) |

Operational audit events form a per-resource SHA-256 chain (`prev_hash`,
`hash`) and are stored separately from raw diagnostic payloads. The API never
renders raw diagnostic blobs in these generic responses.

On a kind cluster with v1.0.0-rc.2, filtering for global automation pause
events after a pause and resume returned an empty list. In v1.0.0-rc.3,
as read from the controller code, each change is an event of kind
`automation-pause` and resource `global`, with `action` `pause` or `resume`
and `params.reason`: `operator` for `/api/v1/pause`, `start-paused` for
`--start-paused` (actor `startup`), and `store-older` when the controller
pauses because a restored store is older than the one it last used (actor
`controller`). The audit event of a pause keeps `params.reason` as `operator`; the reason sent with the pause is in `params.operator_reason`.
After v1.0.0-rc.3, `params.reason` can also be `store-other`, when the
controller pauses because the store is not the one it last used (actor
`controller`).

## Not implemented

Slack interactive approvals, SSE streaming, a metrics query proxy, and
versioned config editing are design targets that do **not** exist;
the API deliberately does not advertise them.
