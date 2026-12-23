// SPDX-License-Identifier: Apache-2.0

package depprofile

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The pin guard for deploy/kubernetes/dependencies: the lock, the manifests
// and values that install from it, and the README that describes it must
// name the same versions, URLs and checksums. A pin moved in one place only
// fails here, offline, before any cluster sees it.

const vmOperatorKustomizationPath = dependenciesDir + "/victoria-metrics-operator/kustomization.yaml"

// lockImage is one images.<name> entry of the lock.
type lockImage struct {
	Repository        string `yaml:"repository"`
	Tag               string `yaml:"tag"`
	Version           string `yaml:"version"`
	RuntimeTagPattern string `yaml:"runtimeTagPattern"`
	Digest            string `yaml:"digest"`
}

// ref is the tag (or, for the driver, the version) the entry pins.
func (i lockImage) ref() string {
	if i.Tag != "" {
		return i.Tag
	}
	return i.Version
}

// pinned is how a manifest names the entry: the tag and, when the lock
// records one, its digest.
func (i lockImage) pinned() string {
	if i.Digest == "" {
		return i.ref()
	}
	return i.ref() + "@" + i.Digest
}

type lockArtifact struct {
	Version string `yaml:"version"`
	Variant string `yaml:"variant"`
	URL     string `yaml:"url"`
	SHA256  string `yaml:"sha256"`
}

type fullLock struct {
	Artifacts map[string]lockArtifact `yaml:"artifacts"`
	Charts    map[string]struct {
		Version string `yaml:"version"`
	} `yaml:"charts"`
	Images map[string]lockImage `yaml:"images"`
}

func loadFullLock(t *testing.T) fullLock {
	t.Helper()
	var lock fullLock
	dec := yaml.NewDecoder(strings.NewReader(string(readFile(t, versionsLockPath))))
	dec.KnownFields(false)
	if err := dec.Decode(&lock); err != nil {
		t.Fatalf("%s: %v", versionsLockPath, err)
	}
	return lock
}

func (l fullLock) image(t *testing.T, name string) lockImage {
	t.Helper()
	img, ok := l.Images[name]
	if !ok || img.Repository == "" || img.ref() == "" {
		t.Fatalf("%s: images.%s is missing its repository or tag", versionsLockPath, name)
	}
	return img
}

func (l fullLock) artifact(t *testing.T, name string) lockArtifact {
	t.Helper()
	a, ok := l.Artifacts[name]
	if !ok || a.Version == "" || a.URL == "" || a.SHA256 == "" {
		t.Fatalf("%s: artifacts.%s is missing its version, url or sha256", versionsLockPath, name)
	}
	return a
}

// sameRepository compares image repositories the way a container runtime
// resolves them: a Docker Hub name with or without its docker.io/ prefix.
func sameRepository(a, b string) bool {
	return strings.TrimPrefix(a, "docker.io/") == strings.TrimPrefix(b, "docker.io/")
}

var (
	sha256HexRE    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	imageDigestRE  = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	backtickRE     = regexp.MustCompile("`([^`]+)`")
	markdownLinkRE = regexp.MustCompile(`\]\((https://[^)\s]+)\)`)
)

// The lock agrees with itself: a chart, its operator image and its archive
// carry one version; every URL names the version next to it; checksums and
// digests are well formed; images of one upstream release move together.
func TestLockIsSelfConsistent(t *testing.T) {
	lock := loadFullLock(t)

	for name, a := range lock.Artifacts {
		if !sha256HexRE.MatchString(a.SHA256) {
			t.Errorf("artifacts.%s.sha256 %q is not a lowercase hex SHA-256", name, a.SHA256)
		}
		if !strings.Contains(a.URL, a.Version) {
			t.Errorf("artifacts.%s.url %s does not name its version %s", name, a.URL, a.Version)
		}
	}
	for name, img := range lock.Images {
		if img.Digest != "" && !imageDigestRE.MatchString(img.Digest) {
			t.Errorf("images.%s.digest %q is not a sha256: digest", name, img.Digest)
		}
		if img.Tag != "" && img.Version != "" {
			t.Errorf("images.%s sets both tag and version", name)
		}
		// The NVIDIA images are tag only; every other image carries the
		// digest of its tag.
		if img.Digest == "" && !strings.HasPrefix(img.Repository, "nvcr.io/nvidia/") {
			t.Errorf("images.%s (%s) has no digest", name, img.Repository)
		}
	}

	chart := lock.artifact(t, "nvidiaGpuOperatorChart")
	equal(t, "charts.nvidiaGpuOperator.version", lock.Charts["nvidiaGpuOperator"].Version, chart.Version)
	equal(t, "images.nvidiaGpuOperator.tag", lock.image(t, "nvidiaGpuOperator").Tag, chart.Version)
	equal(t, "charts.nodeFeatureDiscovery.version (as the image tag)", "v"+lock.Charts["nodeFeatureDiscovery"].Version, lock.image(t, "nodeFeatureDiscovery").Tag)

	driver := lock.image(t, "nvidiaDriver")
	equal(t, "images.nvidiaDriver.runtimeTagPattern", driver.RuntimeTagPattern, driver.Version+"-<node-os-version>")

	vmOperator := lock.artifact(t, "victoriaMetricsOperatorManifest")
	equal(t, "images.victoriaMetricsOperator.tag", lock.image(t, "victoriaMetricsOperator").Tag, vmOperator.Version)
	equal(t, "images.kueue.tag", lock.image(t, "kueue").Tag, lock.artifact(t, "kueueManifest").Version)

	// One VictoriaMetrics release: VMSingle, vmagent, vmalert and the rule
	// tester the alert-rule tests run.
	vm := lock.image(t, "victoriaMetricsSingle").Tag
	for _, name := range []string{"victoriaMetricsAgent", "victoriaMetricsAlert", "victoriaMetricsAlertTool"} {
		equal(t, "images."+name+".tag (same release as victoriaMetricsSingle)", lock.image(t, name).Tag, vm)
	}
}

// Every image the GPU Operator values name is the lock entry for that
// operand, by repository and tag; a values image without a lock entry fails.
func TestValuesImagesMatchLock(t *testing.T) {
	lock := loadFullLock(t)
	var values map[string]any
	if err := yaml.Unmarshal(readFile(t, valuesPath), &values); err != nil {
		t.Fatal(err)
	}

	// values path -> lock image entry. The chart joins repository and image.
	want := map[string]string{
		"operator":                     "nvidiaGpuOperator",
		"validator":                    "nvidiaGpuOperator",
		"driver":                       "nvidiaDriver",
		"driver.manager":               "nvidiaDriverManager",
		"toolkit":                      "nvidiaContainerToolkit",
		"devicePlugin":                 "nvidiaDevicePluginAndGfd",
		"gfd":                          "nvidiaDevicePluginAndGfd",
		"dcgm":                         "nvidiaDcgm",
		"dcgmExporter":                 "nvidiaDcgmExporter",
		"migManager":                   "nvidiaMigManager",
		"node-feature-discovery.image": "nodeFeatureDiscovery",
	}
	found := valuesImages(values, "")
	var paths []string
	for p := range found {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		name, ok := want[p]
		if !ok {
			t.Errorf("%s: %s names image %s, which has no lock entry in this guard; pin it in %s and add it here", valuesPath, p, found[p], versionsLockPath)
			continue
		}
		img := lock.image(t, name)
		got := found[p]
		if !sameRepository(got.repository, img.Repository) || got.tag != img.pinned() {
			t.Errorf("%s: %s is %s:%s, lock images.%s is %s:%s", valuesPath, p, got.repository, got.tag, name, img.Repository, img.pinned())
		}
	}
	for p := range want {
		if _, ok := found[p]; !ok {
			t.Errorf("%s: no image at %s; the guard expects one", valuesPath, p)
		}
	}
}

type valuesImage struct{ repository, tag string }

func (v valuesImage) String() string { return v.repository + ":" + v.tag }

// valuesImages finds every image in GPU Operator values: the operand form
// {repository, image, version} and the subchart form image: {repository, tag}.
func valuesImages(m map[string]any, prefix string) map[string]valuesImage {
	out := map[string]valuesImage{}
	if repo, image := str(m["repository"]), str(m["image"]); repo != "" && image != "" {
		out[strings.TrimSuffix(prefix, ".")] = valuesImage{repo + "/" + image, fmt.Sprint(m["version"])}
	}
	if repo, tag := str(m["repository"]), m["tag"]; repo != "" && tag != nil && m["image"] == nil {
		out[strings.TrimSuffix(prefix, ".")] = valuesImage{repo, fmt.Sprint(tag)}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if child, ok := m[k].(map[string]any); ok {
			for p, img := range valuesImages(child, prefix+k+".") {
				out[p] = img
			}
		}
	}
	return out
}

// The four observability custom resources and the VictoriaMetrics operator
// kustomization pin what the lock pins.
func TestManifestPinsMatchLock(t *testing.T) {
	lock := loadFullLock(t)
	crs := map[string]string{
		"vmsingle.yaml":       "victoriaMetricsSingle",
		"vmagent.yaml":        "victoriaMetricsAgent",
		"vmalert.yaml":        "victoriaMetricsAlert",
		"vmalertmanager.yaml": "prometheusAlertmanager",
	}
	for file, name := range crs {
		path := observabilityDir + "/" + file
		docs := yamlDocs(t, readFile(t, path), path)
		if len(docs) != 1 {
			t.Fatalf("%s: %d documents, want 1", path, len(docs))
		}
		img := lock.image(t, name)
		repo, tag := str(dig(docs[0], "spec", "image", "repository")), str(dig(docs[0], "spec", "image", "tag"))
		if !sameRepository(repo, img.Repository) || tag != img.pinned() {
			t.Errorf("%s: image %s:%s, lock images.%s is %s:%s", path, repo, tag, name, img.Repository, img.pinned())
		}
		// The operator reads the Alertmanager version from image.tag to turn
		// on utf8-strict-mode and reads none from a tag with a digest, so the
		// CR sets the flag itself.
		if file == "vmalertmanager.yaml" {
			if got := str(dig(docs[0], "spec", "extraArgs", "enable-feature")); got != "utf8-strict-mode" {
				t.Errorf("%s: spec.extraArgs.enable-feature is %q, want utf8-strict-mode", path, got)
			}
		}
	}

	// Any other image the observability files name is outside this guard.
	for _, file := range []string{"rules.yaml", "namespace.yaml", "kustomization.yaml"} {
		path := observabilityDir + "/" + file
		if strings.Contains(string(readFile(t, path)), "image:") {
			t.Errorf("%s names an image; pin it in the lock and add it to this guard", path)
		}
	}

	manifest := lock.artifact(t, "victoriaMetricsOperatorManifest")
	docs := yamlDocs(t, readFile(t, vmOperatorKustomizationPath), vmOperatorKustomizationPath)
	resources, _ := dig(docs[0], "resources").([]any)
	if len(resources) != 1 || fmt.Sprint(resources[0]) != manifest.URL {
		t.Errorf("%s: resources %v, lock artifacts.victoriaMetricsOperatorManifest.url is %s", vmOperatorKustomizationPath, resources, manifest.URL)
	}
}

// readmeTableRows maps each "Locked versions" row to the lock pins its Pin
// cell must show, in order. A row this guard does not know fails, so a new
// row comes with its mapping.
func readmeTableRows(t *testing.T, lock fullLock) map[string][]string {
	t.Helper()
	tag := func(name string) string { return lock.image(t, name).ref() }
	// One Pin cell for two lock entries holds only while both name it.
	same := func(a, b string) string {
		if a != b {
			t.Errorf("lock pins %s and %s for one README row", a, b)
		}
		return a
	}
	return map[string][]string{
		"NVIDIA GPU Operator chart and operator/validator": {lock.artifact(t, "nvidiaGpuOperatorChart").Version},
		"Node Feature Discovery chart/image":               {lock.Charts["nodeFeatureDiscovery"].Version, tag("nodeFeatureDiscovery")},
		"NVIDIA driver":                                    {tag("nvidiaDriver")},
		"NVIDIA driver manager":                            {tag("nvidiaDriverManager")},
		"NVIDIA Container Toolkit":                         {tag("nvidiaContainerToolkit")},
		"NVIDIA Device Plugin / GPU Feature Discovery":     {tag("nvidiaDevicePluginAndGfd")},
		"NVIDIA dcgm-exporter":                             {tag("nvidiaDcgmExporter")},
		"NVIDIA MIG Manager":                               {tag("nvidiaMigManager")},
		"VictoriaMetrics Operator":                         {lock.artifact(t, "victoriaMetricsOperatorManifest").Version},
		"VictoriaMetrics, vmagent, and vmalert":            {tag("victoriaMetricsSingle")},
		"Alertmanager":                                     {tag("prometheusAlertmanager")},
		"NVIDIA DCGM":                                      {tag("nvidiaDcgm")},
		"OpenTelemetry Collector (k8s distribution)":       {tag("otelCollectorK8s")},
		"vmalert-tool":                                     {tag("victoriaMetricsAlertTool")},
		"Prometheus (`promtool`)":                          {tag("prometheusTool")},
		"Grafana":                                          {tag("grafana")},
		"Kueue manifest and image":                         {same(lock.artifact(t, "kueueManifest").Version, tag("kueue"))},
		"KubeRay operator chart":                           {lock.artifact(t, "kuberayOperatorChart").Version},
		"Ray (CPU image)":                                  {tag("rayCpu")},
	}
}

// The README's version table, its checksums, its install commands and its
// release links name the lock's pins.
func TestReadmePinsMatchLock(t *testing.T) {
	lock := loadFullLock(t)
	md := string(readFile(t, dependenciesDoc))
	want := readmeTableRows(t, lock)

	table := section(t, md, "## Locked versions")
	seen := map[string]bool{}
	for _, line := range strings.Split(table, "\n") {
		if !strings.HasPrefix(line, "| ") || strings.HasPrefix(line, "| Component ") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) < 2 {
			t.Errorf("%s: malformed table row %q", dependenciesDoc, line)
			continue
		}
		label := strings.TrimSpace(cells[0])
		var pins []string
		for _, m := range backtickRE.FindAllStringSubmatch(cells[1], -1) {
			pins = append(pins, m[1])
		}
		expected, ok := want[label]
		if !ok {
			t.Errorf("%s: table row %q is not mapped to a lock entry in this guard", dependenciesDoc, label)
			continue
		}
		seen[label] = true
		if strings.Join(pins, " / ") != strings.Join(expected, " / ") {
			t.Errorf("%s: %q shows %v, the lock pins %v", dependenciesDoc, label, pins, expected)
		}
	}
	for label := range want {
		if !seen[label] {
			t.Errorf("%s: the table has no %q row", dependenciesDoc, label)
		}
	}

	// Every SHA-256 the README prints is one of the lock's artifact
	// checksums, and the two install-time downloads print theirs.
	sums := map[string]bool{}
	for _, a := range lock.Artifacts {
		sums[a.SHA256] = true
	}
	for _, s := range regexp.MustCompile(`\b[a-f0-9]{64}\b`).FindAllString(md, -1) {
		if !sums[s] {
			t.Errorf("%s: SHA-256 %s is not an artifact checksum in the lock", dependenciesDoc, s)
		}
	}
	chart := lock.artifact(t, "nvidiaGpuOperatorChart")
	manifest := lock.artifact(t, "victoriaMetricsOperatorManifest")
	for _, s := range []string{
		chart.SHA256,
		manifest.SHA256,
		manifest.URL,
		"gpu-operator-" + chart.Version + ".tgz",
		"--version " + chart.Version,
		"enables driver `" + lock.image(t, "nvidiaDriver").Version + "`",
	} {
		if !strings.Contains(squash(md), s) {
			t.Errorf("%s does not mention the lock's %s", dependenciesDoc, s)
		}
	}

	// Release links that carry a version name the pinned one.
	links := map[string]string{
		"https://github.com/NVIDIA/gpu-operator/releases/tag/":             chart.Version,
		"https://github.com/VictoriaMetrics/operator/releases/tag/":        manifest.Version,
		"https://github.com/VictoriaMetrics/VictoriaMetrics/releases/tag/": lock.image(t, "victoriaMetricsSingle").Tag,
		"https://github.com/prometheus/alertmanager/releases/tag/":         lock.image(t, "prometheusAlertmanager").Tag,
	}
	for _, m := range markdownLinkRE.FindAllStringSubmatch(md, -1) {
		for prefix, version := range links {
			if strings.HasPrefix(m[1], prefix) && m[1] != prefix+version {
				t.Errorf("%s: link %s does not name the pinned %s", dependenciesDoc, m[1], version)
			}
		}
	}
}

func equal(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: %s is %q, want %q", versionsLockPath, what, got, want)
	}
}

// The kind GPU observability fixture runs the lock's images, by tag and
// digest.
func TestObservabilityFixtureMatchesLock(t *testing.T) {
	const dir = "test/integration/gpu-observability/"
	lock := loadFullLock(t)
	for file, name := range map[string]string{
		"vmsingle.yaml":          "victoriaMetricsSingle",
		"vmagent.yaml":           "victoriaMetricsAgent",
		"vmalert.yaml":           "victoriaMetricsAlert",
		"alertmanager.yaml.tmpl": "prometheusAlertmanager",
		"grafana.yaml":           "grafana",
	} {
		img := lock.image(t, name)
		if img.Digest == "" {
			t.Errorf("%s: images.%s has no digest", versionsLockPath, name)
			continue
		}
		want := img.Repository + ":" + img.Tag + "@" + img.Digest
		var images []string
		for _, doc := range yamlDocs(t, readFile(t, dir+file), dir+file) {
			containers, _ := dig(doc, "spec", "template", "spec", "containers").([]any)
			for _, c := range containers {
				if c, ok := c.(map[string]any); ok {
					images = append(images, str(c["image"]))
				}
			}
		}
		if len(images) != 1 || images[0] != want {
			t.Errorf("%s: containers run %q, want one running the lock's %s", dir+file, images, want)
		}
	}
}

// The images the scripts, the manifests and the examples share are named in
// one version: an update that misses a copy fails here.
func TestSharedImagesHaveOneVersion(t *testing.T) {
	found := sharedImageRefs(t, repoRoot(t))
	for _, name := range []string{"busybox", "curlimages/curl", "postgres"} {
		if len(found[name]) != 1 {
			t.Errorf("%s is named in %d versions, want 1: %v", name, len(found[name]), found[name])
		}
	}
}

var (
	sharedImageRE     = regexp.MustCompile(`\b(busybox|curlimages/curl|postgres):([0-9][A-Za-z0-9._-]*@sha256:[0-9a-f]{64})`)
	releasedSectionRE = regexp.MustCompile(`(?m)^## \[v?[0-9]`)
)

// sharedImageMaxBytes keeps built binaries out of the scan. Every text file
// in the tree is smaller.
const sharedImageMaxBytes = 4 << 20

// sharedImageRefs finds the shared images named with a digest anywhere under
// root: image name -> tag and digest -> files. It reads every folder except
// the ones listed here, so a new folder is covered without a change. A
// released section of CHANGELOG.md keeps the version it was released with.
func sharedImageRefs(t *testing.T, root string) map[string]map[string][]string {
	t.Helper()
	// Git's own data, dependencies, build output and local state.
	skipAnywhere := []string{".git", "node_modules", "vendor"}
	skipAtRoot := []string{".claude", ".idea", ".vscode", "bin", "dist", "site"}

	found := map[string]map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		file, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if slices.Contains(skipAnywhere, d.Name()) || slices.Contains(skipAtRoot, file) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > sharedImageMaxBytes {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if file == "CHANGELOG.md" {
			if at := releasedSectionRE.FindIndex(b); at != nil {
				b = b[:at[0]]
			}
		}
		for _, m := range sharedImageRE.FindAllStringSubmatch(string(b), -1) {
			if found[m[1]] == nil {
				found[m[1]] = map[string][]string{}
			}
			if at := found[m[1]][m[2]]; !slices.Contains(at, file) {
				found[m[1]][m[2]] = append(at, file)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// A copy counts wherever it is, in a folder nobody listed too. Dependencies,
// build output, local state, large files and released changelog sections do
// not count.
func TestSharedImageRefsCoverTheWholeTree(t *testing.T) {
	root := t.TempDir()
	ref := func(tag string) string { return "image: busybox:" + tag + "@sha256:" + strings.Repeat("a", 64) + "\n" }
	large := strings.Repeat("x", sharedImageMaxBytes) + "\n"
	for file, content := range map[string]string{
		"Makefile":                 ref("1.1"),
		"cmd/tool/main.go":         ref("1.2"),
		"web/dist/index.html":      ref("1.3"),
		"new-folder/bin/job.yaml":  ref("1.4"),
		"CHANGELOG.md":             "## [Unreleased]\n" + ref("1.5") + "## [v1.0.0] - 2026-01-01\n" + ref("9.1"),
		".git/config":              ref("9.2"),
		"web/node_modules/a/b.yml": ref("9.3"),
		"vendor/a/b.go":            ref("9.4"),
		"bin/tool":                 ref("9.5"),
		"dist/install.yaml":        ref("9.6"),
		"site/index.html":          ref("9.7"),
		".claude/copy/job.yaml":    ref("9.8"),
		".idea/job.xml":            ref("9.9"),
		".vscode/tasks.json":       ref("9.10"),
		"cmd/tool/tool":            large + ref("9.11"),
	} {
		path := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for version, files := range sharedImageRefs(t, root)["busybox"] {
		tag, _, _ := strings.Cut(version, "@")
		got = append(got, tag+" "+strings.Join(files, ","))
	}
	sort.Strings(got)
	want := []string{"1.1 Makefile", "1.2 cmd/tool/main.go", "1.3 web/dist/index.html", "1.4 new-folder/bin/job.yaml", "1.5 CHANGELOG.md"}
	if !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
}
