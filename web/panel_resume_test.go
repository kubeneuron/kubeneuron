// SPDX-License-Identifier: Apache-2.0

package web

import (
	"reflect"
	"testing"
)

// The panel sends the actor of a resume in a header: the request line, which
// a proxy or an ingress may log, carries no name, and the DELETE no body.
func TestPanelSendsTheResumeActorInAHeader(t *testing.T) {
	var got [][3]string
	panelScript(t, []string{"api", "actor", "setPause"}, `
const me = {actor: "Ann Lee/ops"};
const calls = [];
globalThis.fetch = async (path, opts) => { calls.push([opts.method + " " + path, opts.headers["X-KubeNeuron-Actor"] ?? "", opts.body ?? ""]); return {ok: true, status: 204, headers: new Map()}; };
const toast = () => {}, tick = async () => {}, sessionEnded = () => {}, decidedHeaders = () => null;
(async () => {
  await setPause(true);
  await setPause(false);
  process.stdout.write(JSON.stringify(calls));
})();
`, nil, &got)
	want := [][3]string{
		{"POST /api/v1/pause", "", `{"actor":"Ann Lee/ops"}`},
		{"DELETE /api/v1/pause", "Ann%20Lee%2Fops", ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requests %q, want %q", got, want)
	}
}
