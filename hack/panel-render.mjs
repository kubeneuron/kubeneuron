// SPDX-License-Identifier: Apache-2.0

// Renders Overview, Fleet and Readiness with the panel's own script against
// the live API, GET only, and prints one line for each element that the
// page's own CSS colours as a warning or an error:
//   panel <view>/<element id>[ <node role>] <rule> "<text>"
// with node names replaced by their roles and digits by #. Writes the text
// of every shown element to <texts.json> for checks of what they say.
//   node hack/panel-render.mjs <index.html> <API base URL> <token file> <roles.json> <texts.json>
import fs from "node:fs";
import vm from "node:vm";

const [, , pagePath, base, tokenPath, rolesPath, textsPath] = process.argv;
const page = fs.readFileSync(pagePath, "utf8");
const token = fs.readFileSync(tokenPath, "utf8").trim();
const roles = JSON.parse(fs.readFileSync(rolesPath, "utf8"));

// Enough of an HTML reader for the panel's markup: elements with their
// attributes, children and text.
const VOID = new Set(["area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "source", "track", "wbr"]);
const ENTITY = { amp: "&", lt: "<", gt: ">", quot: '"', "#39": "'", nbsp: " " };
function parse(html) {
  const root = { tag: "", attrs: {}, children: [], parent: null };
  let cur = root;
  for (const m of html.matchAll(/<!--[\s\S]*?-->|<(\/?)([a-zA-Z][\w-]*)((?:[^>"']|"[^"]*"|'[^']*')*)>|([^<]+)|</g)) {
    if (m[4] !== undefined) {
      cur.children.push({ text: m[4].replace(/&(#?\w+);/g, (e, n) => ENTITY[n] ?? e) });
      continue;
    }
    if (!m[2]) continue;
    const tag = m[2].toLowerCase();
    if (m[1]) {
      for (let n = cur; n !== root; n = n.parent) {
        if (n.tag === tag) {
          cur = n.parent;
          break;
        }
      }
      continue;
    }
    const attrs = {};
    for (const a of m[3].matchAll(/([^\s=/]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?/g)) {
      attrs[a[1].toLowerCase()] = a[2] ?? a[3] ?? a[4] ?? "";
    }
    const el = { tag, attrs, children: [], parent: cur };
    cur.children.push(el);
    if (!VOID.has(tag) && !m[3].trim().endsWith("/")) cur = el;
  }
  return root;
}
const textOf = (n) => (n.text ?? n.children.map(textOf).join(" ")).replace(/\s+/g, " ").trim();
function* walk(n) {
  for (const c of n.children ?? []) {
    if (c.tag) {
      yield c;
      yield* walk(c);
    }
  }
}

// The page's markup without its script and style: where each id is.
const markup = parse(page.replace(/<(script|style)\b[\s\S]*?<\/\1>/g, ""));
const byId = new Map();
for (const el of walk(markup)) if (el.attrs.id) byId.set(el.attrs.id, el);
const idsIn = (el) => (el ? [...walk(el)].map((e) => e.attrs.id).filter(Boolean) : []);
const VIEWS = ["overview", "fleet", "readiness"];
const viewIds = Object.fromEntries(VIEWS.map((v) => [v, idsIn(byId.get("view-" + v))]));
// The side bar shows on every view: the pause chip and the counters.
viewIds.header = idsIn([...walk(markup)].find((e) => e.tag === "aside"));
function idAncestors(id) {
  const out = [];
  for (let p = byId.get(id)?.parent; p; p = p.parent) if (p.attrs?.id) out.push(p.attrs.id);
  return out;
}

// The page's CSS rules that colour with var(--warn) or var(--bad), each as
// the classes and ids its subject carries, and the rules that take a colour
// back to a calm one, such as .state.ObservedOnly.unprofiled.
const css = [...page.matchAll(/<style[^>]*>([\s\S]*?)<\/style>/g)].map((m) => m[1]).join("\n").replace(/\/\*[\s\S]*?\*\//g, "");
const signal = [];
const calm = [];
for (const [, selectors, body] of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
  const tone = /var\(--(warn|bad)\)/.test(body) ? "signal" : /(^|;)\s*color\s*:/.test(body) ? "calm" : "";
  if (!tone) continue;
  for (const selector of selectors.split(",")) {
    // Not a colour at rest, or not a state: the variables, hover and focus,
    // and buttons, which are controls.
    if (/^\s*:root|:hover|:focus|:active|\.btn\b/.test(selector)) continue;
    const key = keyOf(selector);
    if (key) (tone === "signal" ? signal : calm).push(key);
  }
}
// The compound selector with the most classes and ids: .stat.attn in
// ".stat.attn .n", .count.hot in ".nav a .count.hot".
function keyOf(selector) {
  let key = null;
  for (const compound of selector.replace(/::?[\w-]+(\([^)]*\))?/g, "").trim().split(/\s*[\s>+~]\s*/)) {
    const tokens = compound.match(/[.#][\w-]+/g) ?? [];
    if (tokens.length && (!key || tokens.length >= key.length)) key = tokens;
  }
  return key;
}
const carries = (key, tag) => key.every((t) => (t[0] === "." ? tag.classes.has(t.slice(1)) : tag.id === t.slice(1)));
function rulesOf(tag) {
  const out = new Set();
  for (const key of signal) {
    if (!carries(key, tag)) continue;
    if (calm.some((c) => c.length > key.length && key.every((t) => c.includes(t)) && carries(c, tag))) continue;
    out.add(key.join(""));
  }
  for (const tone of ["warn", "bad"]) if (tag.style.includes(`var(--${tone})`)) out.add("style:" + tone);
  return out;
}

// The browser, as far as the panel uses it: elements by id with the class,
// style and value of their markup, and fetch with GET only.
const classes = (e) => (e.className || "").split(/\s+/).filter(Boolean);
function initialValue(el) {
  if (el?.tag !== "select") return el?.attrs.value ?? "";
  const options = [...walk(el)].filter((o) => o.tag === "option");
  const chosen = options.find((o) => "selected" in o.attrs) ?? options[0];
  return chosen ? (chosen.attrs.value ?? textOf(chosen)) : "";
}
const els = new Map();
function element(id) {
  if (els.has(id)) return els.get(id);
  const m = byId.get(id);
  const e = {
    id, innerHTML: "", textContent: "", value: initialValue(m), className: m?.attrs.class ?? "", dataset: {},
    style: { display: /display\s*:\s*none/.test(m?.attrs.style ?? "") ? "none" : "" },
    checked: false, disabled: false,
    addEventListener() {}, removeEventListener() {}, setAttribute() {}, removeAttribute() {}, getAttribute: () => null,
    focus() {}, blur() {}, click() {}, appendChild() {}, remove() {},
    children: [], getBoundingClientRect: () => ({ top: 0, bottom: 0 }),
    querySelector: () => element(""), querySelectorAll: () => [],
  };
  e.classList = {
    add: (...c) => { e.className = [...new Set([...classes(e), ...c])].join(" "); },
    remove: (...c) => { e.className = classes(e).filter((x) => !c.includes(x)).join(" "); },
    toggle: (c, force) => {
      const on = force ?? !classes(e).includes(c);
      if (on) e.classList.add(c);
      else e.classList.remove(c);
      return on;
    },
    contains: (c) => classes(e).includes(c),
  };
  if (id) els.set(id, e);
  return e;
}
const define = (name, value) => Object.defineProperty(globalThis, name, { value, configurable: true, writable: true });
// The page keeps no token: it reads with the session that the token sign-in
// sets as a cookie, as a person's browser does after signing in.
const signIn = await fetch(new URL("/api/v1/session/token", base), {
  method: "POST", headers: { "Content-Type": "application/json", Origin: new URL(base).origin }, body: JSON.stringify({ token }),
});
if (!signIn.ok) throw new Error(`token sign-in: ${signIn.status} ${(await signIn.text()).trim()}`);
const cookie = signIn.headers.getSetCookie().map((c) => c.split(";")[0]).join("; ");
const storage = { getItem: () => null, setItem() {}, removeItem() {} };
define("window", globalThis);
define("document", {
  getElementById: element, querySelector: () => element(""), querySelectorAll: () => [],
  createElement: () => element(""), addEventListener() {}, body: element(""),
});
define("location", { hash: "#/overview", origin: base, pathname: "/", search: "", reload() {} });
define("sessionStorage", storage);
define("localStorage", storage);
define("addEventListener", () => {});
define("setInterval", () => 0);
// Nothing here holds the focus, so nothing has to be put back.
define("MutationObserver", class { observe() {} });
define("confirm", () => false);
define("alert", () => {});
const realFetch = globalThis.fetch;
const refused = [];
let inflight = 0;
define("fetch", async (path, opts = {}) => {
  const method = (opts.method ?? "GET").toUpperCase();
  if (method !== "GET") throw new Error(`this check only reads, not ${method} ${path}`);
  inflight++;
  try {
    const resp = await realFetch(new URL(path, base), { headers: { ...(opts.headers ?? {}), Cookie: cookie } });
    const body = await resp.text();
    if (resp.status >= 400) refused.push(`${resp.status} ${String(path).split("?")[0]}`);
    return { status: resp.status, ok: resp.ok, headers: resp.headers, text: async () => body, json: async () => JSON.parse(body) };
  } finally {
    inflight--;
  }
});
const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
async function settled() {
  for (let quiet = 0; quiet < 3; quiet = inflight ? 0 : quiet + 1) await pause(100);
}

const script = [...page.matchAll(/<script>([\s\S]*?)<\/script>/g)].at(-1)?.[1];
if (!script) throw new Error(`no panel script in ${pagePath}`);
vm.runInThisContext(script, { filename: pagePath });
await settled();

const names = Object.keys(roles).sort((a, b) => b.length - a.length);
const nameRe = new RegExp(`(?<![\\w.-])(${names.map((n) => n.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("|")})(?![\\w.-])`, "g");
const normal = (s) => s.replace(nameRe, (n) => `<${roles[n]}>`).replace(/\d+/g, "#").slice(0, 48).trim();
// The role of the one node the nearest row or card around the tag names.
function roleOf(tag) {
  for (let n = tag; n?.tag; n = n.parent) {
    const found = new Set(textOf(n).match(nameRe) ?? []);
    if (found.size) return found.size === 1 ? roles[[...found][0]] : "";
  }
  return "";
}
// Hidden as a browser hides it: display none, or the page's .hide class
// that no display set by the script overrides, as on the views until
// route() shows one.
const hidden = (e) => e.style.display === "none" || (!e.style.display && classes(e).includes("hide"));
const shown = (id) => [id, ...idAncestors(id)].every((a) => !hidden(element(a)));
const items = new Set();
const texts = {};
function report(view, id) {
  const e = element(id);
  if (!shown(id)) return;
  const tree = parse(e.innerHTML || e.textContent.replace(/</g, "&lt;"));
  const where = `${view}/${id}`;
  texts[where] = textOf(tree);
  const add = (role, rule, tag) => items.add(`panel ${where}${role ? " " + role : ""} ${rule} "${normal(textOf(tag))}"`);
  const style = [byId.get(id)?.attrs.style ?? "", ...Object.entries(e.style).map(([k, v]) => `${k}:${v}`)].join(";");
  for (const rule of rulesOf({ classes: new Set(classes(e)), id, style })) add("", rule, tree);
  for (const tag of walk(tree)) {
    const t = { classes: new Set((tag.attrs.class ?? "").split(/\s+/).filter(Boolean)), id: tag.attrs.id ?? "", style: tag.attrs.style ?? "" };
    for (const rule of rulesOf(t)) add(roleOf(tag), rule, tag);
  }
}
for (const view of VIEWS) {
  location.hash = "#/" + view;
  vm.runInThisContext("route(); tick();");
  await settled();
  for (const id of viewIds[view]) if (!id.startsWith("view-")) report(view, id);
}
for (const id of viewIds.header) report("header", id);

fs.writeFileSync(textsPath, JSON.stringify(texts, null, 1) + "\n");
const missing = names.filter((n) => !(texts["fleet/nodeRows"] ?? "").includes(n));
if (refused.length || missing.length) {
  console.error(`the panel did not render: ${[...refused, ...missing.map((n) => "Fleet has no " + n)].join(", ")}`);
  process.exit(2);
}
process.stdout.write([...items].sort().map((i) => i + "\n").join(""));
process.exit(0);
