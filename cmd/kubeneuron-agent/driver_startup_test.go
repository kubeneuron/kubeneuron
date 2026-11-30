// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
)

func TestRequiredDriverMissingStopsAgent(t *testing.T) {
	const driverPath = "KUBENEURON_TEST_MISSING_SMI"
	if path := os.Getenv(driverPath); path != "" {
		os.Args = []string{"kubeneuron-agent", "--require-real-driver", "--nvidia-smi", path}
		main()
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRequiredDriverMissingStopsAgent$")
	cmd.Env = append(os.Environ(), driverPath+"="+filepath.Join(t.TempDir(), "nvidia-smi"))
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != inventory.ExitSMIMissing {
		t.Fatalf("agent with missing NVIDIA tooling: got %v, want exit %d: %s", err, inventory.ExitSMIMissing, output)
	}
}
