// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// docs/xid-catalog.md is written by hand beside xidTable. These tests keep
// the two from drifting: every code the page lists is one the table
// classifies and the other way round, and the response the page names for a
// code is the playbook configs/policies.yaml binds to that code's class.

const xidCatalogPath = "docs/xid-catalog.md"

// xidCatalogRowRE matches a table row of the page: | **48** | Meaning | Response | Why |
var xidCatalogRowRE = regexp.MustCompile(`^\| \*\*(\d+)\*\* \| [^|]+ \| ([^|]+) \|`)

var firstBacktickRE = regexp.MustCompile("`([^`]+)`")

// xidCatalogResponses returns each listed code with the playbook its row
// names: the first name in backticks, "observe" for an observe row, and the
// referenced code's playbook for a "same as N" row.
func xidCatalogResponses(t *testing.T) map[int]string {
	t.Helper()
	src, err := os.ReadFile(repoPath(xidCatalogPath))
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]string{}
	sameAs := map[int]int{}
	for _, line := range strings.Split(string(src), "\n") {
		m := xidCatalogRowRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		code, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatal(err)
		}
		if _, dup := out[code]; dup {
			t.Fatalf("%s lists XID %d twice", xidCatalogPath, code)
		}
		cell := strings.TrimSpace(m[2])
		switch {
		case strings.HasPrefix(cell, "same as "):
			ref, err := strconv.Atoi(strings.TrimPrefix(cell, "same as "))
			if err != nil {
				t.Fatalf("XID %d: response %q", code, cell)
			}
			sameAs[code] = ref
			out[code] = ""
		case strings.HasPrefix(cell, "observe"):
			out[code] = "observe"
		default:
			b := firstBacktickRE.FindStringSubmatch(cell)
			if b == nil {
				t.Fatalf("XID %d: response %q names no playbook", code, cell)
			}
			out[code] = b[1]
		}
	}
	for code, ref := range sameAs {
		out[code] = out[ref]
		if out[code] == "" {
			t.Fatalf("XID %d: response refers to XID %d, which names no playbook", code, ref)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no XID rows found in %s", xidCatalogPath)
	}
	return out
}

func TestXIDCatalogPageListsExactlyTheClassifiedCodes(t *testing.T) {
	listed := xidCatalogResponses(t)
	classified := map[int]bool{}
	for _, info := range XIDTable() {
		classified[info.Code] = true
	}
	var missing, extra []int
	for code := range classified {
		if _, ok := listed[code]; !ok {
			missing = append(missing, code)
		}
	}
	for code := range listed {
		if !classified[code] {
			extra = append(extra, code)
		}
	}
	sort.Ints(missing)
	sort.Ints(extra)
	if len(missing) > 0 {
		t.Errorf("%s does not list classified XID(s) %v", xidCatalogPath, missing)
	}
	if len(extra) > 0 {
		t.Errorf("%s lists XID(s) %v that xidTable does not classify; they open no incident", xidCatalogPath, extra)
	}
}

func TestXIDCatalogPageNamesThePlaybookBoundToEachClass(t *testing.T) {
	src, err := os.ReadFile(repoPath("configs/policies.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Policies []struct {
			Match struct {
				Class  string `yaml:"class"`
				Vendor string `yaml:"vendor"`
			} `yaml:"match"`
			Playbook string `yaml:"playbook"`
		} `yaml:"policies"`
	}
	if err := yaml.Unmarshal(src, &cfg); err != nil {
		t.Fatal(err)
	}
	// The first unscoped binding wins, as in the controller.
	bound := map[string]string{}
	for _, p := range cfg.Policies {
		if p.Match.Vendor != "" {
			continue
		}
		if _, seen := bound[p.Match.Class]; !seen {
			bound[p.Match.Class] = p.Playbook
		}
	}
	listed := xidCatalogResponses(t)
	for _, info := range XIDTable() {
		doc, ok := listed[info.Code]
		if !ok {
			continue // reported by the test above
		}
		want, ok := bound[string(info.Class)]
		if !ok {
			t.Errorf("XID %d: class %s has no binding in configs/policies.yaml", info.Code, info.Class)
			continue
		}
		if want == "observe-suspect" {
			want = "observe"
		}
		if doc != want {
			t.Errorf("XID %d (class %s): %s names %q, configs/policies.yaml binds %q", info.Code, info.Class, xidCatalogPath, doc, want)
		}
	}
}
