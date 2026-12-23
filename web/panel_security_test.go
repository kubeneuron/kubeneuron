// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The panel's Content-Security-Policy runs only its one inline script, by
// digest, and applies only its one inline stylesheet: the page has no other
// script, no inline handler, no javascript: URL and no style attribute, in
// its markup or in the markup its script builds. The script styles elements
// only through their style property, which the policy does not restrict.
func TestPanelHasNoInlineCode(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if n := strings.Count(page, "<script"); n != 1 || !strings.Contains(page, "<script>") {
		t.Fatalf("%d script elements, want one inline <script>", n)
	}
	if n := strings.Count(page, "<style"); n != 1 || !strings.Contains(page, "<style>") {
		t.Fatalf("%d style elements, want one inline <style>", n)
	}
	for _, re := range []string{`(?i)<[a-z][^<>]*\son[a-z]+\s*=`, `(?i)<[a-z][^<>]*\sstyle\s*=`, `(?i)\sstyle=["']`, `(?i)setAttribute\(\s*["']style`, `(?i)javascript:`, `(?i)<link\b`, `(?i)\bsrc\s*=\s*["']?https?:`} {
		if m := regexp.MustCompile(re).FindString(page); m != "" {
			t.Errorf("panel has %q", m)
		}
	}
}

// A token is exchanged for a session: after a sign-in, by the form or with a
// token an older panel left in the tab, neither storage holds it and no
// request carries it but the exchange itself.
func TestPanelKeepsNoToken(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if strings.Contains(page, `"Authorization"`) || strings.Contains(page, `sessionStorage.setItem("kn-token"`) || strings.Contains(page, "localStorage") {
		t.Fatal("the panel sets an Authorization header or stores a token")
	}
	node := lookNode(t, "the sign-in is not run")
	script := `
const store = () => { const m = new Map(); return {getItem: k => m.has(k) ? m.get(k) : null, setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k), dump: () => [...m.entries()]}; };
const sessionStorage = store(), localStorage = store();
const els = {};
const $ = id => els[id] || (els[id] = {style:{}, textContent:"", value:""});
let me = {authenticated:false}, drawerRequest = 0;
const panelReads = new Map([["incidents", {}]]);
const latestIncidents = new Map();
let pendingRows = new Map(), readinessLoading = null, readinessAgain = false;
const requests = [];
let signedIn = false;
async function fetch(path, opts){
  opts = opts || {};
  requests.push({path, headers: opts.headers || {}, body: opts.body || ""});
  if(path === "/api/v1/session/token"){ signedIn = JSON.parse(opts.body).token === "the-token"; return {ok: signedIn, text: async () => "no"}; }
  if(path === "/api/v1/session") return {ok: true, json: async () => signedIn ? {authenticated:true, actor:"", method:"static-token", basic:true, sso:false} : {authenticated:false, basic:true, sso:false}};
  if(path === "/api/v1/expired") return {ok: false, status: 401, text: async () => "operator authentication failed"};
  return {ok: true, status: 200, json: async () => ({})};
}
let entered = 0;
function enterApp(){ entered++; }
function showLogin(){}
function hideDrawer(){}
` + panelFunction(t, page, "panelRequest") + "\n" + panelFunction(t, page, "boot") + "\n" + panelFunction(t, page, "signInWithToken") + "\n" + panelFunction(t, page, "saveToken") + "\n" + panelFunction(t, page, "actor") + "\n" + panelFunction(t, page, "api") + "\n" + panelFunction(t, page, "resetReads") + "\n" + panelFunction(t, page, "sessionEnded") + `
(async () => {
  const out = {};
  sessionStorage.setItem("kn-token", "the-token");
  await boot();
  out.migrated = {entered, session: sessionStorage.dump(), local: localStorage.dump(), actor: actor()};
  signedIn = false; entered = 0;
  $("token").value = "the-token";
  saveToken();
  await new Promise(r => setTimeout(r, 10));
  out.form = {entered, session: sessionStorage.dump(), local: localStorage.dump(), field: $("token").value};
  await api("/api/v1/incidents");
  out.requests = requests;
  try { await api("/api/v1/expired"); } catch(e){}
  out.ended = $("loginErr").textContent;
  out.reset = !me.authenticated && !panelReads.size && drawerRequest === 1;
  process.stdout.write(JSON.stringify(out));
})();
`
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct {
		Reset          bool
		Migrated, Form struct {
			Entered      int
			Session      [][]string
			Local        [][]string
			Actor, Field string
		}
		Ended    string
		Requests []struct {
			Path    string
			Headers map[string]string
			Body    string
		}
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.Migrated.Entered != 1 || len(got.Migrated.Session) != 0 || len(got.Migrated.Local) != 0 || got.Migrated.Actor != "token" {
		t.Fatalf("after the old tab's token: %+v", got.Migrated)
	}
	if got.Form.Entered != 1 || len(got.Form.Session) != 0 || len(got.Form.Local) != 0 || got.Form.Field != "" {
		t.Fatalf("after the form: %+v", got.Form)
	}
	if !got.Reset {
		t.Error("an expired session retained its authentication, pending reads or open drawer request")
	}
	if got.Ended != "Your session ended. Sign in again." {
		t.Fatalf("a request refused after the sign-in shows %q", got.Ended)
	}
	exchanges := 0
	for _, req := range got.Requests {
		if req.Path == "/api/v1/session/token" {
			exchanges++
			continue
		}
		if _, ok := req.Headers["Authorization"]; ok || strings.Contains(req.Body, "the-token") {
			t.Fatalf("request %s carries the token: %+v", req.Path, req)
		}
	}
	if exchanges != 2 {
		t.Fatalf("%d token exchanges, want 2: %+v", exchanges, got.Requests)
	}
}

// A token an older panel left in the tab is gone after every load, whatever
// the session request answers. It is exchanged only when there is no session.
func TestPanelDropsAKeptTokenOnEveryLoad(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node := lookNode(t, "the page load is not run")
	script := `
const els = {};
const $ = id => els[id] || (els[id] = {style:{}, textContent:"", value:""});
let me, kept, entered, login, exchanges, signedIn, session;
const sessionStorage = {getItem: k => k === "kn-token" ? kept : null, removeItem: k => { if(k === "kn-token") kept = null; }};
function enterApp(){ entered++; }
function showLogin(){ login++; }
async function panelRequest(path, opts){
  if(path === "/api/v1/session/token"){
    exchanges++;
    if(JSON.parse(opts.body).token !== "the-token") throw new Error("refused");
    signedIn = true;
    return null;
  }
  if(session === "fails" && !signedIn) throw new Error("no answer");
  return {authenticated: signedIn, basic:true, sso:false};
}
` + panelFunction(t, page, "boot") + "\n" + panelFunction(t, page, "signInWithToken") + `
(async () => {
  const out = {};
  for(const [name, answer, token] of [["valid", "valid", "the-token"], ["none", "none", "the-token"], ["refused", "none", "old-token"], ["fails", "fails", "the-token"], ["failsRefused", "fails", "old-token"]]){
    me = null; kept = token; entered = 0; login = 0; exchanges = 0; session = answer; signedIn = answer === "valid";
    await boot();
    out[name] = {gone: kept === null, entered, login, exchanges};
  }
  process.stdout.write(JSON.stringify(out));
})();
`
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	type result struct {
		Gone                      bool
		Entered, Login, Exchanges int
	}
	var got map[string]result
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for name, want := range map[string]result{
		"valid":        {Gone: true, Entered: 1},
		"none":         {Gone: true, Entered: 1, Exchanges: 1},
		"refused":      {Gone: true, Login: 1, Exchanges: 1},
		"fails":        {Gone: true, Entered: 1, Exchanges: 1},
		"failsRefused": {Gone: true, Login: 1, Exchanges: 1},
	} {
		if got[name] != want {
			t.Errorf("%s: %+v, want %+v", name, got[name], want)
		}
	}
}

// An action refused with a command to run instead keeps that command on the
// page, under the action; another refusal is a toast.
func TestPanelKeepsTheCommandForAnActionASessionCannotDo(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node := lookNode(t, "the refusal is not run")
	script := `
const els = {};
const $ = id => els[id] || (els[id] = {textContent:""});
const toasts = [];
function toast(msg){ toasts.push(msg); }
function prompt(){ return "sre"; }
async function freshAutonomyPlan(){ return {resource_version: 1}; }
async function loadAutonomy(){}
function operationKey(){ return "k"; }
function actor(){ return "token"; }
let answer = "";
async function api(){ const e = new Error(answer); e.status = 403; throw e; }
` + panelFunction(t, page, "actionRefused") + "\n" + panelFunction(t, page, "approveAutonomy") + `
(async () => {
  answer = "This action needs your own Kubernetes token. Run it with kubeneuronctl: kubeneuronctl autonomy approve <plan-id> --role <role>";
  await approveAutonomy("plan-1");
  const kept = $("autonomyNote").textContent;
  answer = "forbidden";
  await approveAutonomy("plan-1");
  process.stdout.write(JSON.stringify({kept, after: $("autonomyNote").textContent, toasts}));
})();
`
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct {
		Kept, After string
		Toasts      []string
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.HasSuffix(got.Kept, "kubeneuronctl autonomy approve <plan-id> --role <role>") || got.After != "" ||
		len(got.Toasts) != 1 || got.Toasts[0] != "forbidden" {
		t.Fatalf("got %+v", got)
	}
}

// The API and the sign-in forms can receive an error page from a proxy.
// A status phrase, a JSON parser error and an exception can all quote it.
func TestPanelOnlyShowsMarkedAPIRefusals(t *testing.T) {
	var got struct {
		Errors                    map[string]string
		Ended                     int
		Reads                     int
		Conflict, Decision, Actor string
	}
	panelScript(t, []string{"panelRequest", "api", "apiBytes", "decidedHeaders", "doLogin", "signInWithToken"}, `
const els = {}, $ = id => els[id] || (els[id] = {value:"", textContent:""});
const out = {errors:{}, ended:0, reads:0};
function sessionEnded(){ out.ended++; }
let me;
const proxy = "private proxy text";
const reply = (status, marker, type, body=proxy) => ({
  status, statusText:proxy, ok:status < 300,
  headers:new Map([["KubeNeuron-Error", marker], ["Content-Type", type],
    ["X-Approval-Conflict", "already-decided"], ["X-Approval-Decision", "approved"], ["X-Approval-Actor", "test%20actor"]]),
  text:async () => { out.reads++; return body; },
  json:async () => { throw new SyntaxError(proxy); }
});
const read = () => api("/api/v1/incidents");
const upload = () => apiBytes("/api/v1/candidates", "test", "text/plain");
const token = () => signInWithToken("test");
const password = async () => { await doLogin({preventDefault(){}}); return $("loginErr").textContent; };
async function check(name, request, response){
  globalThis.fetch = async path => typeof response === "function" ? response(path) : response;
  try { out.errors[name] = await request(); }
  catch(e){
    out.errors[name] = e.message;
    if(name === "conflict"){
      out.conflict = e.approvalConflict;
      out.decision = e.decided?.decision;
      out.actor = e.decided?.actor;
    } else if(name === "stale" && (e.approvalConflict !== "request-changed" || e.decided)){
      out.errors[name] = "expected only the preview reload signal";
    } else if(name === "unmarked" && (e.approvalConflict || e.decided)) out.errors[name] = "unexpected approval details";
  }
}
(async () => {
  await check("unmarked", read, reply(409, null, "text/plain"));
  const stale = reply(409, null, "text/plain");
  stale.headers.set("X-Approval-Conflict", "request-changed");
  await check("stale", read, stale);
  await check("unknown", read, reply(502, "v2", "text/plain"));
  await check("html", upload, reply(502, "v1", "text/html"));
  await check("token", token, reply(401, null, "text/plain"));
  await check("password", password, reply(503, null, "text/html"));
  await check("session", token, path => path.endsWith("/token") ? reply(204) : reply(502));
  await check("expired", upload, reply(401, "v1", "text/plain"));
  await check("network", read, () => { throw new TypeError(proxy); });
  await check("malformed", read, reply(200));
  await check("sessionJSON", password, reply(200));
  await check("loginRefused", password, reply(401, "v1", "text/plain", "sign-in failed\n"));
  await check("bytesRefused", upload, reply(400, "v1", "text/plain", "invalid candidate\n"));
  await check("conflict", read, reply(409, "v1", "Text/Plain; charset=utf-8", "already decided\n"));
  process.stdout.write(JSON.stringify(out));
})();
`, nil, &got)
	want := map[string]string{
		"unmarked": "HTTP 409", "stale": "HTTP 409", "unknown": "HTTP 502", "html": "HTTP 502",
		"token": "HTTP 401", "password": "HTTP 503", "session": "HTTP 502", "expired": "unauthorized",
		"network": "no answer from the controller", "malformed": "The response was not valid JSON.",
		"sessionJSON": "The response was not valid JSON.", "loginRefused": "sign-in failed",
		"bytesRefused": "invalid candidate", "conflict": "already decided",
	}
	for name, message := range want {
		if got.Errors[name] != message {
			t.Errorf("%s showed %q, want %q", name, got.Errors[name], message)
		}
	}
	if got.Ended != 1 || got.Reads != 3 || got.Conflict != "already-decided" || got.Decision != "approved" || got.Actor != "test actor" {
		t.Fatalf("unexpected handling of session, bodies or approval headers: %+v", got)
	}
}

func TestPanelTimelineIgnoresPrivateAuditParams(t *testing.T) {
	var got string
	panelScript(t, []string{"renderTimeline"}, `
const recoveryActionLabel = action => action;
const row = {time:"2026-12-23T18:49:10Z", actor:"system", action:"quarantine", from_state:"EXECUTING", to_state:"NEEDS_HUMAN",
             result:"Repair stopped.", params:{cause:"private cause", detail:"private detail"}, details_withheld:true};
process.stdout.write(JSON.stringify(renderTimeline("inc-1", [row])));
`, nil, &got)
	if strings.Contains(got, "private") || !strings.Contains(got, "Repair stopped.") || !strings.Contains(got, "inc-1 --details") {
		t.Fatalf("timeline = %s", got)
	}
}
