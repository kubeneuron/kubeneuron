# SPDX-License-Identifier: Apache-2.0

GO        ?= go
# The toolchain of go.mod, as in CI, unless GOTOOLCHAIN is set: a newer local
# Go would otherwise build, test and run the licence gate with itself.
GOTOOLCHAIN ?= $(shell sed -n 's/^toolchain //p' go.mod)
export GOTOOLCHAIN
BIN_DIR   := bin
VERSION   ?= $(shell git describe --tags --match 'v[0-9]*' --always --dirty 2>/dev/null || echo dev)
LDFLAGS   := -s -w -X main.version=$(VERSION)
KIND      ?= kind
KUBECTL   ?= kubectl
KIND_CLUSTER_NAME ?= kubeneuron-integration
KIND_KUBECONFIG   ?= /tmp/$(KIND_CLUSTER_NAME).kubeconfig
# all runs all leaf suites; main runs functional and tls.
INTEGRATION_LEAF_SUITES := functional tls installer-retention installer-quiet installer-managed
INTEGRATION_SUITE ?= all

BINARIES := kubeneuron-operator kubeneuron-controller kubeneuron-agent kubeneuronctl

IMAGE_REPO ?= ghcr.io/kubeneuron/kube-neuron
IMAGE_TAG  ?= $(VERSION)
IMAGE_TARGETS := operator controller agent kubeneuronctl
# Dockerfile stage per published image name.
image_stage = $(if $(filter kubeneuronctl,$(1)),cli,$(1))
GENERATED_PATHS := api/v1alpha1/zz_generated.deepcopy.go config/crd/bases deploy/helm/kubeneuron/crds config/gpu-metrics docs/reference-gpu-metrics.md
# The lock verify-generate serialises on. In .gitignore; created on first use.
GENERATE_LOCK := .make-generate.lock

.PHONY: all build test test-integration-kind test-journal-kind test-dcgm-wiring-kind test-agent-without-gpu-kind test-dependencies-profile-kind test-dependencies-upgrade-kind test-upgrade-rollback-kind kind-clean lint clean tidy generate verify-generate verify-generate-locked generate-gpucatalog verify-gpucatalog proto web docs docs-serve docker gates gates-full verify-docs verify-image verify-hw-e2e-sweep verify-hw-e2e-observability verify-tls-scripts mirror test-gpu-observability-kind verify-gpu-observability-fixture kind-gpu-observability-clean test-workload-safe-kind test-pair-failover-kind verify-workload-safe-examples test-alert-rules check-rules

all: build

.PHONY: print-version
print-version:
	@printf '%s\n' '$(VERSION)'

build: $(BINARIES)
	cp NOTICE THIRD_PARTY_LICENSES LICENSE $(BIN_DIR)/

$(BINARIES): | $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$@ ./cmd/$@

$(BIN_DIR):
	mkdir -p $(BIN_DIR)

# Nested modules (each has its own go.mod and is not matched by ./... from the
# root). pkg/accelerator and pkg/cloud are the adapter contract,
# tagged pkg/accelerator/vX.Y.Z and pkg/cloud/vX.Y.Z.
NESTED_MODULES := pkg/accelerator pkg/cloud

test:
	$(GO) test ./...
	@for m in $(NESTED_MODULES); do (cd $$m && $(GO) test ./...) || exit 1; done

.PHONY: test-linux
test-linux:
	GO="$(GO)" hack/test-linux.sh

# The version range of the site's build tool is kept in one list,
# hack/docs-requirements.txt, for local runs and CI alike.
MKDOCS_MISSING = { echo "mkdocs is not installed; install it with: pip install -r hack/docs-requirements.txt" >&2; exit 1; }

# --- gates -------------------------------------------------------------------
#
# The gate set used to live only as CI job steps and as prose in a checkpoint
# document. That was survivable while every push ran CI; it stopped being so
# when Actions was disabled on the private development repository, because the
# public repository now sees one squashed commit per release — CI runs after
# every decision has already been made.
#
# Two tiers, deliberately. Bundling a four-second check with a forty-minute one
# is how the four-second check stops being run: `gates` is fast enough to run
# before every commit, `gates-full` is what a release deserves.

## gates: everything that finishes in minutes. Run before every commit.
gates:
	$(MAKE) verify-generate
	$(GO) build ./...
	$(MAKE) lint
# -timeout 60m, not the default 10m. internal/controller under -race takes
# 22 to 27 minutes on a hosted CI runner; a box that also runs kind clusters,
# docker builds and hardware E2E is slower, and a package that crosses the
# limit dies with "test timed out" and passes on a quiet re-run. CI uses the
# same 60m (.github/workflows/ci.yaml).
	$(GO) test -race -timeout 60m ./...
	@for m in $(NESTED_MODULES); do (cd $$m && $(GO) test -race ./...) || exit 1; done
	$(MAKE) verify-docs
	$(MAKE) verify-hw-e2e-sweep
	$(MAKE) verify-hw-e2e-observability
	$(MAKE) verify-tls-scripts
	$(MAKE) verify-workload-safe-examples
	$(MAKE) test-replacement-assertions
	$(MAKE) test-replacement-conformance
	@echo
	@echo "gates: OK (generate, build, lint, race tests, docs, hw-e2e sweep, hw-e2e observability, TLS helpers, workload-safe examples, replacement assertions, simulator conformance)"
	@echo "note: the PostgreSQL conformance suite and the kind/image/release"
	@echo "      gates are in 'make gates-full' — this tier proves the code,"
	@echo "      not the artifact."

## gates-full: gates plus everything that needs Docker or a cluster.
# Order: the offline image check first, then the three disposable kind
# clusters from cheapest to dearest. test-integration-kind is fully offline.
# test-gpu-observability-kind is the GPU observability fixture: its own
# CPU-only kind cluster with a SYNTHETIC dcgm-exporter stand-in, scraped and
# evaluated by the pinned VictoriaMetrics v1.157.0 pipeline, routed through
# the shipped Alertmanager route tree into recorder sinks, and provisioned
# into the pinned Grafana; it pulls those images from Docker Hub. It covers
# the G2 rows for recording rules, label contract, missing data, fail-slow,
# shadow routing and dashboard provisioning on fabricated series, never
# hardware or G2 as a whole.
# test-upgrade-rollback-kind pulls the published baseline images from GHCR
# and is the slowest, so it goes last.
gates-full: gates
	$(MAKE) verify-image
	$(MAKE) test-integration-kind
	$(MAKE) test-gpu-observability-kind
	$(MAKE) test-upgrade-rollback-kind
	@echo
	@echo "gates-full: OK (code gates, published images, kind integration, synthetic GPU observability fixture, upgrade/rollback rehearsal)"
	@echo "note: the GPU observability fixture is a separate CPU-only kind validation"
	@echo "      with fabricated DCGM series; it is not a hardware result and not G2."

# The docs check also builds the site: with --strict a broken link, a link
# out of docs/ or a page missing from the nav fails it (see mkdocs.yml).
verify-docs:
	bash hack/verify-docs.sh
	@command -v mkdocs >/dev/null || $(MKDOCS_MISSING)
	@site=$$(mktemp -d) && trap 'rm -rf "$$site"' EXIT && mkdocs build --strict --site-dir "$$site"

test-alert-rules:
	bash hack/test-alert-rules.sh

check-rules:
	bash hack/check-rules.sh

verify-image:
	python3 -I hack/test_verify_image.py
	bash hack/verify-image.sh

# The hardware sweep's networking cleanup, run against a scripted aws/eksctl
# (hack/hw-e2e-fake-aws.py). No AWS, no cluster, a few seconds: it is the only
# deterministic proof that the sweep removes exactly this run's orphaned VPC-CNI
# interface and EKS cluster security group, and refuses everything else — a live
# cluster's interface, another cluster's group, an ambient or default VPC.
verify-hw-e2e-sweep:
	bash hack/verify-hw-e2e-sweep.sh

# Offline check of the hardware harness's GPU operator profile wiring
# (pinned --values, v26.3.3 default, fail-closed pre-Helm gate), the
# read-only test-observability phase (dispatch, target guard, bounded curl,
# T0/T1 witness fields, node/gpu_uuid/gpu_model/node_pool label contract,
# Tesla T4 absence checks, VMSingle port read from the Service, reaped EXIT
# cleanup) and the deploy-observability phase that installs the stack it
# reads (workflow order, VictoriaMetrics operator pin equal to
# versions.lock.yaml, no remote apply, the README's install order behind
# bounded gates, the fail-closed webhook-token copy, the swept VMSingle
# claim; the REAL phase run against scripted aws/kubectl/curl refuses lock
# drift, a checksum mismatch, a missing root and a Service port drift, and
# applies everything in order on the green path), plus the workflow's own
# kubectl pin (minor equal to the EKS K8S_VERSION, version and SHA-256
# equal to the reviewed pair the verifier records, verified before
# chmod/PATH; the install step is run against a scripted curl). No cluster,
# seconds. It proves wiring, not hardware behaviour.
verify-hw-e2e-observability:
	bash hack/verify-hw-e2e-observability.sh

# Offline regression coverage for the TLS helpers' optimistic-concurrency path
# (hack/tls-rotate.sh, hack/tls-emergency-recover.sh) against a scripted kubectl
# that enforces the resourceVersion compare-and-swap and injects a concurrent
# writer: status-only conflicts are retried, exact already-applied state is
# accepted, and every TLS-relevant drift (foreign transaction, UID lookalike,
# spec change, root turned Ready mid-recovery) fails closed. A live kind run
# lost this race once; no cluster, a few seconds.
verify-tls-scripts:
	bash hack/verify-tls-scripts.sh

## mirror: publish this tree to the public repository. See hack/mirror.sh.
mirror:
	bash hack/mirror.sh

lint: verify-licenses verify-sqlite-libc
	$(GO) vet ./...
	python3 -I hack/verify-spdx.py
	$(MAKE) verify-adapter-modules
	$(GO) mod tidy -diff
	@for m in $(NESTED_MODULES); do (cd $$m && $(GO) vet ./... && $(GO) mod tidy -diff) || exit 1; done
# An explicit if/else, not `command -v X && X || echo skipped`. The && chain
# returns X's exit status into `|| echo`, so a real lint FAILURE printed
# "not installed, skipped" and the gate passed — golangci-lint reported four
# issues under a green `make lint`. Same fix applies to shellcheck below.
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./... && \
		for m in $(NESTED_MODULES); do (cd $$m && golangci-lint run --config $(CURDIR)/.golangci.yml ./...) || exit 1; done; \
	else \
		echo "golangci-lint not installed, skipped"; \
	fi
# actionlint (with its embedded shellcheck) is the one CI linter that golangci-lint
# does not cover, and workflow YAML is the one place a defect cannot be caught by
# running the code. It is pinned to the same version CI uses.
#
# Run from the module's own tool dependency, not `go run …@v1.7.7`: the @version
# form is the only step in `gates` that reaches the network, so a cold module
# cache or a proxy hiccup fails the whole gate and a retry passes. That is the
# other half of the unreproducible-failure signature.
	$(GO) tool actionlint
	bash hack/verify-pins.sh
	python3 -I hack/base-image-packages.py --check-digests
# actionlint's shellcheck reaches `run:` blocks only. Everything load-bearing in
# hack/ is a standalone script it never sees — the mirror, the release check,
# the image check, the hardware stand — and those are exactly the scripts whose
# job is to refuse. hack/mirror.sh carried a dead array for as long as it
# existed (SC2034), so its drift assertion checked one direction while its
# header claimed two; nothing reported it because nothing ran shellcheck here.
	@if command -v shellcheck >/dev/null 2>&1; then \
		shellcheck hack/*.sh deploy/install.sh; \
	else \
		echo "shellcheck not installed, skipped"; \
	fi
	$(MAKE) verify-hw-e2e-curl-bounds

# No unbounded network call in the scripts that spend money.
#
# The hardware stand's cost guarantee has now died twice on a cleanup step that
# could not fail: once on a teardown piped through tee, and once on a curl with
# no --max-time, which hung an EXIT trap for two hours with a GPU cluster still
# billing. A port-forward keeps its local listener up after the remote end dies,
# so the connect succeeds and the read never returns — the failure looks exactly
# like a slow test.
#
# Scoped to hw-e2e.sh, and the scope is the honest limit of a grep.
#
# That is the only script that holds a PAID cluster, and every curl in it is
# written with its flags inline, so a line-oriented check can actually prove
# something there. The kind scripts build their flags in arrays
# (valid_tls=(... --max-time 10)) and kind-upgrade.sh wraps curl in api_curl —
# both bounded, neither visible to grep on the invocation line. Widening this to
# hack/*.sh produced five false positives and zero real ones, which is how a
# guard gets deleted six months later.
#
# deploy/install.sh is bounded too (a hung install costs patience, not dollars)
# but is not what this guards.
#
# Cheap, mechanical, and it fails the build rather than a paid run.
.PHONY: verify-hw-e2e-curl-bounds
verify-hw-e2e-curl-bounds:
	@! grep -nEw 'curl' hack/hw-e2e.sh \
		| grep -v -- '--max-time' | grep -vE ':[[:space:]]*#|require_cmd|curlimages/' | grep . \
		|| (echo "curl without --max-time in hack/hw-e2e.sh, which holds a paid cluster:" >&2; \
		    grep -nEw 'curl' hack/hw-e2e.sh \
		      | grep -v -- '--max-time' | grep -vE ':[[:space:]]*#|require_cmd|curlimages/' >&2; \
		    exit 1)

tidy:
	$(GO) mod tidy

.PHONY: verify-adapter-modules
verify-adapter-modules:
	GO="$(GO)" python3 -I hack/verify-adapter-modules.py
	GO="$(GO)" python3 -I hack/test-verify-adapter-modules.py

.PHONY: verify-module-tags test-verify-module-tags
verify-module-tags:
	GO="$(GO)" python3 -I hack/check-module-tags.py

test-verify-module-tags:
	GO="$(GO)" python3 -I hack/test-check-module-tags.py

generate:
	$(GO) tool controller-gen object:headerFile=hack/boilerplate.go.txt paths=./api/v1alpha1
	$(GO) tool controller-gen crd:allowDangerousTypes=true paths=./api/v1alpha1 output:crd:artifacts:config=config/crd/bases
	cp config/crd/bases/*.yaml deploy/helm/kubeneuron/crds/
	$(MAKE) generate-gpucatalog

# Serialised, because it REWRITES tracked files and then asserts they are
# unchanged. Two of these on one working tree can in principle interleave one's
# rewrite with the other's `git diff`.
#
# Read that as removing a hazard, NOT as the fix for a known bug. `make gates`
# has failed three times unreproducibly on this machine and the cause is still
# unknown. What has been ruled out: 32 clean runs of `go test -race ./...` (25
# in one sitting, 7 by a reviewer) reproduced nothing in the tests; actionlint's
# network fetch is gone; the 10-minute per-package timeout is gone; no OOM kill
# appears in the kernel log. This hypothesis fitted — every observed failure
# coincided with a second agent working in the tree — but six concurrent
# unserialised pairs did not reproduce it either, so it is a hypothesis that
# survives rather than one that was confirmed.
#
# The lock is cheap and removes the class without changing what generation does.
# controller-gen's `object` mode writes zz_generated.deepcopy.go beside its
# source and takes no output directory, so generating into a scratch tree and
# comparing would mean copying the module — more machinery than the problem is
# worth. Serialising costs nothing when nobody else is running.
#
# flock is not everywhere (macOS ships none), so its absence degrades to the
# old behaviour with a warning rather than failing the gate.
verify-generate:
	@if command -v flock >/dev/null 2>&1; then \
		flock "$(GENERATE_LOCK)" $(MAKE) verify-generate-locked; \
	else \
		echo "flock not found; running verify-generate unserialised (do not run two at once)" >&2; \
		$(MAKE) verify-generate-locked; \
	fi

verify-generate-locked: generate
	@git diff --exit-code -- $(GENERATED_PATHS)
	@test -z "$$(git ls-files --others --exclude-standard -- $(GENERATED_PATHS))" || \
		(echo "untracked generated files found; run 'make generate' and commit the result" >&2; \
		 git ls-files --others --exclude-standard -- $(GENERATED_PATHS) >&2; \
		 exit 1)

# --- GPU metric catalog -------------------------------------------------------
#
# internal/gpucatalog is the source of truth; config/gpu-metrics/ and
# docs/reference-gpu-metrics.md are rendered from it. `make generate` runs
# generate-gpucatalog and both artifacts are in GENERATED_PATHS, so the
# standard verify-generate / gates path fails on catalog drift. The render is
# a pure function of the Go tables, so verify-gpucatalog needs no lock: it
# compares an in-memory render against the checked-in files and rewrites
# nothing.
generate-gpucatalog:
	$(GO) run ./hack/gpucatalog

verify-gpucatalog:
	$(GO) run ./hack/gpucatalog -check

# The suites run only kubeneuronctl from bin/; the images compile in
# build/Dockerfile. INTEGRATION_IMAGE_DOCKERFILE=test/integration/Dockerfile,
# the faster local loop, packages the other three binaries from bin/ instead.
test-integration-kind: $(if $(INTEGRATION_IMAGE_DOCKERFILE),build,kubeneuronctl)
	CLUSTER_NAME="$(KIND_CLUSTER_NAME)" \
	KUBECONFIG_PATH="$(KIND_KUBECONFIG)" \
	KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	INTEGRATION_SUITE="$(INTEGRATION_SUITE)" \
	./hack/kind-integration.sh

# The agent's journal mount on its own kind cluster (1 control plane + 2
# workers): upgrade from main, the node label, one agent per node, the
# neighbour's Pod UID, a failed mount and the switch off
# (hack/kind-journal.sh). Builds the images of this tree and of main.
test-journal-kind:
	CLUSTER_NAME="$(KIND_CLUSTER_NAME)" KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	./hack/kind-journal.sh

# An agent and a controller of different releases, in a Linux container
# without Kubernetes: the agent of EARLIER (default v1.0.0-rc.2), built from
# git, against this tree's controller, and this tree's agent against both
# (hack/agent-skew.sh).
.PHONY: test-agent-skew
test-agent-skew:
	GO_BIN="$(GO)" ./hack/agent-skew.sh

# The DCGM diagnostic's wiring with node-level actions on its own kind cluster
# (1 control plane + 1 worker): our test double of the dcgmi client in the
# worker's binDir, attestation, a Quick health check that runs it and one that
# is blocked without dcgmiPath, a RunDiag step that passes, fails and is
# refused, and an uninstall that leaves no agent data on the node
# (hack/kind-dcgm-wiring.sh). No DCGM runs and no GPU is tested.
test-dcgm-wiring-kind:
	CLUSTER_NAME="$(KIND_CLUSTER_NAME)" KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	./hack/kind-dcgm-wiring.sh

# Agents with node-level actions and host tooling but no nodeSelector, on
# their own kind cluster (1 control plane + 2 workers): the agents on the
# nodes without nvidia-smi and without an NVIDIA GPU on the PCI bus start
# without GPUs, the installation is Ready and readiness shows such a node as
# NotApplicable (hack/kind-agent-without-gpu.sh). Stops at the start on a
# machine with an NVIDIA GPU, whose PCI bus the kind nodes share.
test-agent-without-gpu-kind:
	CLUSTER_NAME="$(KIND_CLUSTER_NAME)" KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	./hack/kind-agent-without-gpu.sh

# The external dependency profile (deploy/kubernetes/dependencies) on its own
# kind cluster (1 control plane + 1 worker) without an NVIDIA GPU and without
# KubeNeuron, installed by the commands of its README's install section as
# written (hack/depreadme): the GPU Operator with NFD and a ready
# ClusterPolicy but no operand (no GPU node), the observability resources
# operational with every rule loaded, the two webhook-token Secrets holding
# one token, and KubeNeuronControllerDown firing to Alertmanager's
# human-default receiver (hack/kind-dependencies-profile.sh). The GPU
# operands never run. Pulls from nvcr.io, registry.k8s.io and Docker Hub, so
# it is not offline. Stops at the start on a machine with an NVIDIA GPU, whose
# PCI bus the kind nodes share.
test-dependencies-profile-kind:
	CLUSTER_NAME="$(KIND_CLUSTER_NAME)" KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	./hack/kind-dependencies-profile.sh

# Steps 2 and 3 of the profile README's upgrade section as written, on a kind
# cluster without an NVIDIA GPU and without KubeNeuron that first got the
# profile of BASE_REF (default v1.0.0-rc.2, which must be in the local
# repository) by that README's install commands; the upgrade runs twice
# (hack/kind-dependencies-upgrade.sh). Pulls from nvcr.io, registry.k8s.io
# and Docker Hub, so it is not offline.
test-dependencies-upgrade-kind:
	CLUSTER_NAME="$(KIND_CLUSTER_NAME)" KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	./hack/kind-dependencies-upgrade.sh

# The BASELINE -> HEAD -> BASELINE (restore the pre-upgrade snapshot, then
# the images) -> HEAD rehearsal from docs/upgrade.md, on one disposable kind
# cluster, for BOTH stores at once (SQLite PVC and a throwaway in-cluster
# PostgreSQL). Without BASELINE (no published release to start from) it only
# prints "upgrade rehearsal: skipped, no base release". Pulls the published
# baseline images from GHCR, so it is the one kind gate that is not offline.
# Deletes its cluster on exit unless KEEP_CLUSTER=1. Docker group membership
# required
# (sg docker -c 'make test-upgrade-rollback-kind').
test-upgrade-rollback-kind:
	KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	./hack/kind-upgrade-rollback.sh

# The BASELINE -> HEAD upgrade from docs/upgrade.md in its documented order on
# a disposable kind cluster (SQLite store), with the state between the steps:
# after the operator upgrade the controller still runs the baseline image and
# the API answers (hack/kind-upgrade.sh). BASELINE is required here: the
# script alone treats an empty BASELINE as "skipped" and exits 0. Pulls the
# published baseline images from GHCR. Deletes its cluster on exit unless
# KEEP_CLUSTER=1.
.PHONY: test-upgrade-kind
test-upgrade-kind:
	@test -n "$(BASELINE)" || { echo "test-upgrade-kind: set BASELINE to a published release, for example BASELINE=v1.0.0-rc.2" >&2; exit 2; }
	BASELINE="$(BASELINE)" KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	./hack/kind-upgrade.sh

# The DRA device-taint read against a Kubernetes 1.36.4 API server in kind:
# a hand-written ResourceSlice with a device taint, read by the platform code
# (hack/kind-dra-health.sh). No DRA driver runs. Deletes its cluster on exit
# unless KEEP_CLUSTER=1.
.PHONY: test-dra-health-kind
test-dra-health-kind:
	KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" \
	./hack/kind-dra-health.sh

# GPU observability fixture on its own disposable kind cluster
# (kubeneuron-gpu-observability): a synthetic dcgm-exporter stand-in
# (hack/dcgmfixture, CPU-only, no DCGM/NVML) scraped by vmagent with the
# checked-in M2 relabeling into vmsingle; vmalert evaluating
# configs/vmalert/gpu-recording-rules.yaml and gpu-shadow-rules.yaml
# byte-for-byte; Alertmanager v0.32.2 running the route tree of the
# checked-in VMAlertmanager verbatim (the integration-less human-default
# receiver gets one test-only webhook) in front of two recorder sinks
# (hack/alertsink), the controller one under the shipped receiver's own
# Service name, namespace, port and token file; and Grafana (tag+digest from
# versions.lock.yaml) provisioning the five deploy/grafana boards against a
# vmsingle datasource. Asserts through the query API that the
# canonical/derived series, units, node_pool/cluster presence, absent-not-zero
# for omitted sources and the fail-slow peer score are wired as the catalog
# promises; that ShadowGpuMemoryBeyondRepair fires on the synthetic
# unrepairable device and is delivered to human-default only, with exactly
# zero requests at the controller webhook sink (then API-injected probes
# prove both sinks and the route order are live); and through the Grafana
# API that every board is provisioned with its datasource bound and every
# variable and panel query executes without a query error (a wiring check on
# synthetic data, not panel semantics). G2 rows on fabricated series, not G2
# and no evidence about real GPUs, a real pager or the controller. Pulls the
# VictoriaMetrics, Alertmanager and Grafana images from Docker Hub. Deletes
# its cluster on exit unless KEEP_CLUSTER=1. Docker group membership
# required (sg docker -c 'make test-gpu-observability-kind').
test-gpu-observability-kind:
	KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" GO_BIN="$(GO)" \
	./hack/kind-gpu-observability.sh

# Offline half of the above: bash -n, shellcheck, go vet/test of the fixture
# exporter and recorder sink, pinned tag/digest checks against
# versions.lock.yaml, scrape-config and Alertmanager-config extraction from
# the checked-in VMAgent/VMAlertmanager (route tree, inhibit rules and
# kubeneuron receiver must come back unchanged), shadow-rule and fixture-spec
# drift checks, dashboard placeholder binding, Grafana provisioning
# consistency, manifest rendering; amtool route tests when AMTOOL_BIN is
# set. No cluster, no Docker, no network.
verify-gpu-observability-fixture:
	GO_BIN="$(GO)" ./hack/kind-gpu-observability.sh --verify

kind-gpu-observability-clean:
	$(KIND) delete cluster --name kubeneuron-gpu-observability

# Measure controller failover through the Service on a dedicated kind cluster
# with a disposable PostgreSQL instance.
test-pair-failover-kind:
	KIND_BIN="$(KIND)" KUBECTL_BIN="$(KUBECTL)" ./hack/kind-pair-failover.sh

# Workload-safe examples fixture: examples/checkpoint/{plain-job,kueue-job,
# kuberay-ray-train} driven through a REAL KubeNeuron installation on an
# existing cluster (the one `KEEP_CLUSTER=1 make test-integration-kind`
# leaves behind fits the defaults), with the Kueue release manifest and the
# KubeRay operator chart pinned in versions.lock.yaml installed when missing.
# Asserts the advisory, the preview with owner/Kueue/Ray contexts, the
# digest-bound approve, the request, every acknowledgement (Job Pods leave,
# Ray workers write checkpoint-state) and that no Kueue or Ray object gained
# a KubeNeuron field manager. CPU-only toys: not evidence that any framework
# integrates with KubeNeuron, and no hardware claim. Pulls Kueue, KubeRay and
# the Ray image, so it is not offline.
test-workload-safe-kind:
	KUBECTL_BIN="$(KUBECTL)" ./hack/kind-workload-safe.sh

# Offline half of the above: bash -n/shellcheck, manifest rendering and
# shape, lock pins, README disclaimers, the trainer and sidecar run locally
# through an advisory and a request, and every preview/annotation/audit
# assertion shown to fail on deliberate defects. No cluster, no network.
verify-workload-safe-examples:
	./hack/kind-workload-safe.sh --verify

.PHONY: test-replacement-kind
test-replacement-kind:
	./test/replacement/run.sh

.PHONY: test-replacement-restart-kind
test-replacement-restart-kind:
	RESTART_SCENARIO="$${RESTART_SCENARIO:-resolved}" ./test/replacement/run.sh

# The kind rehearsal's audit assertions against recorded incidents, and its
# diagnostics against a fake kubectl. No cluster.
.PHONY: test-replacement-assertions
test-replacement-assertions:
	bash test/replacement/test-assertions.sh
	bash test/replacement/test-diagnostics.sh

# The rehearsal simulators swap in for the cloud clients only under this
# overlay, so ./... never checks that they still keep the provider contract,
# or the cases the rehearsal sets them up for.
.PHONY: test-replacement-conformance
test-replacement-conformance:
	$(GO) test -count=1 -overlay=test/replacement/conformance.json -run TestKindSimulator ./internal/cloud/aws/ ./internal/cloud/azure/ ./internal/cloud/gcp/

kind-clean:
	$(KIND) delete cluster --name "$(KIND_CLUSTER_NAME)"
	@echo "left kubeconfig untouched at $(KIND_KUBECONFIG); remove it only if you created it"

docker:
	$(foreach t,$(IMAGE_TARGETS),docker build -f build/Dockerfile \
		--build-arg VERSION=$(VERSION) \
		--target $(call image_stage,$(t)) \
		-t $(IMAGE_REPO)/$(t):$(IMAGE_TAG) . &&) true

proto:
	protoc --go_out=. --go_opt=paths=source_relative \
	       --go-grpc_out=. --go-grpc_opt=paths=source_relative \
	       api/proto/agent/v1/agent.proto

web:
	@echo "panel v1 is a zero-dependency static file (web/dist/index.html); no build step required"

docs:
	@command -v mkdocs >/dev/null || $(MKDOCS_MISSING)
	mkdocs build --strict

docs-serve:
	mkdocs serve

clean:
	rm -rf $(BIN_DIR)

# Collector v1 is maintained in-tree; no network-installed tooling.
.PHONY: licenses verify-licenses
licenses:
	GO=$(GO) python3 -I hack/third-party-licenses.py

verify-licenses:
	python3 -I hack/test_third_party_licenses.py
	GO=$(GO) python3 -I hack/third-party-licenses.py --check

.PHONY: verify-sqlite-libc
verify-sqlite-libc:
	GO=$(GO) bash hack/verify-sqlite-libc.sh

.PHONY: test-install-manifest-namespaces
test-install-manifest-namespaces:
	bash hack/test-install-manifest-namespaces.sh

.PHONY: test-install-latest
test-install-latest:
	bash hack/test-install-latest.sh

.PHONY: test-install-gpu-nodes
test-install-gpu-nodes:
	bash hack/test-install-gpu-nodes.sh

.PHONY: test-install-node-level
test-install-node-level:
	bash hack/test-install-node-level.sh

.PHONY: test-install-upgrade
test-install-upgrade:
	bash hack/test-install-upgrade.sh

.PHONY: test-install-pack-revision
test-install-pack-revision:
	bash hack/test-install-pack-revision.sh

.PHONY: test-install-pending
test-install-pending:
	bash hack/test-install-pending.sh

.PHONY: test-install-reads
test-install-reads:
	bash hack/test-install-reads.sh

.PHONY: test-install-retained-store
test-install-retained-store:
	bash hack/test-install-retained-store.sh

.PHONY: test-install-uninstall-stops
test-install-uninstall-stops:
	bash hack/test-install-uninstall-stops.sh
	bash hack/test-install-uninstall-cleanup.sh
	bash hack/test-install-uninstall-selectors.sh

.PHONY: test-install-incident-check-token
test-install-incident-check-token:
	bash hack/test-install-incident-check-token.sh

.PHONY: test-install-stamp
test-install-stamp:
	bash hack/test-install-stamp.sh

.PHONY: test-verify-dco
test-verify-dco:
	bash hack/test-verify-dco.sh

.PHONY: test-verify-pins
test-verify-pins:
	bash hack/test-verify-pins.sh

.PHONY: test-cloud-pack-render
test-cloud-pack-render:
	bash hack/test-cloud-pack-render.sh

.PHONY: test-install-flags
test-install-flags:
	bash hack/test-install-flags.sh

.PHONY: check-image-freshness
check-image-freshness:
	python3 -I hack/check-image-freshness.py
