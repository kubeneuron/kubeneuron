// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// specFieldsFile lists every spec field path of every kind, each marked
// "read" (something in the operator, controller, agent or CLI reads it) or
// "exempt" with the reason nothing does. A new field fails this test until
// someone adds it there and says which it is.
const specFieldsFile = "testdata/spec-fields.txt"

var specRoots = map[string]reflect.Type{
	"KubeNeuron":                reflect.TypeOf(KubeNeuronSpec{}),
	"GPURemediationPolicy":      reflect.TypeOf(GPURemediationPolicySpec{}),
	"GPUPlaybook":               reflect.TypeOf(GPUPlaybookSpec{}),
	"GPUSignalMapping":          reflect.TypeOf(GPUSignalMappingSpec{}),
	"GPUMaintenanceWindow":      reflect.TypeOf(GPUMaintenanceWindowSpec{}),
	"GPUNodeConfig":             reflect.TypeOf(GPUNodeConfigSpec{}),
	"AcceleratorRuntimeProfile": reflect.TypeOf(AcceleratorRuntimeProfileSpec{}),
	"GPUAutonomyPlan":           reflect.TypeOf(GPUAutonomyPlanSpec{}),
}

// specFieldPaths walks a spec type by its JSON names. Types from other
// packages (label selectors, times, resource requirements) are leaves: their
// meaning is Kubernetes', not ours.
func specFieldPaths(prefix string, t reflect.Type, out map[string]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t.PkgPath() != reflect.TypeOf(KubeNeuronSpec{}).PkgPath() {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" && f.Anonymous {
			specFieldPaths(prefix, f.Type, out)
			continue
		}
		path := prefix + "." + name
		out[path] = true
		specFieldPaths(path, f.Type, out)
	}
}

func TestEverySpecFieldIsClassified(t *testing.T) {
	data, err := os.ReadFile(specFieldsFile)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for n, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cols := strings.Split(line, "\t")
		switch {
		case len(cols) == 2 && cols[1] == "read":
		case len(cols) == 3 && cols[1] == "exempt" && strings.TrimSpace(cols[2]) != "":
		default:
			t.Errorf("%s:%d: want <path> TAB read, or <path> TAB exempt TAB <reason>: %q", specFieldsFile, n+1, line)
			continue
		}
		if listed[cols[0]] {
			t.Errorf("%s:%d: %s is listed twice", specFieldsFile, n+1, cols[0])
		}
		listed[cols[0]] = true
	}
	paths := map[string]bool{}
	for kind, root := range specRoots {
		specFieldPaths(kind+".spec", root, paths)
	}
	var missing, stale []string
	for p := range paths {
		if !listed[p] {
			missing = append(missing, p)
		}
	}
	for p := range listed {
		if !paths[p] {
			stale = append(stale, p)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	for _, p := range missing {
		t.Errorf("%s is not in %s: find what reads it and add it as read, or as exempt with the reason nothing does (and say so in its description)", p, specFieldsFile)
	}
	for _, p := range stale {
		t.Errorf("%s is in %s but is no spec field", p, specFieldsFile)
	}
}
