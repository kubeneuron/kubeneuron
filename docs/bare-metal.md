# Bare metal (alpha)

**Alpha, not validated on real hardware.**

Choose `--policy-pack bare-metal-alpha` explicitly on a fresh installation
to install the node-level recovery playbooks. The default cloud pack uses
provider APIs. An agent reboot restarts the host operating system. GPU reset
and driver operations can interrupt workloads using the device.

On a fresh installation, `--policy-pack bare-metal-alpha` enables node-level actions on the operator and on this installation (Alpha, not validated on real hardware). These actions can reboot hosts and reset GPUs.

For a separately managed operator, enable the operator permission explicitly. With
Helm, set `operator.allowNodeLevelActions=true`. With a manifest-managed
operator, add `--allow-node-level-actions=true` to the operator container's
arguments in the Deployment manifest and apply it. Keep this setting in the
manifest used for upgrades. With `deploy/install.sh`, pass
`--allow-node-level-actions`: it sets only the operator permission (see
[Allow node-level actions on a cloud cluster](install.md#allow-node-level-actions-on-a-cloud-cluster)).

The installation owner must also set `spec.safety.nodeLevelActions: true` on
each installation that needs node-level recovery. The installer sets this field
when creating a fresh installation with the bare-metal pack. Both permissions
default to false. If the CR requests actions while the operator switch is off,
the CR reports `OperatorPermissionRequired` and the affected playbooks fall
back to observation. If the installation omits or disables
`spec.safety.nodeLevelActions`, the condition reports
`InstallationOptInRequired`.

With node-level actions the agent reads NVIDIA GPUs only through the host
tooling named in `spec.agent.hostTooling`: set it for your node image, or
the agents report no NVIDIA GPUs. The installer sets it only for a new
installation: when all nodes labelled `nvidia.com/gpu.present=true` have one
layout it recognises, or for the layout you name with `--profile` (see
[Check GPU visibility](quickstart.md#check-gpu-visibility)). Otherwise set it
yourself, as [NVIDIA host tooling](operations.md#nvidia-host-tooling-in-the-agent-daemonset)
shows: on a cluster with GPU nodes, or with `--profile none`, the installer
says that it is not set, in the words of the `HostToolingNotConfigured` reason
below. So does a re-run, which does not change it, unless it cannot read the
installation. Until it is set, once a node advertises an accelerator resource, the
`GPUVisibility` condition of the installation is `False` with reason
`HostToolingNotConfigured`.

Start in `DryRun` to inspect the proposed steps. For live node-level
recovery use an approval policy. An Automatic policy that reaches an agent
action through an escalation also fails validation.

## NVIDIA diagnostics and reset checks

Diagnostics and some pre-reset checks require a working DCGM client that
you supply under NVIDIA's terms. With `nvidia-smi` alone, without a DCGM
client, the agent does not run a GPU reset or a DCGM diagnostic; a node
reboot and the other node-level actions do not need the client. See [DCGM client](install.md#dcgm-client)
for the agent's behavior when runtime attestation is unavailable.

## What has been tested

Tests with simulated devices exercise action refusal and execution. Physical
bare-metal GPU reset, host reboot and driver recovery have yet to be validated.
See the
[capability reference](reference-capabilities.md) for evidence by action.

## Known issues

- **Uncertain action outcomes.** After dispatch, a single error reading the
  action record ends the step. For a GPU reset or a reboot the incident then
  goes to an operator (NEEDS_HUMAN) as an action whose outcome is unknown; a
  reboot escalates instead only where the next playbook has no step the
  agent runs. For other agent steps the step fails and its configured
  escalation runs. The agent may already have reset the GPU or rebooted the
  node. Check the
  node and action record before approving a further intervention. After a
  controller restart, a step that runs through the agent continues with the
  action it had queued. If the incident leaves the step instead, an action
  no agent holds is withdrawn: one no agent has taken, and one whose lease
  has expired. An action under an unexpired lease still runs, and its result
  is recorded in the audit trail when it arrives.
- **Reset checks.** The controller checks the last reported device holders
  without checking the age of that observation. The agent still performs
  its local preflight. When node labels or accelerator evidence are missing,
  the controller measures the grace period from the incident's last state
  transition. A late first hold can therefore reach quarantine immediately.
- **Diagnostics.** A health check can show `timed_out` while its diagnostic
  action is still leased to the agent. Once that lease has expired, the
  controller cancels the action instead of handing it out again. Check the
  action outcome before
  starting another diagnostic. The `run_diag` command runs the node's
  dcgmi client, named in `spec.agent.hostTooling.dcgmiPath`, against the
  engine in `dcgmEndpoint`; KubeNeuron ships no client. Without that
  client the diagnostic does not start: a health check ends as `blocked`
  or `failed` and says why, and a `RunDiag` step hands the incident to an
  operator (`NEEDS_HUMAN`) instead of moving to the next playbook. This
  is checked in unit tests; it has not run on a live cluster. A
  successful `verify.gpu_health` step shows that the node's agent reported
  after the step before it. Only for an incident that names an NVIDIA GPU
  on a node that an `AcceleratorRuntimeProfile` selects does it also show
  that the agent's accelerator report from after that step lists the GPU.
  On any other node no GPU is looked at, unless the agent sent a report for
  that vendor in the last five minutes, which must then list the GPU. In
  neither case does the step check the health of the GPU; confirming
  physical recovery requires separate GPU evidence.
- **Alerts after a repair in place.** After a GPU reset or a reboot, an
  alert rule that looks back over a window can still fire for errors from
  before the step, and count as the fault coming back. See
  [How a signal becomes an incident](accelerator-health.md#how-a-signal-becomes-an-incident).
- **Deployment limits.** The SSH actuator is a stub. The Kubernetes agent
  runs privileged and shares the host PID namespace only when both the
  operator and installation permit node-level actions. See [Data and privacy](data-and-privacy.md).
