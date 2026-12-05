// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"testing"

	sigyaml "sigs.k8s.io/yaml"
)

// TestKubeNeuronSampleMatchesCRDSchema checks the published sample resource
// against the generated CRD's openAPIV3Schema: every field it sets is in the
// schema, with the declared type, enum, pattern, length, bound and required
// siblings. It also decodes the sample strictly into the Go type. The
// x-kubernetes-validations (CEL) rules are not evaluated here.
func TestKubeNeuronSampleMatchesCRDSchema(t *testing.T) {
	sampleData, err := os.ReadFile("../../config/samples/kubeneuron_v1alpha1_kubeneuron.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var strict KubeNeuron
	if err := sigyaml.UnmarshalStrict(sampleData, &strict); err != nil {
		t.Fatalf("sample does not decode strictly into KubeNeuron: %v", err)
	}

	crdData, err := os.ReadFile("../../config/crd/bases/kubeneuron.io_kubeneurons.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Name   string `json:"name"`
				Schema struct {
					OpenAPIV3Schema map[string]any `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := sigyaml.Unmarshal(crdData, &crd); err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	for _, v := range crd.Spec.Versions {
		if v.Name == "v1alpha1" {
			schema = v.Schema.OpenAPIV3Schema
		}
	}
	if schema == nil {
		t.Fatal("CRD has no v1alpha1 schema")
	}

	var sample map[string]any
	if err := sigyaml.Unmarshal(sampleData, &sample); err != nil {
		t.Fatal(err)
	}
	// apiVersion, kind and metadata are checked by the API server itself.
	spec, ok := sample["spec"]
	if !ok {
		t.Fatal("sample has no spec")
	}
	props, _ := schema["properties"].(map[string]any)
	specSchema, _ := props["spec"].(map[string]any)
	if specSchema == nil {
		t.Fatal("CRD schema has no spec")
	}
	checked := 0
	for _, problem := range checkAgainstSchema("spec", spec, specSchema, &checked) {
		t.Error(problem)
	}
	if checked < 30 {
		t.Fatalf("checked only %d values; the walk is broken", checked)
	}
}

// TestSchemaWalkRejectsBadValues keeps the walk above honest: each mutation
// of a known-good value must be reported.
func TestSchemaWalkRejectsBadValues(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"required": []any{"name"},
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "maxLength": float64(3), "pattern": "^[a-z]+$"},
			"mode": map[string]any{"type": "string", "enum": []any{"A", "B"}},
			"n":    map[string]any{"type": "integer", "minimum": float64(1)},
			"q":    map[string]any{"x-kubernetes-int-or-string": true, "anyOf": []any{map[string]any{"type": "integer"}, map[string]any{"type": "string"}}},
			"m":    map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
		},
	}
	good := map[string]any{"name": "ab", "mode": "A", "n": float64(2), "q": "1Gi", "m": map[string]any{"k": "v"}}
	var n int
	if got := checkAgainstSchema("x", good, schema, &n); len(got) != 0 {
		t.Fatalf("good value reported: %v", got)
	}
	for name, mutate := range map[string]func(map[string]any){
		"unknown field":  func(v map[string]any) { v["extra"] = "x" },
		"missing":        func(v map[string]any) { delete(v, "name") },
		"too long":       func(v map[string]any) { v["name"] = "abcd" },
		"pattern":        func(v map[string]any) { v["name"] = "A1" },
		"enum":           func(v map[string]any) { v["mode"] = "C" },
		"minimum":        func(v map[string]any) { v["n"] = float64(0) },
		"not integer":    func(v map[string]any) { v["n"] = 1.5 },
		"wrong type":     func(v map[string]any) { v["n"] = "2" },
		"int-or-string":  func(v map[string]any) { v["q"] = true },
		"map value type": func(v map[string]any) { v["m"] = map[string]any{"k": float64(1)} },
	} {
		v := map[string]any{}
		for k, val := range good {
			v[k] = val
		}
		mutate(v)
		if got := checkAgainstSchema("x", v, schema, &n); len(got) == 0 {
			t.Errorf("%s: not reported", name)
		}
	}
}

func checkAgainstSchema(path string, value any, schema map[string]any, checked *int) []string {
	*checked++
	var problems []string
	report := func(format string, args ...any) {
		problems = append(problems, path+": "+fmt.Sprintf(format, args...))
	}
	if schema["x-kubernetes-int-or-string"] == true {
		switch v := value.(type) {
		case string:
		case float64:
			if v != float64(int64(v)) {
				report("%v is not an integer", v)
			}
		default:
			report("want an integer or a string, got %T", value)
		}
		return problems
	}
	switch schema["type"] {
	case "object":
		obj, ok := value.(map[string]any)
		if !ok {
			report("want an object, got %T", value)
			return problems
		}
		props, _ := schema["properties"].(map[string]any)
		additional, _ := schema["additionalProperties"].(map[string]any)
		preserve := schema["x-kubernetes-preserve-unknown-fields"] == true
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			child := path + "." + k
			if sub, ok := props[k].(map[string]any); ok {
				problems = append(problems, checkAgainstSchema(child, obj[k], sub, checked)...)
			} else if additional != nil {
				problems = append(problems, checkAgainstSchema(child, obj[k], additional, checked)...)
			} else if !preserve {
				problems = append(problems, child+": not in the CRD schema")
			}
		}
		if req, ok := schema["required"].([]any); ok {
			for _, r := range req {
				if _, ok := obj[r.(string)]; !ok {
					report("missing required field %q", r)
				}
			}
		}
	case "array":
		list, ok := value.([]any)
		if !ok {
			report("want an array, got %T", value)
			return problems
		}
		if limit, ok := schema["maxItems"].(float64); ok && float64(len(list)) > limit {
			report("%d items, at most %v", len(list), limit)
		}
		items, _ := schema["items"].(map[string]any)
		for i, item := range list {
			if items != nil {
				problems = append(problems, checkAgainstSchema(fmt.Sprintf("%s[%d]", path, i), item, items, checked)...)
			}
		}
	case "string":
		s, ok := value.(string)
		if !ok {
			report("want a string, got %T", value)
			return problems
		}
		if limit, ok := schema["maxLength"].(float64); ok && float64(len([]rune(s))) > limit {
			report("%q is longer than %v", s, limit)
		}
		if limit, ok := schema["minLength"].(float64); ok && float64(len([]rune(s))) < limit {
			report("%q is shorter than %v", s, limit)
		}
		if p, ok := schema["pattern"].(string); ok {
			re, err := regexp.Compile(p)
			if err != nil {
				report("pattern %q: %v", p, err)
			} else if !re.MatchString(s) {
				report("%q does not match %s", s, p)
			}
		}
		if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, any(s)) {
			report("%q is not one of %v", s, enum)
		}
	case "integer", "number":
		f, ok := value.(float64)
		if !ok {
			report("want a number, got %T", value)
			return problems
		}
		if schema["type"] == "integer" && f != float64(int64(f)) {
			report("%v is not an integer", f)
		}
		if limit, ok := schema["minimum"].(float64); ok && f < limit {
			report("%v is below %v", f, limit)
		}
		if limit, ok := schema["maximum"].(float64); ok && f > limit {
			report("%v is above %v", f, limit)
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			report("want a boolean, got %T", value)
		}
	default:
		report("schema type %v is not handled by this test", schema["type"])
	}
	return problems
}
