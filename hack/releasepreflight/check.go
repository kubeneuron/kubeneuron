// SPDX-License-Identifier: Apache-2.0

// Package releasepreflight checks that the pre-tag release workflow runs the
// release workflow's checks and builds, with the tag's version replaced by
// the version input, and that nothing in it can publish.
package releasepreflight

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Shared jobs are copied from release.yaml; their only difference is the
// version they read and steps whose id starts with "preflight-".
var shared = []string{"gates", "source-metadata", "manifest", "ctl", "upgrade-rehearsal"}

// The release's jobs that publish, sign or write a release. None of them has
// a counterpart in the preflight.
var publishing = []string{"release", "release-verify", "release-publish"}

// Jobs only the preflight has. Each runs, with the command given here, a
// check that the release job runs as one of its steps before it signs.
var preflightChecks = map[string]string{
	"check-release-inputs": "bash hack/check-release-inputs.sh collected",
}

// Jobs only the preflight has that run, with the command given here, the
// check the release's job of that name runs on the signed draft, on a
// release that is already published.
var preflightVerifies = map[string]struct{ command, releaseJob string }{
	"verify-published-release": {"bash hack/verify-release.sh", "release-verify"},
}

// Jobs only the preflight has that run, with the command given here, a test
// of the tree that the release does not run again: it gates the commit
// before the tag, as the CI gates do.
var preflightTests = map[string]string{
	"agent-skew":                "make test-agent-skew",
	"upgrade-rehearsal-install": "bash hack/kind-upgrade-install.sh",
}

// signing is the release job's command that signs the checksums.
const signing = "cosign sign-blob"

// cosignInstaller is the action that installs the cosign the release signs
// and verifies with.
const cosignInstaller = "sigstore/cosign-installer"

// Text no line of the preflight may contain: each one logs in, signs or
// writes with cosign, creates or edits a release, or reads a stored secret.
var forbidden = []string{"docker/login-action", "cosign sign", "cosign attest", "cosign attach", "cosign upload", "cosign copy", "cosign clean", "cosign login", "cosign initialize", "key-pair", "gh release create", "gh release edit", "gh release upload", "gh release delete", "gh api", "action-gh-release", "secrets.", "id-token", ": write"}

var versionInput = strings.NewReplacer(
	"${GITHUB_REF_NAME}", "${RELEASE_VERSION}",
	"${{ github.ref_name }}", "${{ inputs.version }}",
)

// Check returns every way the preflight departs from the release workflow.
func Check(release, preflight []byte) []string {
	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	var rel, pre map[string]any
	if err := yaml.Unmarshal(release, &rel); err != nil {
		return []string{"release.yaml: " + err.Error()}
	}
	if err := yaml.Unmarshal(preflight, &pre); err != nil {
		return []string{"release-preflight.yaml: " + err.Error()}
	}
	for i, line := range strings.Split(string(preflight), "\n") {
		for _, f := range forbidden {
			if strings.Contains(line, f) {
				fail("release-preflight.yaml:%d contains %q", i+1, f)
			}
		}
	}
	if on, _ := pre["on"].(map[string]any); len(on) != 1 || on["workflow_dispatch"] == nil {
		fail("release-preflight.yaml must run on workflow_dispatch only")
	}
	if p, ok := pre["permissions"].(map[string]any); !ok || len(p) != 0 {
		fail("release-preflight.yaml must default to no permissions")
	}
	wantEnv := map[string]any{"RELEASE_VERSION": "${{ inputs.version }}"}
	maps.Copy(wantEnv, mapOf(rel["env"]))
	if !reflect.DeepEqual(mapOf(pre["env"]), wantEnv) {
		fail("release-preflight.yaml env must be release.yaml env plus RELEASE_VERSION")
	}

	relJobs, preJobs := mapOf(rel["jobs"]), mapOf(pre["jobs"])
	known := append(append([]string{"images"}, shared...), publishing...)
	for _, name := range slices.Sorted(maps.Keys(relJobs)) {
		if !slices.Contains(known, name) {
			fail("release.yaml job %s has no preflight counterpart; add it to the preflight or list it as publishing", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(preJobs)) {
		if command, ok := preflightChecks[name]; ok {
			if !strings.Contains(runText(mapOf(preJobs[name])), command) {
				fail("release-preflight.yaml job %s does not run %s", name, command)
			}
			run := runText(mapOf(relJobs["release"]))
			at, signs := strings.Index(run, command), strings.Index(run, signing)
			if at < 0 {
				fail("release.yaml job release no longer runs %s; drop the preflight job %s or check the release the same way", command, name)
			} else if signs >= 0 && signs < at {
				fail("release.yaml job release runs %s after %s; check the inputs before signing", command, signing)
			}
		} else if v, ok := preflightVerifies[name]; ok {
			if !strings.Contains(runText(mapOf(preJobs[name])), v.command) {
				fail("release-preflight.yaml job %s does not run %s", name, v.command)
			}
			if !strings.Contains(runText(mapOf(relJobs[v.releaseJob])), v.command) {
				fail("release.yaml job %s no longer runs %s; drop the preflight job %s or verify the release the same way", v.releaseJob, v.command, name)
			}
			if len(stepsUsing(mapOf(preJobs[name]), cosignInstaller)) == 0 {
				fail("release-preflight.yaml job %s does not install cosign with %s", name, cosignInstaller)
			}
		} else if command, ok := preflightTests[name]; ok {
			if !strings.Contains(runText(mapOf(preJobs[name])), command) {
				fail("release-preflight.yaml job %s does not run %s", name, command)
			}
		} else if !slices.Contains(shared, name) && name != "images" {
			fail("release-preflight.yaml job %s is not a release job", name)
		}
		for scope, access := range mapOf(mapOf(preJobs[name])["permissions"]) {
			if access != "read" {
				fail("release-preflight.yaml job %s asks for %s: %v", name, scope, access)
			}
		}
	}
	problems = append(problems, samePins(relJobs, preJobs)...)
	for _, name := range slices.Concat(slices.Sorted(maps.Keys(preflightChecks)), slices.Sorted(maps.Keys(preflightVerifies)), slices.Sorted(maps.Keys(preflightTests))) {
		if preJobs[name] == nil {
			fail("release-preflight.yaml has no job %s", name)
		}
	}
	for _, name := range append([]string{"images"}, shared...) {
		if relJobs[name] == nil {
			fail("release.yaml has no job %s; the preflight must follow the release", name)
		}
		if preJobs[name] == nil {
			fail("release-preflight.yaml has no job %s", name)
		}
	}
	for _, name := range shared {
		if relJobs[name] == nil || preJobs[name] == nil {
			continue
		}
		want := normalize(relJobs[name])
		got := withoutPreflightSteps(preJobs[name])
		if !reflect.DeepEqual(got, want) {
			w, _ := yaml.Marshal(want)
			g, _ := yaml.Marshal(got)
			fail("job %s differs from release.yaml\nwant:\n%s\ngot:\n%s", name, w, g)
		}
	}
	if relJobs["images"] != nil && preJobs["images"] != nil {
		ri, pi := mapOf(relJobs["images"]), mapOf(preJobs["images"])
		for _, key := range []string{"if", "needs", "outputs"} {
			if !reflect.DeepEqual(pi[key], ri[key]) {
				fail("job images: %s differs from release.yaml", key)
			}
		}
		if !reflect.DeepEqual(pi["permissions"], map[string]any{"contents": "read"}) {
			fail("job images must ask only for contents: read")
		}
		run := runText(pi)
		if !strings.Contains(run, `image="localhost:5000/kubeneuron/${name}"`) || strings.Contains(run, `image="${IMAGE_REPO}`) {
			fail("job images must push only to the registry on the runner")
		}
	}
	return problems
}

// samePins reports an action the preflight pins to another commit than the
// release does, and a cosign-installer step whose inputs differ from the
// release's: the cosign the preflight verifies with must be the one the
// release signs with.
func samePins(relJobs, preJobs map[string]any) []string {
	var problems []string
	refs := map[string]string{}
	var installer any
	for _, name := range slices.Sorted(maps.Keys(relJobs)) {
		for _, step := range steps(mapOf(relJobs[name])) {
			action, ref, ok := strings.Cut(stringOf(step["uses"]), "@")
			if !ok {
				continue
			}
			if old, seen := refs[action]; seen && old != ref {
				problems = append(problems, fmt.Sprintf("release.yaml pins %s to both %s and %s", action, old, ref))
			}
			refs[action] = ref
			if action == cosignInstaller {
				if installer != nil && !reflect.DeepEqual(installer, step["with"]) {
					problems = append(problems, fmt.Sprintf("release.yaml job %s installs cosign with other inputs than an earlier job", name))
				}
				installer = step["with"]
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(preJobs)) {
		for _, step := range steps(mapOf(preJobs[name])) {
			action, ref, ok := strings.Cut(stringOf(step["uses"]), "@")
			if !ok {
				continue
			}
			if want, known := refs[action]; known && ref != want {
				problems = append(problems, fmt.Sprintf("release-preflight.yaml job %s pins %s to %s, release.yaml to %s", name, action, ref, want))
			}
			if action == cosignInstaller && !reflect.DeepEqual(step["with"], installer) {
				problems = append(problems, fmt.Sprintf("release-preflight.yaml job %s installs cosign with %v, release.yaml with %v", name, step["with"], installer))
			}
		}
	}
	return problems
}

func stepsUsing(job map[string]any, action string) []map[string]any {
	var out []map[string]any
	for _, step := range steps(job) {
		if a, _, _ := strings.Cut(stringOf(step["uses"]), "@"); a == action {
			out = append(out, step)
		}
	}
	return out
}

func steps(job map[string]any) []map[string]any {
	list, _ := job["steps"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, s := range list {
		out = append(out, mapOf(s))
	}
	return out
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

func normalize(v any) any {
	switch t := v.(type) {
	case string:
		return versionInput.Replace(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = normalize(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = normalize(e)
		}
		return out
	}
	return v
}

func withoutPreflightSteps(job any) any {
	out := maps.Clone(mapOf(job))
	steps, ok := out["steps"].([]any)
	if out == nil || !ok {
		return out
	}
	kept := []any{}
	for _, s := range steps {
		if id, _ := mapOf(s)["id"].(string); strings.HasPrefix(id, "preflight-") {
			continue
		}
		kept = append(kept, s)
	}
	out["steps"] = kept
	return out
}

func runText(job map[string]any) string {
	var b strings.Builder
	steps, _ := job["steps"].([]any)
	for _, s := range steps {
		if run, ok := mapOf(s)["run"].(string); ok {
			b.WriteString(run)
		}
	}
	return b.String()
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
