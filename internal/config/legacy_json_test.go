// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The JSON key of every field of these types is its YAML name, with the
// same options, so the API and a configuration file spell a field alike.
func TestTheConfigTypesUseTheirYAMLNamesAsJSONKeys(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeFor[AcceleratorRuntimeProfile](),
		reflect.TypeFor[AcceleratorActionPolicy](),
		reflect.TypeFor[Policy](),
		reflect.TypeFor[Match](),
		reflect.TypeFor[Replacement](),
		reflect.TypeFor[Recycle](),
		reflect.TypeFor[Interruption](),
	} {
		for i := range typ.NumField() {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}
			if jsonTag, yamlTag := field.Tag.Get("json"), field.Tag.Get("yaml"); jsonTag == "" || jsonTag != yamlTag {
				t.Errorf("%s.%s has json tag %q and yaml tag %q", typ.Name(), field.Name, jsonTag, yamlTag)
			}
		}
	}
}

func legacyProfile() AcceleratorRuntimeProfile {
	return AcceleratorRuntimeProfile{
		Name: "nvidia-a100", NodeSelector: map[string]string{"pool": "a100"}, Vendor: types.AcceleratorVendorNVIDIA,
		ProfileDigest: profileDigest, DriverVersion: "550.54.15", RuntimeVersion: "dcgm-3.3.5",
		ProfileUID: "profile-uid", ProfileGeneration: 3, MaxReportAge: Duration(5 * time.Minute),
		AllowedActions: []AcceleratorActionPolicy{{
			Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice},
			RequireVerifiedUnpartitionedTopology: true,
		}},
	}
}

func legacyPolicy() Policy {
	return Policy{
		Name: "auto-dbe", Match: Match{Class: types.ClassECCDBE, Vendor: types.AcceleratorVendorNVIDIA},
		Playbook: "drain-and-reset", Params: map[string]string{"threshold": "2"}, Mode: recoverymode.Automatic,
		Automatic: &recoverymode.Settings{
			NodeSelector: map[string]string{"pool": "a100"}, PoolLabel: "pool", MaxConcurrentNodes: 2,
			NodeCooldown: 6 * time.Hour, MaxUnhealthyPercent: 25, EnabledBy: "alice",
			EnabledAt: time.Date(2026, time.November, 15, 9, 0, 0, 0, time.UTC), Acknowledgement: recoverymode.Acknowledgement,
		},
		Replacement:  Replacement{Strategy: recoverymode.RemoveFirst, SuccessorZone: recoverymode.SameZone, SuccessorTimeout: 20 * time.Minute},
		Recycle:      Recycle{Enabled: true},
		Interruption: Interruption{Lead: 2 * time.Minute},
	}
}

// A candidate stored before the profile and the policy types had JSON keys
// holds them under their Go field names, as encoding/json wrote them; they
// read as the same profile and policy as the current keys.
const (
	goFieldNameProfile = `{"Name":"nvidia-a100","NodeSelector":{"pool":"a100"},"Vendor":"nvidia",` +
		`"ProfileDigest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",` +
		`"DriverVersion":"550.54.15","RuntimeVersion":"dcgm-3.3.5","ProfileUID":"profile-uid","ProfileGeneration":3,` +
		`"MaxReportAge":300000000000,"AllowedActions":[{"Action":"reset-device","Scopes":["physical-device"],` +
		`"RequireVerifiedUnpartitionedTopology":true}]}`
	goFieldNamePolicy = `{"Name":"auto-dbe","Match":{"Class":"ecc-dbe","Vendor":"nvidia"},"Playbook":"drain-and-reset",` +
		`"Params":{"threshold":"2"},"Mode":"automatic","Automatic":{"nodeSelector":{"pool":"a100"},"poolLabel":"pool",` +
		`"maxConcurrentNodes":2,"nodeCooldown":21600000000000,"maxUnhealthyPercent":25,"enabledBy":"alice",` +
		`"enabledAt":"2026-11-15T09:00:00Z","acknowledgement":"I understand that automatic mode drains and replaces nodes without asking"},` +
		`"Replacement":{"Strategy":"remove-first","SuccessorZone":"SameZone","SuccessorTimeout":1200000000000},` +
		`"Recycle":{"Enabled":true},"Interruption":{"Lead":120000000000}}`

	currentProfile = `{"name":"nvidia-a100","node_selector":{"pool":"a100"},"vendor":"nvidia",` +
		`"profile_digest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",` +
		`"driver_version":"550.54.15","runtime_version":"dcgm-3.3.5","profile_uid":"profile-uid","profile_generation":3,` +
		`"max_report_age":300000000000,"allowed_actions":[{"action":"reset-device","scopes":["physical-device"],` +
		`"require_verified_unpartitioned_topology":true}]}`
	currentPolicy = `{"name":"auto-dbe","match":{"class":"ecc-dbe","vendor":"nvidia"},"playbook":"drain-and-reset",` +
		`"params":{"threshold":"2"},"mode":"automatic","automatic":{"node_selector":{"pool":"a100"},"pool_label":"pool",` +
		`"max_concurrent_nodes":2,"node_cooldown":21600000000000,"max_unhealthy_percent":25,"enabled_by":"alice",` +
		`"enabled_at":"2026-11-15T09:00:00Z","acknowledgement":"I understand that automatic mode drains and replaces nodes without asking"},` +
		`"replacement":{"strategy":"remove-first","successor_zone":"SameZone","successor_timeout":1200000000000},` +
		`"recycle":{"enabled":true},"interruption":{"lead":120000000000}}`
)

// A profile and a policy are written in their JSON keys and read in those
// or in their Go field names, the two mixed as well.
func TestAProfileAndAPolicyReadTheirGoFieldNames(t *testing.T) {
	profile, policy := legacyProfile(), legacyPolicy()
	for name, tc := range map[string]struct {
		value any
		want  string
	}{"profile": {profile, currentProfile}, "policy": {policy, currentPolicy}} {
		got, err := json.Marshal(tc.value)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Errorf("the %s is written as\n%s\nwant\n%s", name, got, tc.want)
		}
	}
	for _, in := range []string{
		goFieldNameProfile,
		currentProfile,
		`{"Name":"nvidia-a100","node_selector":{"pool":"a100"},"Vendor":"nvidia",` +
			`"profile_digest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",` +
			`"DriverVersion":"550.54.15","runtime_version":"dcgm-3.3.5","ProfileUID":"profile-uid","profile_generation":3,` +
			`"MaxReportAge":300000000000,"allowed_actions":[{"Action":"reset-device","scopes":["physical-device"],` +
			`"RequireVerifiedUnpartitionedTopology":true}]}`,
	} {
		var got AcceleratorRuntimeProfile
		if err := json.Unmarshal([]byte(in), &got); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if !reflect.DeepEqual(got, profile) {
			t.Errorf("%s reads as\n%+v\nwant\n%+v", in, got, profile)
		}
	}
	for _, in := range []string{
		goFieldNamePolicy,
		currentPolicy,
		`{"name":"auto-dbe","Match":{"class":"ecc-dbe","Vendor":"nvidia"},"Playbook":"drain-and-reset",` +
			`"params":{"threshold":"2"},"Mode":"automatic","automatic":{"nodeSelector":{"pool":"a100"},"pool_label":"pool",` +
			`"maxConcurrentNodes":2,"node_cooldown":21600000000000,"maxUnhealthyPercent":25,"enabled_by":"alice",` +
			`"enabledAt":"2026-11-15T09:00:00Z","acknowledgement":"I understand that automatic mode drains and replaces nodes without asking"},` +
			`"Replacement":{"strategy":"remove-first","SuccessorZone":"SameZone","successor_timeout":1200000000000},` +
			`"recycle":{"Enabled":true},"Interruption":{"lead":120000000000}}`,
	} {
		var got Policy
		if err := json.Unmarshal([]byte(in), &got); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if !reflect.DeepEqual(got, policy) {
			t.Errorf("%s reads as\n%+v\nwant\n%+v", in, got, policy)
		}
	}
}

// Where an object has a field under both names, the JSON key is read,
// wherever it stands, at every level.
func TestTheJSONKeyWinsOverTheGoFieldName(t *testing.T) {
	var profile AcceleratorRuntimeProfile
	if err := json.Unmarshal([]byte(`{"driver_version":"new","DriverVersion":"old","AllowedActions":[{"Action":"old"}],`+
		`"allowed_actions":[{"RequireVerifiedUnpartitionedTopology":false,"action":"new","Action":"old","require_verified_unpartitioned_topology":true}]}`), &profile); err != nil {
		t.Fatal(err)
	}
	want := AcceleratorRuntimeProfile{DriverVersion: "new", AllowedActions: []AcceleratorActionPolicy{{Action: "new", RequireVerifiedUnpartitionedTopology: true}}}
	if !reflect.DeepEqual(profile, want) {
		t.Errorf("profile reads as %+v, want %+v", profile, want)
	}
	var policy Policy
	if err := json.Unmarshal([]byte(`{"Playbook":"old","playbook":"new","match":{"Class":"old","class":"new"},"Match":{"class":"old"},`+
		`"replacement":{"SuccessorTimeout":1,"successor_timeout":2},"Recycle":{"enabled":false},"recycle":{"Enabled":false,"enabled":true},`+
		`"interruption":{"lead":3,"Lead":4}}`), &policy); err != nil {
		t.Fatal(err)
	}
	wantPolicy := Policy{Playbook: "new", Match: Match{Class: "new"}, Replacement: Replacement{SuccessorTimeout: 2}, Recycle: Recycle{Enabled: true}, Interruption: Interruption{Lead: 3}}
	if !reflect.DeepEqual(policy, wantPolicy) {
		t.Errorf("policy reads as %+v, want %+v", policy, wantPolicy)
	}
}
