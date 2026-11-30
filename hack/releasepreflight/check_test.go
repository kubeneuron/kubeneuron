// SPDX-License-Identifier: Apache-2.0

package releasepreflight

import (
	"os"
	"strings"
	"testing"
)

func workflows(t *testing.T) (string, string) {
	t.Helper()
	release, err := os.ReadFile("../../.github/workflows/release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	preflight, err := os.ReadFile("../../.github/workflows/release-preflight.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(release), string(preflight)
}

func TestPreflightFollowsTheRelease(t *testing.T) {
	release, preflight := workflows(t)
	for _, p := range Check([]byte(release), []byte(preflight)) {
		t.Error(p)
	}
}

func TestCheckReportsDrift(t *testing.T) {
	release, preflight := workflows(t)
	cases := []struct {
		name, release, preflight, want string
	}{
		{"renamed release job", strings.Replace(release, "\n  ctl:\n", "\n  cli:\n", 1), preflight, "release.yaml has no job ctl"},
		{"new release job", release + "  notarize:\n    runs-on: ubuntu-latest\n    steps: []\n", preflight, "job notarize has no preflight counterpart"},
		{"changed release step", strings.Replace(release, "go build -trimpath", "go build -trimpath -a", 1), preflight, "job ctl differs"},
		{"changed baseline", strings.Replace(release, "baseline: [v1.0.0-rc.2, v1.0.0-rc.1]", "baseline: [v1.0.0-rc.3, v1.0.0-rc.1]", 1), preflight, "job upgrade-rehearsal differs"},
		{"new preflight job", release, preflight + "  lint-more:\n    runs-on: ubuntu-latest\n    steps: []\n", "job lint-more is not a release job"},
		{"release drops an input check", strings.Replace(release, "bash hack/check-release-inputs.sh collected", "true", 1), preflight, "job release no longer runs bash hack/check-release-inputs.sh collected"},
		{"input check moved after signing", strings.Replace(strings.Replace(release, "          bash hack/check-release-inputs.sh collected \"$version\"\n", "", 1), "          )\n          {\n", "          )\n          bash hack/check-release-inputs.sh collected \"$version\"\n          {\n", 1), preflight, "after cosign sign-blob; check the inputs before signing"},
		{"input check job removed", release, strings.Replace(preflight, "\n  check-release-inputs:\n", "\n  removed-check:\n", 1), "release-preflight.yaml has no job check-release-inputs"},
		{"preflight input check runs another command", release, strings.Replace(preflight, "bash hack/check-release-inputs.sh collected", "true", 1), "job check-release-inputs does not run"},
		{"skew test runs another command", release, strings.Replace(preflight, "make test-agent-skew", "true", 1), "job agent-skew does not run make test-agent-skew"},
		{"skew test job removed", release, strings.Replace(preflight, "\n  agent-skew:\n", "\n  removed-skew:\n", 1), "release-preflight.yaml has no job agent-skew"},
		{"tag push trigger", release, strings.Replace(preflight, "on:\n  workflow_dispatch:", "on:\n  push:\n    tags: [\"v*\"]\n  workflow_dispatch:", 1), "workflow_dispatch only"},
		{"write permission", release, strings.Replace(preflight, "    outputs:\n      digests:", "      packages: write\n    outputs:\n      digests:", 1), `contains ": write"`},
		{"registry login", release, strings.Replace(preflight, "      - uses: anchore/sbom-action", "      - uses: docker/login-action@0000000000000000000000000000000000000000\n      - uses: anchore/sbom-action", 1), `contains "docker/login-action"`},
		{"push to GHCR", release, strings.Replace(preflight, `image="localhost:5000/kubeneuron/${name}"`, `image="${IMAGE_REPO}/${name}"`, 1), "push only to the registry on the runner"},
		{"installer pinned to another commit", release, strings.Replace(preflight, "sigstore/cosign-installer@881c63bd87e38389154debd8331404ce7ca8a3ab", "sigstore/cosign-installer@756fe2d284c7292c4e9b62c8a28f1e5629c59532", 1), "pins sigstore/cosign-installer to 756fe2d2"},
		{"release moves the installer alone", strings.ReplaceAll(release, "sigstore/cosign-installer@881c63bd87e38389154debd8331404ce7ca8a3ab", "sigstore/cosign-installer@756fe2d284c7292c4e9b62c8a28f1e5629c59532"), preflight, "release.yaml to 756fe2d2"},
		{"preflight installs another cosign", release, strings.Replace(preflight, "cosign-release: 'v3.1.4'", "cosign-release: 'v3.1.5'", 1), "installs cosign with map[cosign-release:v3.1.5], release.yaml with map[cosign-release:v3.1.4]"},
		{"release installs two cosigns", strings.Replace(release, "cosign-release: 'v3.1.4'", "cosign-release: 'v3.1.5'", 1), preflight, "installs cosign with other inputs than an earlier job"},
		{"release moves to another cosign", strings.ReplaceAll(release, "cosign-release: 'v3.1.4'", "cosign-release: 'v3.1.5'"), preflight, "installs cosign with map[cosign-release:v3.1.4], release.yaml with map[cosign-release:v3.1.5]"},
		{"preflight signs", release, strings.Replace(preflight, "          cosign version\n", "          cosign version\n          cosign sign-blob --yes checksums.txt\n", 1), `contains "cosign sign"`},
		{"verify job asks for an OIDC token", release, strings.Replace(preflight, "    timeout-minutes: 15\n    permissions:\n      contents: read\n    steps:\n      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1\n      - uses: sigstore/cosign-installer", "    timeout-minutes: 15\n    permissions:\n      contents: read\n      id-token: write\n    steps:\n      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1\n      - uses: sigstore/cosign-installer", 1), `contains "id-token"`},
		{"verify job runs another check", release, strings.Replace(preflight, `bash hack/verify-release.sh "$tag"`, `true "$tag"`, 1), "job verify-published-release does not run bash hack/verify-release.sh"},
		{"verify job without cosign", release, strings.Replace(preflight, "      - uses: sigstore/cosign-installer@881c63bd87e38389154debd8331404ce7ca8a3ab # v4.1.4\n        with:\n          cosign-release: 'v3.1.4'\n", "", 1), "does not install cosign with sigstore/cosign-installer"},
		{"release stops verifying", strings.Replace(release, `bash hack/verify-release.sh "${GITHUB_REF_NAME}"`, `true "${GITHUB_REF_NAME}"`, 1), preflight, "job release-verify no longer runs bash hack/verify-release.sh"},
		{"verify job removed", release, strings.Replace(preflight, "\n  verify-published-release:\n", "\n  removed-verify:\n", 1), "release-preflight.yaml has no job verify-published-release"},
		{"tag version in a copied job", release, strings.Replace(preflight, `version="${RELEASE_VERSION}"`+"\n          mkdir -p dist\n          for platform", `version="${GITHUB_REF_NAME}"`+"\n          mkdir -p dist\n          for platform", 1), "job ctl differs"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.release == release && c.preflight == preflight {
				t.Fatal("the mutation did not apply")
			}
			problems := strings.Join(Check([]byte(c.release), []byte(c.preflight)), "\n")
			if !strings.Contains(problems, c.want) {
				t.Fatalf("want a problem containing %q, got:\n%s", c.want, problems)
			}
		})
	}
}
