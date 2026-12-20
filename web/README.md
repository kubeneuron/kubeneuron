# KubeNeuron Web UI

The controller serves the embedded control panel from this directory at
`GET /` and `GET /ui/` on the public listener.

**Panel v1 (current):** a zero-dependency single-file application
(`dist/index.html`) — no Node.js, npm, or build step. It talks to the
operator REST API with a session after password or OIDC sign-in, or with the
bearer token you paste at the login screen (sent once to the controller, which
sets a session cookie; the page keeps no copy).
Surfaces:

1. Global pause banner with pause/resume controls.
2. Incidents with state badges, playbook progress, and per-incident
   Approve / Reject / Resolve actions (audited with the actor).
3. Incident audit-trail drill-down, with the approval round's impact
   preview: node and topology, what the pending step
   would touch, which workloads are eligible for a checkpoint request,
   each workload's owner chain and resolved context (batch Job, Kueue,
   Ray), checkpoint groups with their on-node count and a cluster total
   that may be unknown, warnings, when the preview was computed and how
   old it is, and the digest an Approve from the drawer binds to; an
   unavailable preview offers Recompute. The round's recorded decision
   says whether it was bound to the preview that is still current. When
   the controller answers an Approve / Reject with 409 (the round or the
   preview changed), the panel drops its copy, reloads the preview, and
   asks the operator to review it and decide again — nothing is
   resubmitted on its own. When the round was already decided, the panel
   shows that decision (what, by whom, through which channel and when) and
   offers to refresh the incident instead. For an add-first replacement
   the drawer shows the successor's node, pool, phase, outcome and reason.
   When the incident waits for an operator to record the outcome of its
   cloud operation, it says what to check in the cloud provider and shows
   the settlement command to copy; the panel does not run it.
4. Node inventory with agent heartbeat age, per-node pause state, and the
   read-only device topology classification (topology, whether device
   actions are eligible or refused, reason codes) fetched per node while
   the Fleet view is open.
5. Readiness; Operations: candidate configurations and their previews,
   health checks, and the simulation studio with its hand-off to an
   incident; Autonomy plans with their lifecycle controls; and the Audit
   explorer.

The static page itself is public. Every API call it makes is
authenticated: with a session after password or OIDC sign-in, or with the
operator token (see [authentication](../docs/reference-api.md)). Decisions
and operations record their actor in the audit log: after password or OIDC
sign-in, the signed-in identity; with the operator token, `token`, or the
name typed into a form's actor field, which the controller records as
`token:<name>` without verifying it. A pause or resume is recorded when it
changes the global pause; pausing what is paused, or resuming what runs,
writes no audit record and keeps the first pause's actor. A mutation
authenticated by the session cookie is accepted only from the panel's own
origin.
