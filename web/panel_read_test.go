// SPDX-License-Identifier: Apache-2.0

package web

import (
	"bytes"
	"os/exec"
	"testing"
)

// Exercise the embedded panel through sign-in, navigation and the periodic
// refresh. The driver supplies the API responses and the browser clock.
func TestPanelReadStates(t *testing.T) {
	page, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	node := lookNode(t, "the panel is not run")
	for _, driver := range []string{"panel_read.js", "panel_sections.js", "panel_parts.js"} {
		t.Run(driver, func(t *testing.T) {
			cmd := exec.Command(node, "testdata/"+driver)
			cmd.Stdin = bytes.NewReader(page)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("panel reads: %v\n%s", err, out)
			}
		})
	}
}
