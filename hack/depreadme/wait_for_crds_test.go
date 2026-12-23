// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var requestTimeoutRE = regexp.MustCompile(` --request-timeout=([0-9]+)s `)

// TestWaitForCRDs runs hack/wait-for-crds.sh, which the README's install
// commands call, with a fake kubectl. The fake answers each read of a CRD
// with the next line of a list: "-" is a CRD without conditions, "error" a
// read that fails. The last line repeats. The script waits a second between
// two reads of a CRD, so the time left bounds the timeout of each read.
func TestWaitForCRDs(t *testing.T) {
	const fake = `#!/usr/bin/env bash
echo "$2" >>"$FAKE_DIR/calls"
echo "$*" >>"$FAKE_DIR/args"
n=$(grep -cx "$2" "$FAKE_DIR/calls")
answer=$(printf '%s\n' $FAKE_ANSWERS | sed -n "${n}p")
[[ -n $answer ]] || answer=${FAKE_ANSWERS##* }
case $answer in
error) echo 'Error from server (Forbidden)' >&2; exit 1 ;;
-) ;;
*) printf '%s' "$answer" ;;
esac
`
	for _, tc := range []struct {
		name, seconds, answers string
		wantCode               int
		wantErr, wantCalls     string
	}{
		{"established after no conditions and False", "30", "- False True", 0,
			"", "crd/a crd/a crd/a crd/b crd/b crd/b"},
		{"a failed read stops at once", "30", "error True", 1,
			"could not read crd/a while waiting for Established\n", "crd/a"},
		{"a later failed read stops at once", "30", "- error True", 1,
			"could not read crd/a while waiting for Established\n", "crd/a crd/a"},
		{"never established", "2", "False", 1,
			"timed out waiting for crd/a to become Established\n", ""},
		{"one deadline for all CRDs", "7", "False False False False True", 1,
			"timed out waiting for crd/b to become Established\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fake), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "../wait-for-crds.sh", tc.seconds, "crd/a", "crd/b")
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_DIR="+dir, "FAKE_ANSWERS="+tc.answers)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			code := 0
			if err := cmd.Run(); err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatal(err)
				}
				code = exit.ExitCode()
			}
			if code != tc.wantCode || stderr.String() != tc.wantErr {
				t.Errorf("exit %d, stderr %q; want %d, %q", code, stderr.String(), tc.wantCode, tc.wantErr)
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(strings.Fields(string(calls)), " ")
			if tc.wantCalls != "" && got != tc.wantCalls {
				t.Errorf("reads %q, want %q", got, tc.wantCalls)
			}
			if strings.Contains(got, "crd/b") && strings.Contains(tc.wantErr, "crd/a") {
				t.Errorf("read crd/b after crd/a failed: %q", got)
			}
			args, err := os.ReadFile(filepath.Join(dir, "args"))
			if err != nil {
				t.Fatal(err)
			}
			left, err := strconv.Atoi(tc.seconds)
			if err != nil {
				t.Fatal(err)
			}
			prev := ""
			for _, line := range strings.Split(strings.TrimSpace(string(args)), "\n") {
				crd := strings.Fields(line)[1]
				if crd == prev {
					left--
				}
				prev = crd
				m := requestTimeoutRE.FindStringSubmatch(line)
				if m == nil {
					t.Fatalf("read without a request timeout: %q", line)
				}
				if n, err := strconv.Atoi(m[1]); err != nil || n < 1 || n > left {
					t.Errorf("request timeout %ss with at most %d s left: %q", m[1], left, line)
				}
			}
		})
	}
}
