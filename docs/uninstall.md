# Uninstall KubeNeuron

## Pause repairs and keep the installation

Use `kubeneuronctl pause` to stop new remediation actions immediately while you
investigate. A replacement step already running can finish. In an add-first
replacement, the old node can be cordoned after you pause. A successor already
requested stays in the pool and continues to incur charges. Use `kubeneuronctl resume` when ready.
To simulate subsequent actions for both open and new incidents, set the
installation's `spec.safety.executionMode` to `DryRun`. This takes effect when
the controller [loads the updated configuration](operations.md#when-a-configuration-change-takes-effect).
An add-first successor already requested stays in the pool and continues to incur
charges in this mode.
After you switch the installation back to `Enabled`, an open incident that was
opened under `Enabled` and had steps simulated in the meantime can start its
playbook again from the first step; [Recovery
modes](playbook-authoring.md#recovery-modes) says when.
Switching an individual policy to `DryRun` simulates only
incidents opened after the change. A replacement already running continues. Its
next step that needs approval (a step with `approval: required`, a
[node-level action](playbook-authoring.md#the-mental-model), recycling or
replacing the node, or, where the policy adds the replacement node first, the
first cordon, drain or GPU workload eviction before the replacement, unless the
playbook recycles the node in between) waits for a person, also where the policy
was `Automatic`. Any other step, such as a cordon, a drain or a GPU workload
eviction without `approval: required`, runs as before the switch, and
verification and notification proceed. See
[Pausing automation](operations.md#pausing-automation).

## Remove an installation and keep its data

Use the release's `install.sh`, with `kubectl` pointed at the intended cluster.
The machine running the script needs `jq`, `curl` and `openssl`. The open-incident
check needs permission to read the operator API token Secret in the runtime
namespace and open a port-forward to the controller. These examples use the
default installation name and runtime namespace. Check yours first:

```sh
kubectl config current-context
kubectl get kubeneurons -o custom-columns='NAME:.metadata.name,RUNTIME-NAMESPACE:.spec.namespace'
```

1. Pause new repairs with `kubeneuronctl pause`. The pause is kept with the
   store: after a reinstall that uses the kept store again, automation stays
   paused until you run `kubeneuronctl resume`. List incidents with
   `kubeneuronctl incidents`. For each open replacement, run
   `kubeneuronctl incidents show <id>` to see the recorded add-first successor,
   its pool and its phase. Before uninstalling, confirm that each replacement
   has finished. If a replacement needs another step, the pause holds that step.
   Run `kubeneuronctl resume`, wait for the replacement to finish, then run
   `kubeneuronctl pause` again. To close the incident manually, wait for any step in
   `EXECUTING` to finish. From `EVALUATING` or `AWAITING_APPROVAL`, run
   `kubeneuronctl resolve <id> --reason "<why you are closing the incident>"`.
   If the cloud operation still has no confirmed outcome, the CLI prints a
   second command. Check the machines, pool size and tags with the provider.
   On AKS, check both `kubeneuron-replacing` and `kubeneuron-successor`. The
   latter marks an add-first successor for which the pool has grown by one node.
   On AWS, when the hand-over of an add-first replacement says that the old
   machine may still be running, find it in EC2 and terminate it if nothing
   needs it.
   On GKE, when the hand-over of a replacement says that the old machine may
   still be billed, find it in Compute Engine and delete it if nothing needs
   it; after remove-first, check the size of the pool too.
   Once you verify that the operation completed or was canceled, run the printed
   command with your findings:
   `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you found>"`.
   If the incident is already in `NEEDS_HUMAN`, skip the first `resolve`:
   check the provider, then run
   `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you found>"`.
   Uninstalling does not reverse a resize or remove cloud replacement tags.
   The script checks a snapshot of incidents before deleting the root.
   If it cannot read the list, restore API access and try again. Use
   `--skip-open-incident-check` only after checking outstanding operations
   with the provider. With this flag the script still runs the check and
   does not stop: a warning lists the incidents with a replacement in
   progress or waiting for the operator, with their pools, or says that the
   check could not run. See the [AWS](cloud-aws.md), [Azure](cloud-azure.md)
   and [GKE](cloud-gcp.md) replacement procedures.
2. If you plan to reinstall KubeNeuron or to restore a backup of its store later,
   note which nodes KubeNeuron has cordoned before you uninstall; afterwards check them and cordon them again where needed. Use
   `kubectl get nodes` and inspect each affected node with
   `kubectl get node <node> -o yaml`. If the new or restored store has no record
   of the incident, the controller can remove its cordon and make a faulty
   node schedulable again. A cordon already marked as held for an incident
   waiting for the operator is kept.
3. Run the uninstall while the operator is still running. It confirms that
   the installation's SQLite volume claim can be kept before the script
   removes the root resource. The managed metrics claim is also retained.
   Back up data you need before proceeding. See [Backup and restore](operations.md).
   If something changes a Secret, a playbook, a policy or the managed
   metrics claim between the script's last check and its deletion, the
   script keeps it, prints `kept <kind>/<name>: changed since it was read`,
   and asks you to run the uninstall again. With `--delete-data`, the script
   keeps the SQLite volume claim only if it was deleted and created again in
   between; a change made to it in place does not keep it. If the
   installation itself was deleted and created again in between, the script
   stops without deleting anything.

   The v1.0.0-rc.3 installer deletes only the Secrets this installation made: those that
   `install.sh` created, which carry the label
   `kubeneuron.io/installed-by=install-sh`, and the certificates the operator
   issued for it. The names are `<name>-operator-api-token`,
   `<name>-webhook-token`, `<name>-panel-users`, `<name>-panel-admin`,
   `<name>-controller-tls`, `<name>-controller-server-ca`, `<name>-agent-tls`
   and `<name>-agent-client-ca`. A Secret that you or cert-manager put under
   one of these names stays, also with `--delete-data`, and the script prints
   `kept secret/<name>: no install.sh label` for it. A reinstall with the
   same name and namespace uses a kept `<name>-panel-users` again for sign-in.
   Secrets that `install.sh` from v1.0.0-rc.2 or earlier created carry no
   label, so the script keeps them too: the two token Secrets and, with the
   panel, `<name>-panel-users`. It also keeps a Secret rewritten
   without its labels with `kubectl replace` or `kubectl apply`, such as a
   token rotated with `kubectl replace` as the
   [operations guide](operations.md#tokens) advised before. Delete those you
   no longer need with `kubectl -n <namespace> delete secret <name>`.

   Even without `--delete-data`, the script deletes the `<name>-panel-users`
   Secret that `install.sh` created with the first panel account while it
   carries its label, also after you changed the accounts in it with
   `kubectl edit` or `kubectl patch`: a change in place keeps the label. If
   you changed them, save the panel user list in a private location before
   uninstalling. For the default installation, run this in a private
   directory with a new filename:

   ```sh
   (set -C && umask 077 && kubectl -n kube-neuron get secret kubeneuron-panel-users -o yaml > panel-users.yaml)
   ```

   The v1.0.0-rc.1 and v1.0.0-rc.2 installers delete the two token Secrets,
   `<name>-panel-users` and the four controller and agent TLS Secrets by name,
   even without `--delete-data` and even when you or cert-manager supplied them.
   Save the ones you need before running either installer.

   If you have the installer for your installed release, run:

   ```sh
   bash install.sh --uninstall --name kubeneuron --namespace kube-neuron
   ```

   If you installed through a pipe and have no local `install.sh`, download
   and run the matching installer here instead. Use the version shown by
   `kubeneuronctl status` in place of `v1.0.0-rc.3` if yours differs. If the
   CLI shows no version, use the release tag from your installation command.

   ```sh
   curl -fsSLO https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.3/install.sh && bash install.sh --uninstall --name kubeneuron --namespace kube-neuron
   ```

   This page describes the v1.0.0-rc.3 installer. Earlier installers differ
   during `--uninstall`; where they do less, do those parts yourself. The
   v1.0.0-rc.1 installer does not check for open incidents and rejects
   `--skip-open-incident-check` as an unknown flag: check the incidents with
   `kubeneuronctl incidents` as in step 1 and leave the flag out. With
   `--skip-open-incident-check`, the v1.0.0-rc.2 installer does not run the
   check and prints no list of unfinished replacements: check the incidents
   the same way before you run it. The v1.0.0-rc.1 installer does not check
   first that the operator is installed. With a SQLite store it waits for the
   operator and then stops with `operator did not acknowledge state retention;
   installation NOT removed.`, removing nothing; with a PostgreSQL store it
   removes the installation without the operator. With `--delete-data` it does
   not empty `/var/lib/kube-neuron` on the nodes. It does not restore GPU
   Operator labels or Karpenter annotations, and prints no commands for the
   KubeNeuron cordon or the `kubeneuron.io/degraded` taint: after it, check
   each node as in the table in [Remove the installation and clean up its
   data](#remove-the-installation-and-clean-up-its-data). The v1.0.0-rc.1 and
   v1.0.0-rc.2 installers delete Secrets by name, as described above, and
   delete the playbooks, policies, Secrets and claims they name even when one
   of them changed while the script ran, without saying so. They also do not
   print the line about nodes whose machines a replacement deleted. Read from
   the code.

4. After the script succeeds, check for other installations with
   `kubectl get kubeneurons`. Keep the operator while another installation uses it.

   If the operator Deployment has no `affinity` and none of the remaining
   installations has `spec.controller.allowGPUNodes: true`, the uninstall
   says so and names them: the operator can then stay on a GPU node. If
   the uninstall could not check this, it prints two commands to check
   with. To apply the operator with its `affinity`, run install.sh for
   one of the remaining installations, with its `--name` and, where the
   uninstall names a namespace for it, its `--namespace`. The uninstall
   itself does not change the operator Deployment.

   **Release manifest.** If you want to keep data, do not run
   `kubectl delete -f <install manifest>`. It deletes the KubeNeuron CRDs and
   every KubeNeuron custom resource cluster-wide, and deletes the
   `kube-neuron` namespace with every PVC there. Retained claims in a different
   runtime namespace survive. To remove only the operator and its permissions,
   use the commands printed by the script for the release manifest. Where the
   script finds the ValidatingAdmissionPolicy `kubeneuron-operator-grants`, or
   cannot read whether it exists, it also prints the command that deletes the
   policy and its binding. `kubectl delete -f <install manifest>` does not
   delete them: they are not in the manifest. Left in the cluster, they apply
   only to requests of the operator's ServiceAccount. The script prints the
   namespace where it found the operator Deployment.

   **Helm.** Run `install.sh --uninstall` first (step 3), and only then remove the operator release:
   use `helm list -A` to find the operator's release and namespace,
   then run `helm uninstall <release> -n <operator-namespace>`.
   The script prints its `kubectl delete` commands for the operator also when Helm installed it; for a Helm release
   use `helm uninstall` and not those commands. `helm uninstall` deletes the admission policy and its binding with the
   release. It leaves the CRDs, the namespace and the operator's Lease;
   see [What stays after an uninstall that keeps the data](#what-stays-after-an-uninstall-that-keeps-the-data).
   Before removing the operator, Helm runs a Job that checks for remaining
   KubeNeuron installations. If the check fails, use the Helm release namespace for `<namespace>` and read its output with
   `kubectl -n <namespace> logs job/kubeneuron-operator-uninstall-check`.
   If you intend to remove only the operator and leave the installations running
   without it, run `helm uninstall <release> -n <operator-namespace> --no-hooks`.
   This also bypasses the check if the Job cannot start or cannot list installations.
   ClusterRoleBindings that you created for the ClusterRoles
   `kubeneuron-role-diagnostics-extended` and
   `kubeneuron-role-disruption-budget-approver` are yours: the uninstall does
   not remove them. `kubectl get clusterrolebindings -o wide` lists them.
   If you already
   removed the operator with Helm while the installation was still present,
   the controller and agents are still running. To keep the stored data,
   reinstall the operator and repeat the uninstall in this order.
   If you do not need the stored data, repeat `install.sh --uninstall` with
   `--delete-data` instead; it removes the installation and its managed volume
   claims. The script asks for confirmation; in a non-interactive run add `--yes`.

### What stays after an uninstall that keeps the data

After `install.sh --uninstall` without `--delete-data`, and after you removed the operator, the following is still in the cluster and on the nodes. The script's output does not name the operator's Lease or the APIService.

- **The SQLite volume claim `<name>-controller-state` and its volume**, with the incidents, their audit history and the node records. A reinstall with the same name, namespace and storage settings uses it again. The script prints no command that deletes it. If you do not want the data, delete the claim yourself; this cannot be undone: `kubectl -n <namespace> delete pvc <name>-controller-state`. What happens to the volume behind the claim follows the volume's reclaim policy: a volume with the policy `Retain` keeps the database.
- **The managed metrics claim `<name>-metrics-store`**, if the installation had one. The script prints the command that deletes it. The reclaim policy decides about its volume in the same way.
- **Secrets the script kept.** Each is named in a `kept secret/<name>` line; see step 3.
- **Playbooks and policies the script kept.** A `GPUPlaybook` or `GPURemediationPolicy` that names this installation in `spec.kubeNeuronRef` stays in two cases: it does not have the label `kubeneuron.io/installed-by=install-sh`, or its labels say that `install.sh` created it for another installation. Each is named in a `kept gpuplaybook/<name>` or `kept gpuremediationpolicy/<name>` line that says which case it is and gives the command that deletes it. If the script could not list the objects of one case, it says so, prints the command that lists all objects of that kind, and goes on. A later install with the same installation name keeps an object without the label as it is, says so in a line that starts with `Keeping`, and creates its policy pack. It stops before it creates any object of the pack in two cases: an object without the label has the kind and name of an object of the pack, or the labels of an object say that `install.sh` created it for another installation or another policy pack. The message starts with `Conflicting recovery object`, gives the `kubectl delete` command and says to run `install.sh` again; save the object first if you need it.
- **`/var/lib/kube-neuron` on every node where an agent ran**, control-plane nodes included. The script says so and prints no command. The row "Agent files" in the table under [Remove the installation and clean up its data](#remove-the-installation-and-clean-up-its-data) says what the directory holds and gives the command.
- **The agent data mark** `kubeneuron.io/agent-data-<installation UID>=true`, an annotation on each node where the controller saw an agent Pod of the installation. It holds no other value. A later uninstall with `--delete-data` of the last installation reads it to find the nodes to empty, so leave it while the directory is there. Once `/var/lib/kube-neuron` is empty on the node, remove it with `kubectl annotate node <node> kubeneuron.io/agent-data-<installation UID>-`.
- **The runtime namespace**, with everything else that is in it. Deleting the namespace also deletes the kept claims and Secrets in it.
- **The KubeNeuron CRDs and the custom resources you created.** The script deletes no CRD. The API server keeps the APIService `v1alpha1.kubeneuron.io` while a CRD of the group exists. The row "CRDs and user-created resources" in the same table says what deleting a CRD deletes.
- **The operator's Lease `kubeneuron-operator.kubeneuron.io`**, in the namespace the operator ran in. Neither the commands the script prints nor `helm uninstall` delete it. Once the operator is gone, delete it with `kubectl -n <operator-namespace> delete lease kubeneuron-operator.kubeneuron.io`.
- **Checkpoint requests and advisory notices on Pods, in some cases.** `install.sh --uninstall` removes them, with and without `--delete-data`, with your rights, and, when it has changed at least one Pod, says `Removed the checkpoint request or notice from N Pods.` While another KubeNeuron installation remains, it removes only those that carry the mark of the installation it uninstalls, `<installation UID>/<incident>`, and prints each Pod on which a request or notice remains, with the command that removes both the request and the notice from it. Before you run that command, read the Pod's request and notice as they are then, in its annotations `kubeneuron.io/checkpoint-incident` and `kubeneuron.io/checkpoint-advisory-incident`: a Pod can carry a request of one incident and a notice of another. Check every incident they name with every KubeNeuron installation in the cluster, `kubeneuronctl incidents show <incident>`. Run the command only if none of the installations has any of these incidents. If you cannot identify a record or cannot make every check, leave both. If it could not read the UID of the installation it uninstalls while another one remains, it changes no Pod and prints them. A change that the API server refuses is tried once more; a Pod on which it is refused again, or which the script could not read, is printed with the same command. When the script cannot list the Pods, it changes none, says so and prints the command that lists them and the command that removes both from one. The annotations a workload wrote itself stay. When the script's first read of the installations fails, the uninstall stops before it changes a Pod. As long as it has found no other installation, it reads them again after it has read each Pod; an installation created between that read and the change is not seen. Once such a read finds another installation or fails, the script removes only what carries the mark, beginning with the Pod it has just read. After `helm uninstall` or a removal by hand nothing removes requests and notices: the two commands under [Upgrading from v1.0.0-rc.2](upgrade.md#upgrading-from-v100-rc2) list and remove them.
- **Cordons, the `kubeneuron.io/degraded` taint, node annotations and cloud replacement tags.** See the rows "Node scheduling and annotations" and "Cloud resources" in the same table.

Read from the code. The claims, the namespace, the CRDs, the APIService and the Lease were left this way on kind clusters without a GPU, in one run with the operator installed by `install.sh` and one with the Helm chart, both from a local build.

Outside the cluster, a browser that was still signed in to the panel when the uninstall happened keeps its session cookie, `__Host-kn_session` over HTTPS or `kn_session` over plain HTTP, until the cookie expires or you clear the site data; an uninstall cannot remove it. After a sign-in with a password the cookie is set for 12 hours. A panel reinstalled at the same address does not accept the cookie and shows the sign-in form. Seen in one run with Chrome on a kind cluster.

### After a reinstall that keeps the data

A reinstall with the same name, namespace and storage settings uses the kept store again. The installer then prints `this installation uses the SQLite PVC <pvc> that an earlier uninstall retained`. Check with `kubeneuronctl status` and `kubeneuronctl incidents` that the incidents and health-check records are back. Three things need a step from you, and a fourth when cert-manager issues the certificates.

1. **Port-forward and tokens.** Start the port-forward again and load the token again with the commands the installer prints. A port-forward from before the uninstall points at a deleted Pod. Where the uninstall deleted a token Secret, the reinstall generated a new token and the earlier one is rejected; this also holds for the webhook token, so give the new one to whatever sends alerts to KubeNeuron. A token Secret that the uninstall kept is used again.
2. **Pause.** If you paused automation before the uninstall, it is still paused: `kubeneuronctl status` shows `automation paused: true`. Check the incidents with `kubeneuronctl incidents`, then run `kubeneuronctl resume`.
3. **Panel accounts.** Where the uninstall deleted `<name>-panel-users`, the reinstall created a new one with a newly generated first account, and the accounts you saved in step 3 do not sign in until you put them back. `kubectl apply -f panel-users.yaml` fails with a `Conflict`, because the saved file carries the `resourceVersion` and `uid` of the deleted Secret. Merge only the saved accounts into the new Secret. For the default installation, run this in the directory with the saved file (it needs `jq`):

   ```sh
   kubectl create --dry-run=client -o json -f panel-users.yaml | jq '{data}' |
     kubectl -n kube-neuron patch secret kubeneuron-panel-users --type=merge --patch-file=/dev/stdin
   ```

   A saved account replaces the account of the same name in the new Secret. If that is the generated first account, the password in `<name>-panel-admin` no longer signs in. An account that is only in the new Secret stays: if the saved file has no account with the first account's name, the generated one keeps signing in with the password in `<name>-panel-admin`. On each controller Pod, the saved passwords work once the kubelet updates the mounted Secret; until then a sign-in returns 401. The new Secret keeps its `install.sh` label, so the next uninstall deletes it again: save the list again before that. Delete `panel-users.yaml` once sign-in works: it holds the password hashes.
4. **Certificates from cert-manager.** This item is for an installation that ran with `spec.tls.issuer: External` and the example in `deploy/cert-manager`. The uninstall keeps the Secrets that cert-manager wrote, and two steps from the example's README apply. Where the example used its earlier Secret names, `<name>-controller-tls` and `<name>-agent-tls`, delete the two Certificates and then the two Secrets before the reinstall. If you did not, `install.sh` ends with `KubeNeuron did not become Ready in 5 minutes.`, and the condition `TLSMaterialValid` with the reason `LeafNotSignedByCA` gives the command for each Secret; after the deletes the operator issues both certificates. When you then set `issuer: External` again, apply the example again first, with the new `ROOT_UID`: the reinstalled KubeNeuron resource has a new UID, and the agent certificate carries it. Seen on a kind cluster with cert-manager v1.22.0, from a local build.

## Remove the installation and clean up its data

Before confirming `--delete-data`, copy any node-local agent records you need, including NVIDIA diagnostic bundles.

**Deleting the managed claims can destroy SQLite incidents, their audit history
and stored metrics.** Check backups and settle cloud operations first. A PV's
reclaim policy determines what happens to the underlying volume after its claim
is deleted. The backup CronJob and its separate PVC remain, as do user-installed
cert-manager CA Secrets containing private keys. To request deletion, use the same procedure above with this command
at step 3. If you are downloading the script in that step, append `--delete-data`
to the Bash command after `&&`.
The script asks for confirmation and stops without deleting anything when it cannot ask, as in a pipeline; in a
non-interactive run add `--yes`.

```sh
bash install.sh --uninstall --name kubeneuron --namespace kube-neuron --delete-data
```

The script removes the Secrets this installation made (see step 3), and the
playbooks and policies `install.sh` created for it. Any other playbook or
policy that names this installation stays, also with `--delete-data`; see
"Playbooks and policies the script kept" under [What stays after an uninstall
that keeps the
data](#what-stays-after-an-uninstall-that-keeps-the-data).

The script ends with exit code 4 when it removed the installation but did not
confirm that it emptied `/var/lib/kube-neuron` on a node where the agent ran:
the agent image could not be read, a cleanup Pod did not finish, or the
installation was already removed while nodes still carry the agent data mark.
Its output names each such node with the command to run there. A node named
as not known does not change the exit code. A script that runs the uninstall
and stops on any exit code other than 0 stops here too, although the
installation is removed. Checked in stub tests of the installer and unit
tests of the controller.
Kubernetes garbage collection removes runtime components owned by the root.
Review the following resources before declaring cleanup complete. Substitute
the names from your installation before running a deletion command.

| Resource | What to check and how to clean up |
| --- | --- |
| Storage and backups | Inspect `kubectl get pvc -A` and `kubectl get pv`. External PostgreSQL, external metrics stores and user backups remain under their owners' retention policies. For the optional backup example, remove its schedule with `kubectl -n <namespace> delete cronjob kubeneuron-backup`. Copy needed backups before deleting its separate PVC with `kubectl -n <namespace> delete pvc kubeneuron-backups`. |
| CRDs and user-created resources | CRDs and user-created policies, playbooks and other custom resources remain. Inventory types with `kubectl api-resources --api-group=kubeneuron.io`, then `kubectl get <resource-type>`. Delete individual resources with `kubectl delete <resource-type> <name>`. **Deleting a CRD deletes every object of that type across the cluster.** Only after checking all installations and exporting needed resources, use `kubectl delete crd <full-crd-name>` for each definition you intend to retire. |
| Node scheduling and annotations | Inspect `kubectl get node <node> -o yaml` for cordon owners, held and restore annotations, the degraded taint, `karpenter.sh/do-not-disrupt` and the records of a kept cordon or kept taint (`kubeneuron.io/cordon-unknown-owners`, `kubeneuron.io/cordon-unknown-pending`, `kubeneuron.io/degraded-unknown` and `kubeneuron.io/degraded-unknown-pending`). Wait until the last KubeNeuron installation is gone. Once the node is healthy and safe to schedule, use the commands printed for that node: `kubectl uncordon <node>` and, if present, `kubectl taint nodes <node> kubeneuron.io/degraded-`. Directly below each of the two the script prints one `kubectl annotate node <node> <annotation-key>-` command for each annotation that KubeNeuron recorded for that cordon or taint and that the node has; the commands carry no annotation value. Run only the commands for a cordon or taint you decide to remove, together with the annotation commands directly below it. The script runs none of these commands, and they show the node as the script read it: read the node again before you act. The script does not check who else needs a cordon that was there before; check that before you uncordon. The printed commands do not cover every `kubeneuron.io/` key: there is none for `kubeneuron.io/cordon-handoff`, for labels, for the agent data mark, or for an annotation that is left without its cordon or taint. For a node whose machine an incident's replacement deleted, the script prints no uncordon or taint command while the Node keeps that machine's name, UID, provider ID and boot ID: it says that the Node should disappear on its own. If it stays, check its machine with the cloud provider. A node that has a `kubeneuron.io/cordon-handoff` annotation, or that the script cannot verify, is not named in that message; the script prints a separate line for it. Review prior values and other owners before using `kubectl annotate node <node> <annotation-key>-` to remove an obsolete annotation. When removing the last installation, the script removes `karpenter.sh/do-not-disrupt=true` if the cordon restore record shows that the annotation was absent before KubeNeuron cordoned the node. For a node that has a `kubeneuron.io/cordon-handoff` annotation, also an empty one, or that it cannot verify, the script makes no further attempt to remove `karpenter.sh/do-not-disrupt`; it prints one line that names the node, and no command to remove that annotation, a cordon or a taint. The script preserves pre-existing settings. If ownership is unclear, check who needs the annotation before running the printed removal command. |
| NVIDIA GPU Operator | On the last installation, uninstall restores to `true` only components recorded in `kubeneuron.io/quiesced-accelerator-stack` whose `nvidia.com/gpu.deploy.<component>` label is still `false`. It removes the stack annotation in the same update. Leave other disabled components alone. If an update fails, review and run the printed label command for that node. If another installation remains, the script leaves its labels in place. |
| Agent files | Inspect `/var/lib/kube-neuron` on every host where an agent ran, including control-plane nodes. Ordinary uninstall retains these files. With `--delete-data`, removing the last installation also attempts to empty this directory on each node where this installation has an agent Pod before removal, and on each node that carries an agent data mark `kubeneuron.io/agent-data-<installation UID>=true`. The controller sets that mark on the node of each agent Pod of its installation, so a node whose agent Pod is gone is emptied too. A node where the agent ran only while no controller was running, or only under a controller of an earlier version, has no mark. The script reports how many nodes it emptied and lists unconfirmed nodes with a manual command. It removes the mark from each node it emptied; on each other node it keeps the mark and prints the command that removes it, to run once the directory is empty. It names as not known each node that the agent's node selector and tolerations match at the time of the uninstall and that has neither the mark nor an agent Pod, and says that a node they no longer match, such as a node tainted after the agent ran there, is not named. Emptying removes what is in the directory; the empty directory itself stays on the node. When another installation remains, it retains the shared directory and the marks on every node. It contains the event queue (`spool.jsonl`) and local action journal (`actions.jsonl`), and can contain read positions, device state and NVIDIA diagnostic archives in `bundles/`. These archives come from `nvidia-bug-report.sh` and can include kernel logs, process names and device serial numbers. If delivery is delayed, the queue can contain the matching kernel message read from `/dev/kmsg`. Copy any records you need. Restrict access to any copy of the action journal: it can contain per-action lease tokens. Once no agent or other installation uses the directory and its contents can be erased, run `sudo rm -rf -- /var/lib/kube-neuron` on that host. Nodes already removed from the cluster require host access. |
| Certificates and Secrets | Inspect `kubectl -n <namespace> get secrets`. Where cert-manager is installed, also inspect `kubectl -n <namespace> get certificates,issuers`; on a cluster without cert-manager that command fails, because the two resource types do not exist. Remove only dedicated Certificate and Issuer resources first, then delete their unused leaf or CA Secrets with `kubectl -n <namespace> delete secret <name>`. Check other consumers before deleting a CA private key. The script names each Secret it kept under the installation's Secret names (`kept secret/<name>`). |
| Monitoring dependencies | Follow the [dependency removal order](https://github.com/kubeneuron/kubeneuron/blob/main/deploy/kubernetes/dependencies/README.md#removal-order-and-retained-data) while the VictoriaMetrics operator is still running. Remove routes to the old controller and copied webhook Secrets. Inspect remaining claims and workloads before deleting a dedicated namespace with `kubectl delete namespace kubeneuron-monitoring`. |
| Leases and namespaces | The controller's Lease is deleted with the installation. The operator's Lease `kubeneuron-operator.kubeneuron.io` stays in the namespace the operator ran in: inspect `kubectl -n <operator-namespace> get leases` and, when the operator is gone, run `kubectl -n <operator-namespace> delete lease kubeneuron-operator.kubeneuron.io`. Delete a dedicated namespace only after checking its remaining workloads, Secrets and claims. |
| Cloud resources | Check instance identity, pool size and pending provider operations against the incident before removing its records. For AKS, check the pool's replacement tags, including `kubeneuron-replacing` and `kubeneuron-successor`. Use the provider procedure linked above to settle outstanding changes before retiring any tag. |

## Reinstalling after deleting data

After a reinstall, the agent reads kernel messages of the current boot written
in the ten minutes before it started, so a fault that was already handled can
open a new incident. Seen once on an EKS cluster with one NVIDIA T4, with a
synthetic kernel message.

Review `kubeneuronctl incidents` after reinstalling. If you confirm that the
fault was already handled, close the new incident with `kubeneuronctl resolve
<id>`.

## If the uninstall stops part-way

When the uninstall stops, its last lines say where. Three things hold for
every stop.

- A stop before the installation is deleted deletes nothing.
- After a later stop, run the same uninstall again once the line's condition
  is gone. The new run skips what is already deleted; in an uninstall that
  keeps the data, the retained PVC stays retained.
- With `--delete-data`, only a run that starts while the installation exists
  empties `/var/lib/kube-neuron`. If it stopped after it deleted the
  installation and before it emptied the directory, a later run does not
  empty it: it names the nodes that still carry the agent data mark and ends
  with exit code 4. Use that list, the node list the stopped run printed,
  and the command it printed.

If the SQLite PVC is already being deleted when the uninstall starts, a run
that keeps the data stops and changes nothing while the PVC is there. With
`--delete-data`, while the installation is still there and no Pod other than
its own mounts the PVC, the run goes on: it deletes the installation, and
after the controller has stopped it waits for the PVC to go. If the PVC is
still there at the end of that wait, the run stops and says so; by then the
installation is removed. Check which Pod still uses the PVC, delete that Pod
unless it is already being deleted, and run the uninstall again once the PVC
is gone: a run started while it is still there stops and changes nothing.

With `--delete-data`, the uninstall checks which Pods in the namespace mount
the SQLite PVC or the installation's metrics store PVC before it asks for
the confirmation. While the installation exists, its own controller and
metrics store Pods are not counted: the run removes them. If any other Pod
mounts one of these PVCs, for example the restore helper, the run stops,
names each Pod with its PVC and changes nothing. Kubernetes can keep a PVC
while a Pod that mounts it exists, also after the Pod has finished, so do
not wait for such a Pod to finish. Delete it, for the restore helper with
`kubectl -n <namespace> delete pod kubeneuron-restore-helper`, then run the
uninstall again. When the installation is already removed, the run also
names a controller or metrics store Pod that is still being deleted: wait
until it is gone. An uninstall that keeps the data deletes no PVC and does
not make this check. Checked in stub tests of the installer and seen on a
kind cluster without a GPU with the restore helper, running and finished.
