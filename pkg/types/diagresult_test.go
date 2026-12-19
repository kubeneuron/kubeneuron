// SPDX-License-Identifier: Apache-2.0

package types

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseDiagResult(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  DiagResult
	}{
		{"v1;result=pass", DiagResult{Passed: true}},
		{"v1;result=fail;failed=software:29", DiagResult{Failed: []DiagFailedTest{{Name: "software", Codes: []int{29}}}}},
		{"v1;result=fail;failed=memory,software:0+29", DiagResult{Failed: []DiagFailedTest{
			{Name: "memory"}, {Name: "software", Codes: []int{0, 29}},
		}}},
		{"v1;result=fail;unnamed=1", DiagResult{Unnamed: 1}},
		{"v1;result=fail;failed=pcie:9999;unnamed=999", DiagResult{
			Failed: []DiagFailedTest{{Name: "pcie", Codes: []int{9999}}}, Unnamed: 999,
		}},
	} {
		got, ok := ParseDiagResult(tt.value)
		if !ok || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("ParseDiagResult(%q) = %+v, %v; want %+v", tt.value, got, ok, tt.want)
		}
		if back := FormatDiagResult(got); back != tt.value {
			t.Errorf("FormatDiagResult(%+v) = %q, want %q", got, back, tt.value)
		}
	}
}

func TestParseDiagResultRefusesNonCanonicalValues(t *testing.T) {
	long := "v1;result=fail;failed=" + strings.Repeat("a", 32)
	for range 40 {
		long += "," + strings.Repeat("b", 32)
	}
	for _, value := range []string{
		"",
		"v2;result=pass",
		"v1",
		"v1;result=pass;failed=software",
		"v1;result=fail",
		"v1;result=warn",
		"v1;result=fail;failed=",
		"v1;result=fail;failed=software,memory",
		"v1;result=fail;failed=memory,memory",
		"v1;result=fail;failed=Software",
		"v1;result=fail;failed=soft ware",
		"v1;result=fail;failed=software:029",
		"v1;result=fail;failed=software:+29",
		"v1;result=fail;failed=software:-1",
		"v1;result=fail;failed=software:10000",
		"v1;result=fail;failed=software:29+1",
		"v1;result=fail;failed=software:29+29",
		"v1;result=fail;failed=software:",
		"v1;result=fail;failed=software:1+2+3+4+5+6+7+8+9",
		"v1;result=fail;failed=" + strings.Repeat("a", 33),
		"v1;result=fail;unnamed=0",
		"v1;result=fail;unnamed=01",
		"v1;result=fail;unnamed=-1",
		"v1;result=fail;unnamed=1000",
		"v1;result=fail;unnamed=",
		"v1;result=fail;failed=software;unnamed=0",
		"v1;result=fail;unnamed=1;failed=software",
		"v1;result=fail;failed=software;",
		"v1;result=pass ",
		long,
	} {
		if got, ok := ParseDiagResult(value); ok {
			t.Errorf("ParseDiagResult(%q) = %+v, want refused", value, got)
		}
	}
}

func TestFormatDiagResultRefusesBeyondTheLimits(t *testing.T) {
	var many []DiagFailedTest
	for i := range MaxDiagFailedTests + 1 {
		many = append(many, DiagFailedTest{Name: "t" + strings.Repeat("x", i)})
	}
	for _, r := range []DiagResult{
		{},
		{Passed: true, Unnamed: 1},
		{Unnamed: -1},
		{Unnamed: MaxDiagUnnamed + 1},
		{Passed: true, Failed: []DiagFailedTest{{Name: "software"}}},
		{Failed: many},
		{Failed: []DiagFailedTest{{Name: ""}}},
	} {
		if got := FormatDiagResult(r); got != "" {
			t.Errorf("FormatDiagResult(%+v) = %q, want \"\"", r, got)
		}
	}
}

func FuzzParseDiagResult(f *testing.F) {
	for _, seed := range []string{
		"v1;result=pass",
		"v1;result=fail;failed=memory,software:0+29;unnamed=3",
		"v1;result=fail;unnamed=1",
		"v1;result=fail;failed=software:029",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		r, ok := ParseDiagResult(value)
		if !ok {
			return
		}
		if back := FormatDiagResult(r); back != value {
			t.Fatalf("ParseDiagResult(%q) = %+v, which formats as %q", value, r, back)
		}
	})
}
