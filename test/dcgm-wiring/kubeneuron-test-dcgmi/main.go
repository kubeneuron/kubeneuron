// SPDX-License-Identifier: Apache-2.0

// Command kubeneuron-test-dcgmi is our test double of the dcgmi client.
// hack/kind-dcgm-wiring.sh copies it into a kind node's
// spec.agent.hostTooling.binDir, under its own name, and points dcgmiPath at
// it.
//
// It is our own program, not NVIDIA's: it talks to no DCGM host engine and
// tests no GPU. It answers the commands the agent runs, in the forms the
// agent sends them:
//
//	kubeneuron-test-dcgmi --version
//	kubeneuron-test-dcgmi discovery [--host <endpoint>] -l
//	kubeneuron-test-dcgmi dmon [--host <endpoint>] -e 66 -c 3
//	kubeneuron-test-dcgmi diag --help
//	kubeneuron-test-dcgmi diag [--host <endpoint>] -r <level> [-j]
//
// --version names a version no DCGM release has, dcgm-0.0.1-kubeneuron-test
// once the agent normalizes it, so a profile that pins it can only be
// satisfied by this double. Discovery finds one GPU, as the synthetic
// nvidia-smi does, with its UUID. dmon gives that GPU's persistence mode,
// DCGM's field 66, as on: 1, which the synthetic nvidia-smi does not answer
// at all. With -j, diag prints its result as JSON in the layout of
// DCGM 4, with our own text. Anything else, such as --host before the
// subcommand, is refused.
//
// Every call, refused or not, is appended to the file calls in the double's
// directory, one call per line with its arguments. The file mode there holds
// words that change the answers:
//
//	fail         a diag fails: its memory test fails with an error code
//	             other than persistence mode's
//	persistence  a diag fails: its software test fails with DCGM's error
//	             code for persistence mode, 29, alone
//	rejectparam  refuse the persistence-mode diagnostic parameter
//	helpexit     the diag help is printed as usual and exits with status 1
//	nojson       the diag help does not list --json, and -j is refused, as
//	             with a client older than -j
//	pmoff        dmon gives persistence mode as off: 0
//	pmna         dmon gives persistence mode as N/A
//
// The directory is /var/lib/kube-neuron/kubeneuron-test-dcgmi: the agent's
// state directory is the same host path inside its container, so the harness
// reads and writes these files on the node, and an uninstall that deletes the
// agent's data removes them. A call that cannot be recorded fails, so a check
// of the record never passes on a call it missed.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Version is what --version prints, in the form dcgmi prints it.
const Version = "0.0.1-kubeneuron-test"

// UUID is the GPU's UUID, as the synthetic nvidia-smi of
// test/replacement/smi gives it.
const UUID = "GPU-00000000-0000-4000-8000-000000000124"

const persistenceOption = "software.require_persistence_mode=false"

var level = regexp.MustCompile(`^[0-9]+$`)

func main() {
	dir := os.Getenv("KUBENEURON_TEST_DCGMI_DIR")
	if dir == "" {
		dir = "/var/lib/kube-neuron/kubeneuron-test-dcgmi"
	}
	os.Exit(run(dir, os.Args[1:], os.Stdout, os.Stderr))
}

func run(dir string, args []string, stdout, stderr io.Writer) int {
	if err := record(dir, args); err != nil {
		_, _ = fmt.Fprintf(stderr, "kubeneuron-test-dcgmi: cannot record the call: %v\n", err)
		return 3
	}
	command, rest := "", args
	if len(args) > 0 {
		command, rest = args[0], args[1:]
	}
	host := len(rest) >= 2 && rest[0] == "--host" && rest[1] != ""
	if host {
		rest = rest[2:]
	}
	excludePersistence := command == "diag" && len(rest) == 5 && rest[0] == "-r" && rest[1] == "1" &&
		rest[2] == "-j" && rest[3] == "-p" && rest[4] == persistenceOption
	if excludePersistence {
		rest = rest[:3]
	}
	switch {
	case command == "--version" && len(rest) == 0 && !host:
		_, _ = fmt.Fprintf(stdout, "kubeneuron-test-dcgmi version: %s\n", Version)
		return 0
	case command == "discovery" && len(rest) == 1 && rest[0] == "-l":
		_, _ = fmt.Fprint(stdout, discovery)
		return 0
	case command == "dmon" && strings.Join(rest, " ") == "-e 66 -c 3":
		mode, err := readMode(dir)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "kubeneuron-test-dcgmi: cannot read the mode: %v\n", err)
			return 3
		}
		value := "1"
		if mode["pmoff"] {
			value = "0"
		}
		if mode["pmna"] {
			value = "N/A"
		}
		_, _ = fmt.Fprint(stdout, "#Entity         PMMOD        \nID                           \n")
		for range 3 {
			_, _ = fmt.Fprintf(stdout, "GPU 0           %-13s\n", value)
		}
		return 0
	case command == "diag" && len(rest) == 1 && rest[0] == "--help" && !host:
		mode, err := readMode(dir)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "kubeneuron-test-dcgmi: cannot read the mode: %v\n", err)
			return 3
		}
		_, _ = fmt.Fprintln(stdout, "Usage: kubeneuron-test-dcgmi diag [--host <endpoint>] -r <level>")
		if !mode["nojson"] {
			_, _ = fmt.Fprintln(stdout, "  -j, --json  Print the result as JSON")
		}
		if mode["helpexit"] {
			return 1
		}
		return 0
	case command == "diag" && (len(rest) == 2 || len(rest) == 3 && rest[2] == "-j") && rest[0] == "-r" && level.MatchString(rest[1]):
		mode, err := readMode(dir)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "kubeneuron-test-dcgmi: cannot read the mode: %v\n", err)
			return 3
		}
		asJSON := len(rest) == 3
		if asJSON && mode["nojson"] {
			break
		}
		if excludePersistence {
			if mode["rejectparam"] {
				break
			}
			delete(mode, "persistence")
		}
		fail := mode["fail"] || mode["persistence"]
		if asJSON {
			_, _ = stdout.Write(diagJSON(rest[1], mode))
		} else if fail {
			_, _ = fmt.Fprintf(stdout, "Diagnostic level %s: Fail (kubeneuron-test-dcgmi: the failure was asked for, no GPU was tested)\n", rest[1])
		} else {
			_, _ = fmt.Fprintf(stdout, "Diagnostic level %s: Pass (kubeneuron-test-dcgmi: no GPU was tested)\n", rest[1])
		}
		if fail {
			return 1
		}
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "kubeneuron-test-dcgmi: unsupported arguments %q\n", args)
	return 2
}

// discovery is what discovery -l prints, in the layout of DCGM 4.
var discovery = `1 GPU found (Active).
+--------+----------------------------------------------------------------------+
| GPU ID | Device Information                                                   |
+--------+----------------------------------------------------------------------+
| 0      | Name: Tesla T4                                                       |
|        | PCI Bus ID: 00000000:00:1E.0                                         |
|        | Device UUID: ` + UUID + `                             |
+--------+----------------------------------------------------------------------+
0 NvSwitches found.
+-----------+
| Switch ID |
+-----------+
+-----------+
`

// readMode reads the words of the mode file; no file is no words.
func readMode(dir string) (map[string]bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "mode"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	mode := map[string]bool{}
	for _, word := range strings.Fields(string(data)) {
		mode[word] = true
	}
	return mode, nil
}

type diagTest struct {
	Name    string       `json:"name"`
	Results []diagResult `json:"results"`
	Summary struct {
		Status string `json:"status"`
	} `json:"test_summary"`
}

type diagResult struct {
	EntityGroup   string        `json:"entity_group"`
	EntityGroupID int           `json:"entity_group_id"`
	EntityID      int           `json:"entity_id"`
	Status        string        `json:"status"`
	Warnings      []diagWarning `json:"warnings,omitempty"`
	Info          []string      `json:"info,omitempty"`
}

type diagWarning struct {
	ErrorCategory int    `json:"error_category"`
	ErrorID       int    `json:"error_id"`
	ErrorSeverity int    `json:"error_severity"`
	Warning       string `json:"warning"`
}

// Serial is the made-up serial number the double gives its GPU, as DCGM 4
// does in entity_groups; KubeNeuron must keep it nowhere.
const Serial = "KNTEST-DOUBLE-SERIAL-0001"

// diagJSON is the double's result in the layout of `dcgmi diag -j` from
// DCGM 4: a software and a memory test on one GPU, and the GPU's serial
// number.
func diagJSON(level string, mode map[string]bool) []byte {
	test := func(name string, fail bool, code int) diagTest {
		t := diagTest{Name: name}
		r := diagResult{EntityGroup: "GPU", EntityGroupID: 1, Status: "Pass",
			Info: []string{"kubeneuron-test-dcgmi: level " + level + ", no GPU was tested"}}
		if fail {
			r.Status = "Fail"
			r.Warnings = []diagWarning{{ErrorCategory: 1, ErrorID: code, ErrorSeverity: 1,
				Warning: "kubeneuron-test-dcgmi: the failure was asked for, no GPU was tested"}}
		}
		t.Results, t.Summary.Status = []diagResult{r}, r.Status
		return t
	}
	type category struct {
		Category string     `json:"category"`
		Tests    []diagTest `json:"tests"`
	}
	out, err := json.MarshalIndent(map[string]any{
		"DCGM Diagnostic": map[string]any{"test_categories": []category{
			{Category: "Deployment", Tests: []diagTest{test("software", mode["persistence"], 29)}},
			{Category: "Hardware", Tests: []diagTest{test("memory", mode["fail"], 1)}},
		}},
		"entity_groups": []map[string]any{{"entity_group": "GPU", "entity_group_id": 1,
			"entities": []map[string]any{{"entity_id": 0, "serial_num": Serial}}}},
		"metadata": map[string]string{"version": Version},
	}, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(out, '\n')
}

func record(dir string, args []string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, strings.Join(args, " ")); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
