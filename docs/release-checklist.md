# Release checklist

Work through this list, in order, before pushing a release tag, including `v1.0.0-rc.3`.
Release tags (`refs/tags/v*`) and adapter contract module tags
(`refs/tags/pkg/accelerator/v*`, `refs/tags/pkg/cloud/v*`) can be created,
moved, or deleted only by repository admins (repository ruleset "release
tags: admins only").

## 1. Gates

- [ ] `make gates` passes on the release commit.
- [ ] For rc.1, review the live CPU replacement results for EKS, GKE and AKS against the capability matrix. Record the synthetic accelerator capacity and the verification depth. Document any approved exception for a missing cloud run. Mark real GPU, TPU and Trainium validation separately.
- [ ] For stable v1.0.0, require live runs on accelerator hardware and link their results in the capability matrix.
- [ ] Keep each README validation result marked `Pending` until run evidence supports replacing it.
- [ ] Replace any editorial HTML reminder in the README with verified results or remove it.
- [ ] Run govulncheck with the release toolchain on the final dependency graph. Review the pinned XZ decoder for advisories and for a maintained replacement with a hard dictionary limit.
- [ ] Run `make verify-licenses` on the release commit.
- [ ] Before tagging, dispatch the **Rehearse release image verification** workflow on the release branch and wait for a successful run. Confirm the run SHA matches the release commit.
- [ ] CI is green on `main` at the release commit.

## 2. Adapter contract modules

`pkg/accelerator` and `pkg/cloud` are separate Go modules (the adapter
contract). Both are tagged at `v0.1.0`, and the root `go.mod` requires that
version without `replace` directives, so the one-time steps below are done
and kept for reference; on each release, follow the paragraph after them.
Before the tags, the root `go.mod` required them at a
placeholder version (`v0.0.0-00010101000000-000000000000`) through local
`replace` directives. Consumers of the root module ignore its replacements
and cannot resolve the placeholder. Versioned `go install` rejects the
root module's local replacements outright.

Before the first release that contains these modules (admin steps only;
prepare and review the code first, then tag the merged commit):

- [ ] Run `make verify-adapter-modules` and test each module standalone:

      ```sh
      (cd pkg/accelerator && GOWORK=off go test ./...)
      (cd pkg/cloud && GOWORK=off go test ./...)
      cmp pkg/accelerator/LICENSE LICENSE
      cmp pkg/cloud/LICENSE LICENSE
      ```

      Each module must contain the full Apache-2.0 text in a file named
      exactly `LICENSE` inside its module directory for pkg.go.dev. The dependency check covers tests as well as production
      code, rejects root/sibling modules, and uses Go's stdlib classification.
      It checks the current GOOS/GOARCH and build tags; run it for any new
      platform-specific adapter contract code too.

- [ ] On a clean, synced `main`, record the reviewed commit and create tags:

      ```sh
      git checkout main
      git pull --ff-only origin main
      test -z "$(git status --porcelain)"
      module_commit=$(git rev-parse HEAD)
      git tag -a pkg/accelerator/v0.1.0 "$module_commit" -m "Accelerator contract v0.1.0"
      git tag -a pkg/cloud/v0.1.0 "$module_commit" -m "Cloud contract v0.1.0"
      git push origin pkg/accelerator/v0.1.0 pkg/cloud/v0.1.0
      ```

      Do not move an existing published tag. These tags precede the root
      release: the root version update below is a separate commit.

- [ ] Verify public resolution outside the checkout (so local replacements
      cannot mask a broken publication):

      ```sh
      verify_dir=$(mktemp -d)
      (
        cd "$verify_dir"
        GOWORK=off GOPROXY=https://proxy.golang.org go list -m github.com/kubeneuron/kubeneuron/pkg/accelerator@v0.1.0
        GOWORK=off GOPROXY=https://proxy.golang.org go list -m github.com/kubeneuron/kubeneuron/pkg/cloud@v0.1.0
      )
      rmdir "$verify_dir"
      ```

      Both commands must print the module path and `v0.1.0`. If the proxy
      has not indexed the tags yet, retry before proceeding. Visit
      [accelerator v0.1.0](https://pkg.go.dev/github.com/kubeneuron/kubeneuron/pkg/accelerator@v0.1.0)
      and [cloud v0.1.0](https://pkg.go.dev/github.com/kubeneuron/kubeneuron/pkg/cloud@v0.1.0),
      request indexing if needed, and confirm the version, Apache-2.0 license,
      and rendered package documentation.

- [ ] In the root checkout, switch to real versions, **drop both replaces**,
      and commit the resulting `go.mod` and `go.sum`:

      ```sh
      go mod edit \
        -require=github.com/kubeneuron/kubeneuron/pkg/accelerator@v0.1.0 \
        -require=github.com/kubeneuron/kubeneuron/pkg/cloud@v0.1.0 \
        -dropreplace=github.com/kubeneuron/kubeneuron/pkg/accelerator \
        -dropreplace=github.com/kubeneuron/kubeneuron/pkg/cloud
      GOWORK=off go mod tidy
      make gates
      ```

      Recommendation: drop replacements. Versioned `go install` rejects
      modules containing these replacements, even when requires have real
      versions. This also makes release builds consume the published contract.
      For local contract development, use an untracked workspace instead:
      `go work init . ./pkg/accelerator ./pkg/cloud` (or `go work use` if a
      workspace already exists). Do not commit `go.work`/`go.work.sum`;
      use `GOWORK=off` for release verification.

- [ ] After committing the root version update, verify an isolated install
      from its public commit before tagging the root release:

      ```sh
      release_commit=$(git rev-parse HEAD)
      install_dir=$(mktemp -d)
      (
        cd "$install_dir"
        GOWORK=off GOPROXY=https://proxy.golang.org GOBIN="$install_dir/bin" \
          go install github.com/kubeneuron/kubeneuron/cmd/kubeneuronctl@"$release_commit"
      )
      ```

      This requires the reviewed commit to be public. Remove the temporary
      install directory after checking the binary. Do not publish the root
      release until resolution, install, and all release gates pass.

On later releases, tag a new `pkg/accelerator/vX.Y.Z` or `pkg/cloud/vX.Y.Z`
only when that module changed, and require it in the root `go.mod` before
tagging the release.

- [ ] Fetch the published module tags with `git fetch origin 'refs/tags/pkg/*:refs/tags/pkg/*'`
      and run `make verify-module-tags` in the release checkout. The check lists
      each Go source or module file that differs from the tag required by the
      root `go.mod`. Changes confined to `*_test.go` are reported and the check
      passes. A production source or `go.mod` difference, a missing tag, or a
      replacement for a required nested module blocks release preflight.

## 3. Tag and verify

- [ ] For rc.3, verify that Chart.yaml has `version: 1.0.0-rc.3` and `appVersion: v1.0.0-rc.3`, and that the default image tag in values.yaml is `v1.0.0-rc.3`.
- [ ] Check the baselines of the release workflow's `upgrade-rehearsal` job before tagging. The first names the previous published release: `v1.0.0-rc.2` for the release after rc.2. The second is `v1.0.0-rc.1`, the oldest release the [upgrade guide](upgrade.md) covers; keep it while the guide does. Run `make test-upgrade-rollback-kind BASELINE=<baseline>` locally for each first. Confirm the job passes for both baselines and both stores and does not report `upgrade rehearsal: skipped, no base release`.
- [ ] Dispatch the **Release preflight** workflow on the release commit with the version you will tag, for example `v1.0.0-rc.3`, and wait for a successful run. It runs the release's gates, source metadata check, upgrade rehearsal, image builds, install manifest and CLI archives, and verifies the latest published release with the cosign version that the release workflow uses. It publishes nothing. Confirm the commit in the run summary is the one you tag.
- [ ] Confirm approval before pushing the tag. **Pushing the tag starts public distribution**: the workflow can publish four tagged GHCR images before it creates the GitHub Release draft. For rc.3 the image tag is exactly `v1.0.0-rc.3`.
- [ ] Wait for `release-verify` to succeed for the draft ID created by this run. Review the install manifest, installer, CLI archives, image digests, SBOMs and signed checksums.
- [ ] Compare `/licenses/THIRD_PARTY_LICENSES` and `/licenses/NOTICE` from each signed image digest with `THIRD_PARTY_LICENSES` and `NOTICE` in the tagged tree. Require a byte-for-byte match.
- [ ] For rc.3, confirm that exact release ID has the expected tag, `draft=true` and `prerelease=true`. After maintainer review, publish the verified draft by ID with `draft=false`, `prerelease=true` and `make_latest="false"`. Verify the published release retains prerelease status and the Latest release pointer has not moved. For stable tags the workflow publishes automatically after verification.
- [ ] Run `bash hack/verify-release.sh v1.0.0-rc.3 kubeneuron/kubeneuron` against the published candidate.
- [ ] For the first stable (GA) release, return the install command in `docs/quickstart.md` and `docs/install.md` to `latest`, and review every "Not repeated on v1.0.0-rc.1" sentence in README and docs against the runs on the release being tagged.

## Pinned inputs and tool versions

Every external build and test input is immutable: GitHub Actions by full commit
SHA (the version in a trailing comment), container images by multi-arch
digest (`name:tag@sha256:...`). `make lint` and CI run `hack/verify-pins.sh`,
which fails on an unpinned `uses:` or an image tag without a digest in
`.github/workflows/`, the composite actions in `.github/actions/`,
`build/Dockerfile` and `hack/*.sh`. It checks BusyBox
in every tracked file: only the Docker Hub image, as
`busybox:<version>@sha256:<digest>`, and one such image in what a user applies
(`README.md`, `config/`, `configs/`, `deploy/`, `docs/`, `examples/`).
In every tracked file under `deploy/` it also fails on an image named by
tag without a digest. This is a pattern check on the forms this tree
uses, not a YAML parser. It reads an image reference on one line
(`image:`, `--image=`, `FROM`, `docker run`, `docker pull`); where such
a reference has an `@`, a full `sha256:` digest or a shell variable
(`$name`, `${name}`) must follow it, for this repository's own images
too. In the YAML files under `deploy/` it also reads a `repository:`
key with the `tag:` or `version:` key of the same mapping, in either
order, in block form or in the flow form on one line
(`{repository: …, tag: …}`). The tag must carry the digest
(`tag: <tag>@sha256:…`), unless a `digest:` key in the same mapping
holds a full `sha256:` digest. With no `repository:` key in the
mapping, an `image:` key that names an image with no tag is read the
same way. A `registry:` key in the mapping is read as the first part
of the name. An empty tag (`tag: ""`) is judged as a tag without a
digest. A name with no `tag:` or `version:` key in its mapping, or
with one that has no value, fails as an image with no tag, unless a
`digest:` key holds a full digest. Skipped: comment lines, and an
image this repository builds, told by the reference itself and not by
the rest of the line: `ghcr.io/kubeneuron/…`, or a local name
(`kubeneuron-…`, `dcgm-fixture`) with no registry or path in front of
it. In a `repository:` key only `ghcr.io/kubeneuron/…` is taken as
such an image, and a value that holds `://` or starts with `@` or
`alias:` is skipped as a chart source. The images under
`nvcr.io/nvidia/` are skipped in a `repository:` key and where an
`image:` key names them with no tag, not on one line. The dependency
profile's lock file is not read in these YAML forms; a unit test
compares its digests with the profile's manifests. Among the forms it
does not catch: an image named with no tag outside those YAML files
(BusyBox apart), and a reference in JSON (`"image":`). It can also
fail where no image is named by tag alone: a `repository:` key that
does not name an image, such as a chart source written with no
scheme, is judged as one, with or without a `tag:` or `version:` key
beside it, and a YAML alias in `tag:` (`tag: *name`) is judged as the
tag itself. The workflow
`.github/workflows/image-freshness.yaml` runs `make check-image-freshness`
every Monday and when started by hand; it reports a newer tag or a failed
lookup in its log and job summary, changes nothing, and does not fail on
them.

To update a pin:

- Action: resolve the tag to its commit
  (`gh api repos/OWNER/REPO/git/ref/tags/vX.Y.Z`, then the tag object's commit
  if it is an annotated tag), read the release notes, and replace the SHA and
  the version comment together.
- Image: `docker buildx imagetools inspect NAME:TAG` and copy the index
  `Digest:`; keep the tag in front of the digest so the version stays readable.
- BusyBox: change every copy in the tree, `hack/` included, in one commit
  (`git grep -n 'busybox[:@]'`), to an index that lists `linux/amd64` and
  `linux/arm64`.
- curl and PostgreSQL: change every copy in the tree in one commit as well
  (`git grep -nE '(curlimages/curl|postgres):[0-9]'`; a line in a released
  section of `CHANGELOG.md` stays as it is).
  `go test ./internal/depprofile` fails when two copies of BusyBox, curl or
  PostgreSQL that carry a digest differ in tag or digest.
- Distroless base image: after changing its digest, run
  `python3 -I hack/base-image-packages.py` and commit
  `build/licenses/base-image-packages.txt` (the packages, licences and Debian
  sources each image ships as `/licenses/BASE-IMAGE-PACKAGES`). `make lint`
  fails while the record names other digests; `make verify-image` fails while
  its content is stale.
- Base-image sources, at every release: download the Debian source packages
  (`.dsc` and the archives it lists, from the snapshot.debian.org links in
  `build/licenses/base-image-packages.txt`) of the GPL and LGPL packages in the
  image (base-files, netbase, ca-certificates, glibc) and keep them in the
  release's private archive for three years. They back the source offer in
  `/licenses/BASE-IMAGE-PACKAGES`; do not attach them to the GitHub release.

Linters are pinned so a local `make lint` and CI agree: golangci-lint
v2.14.0 (CI `golangci-lint-action` `version:`), shellcheck v0.11.0 (CI installs
that release by checksum; actionlint uses it too).

For v1.0.0-rc.2 and later, confirm the draft includes `checksums-<tag>.txt.sigstore.json`
and verify it with Cosign 3.1.4 or later. Before publication, confirm the
`release-verify` job passed for the draft ID and verified the GitHub OIDC
signatures on both its checksums and image digests. For rc.1 use the
original signature and certificate as described in [Installation](install.md).
Release verification (`hack/verify-release.sh`) requires cosign: it verifies
the checksum file's signature and every image digest in `images.txt` against
the release workflow identity
`https://github.com/kubeneuron/kubeneuron/.github/workflows/release.yaml@refs/tags/<tag>`.
Images are built with `--provenance=false` (buildx attestation manifests break
`kind load docker-image`); the cosign signatures and per-image SBOMs are the
supply-chain evidence, and the release makes no provenance claim.

## Native component source retention

The one native component KubeNeuron builds into the agent image is toybox
`nsenter` (0BSD), built from a checksum-pinned source and statically linked
against musl (MIT); its licence texts and source locations ship in
`/licenses/native/`. Neither licence asks for corresponding source, so
releases carry no native source archive. The distroless base image's Debian
packages keep their own licences.

Agent images from v0.2.0 to v0.8.0 contained BusyBox (GPL-2.0) statically
linked against uClibc-ng (LGPL-2.1), taken from the Docker Official Image. Those
releases and images have been withdrawn. A private archive holds the
corresponding sources for each of those images. Keep it for at least three
years after the withdrawal date, which is recorded in the private release
records, and provide the sources on request.
