// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"math"
	"os"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
)

// terminationLog is where the kubelet reads why a container ended, for
// kubectl describe pod to show.
const terminationLog = "/dev/termination-log"

// recordTermination writes why the controller ends where the kubelet reads
// it. Outside a Pod the file does not exist and nothing is written.
func recordTermination(path, why string) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.WriteString(why)
}

// storeOpenFailed is the termination message when the SQLite store did not
// open for a reason other than space. The cause is SQLite's or the file
// system's text, so it goes to the log only. The operator recognises this
// sentence word for word (internal/operator/controller_readiness.go).
const storeOpenFailed = "could not open the workflow store; the log of the stopped controller has the cause " +
	"(kubectl logs --previous). If the volume filled up during a migration, enlarge it (spec.workflowStore.sqlite.size)"

// storeOpenFailure returns why the SQLite store did not open, for the
// termination message, and the error the controller ends with. For want of
// space both are the sizes and what to do; otherwise the message is a fixed
// sentence and the error, which the log keeps, has the cause.
func storeOpenFailure(err error) (string, error) {
	var short *sqlite.NotEnoughSpaceError
	if errors.As(err, &short) {
		why := notEnoughSpace(short)
		return why, errors.New(why)
	}
	return storeOpenFailed, fmt.Errorf("opening store: %w", err)
}

// notEnoughSpace says what a store refused for want of free space needs.
func notEnoughSpace(e *sqlite.NotEnoughSpaceError) string {
	return "not enough free space to migrate the workflow store: the migration needs about " + roundSize(e.Need, true) +
		", the volume has " + roundSize(e.Free, false) + " free. The store is unchanged. " +
		"Enlarge the volume (spec.workflowStore.sqlite.size) or set the previous images again"
}

// roundSize writes b in GiB to a tenth, or in MiB under one GiB, rounded up
// for a need and down for what there is.
func roundSize(b uint64, up bool) string {
	round := math.Floor
	if up {
		round = math.Ceil
	}
	if b < 1<<30 {
		return fmt.Sprintf("%.0f MiB", round(float64(b)/(1<<20)))
	}
	return fmt.Sprintf("%.1f GiB", round(float64(b)/(1<<30)*10)/10)
}
