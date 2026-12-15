// SPDX-License-Identifier: Apache-2.0

// Package diagredact removes GPU serial numbers from the output of a DCGM
// diagnostic before it is kept anywhere: the agent's action journal, the
// result it posts and the controller's store, and so a backup of the store.
//
// A serial number is recognised by its name, not by its shape. In the JSON
// of `dcgmi diag -j` it is the value of a member whose key contains "serial"
// in any case: entity_groups[].entities[].serial_num in DCGM 4 and the "GPU
// Device Serials" member of DCGM 3, whose every string or number below is
// removed. In text, and in JSON that cannot be read, a quoted key containing
// "serial", a line naming a serial before ':' or '=', and the cells after a
// table cell naming one have their values removed. A removed value of
// sweepMinLen bytes or more is then removed wherever else it appears. More is
// removed rather than less: the outcome of the diagnostic is read from the
// original output, never from this one. GPU UUIDs and other identifiers are
// left as they are.
//
// The output of an operator's own script is not swept: see KeyedOnly.
package diagredact

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Removed replaces each value recognised as a serial number.
const Removed = "[removed]"

// Withheld replaces the whole output when removal could not finish.
const Withheld = "[output withheld: serial numbers could not be removed]"

// MaxJSONBytes bounds the output whose JSON is parsed. A larger output is
// handled by the text rules only.
const MaxJSONBytes = 4 << 20

// sweepMinLen is the shortest removed value that is also removed wherever
// else it appears. A shorter value such as "0" or "N/A" would cut into
// unrelated text.
const sweepMinLen = 6

// Mode is how far a removal reaches.
type Mode int

const (
	// Sweep removes each value on a line or under a key that names a
	// serial, and that value wherever else it appears in the output.
	Sweep Mode = iota
	// KeyedOnly removes only the value on a line or under a key that names
	// a serial. An operator's script prints what its author chose: a value
	// such as "enabled" after "Serial console:" must not blank that word
	// across the whole output.
	KeyedOnly
)

// ModeFor is the mode for an action's output and error: KeyedOnly for the
// operator's own scripts, Sweep for every other action, whose text is a
// tool's.
func ModeFor(action types.ActionType) Mode {
	switch action {
	case types.ActionRunScript, types.ActionDriverReload, types.ActionDriverReinstall:
		return KeyedOnly
	default:
		return Sweep
	}
}

// Bytes returns out with every value recognised as a serial number replaced
// by Removed. It never fails: if removal cannot finish, the whole output is
// replaced by Withheld.
func Bytes(out []byte) []byte {
	return Sweep.Bytes(out)
}

// Bytes is the package's Bytes in mode m.
func (m Mode) Bytes(out []byte) (redacted []byte) {
	if len(out) == 0 {
		return out
	}
	defer func() {
		if recover() != nil {
			redacted = []byte(Withheld)
		}
	}()
	var values []string
	var b bytes.Buffer
	start := -1
	if len(out) <= MaxJSONBytes {
		start = jsonStart(out)
	}
	if start >= 0 {
		var spans []span
		var ok bool
		var end int
		if end, spans, ok = jsonSpans(out[start:]); ok {
			end += start
			b.Write(redactText(out[:start], &values))
			b.Write(replaceSpans(out[start:end], spans, &values))
			b.Write(redactText(out[end:], &values))
		} else {
			start = -1
		}
	}
	if start < 0 {
		b.Write(redactText(out, &values))
	}
	result := b.Bytes()
	if m == KeyedOnly {
		return result
	}
	for _, v := range sweepValues(values) {
		result = bytes.ReplaceAll(result, []byte(v), []byte(Removed))
	}
	for _, v := range sweepValues(values) {
		if bytes.Contains(result, []byte(v)) {
			return []byte(Withheld)
		}
	}
	return result
}

// String is Bytes for a string.
func String(s string) string {
	return Sweep.String(s)
}

// String is Bytes in mode m for a string.
func (m Mode) String(s string) string {
	if s == "" {
		return s
	}
	return string(m.Bytes([]byte(s)))
}

func sweepValues(values []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		// A value the marker holds is what an earlier pass left.
		if len(v) < sweepMinLen || strings.Contains(Removed, v) || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	// Longest first, so a value that holds another is removed whole.
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// jsonStart is where the JSON starts: the first line that opens an object,
// the rule the diagnostic reader uses.
func jsonStart(out []byte) int {
	for i := 0; i < len(out); i++ {
		if (i == 0 || out[i-1] == '\n') && out[i] == '{' {
			return i
		}
	}
	return -1
}

// span is the byte range of one scalar value in the JSON, quotes included.
type span struct {
	start, end int
	value      string
}

var errNotJSON = errors.New("not one JSON value")

// jsonSpans reads one JSON value from the start of data and returns where it
// ends and the spans of the values under a key that names a serial.
func jsonSpans(data []byte) (int, []span, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var spans []span
	// Each open container: whether it is an object, whether the next string
	// in it is a key, and whether everything in it is a serial's value.
	type frame struct{ object, wantKey, serial bool }
	var stack []frame
	pendingSerial := false // the key just read names a serial
	err := func() error {
		for {
			before := dec.InputOffset()
			tok, err := dec.Token()
			if err == io.EOF {
				return errNotJSON
			}
			if err != nil {
				return err
			}
			inSerial := len(stack) > 0 && stack[len(stack)-1].serial
			switch t := tok.(type) {
			case json.Delim:
				switch t {
				case '{', '[':
					serial := pendingSerial || inSerial
					pendingSerial = false
					stack = append(stack, frame{object: t == '{', wantKey: t == '{', serial: serial})
				case '}', ']':
					stack = stack[:len(stack)-1]
					if len(stack) == 0 {
						return nil
					}
					if top := &stack[len(stack)-1]; top.object {
						top.wantKey = true
					}
				}
				continue
			}
			if len(stack) == 0 {
				return errNotJSON
			}
			top := &stack[len(stack)-1]
			if top.object && top.wantKey {
				key, _ := tok.(string)
				pendingSerial = namesSerial(key)
				top.wantKey = false
				continue
			}
			if top.object {
				top.wantKey = true
			}
			if pendingSerial || inSerial {
				s := scalarSpan(data, int(before), int(dec.InputOffset()))
				switch v := tok.(type) {
				case string:
					s.value = v
				case json.Number:
					s.value = string(v)
				default: // a bool or null says nothing
					pendingSerial = false
					continue
				}
				spans = append(spans, s)
			}
			pendingSerial = false
		}
	}()
	if err != nil {
		return 0, nil, false
	}
	return int(dec.InputOffset()), spans, true
}

// scalarSpan finds the token between from and to: past the separators and
// spaces the decoder does not return.
func scalarSpan(data []byte, from, to int) span {
	for from < to {
		switch data[from] {
		case ' ', '\t', '\r', '\n', ':', ',':
			from++
			continue
		}
		break
	}
	return span{start: from, end: to}
}

func replaceSpans(data []byte, spans []span, values *[]string) []byte {
	var b bytes.Buffer
	last := 0
	for _, s := range spans {
		b.Write(data[last:s.start])
		// A number becomes a string: the value is gone either way.
		b.WriteString(`"` + Removed + `"`)
		addValue(values, s.value)
		last = s.end
	}
	b.Write(data[last:])
	return b.Bytes()
}

// addValue keeps a removed value for the sweep, and the value without the
// quotes and punctuation a text rule may have taken with it.
func addValue(values *[]string, v string) {
	*values = append(*values, v, strings.Trim(v, "\"',;:{}[]() \t"))
}

func namesSerial(s string) bool {
	return strings.Contains(strings.ToLower(s), "serial")
}

// redactText applies the text rules: quoted keys across the whole text, so
// an object that spans lines is covered, then the line rules on each line
// that the first pass did not already mark.
func redactText(text []byte, values *[]string) []byte {
	if len(text) == 0 || !namesSerial(string(text)) {
		return text
	}
	s := redactQuotedKeys(string(text), values)
	lines := strings.SplitAfter(s, "\n")
	for i, line := range lines {
		if namesSerial(line) && !strings.Contains(line, Removed) {
			lines[i] = redactLine(line, values)
		}
	}
	return []byte(strings.Join(lines, ""))
}

func redactLine(line string, values *[]string) string {
	body := strings.TrimRight(line, "\r\n")
	eol := line[len(body):]
	lower := strings.ToLower(body)
	at := strings.Index(lower, "serial")
	if strings.Contains(body, "|") {
		cells := strings.Split(body, "|")
		named := false
		for i, cell := range cells {
			if named {
				if v := strings.TrimSpace(cell); v != "" && strings.Trim(v, "-=+ ") != "" {
					addValue(values, v)
					cells[i] = strings.Replace(cell, v, Removed, 1)
				}
				continue
			}
			named = namesSerial(cell)
			if named {
				// A value in the naming cell itself, after ':' or '='.
				if sep := strings.IndexAny(cell[strings.Index(strings.ToLower(cell), "serial"):], ":="); sep >= 0 {
					off := strings.Index(strings.ToLower(cell), "serial") + sep + 1
					if v := strings.TrimSpace(cell[off:]); v != "" {
						addValue(values, v)
						cells[i] = cell[:off] + strings.Replace(cell[off:], v, Removed, 1)
					}
				}
			}
		}
		return strings.Join(cells, "|") + eol
	}
	if sep := strings.IndexAny(body[at:], ":="); sep >= 0 {
		off := at + sep + 1
		if v := strings.TrimSpace(body[off:]); v != "" {
			addValue(values, v)
			return body[:off] + strings.Replace(body[off:], v, Removed, 1) + eol
		}
	}
	return line
}

// redactQuotedKeys handles "key": value pairs in JSON that could not be read
// whole: a key naming a serial has its scalar value, or every string or
// number in its object or array, removed.
func redactQuotedKeys(line string, values *[]string) string {
	var b strings.Builder
	i := 0
	for i < len(line) {
		if line[i] != '"' {
			b.WriteByte(line[i])
			i++
			continue
		}
		end := stringEnd(line, i)
		key := line[i:end]
		b.WriteString(key)
		i = end
		if !namesSerial(key) {
			continue
		}
		j := i
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j >= len(line) || line[j] != ':' {
			continue
		}
		j++
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		b.WriteString(line[i:j])
		i = j
		if i >= len(line) {
			break
		}
		if line[i] == '{' || line[i] == '[' {
			end := containerEnd(line, i)
			b.WriteString(redactContainer(line[i:end], values))
			i = end
			continue
		}
		end = scalarEnd(line, i)
		if v := strings.Trim(line[i:end], `"`); v != "" {
			addValue(values, v)
			b.WriteString(`"` + Removed + `"`)
		} else {
			b.WriteString(line[i:end])
		}
		i = end
	}
	return b.String()
}

// stringEnd is the index after the string that starts at the quote at i, or
// the end of its line for a string that is not closed.
func stringEnd(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		case '\n':
			return j // a JSON string never holds a newline
		}
	}
	return len(s)
}

func scalarEnd(s string, i int) int {
	if s[i] == '"' {
		return stringEnd(s, i)
	}
	j := i
	for j < len(s) && !strings.ContainsRune(",}] \t\r\n", rune(s[j])) {
		j++
	}
	return j
}

// containerEnd is the index after the object or array that opens at i, or
// the end of s when it is not closed there.
func containerEnd(s string, i int) int {
	depth := 0
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '"':
			j = stringEnd(s, j) - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return j + 1
			}
		}
	}
	return len(s)
}

// redactContainer removes every string or number value in an object or
// array; keys stay.
func redactContainer(s string, values *[]string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == '"':
			end := stringEnd(s, i)
			j := end
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			if j < len(s) && s[j] == ':' {
				b.WriteString(s[i:end]) // a key
			} else {
				if v := strings.Trim(s[i:end], `"`); v != "" {
					addValue(values, v)
				}
				b.WriteString(`"` + Removed + `"`)
			}
			i = end
		case c == '-' || (c >= '0' && c <= '9'):
			end := scalarEnd(s, i)
			addValue(values, s[i:end])
			b.WriteString(`"` + Removed + `"`)
			i = end
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}
