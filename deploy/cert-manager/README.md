# TLS via cert-manager

Automates issuance and renewal of the four-Secret TLS model from
[docs/install.md](../../docs/install.md) §3. Requires cert-manager v1.13+.

```sh
export NAME=<kubeneuron name> NAMESPACE=<spec.namespace>
export ROOT_UID=$(kubectl get kubeneuron "$NAME" -o jsonpath='{.metadata.uid}')
envsubst < kubeneuron-pki.yaml | kubectl apply -f -
kubectl -n "$NAMESPACE" wait --for=condition=Ready \
  certificate/${NAME}-cert-manager-controller-tls \
  certificate/${NAME}-cert-manager-agent-tls --timeout=120s
```

This rolls no workload of a running installation: the controller and the
agents use these certificates only once `spec.tls` names them, below.

Then copy each CA certificate, without its key, into a Secret of its own,
and reference these Secrets from `spec.tls`:

```sh
kubectl -n "$NAMESPACE" get secret kubeneuron-server-ca -o jsonpath='{.data.ca\.crt}' | base64 -d |
  kubectl -n "$NAMESPACE" create secret generic ${NAME}-server-ca-bundle --from-file=ca.crt=/dev/stdin
kubectl -n "$NAMESPACE" get secret kubeneuron-client-ca -o jsonpath='{.data.ca\.crt}' | base64 -d |
  kubectl -n "$NAMESPACE" create secret generic ${NAME}-client-ca-bundle --from-file=ca.crt=/dev/stdin
```

```yaml
tls:
  issuer: External
  serverSecretRef:   {name: ${NAME}-cert-manager-controller-tls}
  serverCASecretRef: {name: ${NAME}-server-ca-bundle}
  clientSecretRef:   {name: ${NAME}-cert-manager-agent-tls}
  clientCASecretRef: {name: ${NAME}-client-ca-bundle}
```

Each reference names its own Secret: the operator refuses two references to
the same Secret. These CA Secrets hold only `ca.crt`. The CA keys stay in
cert-manager's Secrets kubeneuron-server-ca and kubeneuron-client-ca in this
namespace; no Pod refers to them.

**Secret names:** do not let cert-manager write to a Secret that the operator
issued, such as `${NAME}-controller-tls` or `${NAME}-agent-tls`. While
`spec.tls.issuer` is `Operator`, the operator and cert-manager then keep
replacing each other's certificate, and each time the controller Deployment
and the agent DaemonSet are rolled. On a kind cluster with cert-manager
v1.22.0 the controller did not become ready while this went on. Earlier
versions of this example used these two names. An installation that already
runs with `issuer: External` and them can keep them. Applying this version to
it adds the two new Certificates and their Secrets and leaves the earlier
ones; the controller and the agents mount the earlier Secrets until
`spec.tls` names the new ones.

**Going back to `issuer: Operator`:** an installation that used the earlier
names needs a step before you set `issuer: Operator` on it, or install again
with `install.sh` under the same name and namespace after an uninstall:
delete the two earlier Certificates and then their two Secrets. On the kind
cluster cert-manager left the Secrets in place when their Certificates were
deleted, so both commands are needed, in this order:

```sh
kubectl -n "$NAMESPACE" delete certificate.cert-manager.io ${NAME}-controller-tls ${NAME}-agent-tls
kubectl -n "$NAMESPACE" delete secret ${NAME}-controller-tls ${NAME}-agent-tls
```

Then set `issuer: Operator` with the four Secret names that `install.sh`
uses: `${NAME}-controller-tls`, `${NAME}-controller-server-ca`,
`${NAME}-agent-tls` and `${NAME}-agent-client-ca`. Under a `-ca-bundle`
Secret left in `spec.tls` the operator issues nothing, because that Secret
does not carry its label `kubeneuron.io/managed-pki=true`.

What happens without the step depends on who made the two Secrets first.
Where the operator made them, they carry its label: while the earlier
Certificates exist, the operator and cert-manager replace each other's
certificate again, as above. Where cert-manager made them, they do not carry
the label, and the operator does not replace them. The CAs it issues did not
sign their certificates, so the agents cannot connect and the installation
does not become Ready. The operator then sets the condition
`TLSMaterialValid` to `False` with the reason `LeafNotSignedByCA`; the
message names each Secret and gives the command to delete it. `install.sh`
ends with `KubeNeuron did not become Ready in 5 minutes.` and prints the
conditions. Seen on the same kind cluster, from a local build.

**After a reinstall with `issuer: External`:** a KubeNeuron resource that is
created again has a new UID, and the agent certificate carries that UID. Run
the first block of this page again, so that `ROOT_UID` is the new one and
cert-manager issues the agent certificate again. On the same kind cluster
the installation became Ready after this step. Until it is done the
controller refuses the agents; this is read from the code, and "Agent pods
are Running but not Ready" in
[docs/troubleshooting.md](../../docs/troubleshooting.md) describes it.

**CA renewal:** cert-manager renews each CA certificate when it is 2/3
through its duration
([by default](https://cert-manager.io/docs/usage/certificate/#reissuance-triggered-by-expiry-renewal)),
here about 16 months after it was issued. `kubeneuron-pki.yaml` sets
`privateKey.rotationPolicy: Never` on both CAs, so the renewed certificate
keeps the CA key, and leaves signed with that key still verify against the
copies. Without it, cert-manager v1.18 and later
[make a new key](https://cert-manager.io/docs/releases/release-notes/release-notes-1.18/#the-default-value-of-certificatespecprivatekeyrotationpolicy-is-now-always)
on renewal. Nothing updates the copies: once cert-manager has renewed a CA
certificate, replace its copy before the copied certificate expires, two
years after it was issued; otherwise the agents and the controller stop
trusting each other. The operator warns with a `TLSMaterialExpiring` event on
the KubeNeuron resource from 45 days before a copied certificate expires,
and if you load the alert rules from
`deploy/kubernetes/dependencies/observability/rules.yaml`,
`KubeNeuronTLSCertExpiringSoon` fires from 30 days before. To replace the
copies, run the commands above with `--dry-run=client -o yaml | kubectl apply -f -`
added:

```sh
kubectl -n "$NAMESPACE" get secret kubeneuron-server-ca -o jsonpath='{.data.ca\.crt}' | base64 -d |
  kubectl -n "$NAMESPACE" create secret generic ${NAME}-server-ca-bundle --from-file=ca.crt=/dev/stdin \
    --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "$NAMESPACE" get secret kubeneuron-client-ca -o jsonpath='{.data.ca\.crt}' | base64 -d |
  kubectl -n "$NAMESPACE" create secret generic ${NAME}-client-ca-bundle --from-file=ca.crt=/dev/stdin \
    --dry-run=client -o yaml | kubectl apply -f -
```

**Renewal:** cert-manager rotates the leaf Secrets in place (35 days before
expiry — ahead of the 30-day `KubeNeuronTLSCertExpiringSoon` alert). No
restart is needed: the operator rolls the workloads that mount the Secret at
its next reconcile.

**CA rotation**, a new CA key, stays a deliberate, human-driven event:
follow the expand-trust → switch-leaf → contract-trust procedure exercised by
the kind harness (`hack/tls-rotate.sh`), never an unattended re-issue of a CA
that every fleet member must trust simultaneously.
