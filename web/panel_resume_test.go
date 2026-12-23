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
	panelScript(t, []string{"panelRequest", "inSession", "api", "actor", "setPause"}, `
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

// A session signed in with the shared token has no actor of its own, so the
// controller needs the claimed one. When the header does not reach it, or the
// controller reads the query only, the panel names the actor once more in the
// query, as kubeneuronctl does; any other refusal is shown as it is.
func TestPanelResumeRetriesWithTheQueryOnlyOnTheNoActorRefusal(t *testing.T) {
	const wantsActor = "actor is required with the static operator token"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		marked bool
		calls  []string
		toast  string
	}{
		{"accepted", 204, "", true, []string{"DELETE /api/v1/pause token"}, "good Automation resumed"},
		{"no actor, legacy", 400, wantsActor + "\n", false, []string{"DELETE /api/v1/pause token", "DELETE /api/v1/pause?actor=token "}, "good Automation resumed"},
		{"no actor", 400, wantsActor + "\n", true, []string{"DELETE /api/v1/pause token", "DELETE /api/v1/pause?actor=token "}, "good Automation resumed"},
		{"proxy", 400, wantsActor + " private", false, []string{"DELETE /api/v1/pause token"}, "bad HTTP 400"},
		{"other 400", 400, "X-KubeNeuron-Actor is not path-escaped\n", true, []string{"DELETE /api/v1/pause token"}, "bad X-KubeNeuron-Actor is not path-escaped"},
		{"same text, other status", 403, wantsActor + "\n", true, []string{"DELETE /api/v1/pause token"}, "bad " + wantsActor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got struct {
				Calls  []string `json:"calls"`
				Toasts []string `json:"toasts"`
			}
			panelScript(t, []string{"panelRequest", "inSession", "api", "actor", "setPause"}, `
const [status, body, marked] = JSON.parse(process.argv[1]);
const me = {actor: "", method: "static-token"};
const calls = [], toasts = [];
let first = true;
globalThis.fetch = async (path, opts) => {
  calls.push(opts.method + " " + path + " " + (opts.headers["X-KubeNeuron-Actor"] ?? ""));
  if(!first) return {ok: true, status: 204, headers: new Map()};
  first = false;
  const headers = new Map(marked ? [["KubeNeuron-Error", "v1"], ["Content-Type", "text/plain"]] : []);
  return {ok: status < 300, status, text: async () => body, headers};
};
const toast = (text, kind) => toasts.push(kind + " " + text), tick = async () => {}, sessionEnded = () => {}, decidedHeaders = () => null;
(async () => {
  await setPause(false);
  process.stdout.write(JSON.stringify({calls, toasts}));
})();
`, []any{tc.status, tc.body, tc.marked}, &got)
			if !reflect.DeepEqual(got.Calls, tc.calls) {
				t.Errorf("requests %q, want %q", got.Calls, tc.calls)
			}
			if !reflect.DeepEqual(got.Toasts, []string{tc.toast}) {
				t.Errorf("toasts %q, want %q", got.Toasts, []string{tc.toast})
			}
		})
	}
}
