// SPDX-License-Identifier: Apache-2.0

package legacykeys

import (
	"encoding/json"
	"errors"
	"testing"
)

type pair struct {
	Name   string `json:"name"`
	Driver string `json:"driver_version"`
}

var renamed = map[string]string{"Name": "name", "DriverVersion": "driver_version"}

// An object in the old keys, in the current ones, or in a mix reads the
// same; where an object has both spellings of a key, the current one is
// read wherever it stands. Other keys and null are read as encoding/json
// reads them.
func TestOldKeysAreReadAsTheCurrentOnes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want pair
	}{
		{`{"Name":"a","DriverVersion":"1"}`, pair{"a", "1"}},
		{`{"name":"a","driver_version":"1"}`, pair{"a", "1"}},
		{`{"Name":"a","driver_version":"1"}`, pair{"a", "1"}},
		{`{"DriverVersion":"old","driver_version":"new"}`, pair{Driver: "new"}},
		{`{"driver_version":"new","DriverVersion":"old"}`, pair{Driver: "new"}},
		{`{"name":"new","Name":"old"}`, pair{Name: "new"}},
		{`{"Name":"old","name":"new"}`, pair{Name: "new"}},
		{`{"name":"a","other":1}`, pair{Name: "a"}},
		{`null`, pair{}},
	} {
		var got pair
		if err := Decode([]byte(tc.in), &got, renamed); err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("%s reads as %+v, want %+v", tc.in, got, tc.want)
		}
	}
	var got pair
	if err := Decode([]byte(`["a"]`), &got, renamed); err == nil {
		t.Error("an array decodes into an object")
	}
	if err := Decode([]byte(`{"name":1}`), &got, renamed); err == nil {
		t.Error("a number decodes into a string")
	}
	var typeErr *json.UnmarshalTypeError
	if err := Decode([]byte(`{"DriverVersion":1}`), &got, renamed); !errors.As(err, &typeErr) {
		t.Errorf("an old key of the wrong type: %v", err)
	}
}

// A struct's old keys are its Go field names, for the fields whose JSON key
// is another name.
func TestGoFieldNamesAreTheKeysOfAnUntaggedStruct(t *testing.T) {
	type tagged struct {
		Name     string `json:"name"`
		Same     string `json:"Same"`
		Skipped  string `json:"-"`
		Untagged string
		Profile  string `json:"profile_digest,omitempty"`
		hidden   string
	}
	_ = tagged{}.hidden
	got := GoFieldNames[tagged]()
	want := map[string]string{"Name": "name", "Profile": "profile_digest"}
	if len(got) != len(want) {
		t.Fatalf("old keys = %v, want %v", got, want)
	}
	for old, current := range want {
		if got[old] != current {
			t.Errorf("old key %s reads as %q, want %q", old, got[old], current)
		}
	}
}
