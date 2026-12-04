// SPDX-License-Identifier: Apache-2.0

package web

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// requireNodeEnv set to 1 makes a missing node a test failure instead of a
// skip. CI sets it, so the panel tests cannot pass there without running.
const requireNodeEnv = "KUBENEURON_TEST_REQUIRE_NODE"

// lookNode returns the path of node. Without node the test is skipped, with
// why as the reason, or fails when requireNodeEnv is 1.
func lookNode(t testing.TB, why string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err == nil {
		return node
	}
	msg := "node is not installed"
	if why != "" {
		msg += "; " + why
	}
	if os.Getenv(requireNodeEnv) == "1" {
		t.Fatalf("%s, and %s=1 requires it", msg, requireNodeEnv)
	}
	t.Skip(msg)
	return ""
}

// TestLookNodeFailsWithoutNodeOnlyWhenRequired runs this test binary again
// with no node on the PATH: the child test is skipped, and with
// requireNodeEnv=1 it fails.
func TestLookNodeFailsWithoutNodeOnlyWhenRequired(t *testing.T) {
	if os.Getenv("KUBENEURON_TEST_LOOKNODE_CHILD") == "1" {
		lookNode(t, "child")
		return
	}
	run := func(require string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLookNodeFailsWithoutNodeOnlyWhenRequired$", "-test.v", "-test.count=1")
		cmd.Env = []string{"PATH=" + t.TempDir(), "KUBENEURON_TEST_LOOKNODE_CHILD=1", requireNodeEnv + "=" + require}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run("")
	if err != nil || !strings.Contains(out, "--- SKIP") || !strings.Contains(out, "node is not installed; child") {
		t.Fatalf("without %s: err %v, output:\n%s", requireNodeEnv, err, out)
	}
	out, err = run("1")
	if err == nil || !strings.Contains(out, "--- FAIL") || !strings.Contains(out, requireNodeEnv+"=1 requires it") {
		t.Fatalf("with %s=1: err %v, output:\n%s", requireNodeEnv, err, out)
	}
}
