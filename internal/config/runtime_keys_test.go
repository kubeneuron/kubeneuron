// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bufio"
	"encoding"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
)

// runtimeKeysGolden lists every key path the controller accepts in the files
// the operator writes for it.
const runtimeKeysGolden = "testdata/runtime-config-keys.golden"

type runtimeFile struct {
	name string
	root reflect.Type
}

// runtimeFiles are the files the operator writes into the ConfigMaps
// <installation>-runtime and <installation>-playbooks, each by the type the
// controller decodes it into. Every replica reloads them in place and decodes
// them strictly (cmd/kubeneuron-controller/reload.go).
var runtimeFiles = []runtimeFile{
	{"policies.yaml", reflect.TypeFor[Config]()},
	{"windows.yaml", reflect.TypeFor[windowsFile]()},
	{"signal-mappings.yaml", reflect.TypeFor[overridesFile]()},
	{"node-configs.yaml", reflect.TypeFor[nodeConfigsFile]()},
	{"playbooks/*.yaml", reflect.TypeFor[playbook.Playbook]()},
}

const addedKeysHelp = `the controller now accepts keys that %s does not list:
%s
The operator writes these files into ConfigMaps whose names do not change.
Every controller replica loads them again when they change, without a restart,
and rejects a file with a key it does not know. docs/upgrade.md updates the
operator first and the controller image in a separate step, so in between the
previous release's controller reads what this operator writes. It then keeps
its previous configuration, holds remediation steps and logs a warning every
15 s, and a replica that restarts in between exits at start. Writing the key
only when a new spec field is set does not avoid this: the first step also
applies the new CRDs, so the field can be set while the previous controller
runs.

Choose one of two routes and name it in the commit message:
- Pass the new input in the controller Pod environment, as KUBENEURON_API_LISTEN
  is (internal/operator/resources.go): an older controller ignores a variable
  it does not read. Not as a command-line flag: an older binary exits on a flag
  it does not know.
- Or write only a key that every controller release which can run next to this
  operator already accepts: one that an earlier release added to the
  controller while its operator did not write it yet, or one inside a map that
  the controller reads as free-form (a path with * in the list).
Then add the lines above to %s in the same commit.`

const removedKeysHelp = `the controller no longer accepts keys that %s lists:
%s
A rollback restores the previous operator before the controller image
(docs/upgrade.md), and in between this controller reads what that operator
writes and rejects a key it does not know. Keep accepting the key for a release
after the operator stops writing it. If the change is intended, remove the
lines above from %s in the same commit and say why in the commit message.`

// TestRuntimeConfigKeysArePinned fails when a key is added to or removed
// from the files the operator writes for the controller, so that whoever
// changes them decides how controllers of the previous release, which run
// next to this operator during an upgrade, read them.
func TestRuntimeConfigKeysArePinned(t *testing.T) {
	got := runtimeConfigKeys(t)
	want := readRuntimeKeysGolden(t)
	var added, removed []string
	for _, line := range got {
		if !slices.Contains(want, line) {
			added = append(added, line)
		}
	}
	for _, line := range want {
		if !slices.Contains(got, line) {
			removed = append(removed, line)
		}
	}
	if len(added) > 0 {
		t.Errorf(addedKeysHelp, runtimeKeysGolden, keyList(added), runtimeKeysGolden)
	}
	if len(removed) > 0 {
		t.Errorf(removedKeysHelp, runtimeKeysGolden, keyList(removed), runtimeKeysGolden)
	}
}

// yamlRules has a field for each rule of gopkg.in/yaml.v3 that walkYAMLKeys
// follows and the runtime files do not use yet.
type yamlRules struct {
	Untagged string
	Skipped  string            `yaml:"-"`
	Inline   yamlRulesInline   `yaml:",inline"`
	Rest     map[string]string `yaml:",inline"`
}

type yamlRulesInline struct {
	Inner bool `yaml:"inner"`
}

// TestRuntimeConfigKeysAreWhatYAMLWrites checks the key walker against
// gopkg.in/yaml.v3 itself: a value of each file type with every field set
// encodes to exactly the walked key paths, and decodes again strictly.
func TestRuntimeConfigKeysAreWhatYAMLWrites(t *testing.T) {
	files := append(slices.Clone(runtimeFiles), runtimeFile{"yaml.v3 rules", reflect.TypeFor[yamlRules]()})
	for _, file := range files {
		t.Run(file.name, func(t *testing.T) {
			full := reflect.New(file.root)
			fillYAMLValue(t, full.Elem())
			data, err := yaml.Marshal(full.Interface())
			if err != nil {
				t.Fatal(err)
			}
			var doc yaml.Node
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			var written []string
			nodeKeyPaths(&doc, "", &written)
			slices.Sort(written)
			written = slices.Compact(written)
			var walked []string
			for _, line := range walkYAMLKeys(t, file.root) {
				path, _, _ := strings.Cut(line, " ")
				walked = append(walked, path)
			}
			if !slices.Equal(written, walked) {
				t.Errorf("key paths of a full %v:\n%s\nwalked:\n%s", file.root, keyList(written), keyList(walked))
			}
			if err := decodeStrict(data, reflect.New(file.root).Interface()); err != nil {
				t.Errorf("a full %v does not decode strictly: %v\n%s", file.root, err, data)
			}
		})
	}
}

// runtimeConfigKeys is one line per key path of every runtime file: the file,
// the path and the kind of its scalar.
func runtimeConfigKeys(t *testing.T) []string {
	t.Helper()
	var lines []string
	for _, file := range runtimeFiles {
		for _, line := range walkYAMLKeys(t, file.root) {
			lines = append(lines, file.name+" "+line)
		}
	}
	slices.Sort(lines)
	return lines
}

func readRuntimeKeysGolden(t *testing.T) []string {
	t.Helper()
	f, err := os.Open(runtimeKeysGolden)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

func keyList(lines []string) string {
	return "  " + strings.Join(lines, "\n  ") + "\n"
}

// yamlScalars are the types the walker takes as one scalar, by the name the
// key list gives it: they decode themselves, or yaml.v3 decodes them from a
// string.
var yamlScalars = map[reflect.Type]string{
	reflect.TypeFor[Duration]():          "duration",
	reflect.TypeFor[playbook.Duration](): "duration",
	reflect.TypeFor[time.Duration]():     "duration",
	reflect.TypeFor[time.Time]():         "timestamp",
}

// selfDecoding are the interfaces by which a type decodes itself, so that
// the walker cannot see which keys it accepts.
var selfDecoding = []reflect.Type{
	reflect.TypeFor[yaml.Unmarshaler](),
	reflect.TypeFor[interface{ UnmarshalYAML(func(any) error) error }](),
	reflect.TypeFor[encoding.TextUnmarshaler](),
}

// walkYAMLKeys lists the key paths that decoding into root accepts, by the
// rules of gopkg.in/yaml.v3: a struct field by its yaml tag, or by its
// lower-cased Go name without one; an inline field among its parent's keys;
// any key of a map as *; the items of a sequence as []. Each line is a path
// and the kind of the scalar it ends at.
func walkYAMLKeys(t *testing.T, root reflect.Type) []string {
	t.Helper()
	var lines []string
	var walk func(path string, typ reflect.Type, outer []reflect.Type)
	key := func(path, name string) string {
		if path == "" {
			return name
		}
		return path + "." + name
	}
	walk = func(path string, typ reflect.Type, outer []reflect.Type) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if kind, ok := yamlScalars[typ]; ok {
			lines = append(lines, path+" "+kind)
			return
		}
		for _, decoder := range selfDecoding {
			if reflect.PointerTo(typ).Implements(decoder) {
				t.Fatalf("%s: %v decodes itself; add it to yamlScalars with the kind of scalar it reads", path, typ)
			}
		}
		switch typ.Kind() {
		case reflect.Bool, reflect.String:
			lines = append(lines, path+" "+typ.Kind().String())
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			lines = append(lines, path+" int")
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			lines = append(lines, path+" uint")
		case reflect.Float32, reflect.Float64:
			lines = append(lines, path+" float")
		case reflect.Interface:
			lines = append(lines, path+" any")
		case reflect.Slice, reflect.Array:
			walk(path+"[]", typ.Elem(), outer)
		case reflect.Map:
			walk(key(path, "*"), typ.Elem(), outer)
		case reflect.Struct:
			if slices.Contains(outer, typ) {
				t.Fatalf("%s: %v contains itself", path, typ)
			}
			outer = append(outer, typ)
			before := len(lines)
			for i := range typ.NumField() {
				field := typ.Field(i)
				if !field.IsExported() && !field.Anonymous {
					continue
				}
				tag := field.Tag.Get("yaml")
				if tag == "" && !strings.Contains(string(field.Tag), ":") {
					tag = string(field.Tag)
				}
				if tag == "-" {
					continue
				}
				name, flags, _ := strings.Cut(tag, ",")
				if slices.Contains(strings.Split(flags, ","), "inline") {
					walk(path, field.Type, outer)
					continue
				}
				if name == "" {
					name = strings.ToLower(field.Name)
				}
				walk(key(path, name), field.Type, outer)
			}
			if len(lines) == before {
				lines = append(lines, path+" mapping")
			}
		default:
			t.Fatalf("%s: the walker does not know how yaml.v3 decodes %v", path, typ)
		}
	}
	walk("", root, nil)
	slices.Sort(lines)
	return lines
}

// fillYAMLValue sets every field reachable from v, so that yaml.v3 writes all
// of its keys: one item in each sequence and one key in each map.
func fillYAMLValue(t *testing.T, v reflect.Value) {
	t.Helper()
	switch v.Type() {
	case reflect.TypeFor[time.Time]():
		v.Set(reflect.ValueOf(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)))
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillYAMLValue(t, v.Elem())
	case reflect.Bool:
		v.SetBool(true)
	case reflect.String:
		v.SetString("x")
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		// A second, so that a duration is written as one.
		if v.OverflowInt(int64(time.Second)) {
			v.SetInt(1)
		} else {
			v.SetInt(int64(time.Second))
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Interface:
		if v.NumMethod() > 0 {
			t.Fatalf("cannot fill a %v", v.Type())
		}
		v.Set(reflect.ValueOf("x"))
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillYAMLValue(t, v.Index(0))
	case reflect.Array:
		for i := range v.Len() {
			fillYAMLValue(t, v.Index(i))
		}
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			t.Fatalf("map %v: keys are not strings", v.Type())
		}
		elem := reflect.New(v.Type().Elem()).Elem()
		fillYAMLValue(t, elem)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.ValueOf(mapKey).Convert(v.Type().Key()), elem)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillYAMLValue(t, v.Field(i))
			}
		}
	default:
		t.Fatalf("cannot fill a %v", v.Type())
	}
}

// mapKey is the key fillYAMLValue puts in a map; nodeKeyPaths reads it as *.
const mapKey = "any-key"

// nodeKeyPaths lists the key paths of a decoded YAML document as the walker
// writes them.
func nodeKeyPaths(n *yaml.Node, path string, out *[]string) {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			nodeKeyPaths(c, path, out)
		}
	case yaml.MappingNode:
		if len(n.Content) == 0 {
			*out = append(*out, path)
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			name := n.Content[i].Value
			if name == mapKey {
				name = "*"
			}
			if path != "" {
				name = path + "." + name
			}
			nodeKeyPaths(n.Content[i+1], name, out)
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			nodeKeyPaths(c, path+"[]", out)
		}
	default:
		*out = append(*out, path)
	}
}
