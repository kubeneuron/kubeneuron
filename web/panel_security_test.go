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
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the sign-in is not run")
	}
	script := `
const store = () => { const m = new Map(); return {getItem: k => m.has(k) ? m.get(k) : null, setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k), dump: () => [...m.entries()]}; };
const sessionStorage = store(), localStorage = store();
const els = {};
const $ = id => els[id] || (els[id] = {style:{}, textContent:"", value:""});
let me = {authenticated:false};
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
` + panelFunction(t, page, "boot") + "\n" + panelFunction(t, page, "signInWithToken") + "\n" + panelFunction(t, page, "saveToken") + "\n" + panelFunction(t, page, "actor") + "\n" + panelFunction(t, page, "api") + "\n" + panelFunction(t, page, "sessionEnded") + `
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
  process.stdout.write(JSON.stringify(out));
})();
`
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct {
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

// An action refused with a command to run instead keeps that command on the
// page, under the action; another refusal is a toast.
func TestPanelKeepsTheCommandForAnActionASessionCannotDo(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the refusal is not run")
	}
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
