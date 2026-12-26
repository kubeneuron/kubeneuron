// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// FuzzSignalFromAlert maps alerts whose labels and annotations the fuzzer
// chooses, as whoever can post to the webhook chooses them. Whatever they
// are, a signal comes only from a firing alert of a mapped rule, and it
// carries a known class and severity, the alert's own target labels, and
// evidence limited to the annotations of the shipped rules: each at most
// maxAlertEvidence bytes, cut on a rune boundary, and still valid UTF-8 when
// the annotation was.
func FuzzSignalFromAlert(f *testing.F) {
	f.Add("firing", "GpuDoubleBitEccVolatile", "critical", "0", "gpu-node-1", "", "", "GPU-1", "Double-bit ECC error", "", "https://runbooks.example/ecc")
	f.Add("firing", "GpuTempCritical", "emergency", "-1", "", "n1", "", "", "", "", "")
	f.Add("firing", "GpuExporterDown", "", "x", "", "", "10.0.0.1:9400", "", strings.Repeat("é", maxAlertEvidence), "", "")
	f.Add("firing", "KubeNeuronAgentDown", "info", "99999999999999999999", "", "", "[2001:db8::1]:9400", "", "", strings.Repeat("x", maxAlertEvidence+1), "")
	f.Add("resolved", "GpuPowerBrake", "info", "3", "n1", "", "", "", "", "", "")
	f.Add("firing", "GpuPowerBrake", "info", "4294967296", "n1", "", "", "GPU-\x00", "", "", "")
	f.Add("firing", "GpuPowerBrake", "info", "-4294967296", "n1", "", "", strings.Repeat("G", maxEventDevice+1), "", "", "")
	f.Add("firing", "SomethingElse", "warning", "", "n1", "", "", "", "", "", "")
	f.Fuzz(func(t *testing.T, status, alertname, severity, gpu, node, hostname, instance, uuid, summary, description, runbook string) {
		annotations := map[string]string{"summary": summary, "description": description, "runbook_url": runbook}
		a := Alert{
			Status: status,
			Labels: map[string]string{
				"alertname": alertname, "severity": severity, "gpu": gpu,
				"node": node, "Hostname": hostname, "instance": instance, "UUID": uuid,
			},
			Annotations: map[string]string{
				"summary": summary, "description": description, "runbook_url": runbook,
				// An annotation no shipped rule writes is never kept.
				"injected": summary + description,
			},
			StartsAt: time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC),
		}

		sig, ok := SignalFromAlert(a)
		class, mapped := alertClassMap[alertname]
		if ok != (status == "firing" && mapped) {
			t.Fatalf("status %q, alertname %q: mapped = %v", status, alertname, ok)
		}
		if !ok {
			return
		}
		if sig.Class != class || sig.Source != types.SourceAlertmanager || !sig.ObservedAt.Equal(a.StartsAt) {
			t.Fatalf("signal = %+v, want class %s from the alert path observed at %s", sig, class, a.StartsAt)
		}

		wantSeverity := types.SeverityWarning
		if candidate := types.Severity(severity); validSeverity(candidate) {
			wantSeverity = candidate
		}
		if sig.Severity != wantSeverity {
			t.Fatalf("severity label %q: severity = %q, want %q", severity, sig.Severity, wantSeverity)
		}

		wantIndex, wantKnown := 0, false
		if n, err := strconv.Atoi(gpu); err == nil && n == int(int32(n)) {
			wantIndex, wantKnown = n, n >= 0
		}
		if sig.GPUIndexKnown() != wantKnown {
			t.Fatalf("gpu label %q: index known = %v, want %v", gpu, sig.GPUIndexKnown(), wantKnown)
		}
		wantUUID := uuid
		if len(uuid) > maxEventDevice || strings.Contains(uuid, "\x00") {
			wantUUID = ""
		}
		wantNode := instance
		if host, _, err := net.SplitHostPort(instance); err == nil {
			wantNode = host
		}
		for _, label := range []string{hostname, node} {
			if label != "" {
				wantNode = label
			}
		}
		if sig.Target.Node != wantNode || sig.Target.GPUUUID != wantUUID || sig.Target.GPUIndex != wantIndex || sig.Target.PCIAddr != "" {
			t.Fatalf("target = %+v, want node %q, UUID %q, index %d", sig.Target, wantNode, wantUUID, wantIndex)
		}

		if sig.Evidence["alertname"] != alertname {
			t.Fatalf("evidence alertname = %q, want %q", sig.Evidence["alertname"], alertname)
		}
		for key, kept := range sig.Evidence {
			if key == "alertname" {
				continue
			}
			annotation, shipped := annotations[key]
			if !shipped {
				t.Fatalf("evidence keeps annotation %q, which no shipped rule writes", key)
			}
			if annotation == "" || len(kept) > maxAlertEvidence+len("…") {
				t.Fatalf("evidence %s = %d bytes from a %d-byte annotation", key, len(kept), len(annotation))
			}
			if kept == annotation {
				continue
			}
			cut, clipped := strings.CutSuffix(kept, "…")
			if !clipped || len(annotation) <= maxAlertEvidence || !strings.HasPrefix(annotation, cut) {
				t.Fatalf("evidence %s = %q, want the annotation or a prefix of it ending in …", key, kept)
			}
			if utf8.ValidString(annotation) && (!utf8.ValidString(kept) || len(cut) <= maxAlertEvidence-utf8.UTFMax) {
				t.Fatalf("evidence %s = %q: a valid annotation must be cut on the last rune boundary", key, kept)
			}
		}
		for key, annotation := range annotations {
			if annotation != "" && sig.Evidence[key] == "" {
				t.Fatalf("annotation %s is not in the evidence", key)
			}
		}
	})
}
