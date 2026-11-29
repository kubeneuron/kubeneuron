// SPDX-License-Identifier: Apache-2.0

package recoverymode

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode"
)

// The JSON key of every field of Settings is its YAML name, with the same
// options, so the API and a configuration file spell a field alike.
func TestSettingsUseTheirYAMLNamesAsJSONKeys(t *testing.T) {
	typ := reflect.TypeFor[Settings]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		if jsonTag, yamlTag := field.Tag.Get("json"), field.Tag.Get("yaml"); jsonTag == "" || jsonTag != yamlTag {
			t.Errorf("Settings.%s has json tag %q and yaml tag %q", field.Name, jsonTag, yamlTag)
		}
	}
}

// camelCaseSettings has every field of Settings under the key it had before
// its JSON keys became its YAML names, as candidates stored then hold it;
// currentSettings has the same under the current keys.
const (
	camelCaseSettings = `{"nodeSelector":{"pool":"a100"},"poolLabel":"pool","maxConcurrentNodes":2,"maxConcurrentNodesPerPool":1,` +
		`"checkpointWait":600000000000,"nodeCooldown":21600000000000,"maxUnhealthyPercent":25,"minUnhealthyNodes":3,` +
		`"maxCheckpointAgeMinutes":30,"allowUnknownCheckpoint":true,"qualifiedProfiles":["nvidia-a100"],"enabledBy":"alice",` +
		`"enabledAt":"2026-11-15T09:00:00Z","generation":4,"acknowledgement":"I understand that automatic mode drains and replaces nodes without asking"}`
	currentSettings = `{"node_selector":{"pool":"a100"},"pool_label":"pool","max_concurrent_nodes":2,"max_concurrent_nodes_per_pool":1,` +
		`"checkpoint_wait":600000000000,"node_cooldown":21600000000000,"max_unhealthy_percent":25,"min_unhealthy_nodes":3,` +
		`"max_checkpoint_age_minutes":30,"allow_unknown_checkpoint":true,"qualified_profiles":["nvidia-a100"],"enabled_by":"alice",` +
		`"enabled_at":"2026-11-15T09:00:00Z","generation":4,"acknowledgement":"I understand that automatic mode drains and replaces nodes without asking"}`
)

func everySetting() Settings {
	return Settings{
		NodeSelector: map[string]string{"pool": "a100"}, PoolLabel: "pool", MaxConcurrentNodes: 2, MaxConcurrentNodesPerPool: 1,
		CheckpointWait: 10 * time.Minute, NodeCooldown: 6 * time.Hour, MaxUnhealthyPercent: 25, MinUnhealthyNodes: 3,
		MaxCheckpointAgeMinutes: 30, AllowUnknownCheckpoint: true, QualifiedProfiles: []string{"nvidia-a100"}, EnabledBy: "alice",
		EnabledAt: time.Date(2026, time.November, 15, 9, 0, 0, 0, time.UTC), Generation: 4, Acknowledgement: Acknowledgement,
	}
}

// Settings are written in their JSON keys and read in those or in the
// camelCase keys they had, the two mixed as well. Each camelCase key is
// the Go field name with a lower-case first letter, and each is read as the
// current key of that field.
func TestSettingsReadTheCamelCaseKeysTheyHad(t *testing.T) {
	want := everySetting()
	value := reflect.ValueOf(want)
	for i := range value.NumField() {
		if value.Field(i).IsZero() {
			t.Fatalf("Settings.%s is not set, so the keys below do not show whether it is read", value.Type().Field(i).Name)
		}
	}
	got, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != currentSettings {
		t.Errorf("settings are written as\n%s\nwant\n%s", got, currentSettings)
	}
	mixed := strings.NewReplacer(`"poolLabel"`, `"pool_label"`, `"nodeCooldown"`, `"node_cooldown"`, `"enabledAt"`, `"enabled_at"`).Replace(camelCaseSettings)
	for _, in := range []string{camelCaseSettings, currentSettings, mixed} {
		var got Settings
		if err := json.Unmarshal([]byte(in), &got); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s reads as\n%+v\nwant\n%+v", in, got, want)
		}
	}

	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(camelCaseSettings), &keys); err != nil {
		t.Fatal(err)
	}
	current := map[string]string{}
	typ := reflect.TypeFor[Settings]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		current[string(unicode.ToLower(rune(field.Name[0])))+field.Name[1:]] = key
	}
	renamed := map[string]string{}
	for old := range keys {
		if current[old] != old {
			renamed[old] = current[old]
		}
	}
	if !reflect.DeepEqual(settingsKeys, renamed) {
		t.Errorf("old keys = %v, want %v", settingsKeys, renamed)
	}
}

// Where settings have a field under both keys, the current one is read,
// wherever it stands.
func TestTheCurrentSettingsKeyWinsOverTheCamelCaseOne(t *testing.T) {
	var got Settings
	if err := json.Unmarshal([]byte(`{"maxConcurrentNodes":1,"max_concurrent_nodes":2,"enabled_by":"new","enabledBy":"old",`+
		`"qualifiedProfiles":["old"],"qualified_profiles":["new"],"allow_unknown_checkpoint":false,"allowUnknownCheckpoint":true}`), &got); err != nil {
		t.Fatal(err)
	}
	want := Settings{MaxConcurrentNodes: 2, EnabledBy: "new", QualifiedProfiles: []string{"new"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("settings read as %+v, want %+v", got, want)
	}
}
