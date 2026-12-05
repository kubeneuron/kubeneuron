// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The IAM table and the eksctl policy in docs/cloud-aws.md list the AWS calls
// that the EKS provider's clients declare, no more and no less. EC2 stop and
// start are left out: recycle is refused before EC2 is called.
func TestGuideListsTheCallsTheClientsMake(t *testing.T) {
	var want []string
	for service, types := range map[string][]reflect.Type{
		"eks":         {reflect.TypeFor[nodegroupReader](), reflect.TypeFor[nodegroupUpdater]()},
		"autoscaling": {reflect.TypeFor[scalingReader](), reflect.TypeFor[instanceTerminator]()},
		"ec2":         {reflect.TypeFor[EC2API](), reflect.TypeFor[instanceStatusReader]()},
	} {
		for _, typ := range types {
			for i := range typ.NumMethod() {
				name := typ.Method(i).Name
				if name != "StopInstances" && name != "StartInstances" {
					want = append(want, service+":"+name)
				}
			}
		}
	}
	slices.Sort(want)
	want = slices.Compact(want)

	raw, err := os.ReadFile("../../../docs/cloud-aws.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	action := regexp.MustCompile(`\b(?:eks|autoscaling|ec2):[A-Z][A-Za-z]+\b`)
	_, table, ok := strings.Cut(doc, "| Actions | IAM resource |\n")
	if !ok {
		t.Fatal("docs/cloud-aws.md has no IAM table")
	}
	table, _, _ = strings.Cut(table, "\n\n")
	_, policy, ok := strings.Cut(doc, "attachPolicy:\n")
	if !ok {
		t.Fatal("docs/cloud-aws.md has no eksctl policy")
	}
	policy, _, _ = strings.Cut(policy, "```")
	var actions []string
	for line := range strings.Lines(policy) {
		if strings.Contains(line, "Action:") {
			actions = append(actions, action.FindAllString(line, -1)...)
		}
	}
	for name, got := range map[string][]string{"IAM table": action.FindAllString(table, -1), "eksctl policy": actions} {
		slices.Sort(got)
		got = slices.Compact(got)
		if !slices.Equal(got, want) {
			t.Errorf("docs/cloud-aws.md %s = %v, the clients call %v", name, got, want)
		}
	}
}
