# Contributing to KubeNeuron

Thanks for contributing. KubeNeuron is a young project with real, documented
validation gaps, so keep a clear distinction between implemented behavior and
target design in code, tests, and documentation.

## Before you start

- Read the [design document](docs/design.md), especially its current-state
  caveats and operator ownership boundaries.
- Check open issues and discussions to avoid duplicate work.
- Discuss non-trivial API changes, new playbook actions, platform
  implementations, or storage changes before investing in an implementation.
- Keep user-facing text, comments, and documentation in English.

## Development setup

Requirements: Go 1.26+, `make`, and Docker for the kind integration target
and `make docker` image builds. Kubernetes API/operator work also needs `kubectl`; the
checked-in integration target uses Docker, jq, kind v0.32.0, and kubectl
v1.33.12 to create a digest-pinned Kubernetes v1.33.12 cluster. Kubernetes
1.29+ remains the API minimum, while unit tests require no cluster or GPU.
The web panel tests run the panel's script in Node.js. Without `node` on the
PATH they are skipped; with `KUBENEURON_TEST_REQUIRE_NODE=1`, which CI sets,
they fail instead of being skipped.

A test can pass on macOS and fail on Linux. On a macOS workstation,
`make test-linux` runs the tests of `./web` in a Linux container, and
`hack/test-linux.sh <package>...` does the same for one or more Go packages
of this repository. The test binaries are built on the workstation with cgo
off; this build step can download Go modules or the Go toolchain like any
other `go` command. They run in the container with networking off and the
checkout mounted read-only; Node.js comes from the container image, so it is
not needed on the workstation. The script needs the `docker` CLI and a
running Docker-compatible engine, and `timeout` or `gtimeout`
(`brew install coreutils`). When the Node.js 22 image that the script pins
is not on the machine yet, Docker downloads it from Docker Hub. The script
starts no cluster and no database, so tests that need one are outside its
scope.

```sh
make build      # build all four binaries into bin/
make test       # run Go unit tests
make lint       # go vet; golangci-lint checks gofmt when installed
make test-integration-kind  # run the slower, CPU-only real-cluster checks
```

The build outputs are `kubeneuron-operator`, `kubeneuron-controller`,
`kubeneuron-agent`, and `kubeneuronctl`.

Local container images for the four binaries can be built with `make docker`
(see `build/Dockerfile`). The end-to-end dry-run behavior is exercised by
`go test ./test/e2e/...` and the kind integration harness. The kind harness
builds that same production `build/Dockerfile` rather than a stand-in, because
the properties worth catching there — the distroless image starting at all,
the agent finding the `nsenter` and `dcgmi` it shells out to — belong to the
artifact and not to the code. Set `INTEGRATION_IMAGE_DOCKERFILE` to
`test/integration/Dockerfile` for a faster local loop, knowing it tests an
image nobody deploys.

Gates come in two tiers, and the split is deliberate: bundling a four-second
check with a forty-minute one is how the four-second check stops being run.

```sh
make gates        # minutes: generate, build, lint, race tests, docs
make gates-full   # + Docker and a cluster: published images, kind integration
```

The docs check in `make gates`, `make verify-docs`, also builds the site with
`mkdocs build --strict`, so it needs mkdocs. Its version range is kept in one
list; install it once, for example in a virtual environment:
`pip install -r hack/docs-requirements.txt`.

Run `make gates` before every commit. `make lint` inside it also runs
actionlint (and, through it, shellcheck on every inline workflow script),
pinned to the version CI uses — workflow YAML is the one place a defect cannot
be found by running the code.

Two checks stay outside both tiers because each needs something neither has:

```sh
bash hack/verify-release.sh vX.Y.Z   # a PUBLISHED release, downloaded and checked
make test-integration-kind           # also reachable directly
```

`verify-release` runs after a tag is published, against the release itself.
Before tagging a release, work through the
[release checklist](docs/release-checklist.md), which includes tagging the
`pkg/accelerator` and `pkg/cloud` adapter contract modules.
The PostgreSQL conformance suite needs a running server:

```sh
docker start kubeneuron-pg-test
KUBENEURON_TEST_POSTGRES_DSN='postgres://postgres:test@127.0.0.1:15432/kubeneuron?sslmode=disable' \
  go test ./internal/store/...
docker stop kubeneuron-pg-test
```

`make lint` also runs actionlint (and, through it, shellcheck on every inline
workflow script), pinned to the version CI uses. Workflow YAML is the one
place where a defect cannot be found by running the code, so it is worth
catching before the push rather than in the run it breaks.

## Kubernetes API and operator changes

The API source lives in `api/v1alpha1/`; generated CRDs live in
`config/crd/bases/`. If markers or API fields change, regenerate both deepcopy
methods and CRDs with the pinned controller-tools version used by the
repository:

```sh
go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.17.3 \
  object paths=./api/v1alpha1

go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.17.3 \
  crd:allowDangerousTypes=true \
  paths=./api/v1alpha1 \
  output:crd:artifacts:config=config/crd/bases
```

Commit generated output with its source change and review the CRD diff for
scope, required fields, defaults, enum values, and status subresources. Do not
hand-edit generated CRDs.

For the repeatable CEL and operator smoke check:

```sh
make test-integration-kind
```

The target creates and normally deletes its own `kubeneuron-integration` kind
cluster. Set `KEEP_CLUSTER=1 KEEP_RESOURCES=1` to retain it, or use
`make kind-clean` afterward. The cleanup target deliberately leaves the
configurable kubeconfig path untouched. The harness refuses an existing
kubeconfig or named smoke fixture and reuse mode is only for a dedicated,
disposable kind cluster. It checks real API-server admission, readiness,
ownership, collision failure/non-adoption, recovery, RBAC, and idempotent
reconciliation. It also exercises mTLS and Pod-bound identity rejection,
induces a rogue-certificate agent rollout, proves readiness becomes stale
during a controller outage and then recovers after another durable
registration acknowledgment, and exercises routine server/client certificate
rotation with immutable versioned Secrets. The rotation smoke covers ordered
trust overlap, leaf activation, explicitly approved trust retirement, an
invalid-server-material failure/rollback, failed trust-contraction recovery,
same-ID/plan collision rejection, bound Secret UIDs, fresh post-controller
acknowledgments, scoped workload rollouts, and old-trust rejection. It does
not install the GPU Operator or observability
dependencies and makes no NVIDIA, NVML, DCGM, GPU-action, automated-PKI,
emergency-revocation, or remediation claim.

`KIND_NODE_IMAGE=oldest` runs the harness on the oldest Kubernetes version the
Helm chart's `kubeVersion` allows, from the digest-pinned image in
`hack/kind-integration.sh`; `make verify-docs` fails when that image and the
chart's minimum differ. CI runs the functional suite this way in the
`kind-oldest-kubernetes` job, which is not required: it reports a failure
without blocking the pull request.

For a manual Kustomize-only smoke check against another cluster:

```sh
kubectl apply -k config/default
kubectl apply -k config/samples

kubectl get crd | grep kubeneuron.io
kubectl -n kube-neuron get deployment kubeneuron-operator
kubectl get kubeneurons.kubeneuron.io
```

The samples contain development settings. Review image references, Secret
references, store selection, and `executionMode` before applying them to any
shared cluster. Installing cleanly is not evidence that the runtime can
safely remediate real nodes.

When changing the reconciler, add focused tests for validation, ownership,
idempotent convergence, status conditions, and deletion/update behavior. The
operator must not silently accept fields the current runtime cannot execute.
VictoriaMetrics, Alertmanager, PostgreSQL, and ClickHouse lifecycle belongs to
their dedicated operators or external installations, not this reconciler.
The pinned preview dependency profile and its separate lifecycle are described
in [`deploy/kubernetes/dependencies/`](deploy/kubernetes/dependencies/).

## Pull requests

Sign off each commit you author with `git commit -s`. Git adds a
`Signed-off-by: Name <email>` line to the commit message. CI checks that the
name and email match the commit author. By signing off, you certify that you
have the right to submit the contribution under the project's license as
described in the [Developer Certificate of Origin 1.1](https://developercertificate.org/).

There is one exception. In a pull request that Dependabot opened in this
repository, on a run that Dependabot first triggered, CI accepts Dependabot's
own `Signed-off-by` line on a commit that Dependabot wrote and GitHub
signed. That line is not a certification under the Developer Certificate
of Origin. A maintainer reviews the update and the licences of the
affected dependencies before merging it. Every other commit in such a
pull request that is not a merge commit needs the sign-off described
above.

- Keep each PR focused on one logical change.
- Add tests for new behavior. Detection mapping, state transitions,
  configuration compilation, and safety gates need especially strong
  coverage.
- Run `make test` and `make lint` before requesting review.
- Follow standard Go style; exported identifiers need useful doc comments.
- Update the README/design status when a placeholder becomes real, and avoid
  documenting a roadmap item as available behavior.

## Safety-sensitive code

Changes to `internal/operator`, `internal/actuator`,
`internal/agent/executor`, `internal/playbook`, or `internal/safety` need
explicit failure-mode review.

- Actions must be typed, idempotent, bounded by timeouts, and compatible with
  dry-run.
- Never add an execution path that bypasses the safety gates or audit trail.
- Reboot-class and more destructive actions must require explicit approval.
- Configuration must fail closed when it references an unsupported action,
  missing dependency, or unresolved Secret.
- Tests must cover retry/reconcile behavior so a repeated event cannot repeat
  a destructive side effect unintentionally.

## Reporting bugs

Include what you expected, what happened, the relevant operator,
controller, and agent logs, the custom-resource status, and your environment
(Kubernetes version or bare-metal distribution, driver, and DCGM versions).
If an incident exists, include its audit data while removing credentials and
other sensitive values.

## License

By contributing, you agree that your contributions are licensed under the
[Apache 2.0 License](LICENSE).
