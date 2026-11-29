// SPDX-License-Identifier: Apache-2.0

// Package legacykeys reads JSON objects whose keys were renamed. An object
// written with the old keys still decodes, and an object that has both the
// old and the current spelling of a key is read by the current one.
package legacykeys

import (
	"encoding/json"
	"reflect"
	"strings"
)

// GoFieldNames maps the Go name of each field of the struct T to its JSON
// key, where the two differ: the keys encoding/json wrote for T before its
// fields had JSON tags.
func GoFieldNames[T any]() map[string]string {
	t := reflect.TypeFor[T]()
	out := make(map[string]string, t.NumField())
	for i := range t.NumField() {
		field := t.Field(i)
		key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.IsExported() && key != "" && key != "-" && key != field.Name {
			out[field.Name] = key
		}
	}
	return out
}

// Decode decodes the JSON object data into out, reading each old key of
// renamed as its current key unless the object has the current key too.
// out must not have an UnmarshalJSON that calls Decode on itself: pass a
// defined type without the method, or Decode recurses.
func Decode(data []byte, out any, renamed map[string]string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	changed := false
	for old, current := range renamed {
		value, ok := fields[old]
		if !ok {
			continue
		}
		delete(fields, old)
		changed = true
		if _, ok := fields[current]; !ok {
			fields[current] = value
		}
	}
	if !changed {
		return json.Unmarshal(data, out)
	}
	blob, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(blob, out)
}
