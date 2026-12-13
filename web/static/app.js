// beacon frontend: vanilla JS, no build step.

// ---------------------------------------------------------------- utilities
const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];

// h builds DOM without innerHTML, so config text can never inject markup.
function h(tag, props, ...kids) {
  const el = tag.includes(":")
    ? document.createElementNS("http://www.w3.org/2000/svg", tag.split(":")[1])
    : document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k === "class") el.setAttribute("class", v);
    else if (k === "style" && typeof v === "object") Object.assign(el.style, v);
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "value") el.value = v;
    else if (k === "checked") el.checked = v;
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const kid of kids.flat(Infinity)) {
    if (kid == null || kid === false) continue;
    el.append(kid instanceof Node ? kid : document.createTextNode(String(kid)));
  }
  return el;
}

const svgIcon = (paths) => {
  const s = h("svg:svg", { viewBox: "0 0 24 24", "aria-hidden": "true" });
  for (const d of paths) s.append(h("svg:path", { d }));
  return s;
};
const ICONS = {
  edit: ["M12 20h9", "M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z"],
  sun: ["M12 4V2", "M12 22v-2", "m4.9 4.9 1.4 1.4", "m17.7 17.7 1.4 1.4", "M2 12h2", "M20 12h2", "m4.9 19.1 1.4-1.4", "m17.7 6.3 1.4-1.4", "M12 8a4 4 0 1 0 0 8 4 4 0 0 0 0-8Z"],
  moon: ["M21 12.8A9 9 0 1 1 11.2 3a7 7 0 0 0 9.8 9.8Z"],
  auto: ["M12 3a9 9 0 1 0 0 18Z", "M12 3a9 9 0 0 1 0 18"],
};

class ApiError extends Error {
  constructor(msg, status, problems) { super(msg); this.status = status; this.problems = problems || []; }
}

async function api(method, path, body, raw) {
  const opts = { method, headers: { "X-Beacon": "1" }, credentials: "same-origin" };
  if (body instanceof FormData) opts.body = body;
  else if (body !== undefined) { opts.body = JSON.stringify(body); opts.headers["Content-Type"] = "application/json"; }
  const res = await fetch(path, opts);
  if (raw) return res;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new ApiError(data.error || res.statusText, res.status, data.problems);
  return data;
}

const store = {
  get: (k, d) => { try { const v = localStorage.getItem("beacon:" + k); return v == null ? d : JSON.parse(v); } catch { return d; } },
  set: (k, v) => { try { localStorage.setItem("beacon:" + k, JSON.stringify(v)); } catch {} },
};

function toast(msg, kind = "") {
  const t = h("div", { class: "toast " + kind }, msg);
  $("#toasts").append(t);
  setTimeout(() => t.remove(), kind === "err" ? 6000 : 3000);
}

const fmtMs = (ms) => (ms == null ? "" : ms < 1 ? "<1 ms" : ms < 1000 ? Math.round(ms) + " ms" : (ms / 1000).toFixed(1) + " s");
function ago(t) {
  const s = Math.max(0, (Date.now() - new Date(t).getTime()) / 1000);
  if (s < 10) return "just now";
  if (s < 60) return Math.round(s) + "s ago";
  if (s < 3600) return Math.round(s / 60) + "m ago";
  if (s < 86400) return Math.round(s / 3600) + "h ago";
  return Math.round(s / 86400) + "d ago";
}
// dur formats a span in ms as "3h 12m" / "2d 4h" / "45s".
function dur(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return s + "s";
  const m = Math.floor(s / 60), hr = Math.floor(m / 60), d = Math.floor(hr / 24);
  if (d) return d + "d" + (hr % 24 ? " " + (hr % 24) + "h" : "");
  if (hr) return hr + "h" + (m % 60 ? " " + (m % 60) + "m" : "");
  return m + "m";
}
const fmtWhen = (t) => new Date(t).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
// Probe states (ok/warn/fail/na) and statuses (up/degraded/down) share colours.
const TONE = { ok: "up", warn: "degraded", fail: "down", na: "unknown", up: "up", degraded: "degraded", down: "down", unknown: "unknown" };
const STATE_WORD = { ok: "OK", warn: "Warning", fail: "Failing", na: "Not available", up: "Up", degraded: "Degraded", down: "Down" };
const BADGE_CLS = { ok: "ok", warn: "warn", fail: "bad", na: "" };
const fmtDate = (t) => new Date(t).toLocaleDateString(undefined, { year: "numeric", month: "short", day: "numeric" });
const hash = (s) => [...s].reduce((a, c) => (a * 31 + c.charCodeAt(0)) | 0, 7);
const clone = (o) => structuredClone(o);
const list = (s) => s.split(/[,\s]+/).map((x) => x.trim()).filter(Boolean);
const BRAND_ACCENT = "#46f400"; // keep in step with --accent in style.css
const STATUS_LABEL = { up: "Up", degraded: "Degraded", down: "Down", unknown: "Pending" };

// ---------------------------------------------------------------- state
const S = {
  page: null,
  status: { services: {} },
  editing: false,
  admin: null, // { version, config }
  query: "",
  statusFilter: null,
  sel: 0,
  offline: false,
  drawerId: null,
};

// ---------------------------------------------------------------- theme & clock
function applyTheme() {
  const pref = store.get("theme", null) || S.page?.theme || "auto";
  const dark = pref === "dark" || (pref === "auto" && matchMedia("(prefers-color-scheme: dark)").matches);
  document.documentElement.dataset.theme = dark ? "dark" : "light";
  const btn = $("#theme-btn");
  btn.replaceChildren(svgIcon(ICONS[pref === "auto" ? "auto" : dark ? "moon" : "sun"]));
  btn.title = `Theme: ${pref} (click to change)`;
  const accent = S.page?.accent;
  if (accent && CSS.supports("color", accent)) document.documentElement.style.setProperty("--accent", accent);
  else document.documentElement.style.removeProperty("--accent");
  $('meta[name="theme-color"]').content = dark ? "#0a0a0a" : "#f3f5f4";
  const bd = $(".backdrop");
  if (S.page?.background) {
    bd.style.backgroundImage = `url("${encodeURI(S.page.background)}")`;
    bd.classList.add("has-image");
  } else {
    bd.style.backgroundImage = "";
    bd.classList.remove("has-image");
  }
}

function cycleTheme() {
  const order = ["auto", "dark", "light"];
  const cur = store.get("theme", null) || S.page?.theme || "auto";
  store.set("theme", order[(order.indexOf(cur) + 1) % 3]);
  applyTheme();
}

function tickClock() {
  const now = new Date();
  $("#clock").textContent = now.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
  const hr = now.getHours();
  $("#greeting").textContent = hr < 5 ? "Good night" : hr < 12 ? "Good morning" : hr < 18 ? "Good afternoon" : "Good evening";
  $("#date").textContent = now.toLocaleDateString(undefined, { weekday: "long", month: "long", day: "numeric" });
}

// ---------------------------------------------------------------- data
async function loadPage() {
  S.page = await api("GET", "/api/page");
  document.title = S.page.title || "Homelab";
  $("#brand-name").textContent = S.page.title || "Homelab";
  $("#brand-sub").textContent = S.page.subtitle || "";
  applyTheme();
}

async function loadStatus() {
  const st = await api("GET", "/api/status");
  S.status = st;
  return st;
}

async function loadAdmin() {
  S.admin = await api("GET", "/api/admin/config");
  if (S.admin.load_error) showBanner(`config.yaml on disk has errors; the last good version is live. ${S.admin.load_error}`, "warn");
}

async function refresh() {
  try {
    const st = await loadStatus();
    if (!S.page || st.version !== S.page.version) {
      await loadPage();
      if (S.editing && !modalOpen()) await loadAdmin();
    }
    if (S.offline) { S.offline = false; hideBanner(); }
    render();
    refreshProbe();
  } catch (e) {
    if (!S.offline) { S.offline = true; showBanner("Can't reach the beacon server, so this is the last data it sent."); }
  }
}

// ---------------------------------------------------------------- rendering
function itemStatus(id) { return S.status.services?.[id]; }

function iconEl(it, big) {
  const cls = "ico" + (big ? " big" : "");
  const letter = () => {
    const hue = Math.abs(hash(it.name)) % 360;
    return h("div", { class: cls + " letter", style: { background: `hsl(${hue} 55% 46%)` } }, (it.name.trim()[0] || "?").toUpperCase());
  };
  if (it.icon_kind === "text" && it.icon) return h("div", { class: cls }, it.icon);
  if (it.icon_kind === "image") {
    const box = h("div", { class: cls });
    const img = h("img", { src: it.icon, alt: "", loading: "lazy", decoding: "async" });
    img.addEventListener("error", () => box.replaceWith(letter()));
    box.append(img);
    return box;
  }
  return letter();
}

function bars(history, n, tall) {
  const pts = (history || []).slice(-n);
  const pad = Array(Math.max(0, n - pts.length)).fill(null);
  return h("div", { class: "bars" + (tall ? " tall" : "") },
    pad.map(() => h("i")),
    pts.map((p) => h("i", { class: TONE[p.s] || p.s, title: `${STATE_WORD[p.s] || p.s} · ${new Date(p.t * 1000).toLocaleString()}${p.ms ? " · " + fmtMs(p.ms) : ""}` })));
}

function badgesFor(st, itemId) {
  return (st?.probes || []).map((p) => {
    const b = h("span", {
      class: "badge " + (BADGE_CLS[p.state] ?? ""), role: "button", tabindex: "0",
      title: `${p.label}: ${p.detail || STATE_WORD[p.state]}` + (p.since ? `\n${STATE_WORD[p.state]} for ${dur(Date.now() - p.since)}` : "") + "\nClick for details",
      "data-key": p.key,
    }, p.short);
    const open = (e) => { if (S.editing) return; e.preventDefault(); e.stopPropagation(); openProbe(itemId, p.key, b); };
    b.addEventListener("click", open);
    b.addEventListener("keydown", (e) => { if (e.key === "Enter" || e.key === " ") open(e); });
    return b;
  });
}

function tile(it, gi) {
  const st = it.monitored ? itemStatus(it.id) : null;
  const status = st?.last?.status || (it.monitored ? "unknown" : null);
  const a = h("a", {
    class: "tile" + (status ? " status-" + status : ""),
    href: it.url, target: "_blank", rel: "noopener noreferrer",
    "data-id": it.id, "data-group": gi,
    draggable: S.editing ? "true" : "false",
  });

  const main = h("div", { class: "tile-main" },
    iconEl(it),
    h("div", { class: "tile-text" },
      h("div", { class: "tile-name" }, it.name),
      it.description ? h("div", { class: "tile-desc" }, it.description) : h("div", { class: "tile-desc" }, hostOf(it.url))));
  a.append(main);

  if (it.monitored) {
    const zone = h("div", { class: "tile-status", role: "button", tabindex: "-1", title: STATUS_LABEL[status] + (st?.last?.reason ? ": " + st.last.reason : "") },
      h("span", { class: "dot " + status }));
    main.append(zone);
    const details = h("div", { class: "tile-details", role: "button", title: "Show details" },
      bars(st?.history, 30),
      h("div", { class: "badges", style: { marginTop: "8px" } }, badgesFor(st, it.id)));
    a.append(details);
    for (const z of [zone, details]) {
      z.addEventListener("click", (e) => {
        if (S.editing) return;
        e.preventDefault(); e.stopPropagation();
        openDrawer(it.id);
      });
    }
  }

  if (it.alt_url && !S.editing) {
    const alt = h("span", { class: "alt-link", title: it.alt_url, role: "link" }, S.page.internal ? "ext" : "lan");
    alt.addEventListener("click", (e) => { e.preventDefault(); e.stopPropagation(); window.open(it.alt_url, "_blank", "noopener"); });
    a.append(alt);
  }

  if (S.editing) {
    a.addEventListener("click", (e) => { e.preventDefault(); openItemEditor(it.id); });
    wireDrag(a);
  }
  return a;
}

function hostOf(u) { try { return new URL(u).host; } catch { return u; } }

function render() {
  if (!S.page) return;
  document.body.classList.toggle("editing", S.editing);
  $("#editbar").hidden = !S.editing;
  $("#edit-btn").replaceChildren(svgIcon(ICONS.edit));
  renderChips();

  const root = $("#groups");
  const collapsed = store.get("collapsed", {});
  const groups = S.page.groups || [];
  const nodes = groups.map((g, gi) => {
    const isCollapsed = !S.query && !S.statusFilter && (collapsed[g.name] ?? g.collapsed);
    const head = h("div", { class: "group-head" },
      h("button", { class: "group-name", onclick: () => toggleGroup(g) }, h("span", { class: "chev" }, "▾"), g.name),
      h("span", { class: "group-count" }, g.items.length),
      h("span", { class: "group-line" }),
      h("div", { class: "group-actions" },
        h("button", { class: "mini-btn", onclick: () => moveGroup(gi, -1), title: "Move up", disabled: gi === 0 }, "↑"),
        h("button", { class: "mini-btn", onclick: () => moveGroup(gi, 1), title: "Move down", disabled: gi === groups.length - 1 }, "↓"),
        h("button", { class: "mini-btn", onclick: () => renameGroup(gi) }, "Rename"),
        h("button", { class: "mini-btn danger", onclick: () => deleteGroup(gi) }, "Delete")));
    const grid = h("div", { class: "grid", "data-group": gi }, g.items.map((it) => tile(it, gi)));
    if (S.editing) {
      const add = h("a", { class: "tile add", href: "#", onclick: (e) => { e.preventDefault(); openItemEditor(null, gi); } }, "+ Add shortcut");
      grid.append(add);
      wireGridDrop(grid);
    }
    return h("section", { class: "group" + (isCollapsed ? " collapsed" : "") }, head, grid);
  });

  if (S.editing) {
    nodes.push(h("button", { class: "btn add-group", onclick: addGroup }, "+ Add group"));
  }
  if (!groups.length && !S.editing) {
    nodes.push(h("div", { class: "empty" }, h("h2", {}, "Nothing here yet"),
      h("p", {}, "Click the pencil to add shortcuts, edit config.yaml, or run ", h("code", {}, "beacon add"), ".")));
  }
  root.replaceChildren(...nodes);
  applyFilter();
  renderFoot();
  if (S.drawerId) renderDrawer();
}

function renderChips() {
  const services = Object.values(S.status.services || {});
  const c = { up: 0, degraded: 0, down: 0, cert: 0 };
  for (const s of services) {
    const st = s.last?.status;
    if (st in c) c[st]++;
    if (s.last?.tls && !s.last.tls.error && s.last.tls.warn) c.cert++;
  }
  const chip = (key, cls, n, label) => {
    const el = h("button", { class: "chip" + (S.statusFilter === key ? " active" : ""), title: "Filter" },
      h("span", { class: "dot " + cls }), h("b", {}, n), label);
    el.addEventListener("click", () => { S.statusFilter = S.statusFilter === key ? null : key; render(); });
    return el;
  };
  const out = [];
  if (services.length) out.push(chip("up", "up", c.up, "up"));
  if (c.degraded) out.push(chip("degraded", "degraded", c.degraded, "degraded"));
  if (c.down) out.push(chip("down", "down", c.down, "down"));
  if (c.cert) out.push(chip("cert", "degraded", c.cert, c.cert === 1 ? "cert expiring" : "certs expiring"));
  $("#chips").replaceChildren(...out);
}

function renderFoot() {
  const p = S.page;
  $("#foot").replaceChildren(
    h("span", {}, p.subtitle || "beacon"),
    h("span", {}, p.internal ? "On your network" : "Remote: showing external URLs"),
    h("span", { title: "config version" }, "config " + p.version),
    h("a", { href: "/metrics", target: "_blank" }, "metrics"),
    h("span", {}, "v" + p.app_version));
}

function toggleGroup(g) {
  if (S.query || S.statusFilter) return;
  const c = store.get("collapsed", {});
  c[g.name] = !(c[g.name] ?? g.collapsed);
  store.set("collapsed", c);
  render();
}

function showBanner(msg, kind = "") { const b = $("#banner"); b.textContent = msg; b.className = "banner " + kind; b.hidden = false; }
function hideBanner() { $("#banner").hidden = true; }

// ---------------------------------------------------------------- search
function allItems() {
  return (S.page?.groups || []).flatMap((g) => g.items.map((it) => ({ ...it, group: g.name })));
}

function matchItem(it, q) {
  const hay = `${it.name} ${it.description || ""} ${it.url} ${it.group}`.toLowerCase();
  return q.split(/\s+/).every((w) => hay.includes(w));
}

function statusMatch(it) {
  if (!S.statusFilter) return true;
  const last = itemStatus(it.id)?.last;
  if (!last) return false;
  if (S.statusFilter === "cert") return last.tls && !last.tls.error && last.tls.warn;
  return last.status === S.statusFilter;
}

function visibleTiles() { return $$("#groups .tile:not(.add):not(.hide)"); }

function applyFilter() {
  const q = S.query.trim().toLowerCase();
  const bang = q.startsWith("!");
  const items = Object.fromEntries(allItems().map((i) => [i.id, i]));
  for (const t of $$("#groups .tile[data-id]")) {
    const it = items[t.dataset.id];
    const show = statusMatch(it) && (!q || bang || matchItem(it, q));
    t.classList.toggle("hide", !show);
  }
  for (const g of $$("#groups .group")) {
    g.classList.toggle("empty-filter", (q || S.statusFilter) && !S.editing && !g.querySelector(".tile[data-id]:not(.hide)"));
  }
  const vis = visibleTiles();
  S.sel = Math.min(S.sel, Math.max(0, vis.length - 1));
  vis.forEach((t, i) => t.classList.toggle("sel", !!q && !bang && i === S.sel));
  renderSearchMeta(vis);
}

function searchAction(force) {
  const raw = S.query.trim();
  if (!raw) return null;
  const engine = S.page.search.engine;
  if (raw.startsWith("!")) {
    const [key, ...rest] = raw.slice(1).split(/\s+/);
    const bang = (S.page.search.bangs || []).find((b) => b.key.toLowerCase() === key.toLowerCase());
    if (bang) return { kind: "web", url: bang.url.replace("{q}", encodeURIComponent(rest.join(" "))), label: `!${bang.key} search for “${rest.join(" ")}”` };
  }
  const vis = visibleTiles();
  if (!force && vis.length) {
    const t = vis[S.sel] || vis[0];
    const it = allItems().find((i) => i.id === t.dataset.id);
    return { kind: "item", url: it.url, label: `open ${it.name}` };
  }
  if (/^(https?:\/\/)?(localhost|[\w-]+(\.[\w-]+)+|\d{1,3}(\.\d{1,3}){3})(:\d+)?(\/\S*)?$/i.test(raw) && !raw.includes(" ")) {
    const url = /^https?:\/\//i.test(raw) ? raw : "http" + (/^(localhost|\d)/.test(raw) ? "" : "s") + "://" + raw;
    return { kind: "web", url, label: `go to ${url}` };
  }
  return { kind: "web", url: engine.replace("{q}", encodeURIComponent(raw)), label: `search the web for “${raw}”` };
}

function renderSearchMeta() {
  const act = searchAction(false);
  const meta = $("#search-meta");
  if (!act) { meta.textContent = ""; return; }
  meta.replaceChildren(h("kbd", {}, "↵"), " ", act.label);
  if (act.kind === "item") meta.append(h("span", {}, "  ·  ", h("kbd", {}, "Ctrl ↵"), " search the web"));
}

function runSearch(force) {
  const act = searchAction(force);
  if (!act) return;
  if (act.kind === "item") window.open(act.url, "_blank", "noopener");
  else location.href = act.url;
}

// ---------------------------------------------------------------- drawer
function openDrawer(id) {
  S.drawerId = id;
  renderDrawer();
  const d = $("#drawer");
  d.classList.add("open");
  d.setAttribute("aria-hidden", "false");
}

function closeDrawer() {
  S.drawerId = null;
  const d = $("#drawer");
  d.classList.remove("open");
  d.setAttribute("aria-hidden", "true");
}

function probeCard(itemId, p, rows) {
  const since = p.since ? `${STATE_WORD[p.state]} for ${dur(Date.now() - p.since)}` : "";
  const card = h("div", { class: "probe clickable", role: "button", tabindex: "0", title: "History and troubleshooting", "data-key": p.key },
    h("div", { class: "probe-head" }, h("span", { class: "dot " + TONE[p.state] }), p.label,
      h("span", { class: "r" }, p.state === "ok" && p.value && p.key !== "tls" ? fmtMs(p.value) : since)),
    h("dl", { class: "kv" }, rows.filter(Boolean).map(([k, v]) => [h("dt", {}, k), h("dd", {}, v)])),
    h("div", { class: "probe-foot" },
      h("span", {}, p.state === "ok" ? (p.last_fail ? `Last problem ${ago(p.last_fail)}` : "No problems recorded")
        : p.last_ok ? `Last OK ${ago(p.last_ok)}` : p.state === "na" ? "" : "Never OK since tracking began"),
      h("span", { class: "more" }, "Details →")));
  const open = (e) => { e.preventDefault(); openProbe(itemId, p.key, card); };
  card.addEventListener("click", open);
  card.addEventListener("keydown", (e) => { if (e.key === "Enter" || e.key === " ") open(e); });
  return card;
}

// probeRows: the current measurement behind a probe, from the raw result.
function probeRows(p, last) {
  if (!last) return [];
  if (p.key === "dns" && last.dns) {
    const d = last.dns;
    return [["Name", d.host], d.ok ? ["Resolves to", d.addrs.join(", ")] : ["Error", d.error],
      d.matches === false ? ["Expected", "a different IP (see config ip:)"] : d.matches === true ? ["Expected IP", "matches"] : null,
      ["Lookup", fmtMs(d.ms)]];
  }
  const pr = p.key === "ping_ip" ? last.ping_ip : p.key === "ping_host" ? last.ping_host : null;
  if (pr) return [["Target", pr.target === pr.addr ? pr.addr : `${pr.target} (${pr.addr})`],
    pr.ok ? ["Round trip", `${fmtMs(pr.rtt_ms)} · ${pr.loss_pct.toFixed(0)}% loss`] : ["Error", pr.error]];
  if (p.key === "http" && last.http) {
    const x = last.http;
    return [["URL", x.url], x.code ? ["Status", String(x.code)] : null, x.error ? ["Error", x.error] : null, ["Response", fmtMs(x.ms)]];
  }
  if (p.key === "tls" && last.tls) {
    const t = last.tls;
    if (t.error) return [["Address", t.addr], ["Error", t.error]];
    return [["Expires", `${fmtDate(t.not_after)} (${t.days_left < 0 ? "expired" : t.days_left + " days"})`], ["Issued", fmtDate(t.not_before)],
      ["Subject", t.subject || "-"], ["Issuer", t.issuer || "-"],
      ["Trust", t.verified ? "Valid chain for this name" : `Untrusted: ${t.verify_error}`],
      t.dns_names?.length ? ["Names", t.dns_names.join(", ")] : null];
  }
  if (p.key.startsWith("tcp:")) {
    const t = (last.tcp || []).find((x) => "tcp:" + x.addr === p.key);
    if (t) return [["Address", t.addr], t.ok ? ["Connect", fmtMs(t.ms)] : ["Error", t.error]];
  }
  return [];
}

function sparkline(history) {
  const pts = (history || []).filter((p) => p.ms > 0);
  if (pts.length < 2) return null;
  const W = 400, H = 48, max = Math.max(...pts.map((p) => p.ms)) * 1.15;
  const xy = pts.map((p, i) => [(i / (pts.length - 1)) * W, H - (p.ms / max) * (H - 4) - 2]);
  const line = xy.map(([x, y], i) => `${i ? "L" : "M"}${x.toFixed(1)},${y.toFixed(1)}`).join("");
  const svg = h("svg:svg", { class: "spark", viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none" },
    h("svg:path", { class: "area", d: `${line}L${W},${H}L0,${H}Z` }),
    h("svg:path", { class: "line", d: line, "vector-effect": "non-scaling-stroke" }));
  const avg = pts.reduce((a, p) => a + p.ms, 0) / pts.length;
  return h("div", {}, h("div", { class: "section-title" }, `Response time · avg ${fmtMs(avg)} · max ${fmtMs(Math.max(...pts.map((p) => p.ms)))}`), svg);
}

function renderDrawer() {
  const it = allItems().find((i) => i.id === S.drawerId);
  if (!it) return closeDrawer();
  const st = itemStatus(it.id);
  const last = st?.last;
  const status = last?.status || "unknown";

  $("#drawer-title").replaceChildren(iconEl(it, true),
    h("div", { style: { minWidth: 0 } }, h("div", {}, it.name), h("div", { class: "sub" }, hostOf(it.url))));

  const body = [];
  body.push(h("div", { class: "status-line " + status }, h("span", { class: "dot " + status }), STATUS_LABEL[status],
    last?.reason ? h("span", { class: "reason" }, last.reason) : null));
  const ov = st?.overall;
  if (ov?.since) {
    const facts = [`${STATE_WORD[ov.state]} for ${dur(Date.now() - ov.since)}${ov.since === ov.first_seen ? " (since monitoring began)" : ""}`];
    if (ov.state !== "up") facts.push(ov.last_ok ? `last up ${ago(ov.last_ok)}` : "not up since monitoring began");
    else if (ov.last_fail) facts.push(`last problem ${ago(ov.last_fail)}`);
    body.push(h("div", { class: "muted small", style: { marginTop: "-8px" } }, facts.join(" · ")));
  }

  body.push(h("div", {},
    h("div", { class: "section-title" }, `Uptime · ${st ? st.uptime.toFixed(1) : "0"}% of last ${st?.history?.length || 0} checks`),
    bars(st?.history, 90, true),
    h("div", { class: "bar-legend" }, h("span", {}, st?.history?.length ? ago(st.history[0].t * 1000) : ""), h("span", {}, "now"))));

  const sp = sparkline(st?.history);
  if (sp) body.push(sp);

  if (st?.probes?.length) {
    body.push(h("div", {}, h("div", { class: "section-title" }, "Probes · click one for its history"),
      h("div", { class: "stack", style: { gap: "10px" } }, st.probes.map((p) => probeCard(it.id, p, probeRows(p, last))))));
  }

  // Long-range uptime and the change log load on demand.
  const extra = h("div", { class: "stack", style: { gap: "18px" } });
  body.push(extra);
  loadServiceDetail(it.id, st, extra);

  const btnCheck = h("button", { class: "btn" }, "Check now");
  btnCheck.addEventListener("click", async () => {
    btnCheck.disabled = true; btnCheck.textContent = "Checking…";
    try {
      const res = await api("POST", `/api/check/${encodeURIComponent(it.id)}`);
      S.status.services[it.id] = res;
      render();
    } catch (e) { toast(e.message, "err"); }
    finally { btnCheck.disabled = false; btnCheck.textContent = "Check now"; }
  });
  body.push(h("div", { style: { display: "flex", gap: "8px", alignItems: "center", flexWrap: "wrap" } },
    btnCheck,
    h("a", { class: "btn primary", href: it.url, target: "_blank", rel: "noopener noreferrer" }, "Open ↗"),
    h("span", { class: "muted small", style: { marginLeft: "auto" } }, last ? `Checked ${ago(last.checked_at)} · took ${fmtMs(last.duration_ms)}` : "Waiting for the first check…")));

  $("#drawer-body").replaceChildren(...body);
}

function labelFor(id, key) {
  if (key === "status") return "Status";
  if (key === "config") return "Settings";
  return itemStatus(id)?.probes?.find((p) => p.key === key)?.label || key.replace(/^tcp:/, "TCP ").replace("_", " ");
}

function eventList(id, events, withKey) {
  if (!events.length) return h("div", { class: "muted small" }, "No changes recorded yet.");
  return h("ol", { class: "events" }, events.map((e) => {
    const change = e.key === "config" ? "check settings changed"
      : e.from ? `${STATE_WORD[e.from] || e.from} → ${STATE_WORD[e.to] || e.to}` : `first check: ${STATE_WORD[e.to] || e.to}`;
    return h("li", { class: "ev " + (TONE[e.to] || "") },
      h("span", { class: "dot " + (TONE[e.to] || "unknown") }),
      h("div", { class: "ev-main" },
        h("div", {}, withKey ? h("b", {}, labelFor(id, e.key) + " ") : null, change),
        e.detail ? h("div", { class: "muted small ev-detail" }, e.detail) : null),
      h("time", { class: "muted small", datetime: new Date(e.t).toISOString(), title: new Date(e.t).toLocaleString() }, fmtWhen(e.t)));
  }));
}

function uptimeRow(wins) {
  return h("div", { class: "uptime-row" }, wins.map((w) =>
    h("div", { class: "upt" }, h("b", {}, w.pct == null ? "–" : (w.pct >= 99.95 || w.pct === 0 ? w.pct.toFixed(0) : w.pct.toFixed(w.pct >= 99 ? 2 : 1)) + "%"),
      h("span", {}, w.label), h("small", {}, w.checks ? `${w.checks} checks` : "no data"))));
}

async function loadServiceDetail(id, st, el) {
  try {
    const d = await api("GET", `/api/service/${encodeURIComponent(id)}`);
    if (S.drawerId !== id) return;
    el.replaceChildren(
      d.uptime.length ? h("div", {}, h("div", { class: "section-title" }, "Uptime (not down)"), uptimeRow(d.uptime)) : null,
      h("div", {}, h("div", { class: "section-title" }, "Recent changes"), eventList(id, d.events, true)));
  } catch { /* history is optional; the drawer is complete without it */ }
}

// ---------------------------------------------------------------- probe popover
// After a status refresh the anchor element was re-rendered: re-anchor to its
// replacement and reload the numbers.
function refreshProbe() {
  if (!popFor) return;
  const { id, key } = popFor;
  const sel = `[data-key="${CSS.escape(key)}"]`;
  const tileEl = $(`#groups .tile[data-id="${CSS.escape(id)}"]`);
  const fresh = (S.drawerId === id && $(`#drawer-body ${sel}`)) || (tileEl && $(sel, tileEl));
  openProbe(id, key, fresh || null, true);
}


// One probe's story: how long it's been this way, when it last worked, how
// often it fails, and what to try next.
let popFor = null; // { id, key, anchor }

function openProbe(id, key, anchor, quiet) {
  if (!quiet && popFor && popFor.id === id && popFor.key === key && popFor.anchor === anchor) return closeProbe();
  popFor = { id, key, anchor };
  const pop = $("#pop");
  pop.hidden = false;
  if (!quiet) renderProbe(null);
  placeProbe();
  api("GET", `/api/service/${encodeURIComponent(id)}/probe/${encodeURIComponent(key)}`)
    .then((d) => { if (popFor?.id === id && popFor.key === key) { renderProbe(d); placeProbe(); } })
    .catch((e) => { if (popFor?.id === id && popFor.key === key) { renderProbe(null, e.message); placeProbe(); } });
  if (!quiet) pop.focus({ preventScroll: true });
}

function closeProbe() {
  if (!popFor) return;
  const a = popFor.anchor;
  popFor = null;
  $("#pop").hidden = true;
  if (a?.isConnected) a.focus({ preventScroll: true });
}

function placeProbe() {
  const pop = $("#pop");
  if (!popFor || pop.hidden) return;
  if (matchMedia("(max-width: 640px)").matches) { pop.classList.add("sheet"); pop.style.left = pop.style.top = ""; return; }
  pop.classList.remove("sheet");
  const a = popFor.anchor?.isConnected ? popFor.anchor.getBoundingClientRect() : null;
  const W = pop.offsetWidth, H = pop.offsetHeight, vw = innerWidth, vh = innerHeight, m = 12;
  let x = a ? a.left : (vw - W) / 2, y = a ? a.bottom + 8 : (vh - H) / 2;
  if (a && y + H > vh - m && a.top - 8 - H > m) y = a.top - 8 - H; // flip above
  x = Math.min(Math.max(m, x), vw - W - m);
  y = Math.min(Math.max(m, y), vh - H - m);
  pop.style.left = x + "px";
  pop.style.top = y + "px";
}

function renderProbe(d, err) {
  const { id, key } = popFor;
  const st = itemStatus(id);
  const it = allItems().find((i) => i.id === id);
  const p = d?.probe || (key === "status" ? st?.overall : st?.probes?.find((x) => x.key === key));
  const pop = $("#pop");
  const close = h("button", { class: "icon-btn sm", "aria-label": "Close" }, "✕");
  close.addEventListener("click", closeProbe);
  if (!p) {
    pop.replaceChildren(h("div", { class: "pop-head" }, h("div", { class: "pop-title" }, labelFor(id, key)), close),
      h("div", { class: "muted small" }, err || "No data for this probe yet."));
    return;
  }
  const now = Date.now();
  const word = STATE_WORD[p.state] || p.state;
  const forLine = p.since ? `${word} for ${dur(now - p.since)}${p.since === p.first_seen ? "+" : ""}` : word;
  const sinceLine = p.since ? (p.since === p.first_seen ? `since monitoring began, ${fmtWhen(p.since)}` : `since ${fmtWhen(p.since)}${p.prev ? `, was ${(STATE_WORD[p.prev] || p.prev).toLowerCase()}` : ""}`) : "";
  const tracked = p.first_seen ? `tracked since ${fmtWhen(p.first_seen)}` : "";

  const stat = (label, value, sub) => h("div", { class: "stat" }, h("span", {}, label), h("b", {}, value), sub ? h("small", {}, sub) : null);
  const okWord = key === "status" ? "Last up" : "Last OK";
  const stats = h("div", { class: "stats" },
    stat(okWord, p.last_ok ? (p.state === "ok" || p.state === "up" ? "Now" : ago(p.last_ok)) : "Never", p.last_ok ? fmtWhen(p.last_ok) : tracked),
    stat("Last problem", p.last_fail ? (p.state === "fail" || p.state === "warn" || p.state === "down" || p.state === "degraded" ? "Now" : ago(p.last_fail)) : "None", p.last_fail ? fmtWhen(p.last_fail) : tracked),
    stat("Streak", `${p.streak || 0}`, `check${p.streak === 1 ? "" : "s"} in a row`));

  const parts = [
    h("div", { class: "pop-head" },
      h("span", { class: "dot " + TONE[p.state] }),
      h("div", { class: "pop-title" }, h("div", {}, p.label, h("span", { class: "muted" }, " · " + (it?.name || id))),
        h("div", { class: "pop-state " + TONE[p.state] }, forLine, sinceLine ? h("span", { class: "muted" }, " · " + sinceLine) : null)),
      close),
    p.detail ? h("div", { class: "pop-detail mono" }, p.detail) : null,
    stats,
  ];
  if (p.state !== "ok" && p.state !== "up" && p.last_error && p.last_error !== p.detail) {
    parts.push(h("div", { class: "pop-detail mono" }, "Last error: " + p.last_error));
  }
  if (d) {
    if (d.series.length) {
      parts.push(h("div", {}, h("div", { class: "section-title" }, `Last ${d.series.length} checks`),
        bars(d.series.map((x) => ({ t: x.t, s: x.s, ms: key === "tls" ? 0 : x.v })), 60, true)));
      const vals = d.series.filter((x) => x.v > 0 && (x.s === "ok" || x.s === "up" || x.s === "degraded"));
      if (key !== "tls" && vals.length > 1) {
        const sp = sparkline(vals.map((x) => ({ t: x.t, ms: x.v })));
        if (sp) parts.push(sp);
      }
    }
    if (d.uptime.length) parts.push(h("div", {}, h("div", { class: "section-title" }, key === "status" ? "Uptime (not down)" : "Success rate"), uptimeRow(d.uptime)));
    parts.push(h("div", {}, h("div", { class: "section-title" }, "Changes"), eventList(id, d.events.slice(0, 8), false)));
  } else if (!err) {
    parts.push(h("div", { class: "muted small" }, "Loading history…"));
  } else {
    parts.push(h("div", { class: "muted small" }, err));
  }
  const tip = hint(key, p, st?.last, st?.probes || []);
  if (tip) parts.push(h("div", { class: "hint" }, h("b", {}, "Try: "), tip));
  pop.replaceChildren(...parts);
}

// hint suggests a next step from the shape of the failure.
function hint(key, p, last, probes) {
  const st = (k) => probes.find((x) => x.key === k)?.state;
  const d = (p.detail || "").toLowerCase();
  if (p.state === "ok" || p.state === "up") return null;
  if (key === "dns") {
    if (p.state === "warn") return `DNS and the configured ip: disagree. If the machine moved, update ip: in the config; if not, the DNS record is stale (or a different resolver is answering: set checks.dns_server to your DNS server).`;
    return `The name doesn't resolve from the beacon host. Check the record exists, and that the container uses your LAN DNS (compose dns:, or checks.dns_server); .lan/.local names won't resolve through public DNS.`;
  }
  if (key.startsWith("ping")) {
    if (p.state === "na") return `This container may not send ICMP. Allow it with the sysctl net.ipv4.ping_group_range (see the README), or set no_ping: true.`;
    if (key === "ping_host" && st("ping_ip") === "ok") return `The configured IP answers but the address DNS returns doesn't: the DNS record is probably stale.`;
    if (key === "ping_ip" && st("ping_host") === "ok") return `The address DNS returns answers but the configured ip: doesn't: the machine probably moved; update ip: in the config.`;
    if (st("http") === "ok" || probes.some((x) => x.key.startsWith("tcp:") && x.state === "ok")) return `The service answers, so the host is up but ignores ping (a firewall dropping ICMP; Windows does by default). Allow ICMP echo or set no_ping: true.`;
    return `The host doesn't answer at all from beacon: it may be off, asleep, or behind a firewall/VLAN rule that blocks the beacon host.`;
  }
  if (key === "http") {
    if (/certificate|x509|tls/.test(d)) return `TLS verification failed. For a self-signed certificate set insecure: true on this check (the certificate badge still reports expiry).`;
    if (/refused/.test(d)) return `The host is up but nothing is listening on that port: the service is stopped, crashed, or moved to another port.`;
    if (/timeout/.test(d)) return `No response within the timeout: the service is hung or overloaded, or a firewall is silently dropping traffic.`;
    if (/no such host/.test(d)) return `The URL's host name doesn't resolve from beacon; see the DNS probe.`;
    const code = last?.http?.code;
    if (code === 401 || code === 403) return `It answers but wants auth (${code}). If that's normal, add ${code} to expect_status.`;
    if (code >= 500) return `The service is running but erroring (${code}): check its logs.`;
    if (code) return `Unexpected status ${code}. If that's normal for this URL, add it to expect_status, or point check url: at a health endpoint.`;
    return null;
  }
  if (key === "tls") {
    if (p.state === "warn") return `The certificate is close to expiry. ACME clients (Let's Encrypt) usually renew at 30 days left; if this one hasn't, check the renewal job or its DNS challenge.`;
    return `The certificate has expired or the TLS handshake failed: renew the certificate, or check the service still serves TLS on this port.`;
  }
  if (key.startsWith("tcp:")) {
    if (/refused/.test(d)) return `The host answered but the port is closed: the service on it is stopped or moved.`;
    return `No answer on that port: the host is down or a firewall drops the traffic.`;
  }
  if (key === "status") return last?.reason ? `Start with the failing probe: ${last.reason}.` : null;
  return null;
}

// ---------------------------------------------------------------- modal
function modalOpen() { return !$("#modal").hidden; }

function openModal(title, body, foot, wide) {
  $("#modal-title").textContent = title;
  $("#modal-body").replaceChildren(body);
  $("#modal-foot").replaceChildren(...(foot || []));
  $("#modal").classList.toggle("wide", !!wide);
  $("#modal").hidden = false;
  setTimeout(() => $("#modal-body").querySelector("input, textarea, select")?.focus(), 30);
}
function closeModal() { $("#modal").hidden = true; }

function field(label, input, hint) {
  return h("div", { class: "field" }, h("label", {}, label), input, hint ? h("div", { class: "hint" }, hint) : null);
}
const input = (value, attrs = {}) => h("input", { class: "input", value: value ?? "", ...attrs });
function problemsEl(err) {
  const items = err.problems?.length ? err.problems : [err.message];
  return h("ul", { class: "problems" }, items.map((p) => h("li", {}, p)));
}

// ---------------------------------------------------------------- admin
async function toggleEdit() {
  if (S.editing) return exitEdit();
  if (!S.page.admin.enabled) {
    toast("Admin is disabled. Run `beacon passwd` on the server (or set BEACON_ADMIN_PASSWORD).", "err");
    return;
  }
  if (!S.page.admin.user) {
    if (!S.page.admin.password) return toast("Sign in through your auth proxy to edit.", "err");
    return openLogin();
  }
  await enterEdit();
}

async function enterEdit() {
  try {
    await loadAdmin();
    S.editing = true;
    closeDrawer();
    render();
  } catch (e) {
    if (e.status === 401) return openLogin();
    toast(e.message, "err");
  }
}

function exitEdit() { S.editing = false; S.admin = null; hideBanner(); render(); }

function openLogin() {
  const pw = input("", { type: "password", autocomplete: "current-password", placeholder: "Admin password" });
  const err = h("div");
  const go = async () => {
    try {
      await api("POST", "/api/login", { password: pw.value });
      closeModal();
      await loadPage();
      await enterEdit();
    } catch (e) { err.replaceChildren(problemsEl(e)); pw.select(); }
  };
  pw.addEventListener("keydown", (e) => { if (e.key === "Enter") go(); });
  openModal("Sign in to edit", h("div", { class: "stack" }, pw, err), [h("span", { class: "grow" }), h("button", { class: "btn primary", onclick: go }, "Sign in")]);
}

// mutate applies fn to a copy of the config and saves it, with optimistic
// concurrency: if someone (CLI, another browser) saved first we reload.
async function mutate(fn, onErr) {
  const cfg = clone(S.admin.config);
  if (fn(cfg) === false) return false;
  try {
    const res = await api("PUT", "/api/admin/config", { version: S.admin.version, config: cfg });
    S.admin.version = res.version;
    await Promise.all([loadAdmin(), loadPage(), loadStatus()]);
    render();
    return true;
  } catch (e) {
    if (e.status === 409) {
      toast("The config changed elsewhere, so it was reloaded. Please redo your change.", "err");
      await Promise.all([loadAdmin(), loadPage()]);
      render();
    } else if (e.status === 401) {
      S.editing = false; render(); openLogin();
    } else if (onErr) onErr(e);
    else toast(e.problems?.[0] || e.message, "err");
    return false;
  }
}

function locate(cfg, id) {
  for (let gi = 0; gi < cfg.groups.length; gi++) {
    const ii = cfg.groups[gi].items.findIndex((i) => i.id === id);
    if (ii >= 0) return [gi, ii];
  }
  return [-1, -1];
}

function openItemEditor(id, groupIndex) {
  const cfg = S.admin.config;
  const [gi0, ii0] = id ? locate(cfg, id) : [groupIndex, -1];
  const orig = id ? cfg.groups[gi0].items[ii0] : { name: "", url: "", icon: "", description: "", check: null };
  const it = clone(orig);
  let monitored = !!it.check;
  const ch = it.check || {};

  const f = {
    name: input(it.name, { placeholder: "Jellyfin" }),
    url: input(it.url, { placeholder: "http://jellyfin.lan:8096", type: "url", inputmode: "url" }),
    ext: input(it.external_url, { placeholder: "https://jellyfin.example.com (optional)", type: "url" }),
    desc: input(it.description, { placeholder: "Optional" }),
    icon: input(it.icon, { placeholder: "jellyfin, https://…, or an emoji" }),
    group: h("select", { class: "input" }, cfg.groups.map((g, i) => h("option", { value: i, selected: i === gi0 }, g.name))),
    host: input(ch.host, { placeholder: "from URL" }),
    ip: input(ch.ip, { placeholder: "e.g. 10.0.0.20" }),
    tcp: input((ch.tcp || []).join(", "), { placeholder: "22, 8443" }),
    curl: input(ch.url, { placeholder: "same as URL, or none" }),
    expect: input((ch.expect_status || []).join(", "), { placeholder: "any code below 400" }),
    interval: input(ch.interval, { placeholder: "global default" }),
    insecure: h("input", { type: "checkbox", checked: !!ch.insecure }),
    noping: h("input", { type: "checkbox", checked: !!ch.no_ping }),
  };

  // iconEl returns a fresh node, so swap it inside a stable box.
  const previewBox = h("div");
  const refreshPreview = () => {
    const v = f.icon.value.trim();
    const kind = !v || /^(https?:\/\/|file:)/.test(v) || /^[a-z0-9][a-z0-9-]*(\.(svg|png|webp))?$/.test(v) ? "image" : "text";
    const src = `/api/admin/icon-preview?icon=${encodeURIComponent(v)}&url=${encodeURIComponent(f.url.value)}`;
    previewBox.replaceChildren(iconEl({ name: f.name.value || "?", icon_kind: kind, icon: kind === "image" ? src : v }));
  };
  let pt;
  const debounced = () => { clearTimeout(pt); pt = setTimeout(refreshPreview, 400); };
  f.icon.addEventListener("input", debounced);
  f.url.addEventListener("change", debounced);
  f.name.addEventListener("input", debounced);
  refreshPreview();

  const upload = h("input", { type: "file", accept: "image/*", hidden: true });
  upload.addEventListener("change", async () => {
    const fd = new FormData();
    fd.append("file", upload.files[0]);
    try {
      const res = await api("POST", "/api/admin/icons", fd);
      f.icon.value = res.icon;
      refreshPreview();
    } catch (e) { toast(e.message, "err"); }
  });

  const checkBox = h("div", { class: "fieldset" },
    h("div", { class: "fieldset-title" }, "Monitoring"),
    h("div", { class: "row" },
      field("DNS name", f.host, "Resolved and pinged"),
      field("IP address", f.ip, "Pinged, and compared with DNS")),
    h("div", { class: "row" },
      field("HTTP check URL", f.curl),
      field("Accepted status codes", f.expect)),
    h("div", { class: "row" },
      field("Extra TCP ports", f.tcp),
      field("Interval", f.interval)),
    h("label", { class: "check" }, f.insecure, "Accept self-signed or invalid TLS in the HTTP check (the certificate is still reported)"),
    h("label", { class: "check" }, f.noping, "Don't ping (for hosts that drop ICMP)"));
  checkBox.hidden = !monitored;

  const seg = h("div", { class: "seg" });
  const segBtn = (label, val) => {
    const b = h("button", { type: "button", class: monitored === val ? "on" : "" }, label);
    b.addEventListener("click", () => { monitored = val; checkBox.hidden = !val; $$("button", seg).forEach((x) => x.classList.toggle("on", x === b)); });
    return b;
  };
  seg.append(segBtn("Link", false), segBtn("Monitored service", true));

  const errBox = h("div");
  const body = h("div", { class: "stack" },
    h("div", { class: "row" }, field("Name", f.name), field("Group", f.group)),
    field("URL", f.url, "Opens in a new tab"),
    field("External URL", f.ext, "Used instead when you open the page from outside your network"),
    h("div", { class: "field" }, h("label", {}, "Icon"),
      h("div", { class: "icon-field" }, previewBox, f.icon, h("button", { type: "button", class: "btn", onclick: () => upload.click() }, "Upload"), upload),
      h("div", { class: "hint" }, "A name from dashboard-icons (proxmox, plex, home-assistant; add -light for dark logos such as github-light), an image URL, an emoji, or leave empty for the site's favicon.")),
    field("Description", f.desc),
    h("div", { class: "field" }, h("div", { class: "lbl" }, "Type"), seg),
    checkBox,
    errBox);

  const save = async () => {
    const next = { ...it, name: f.name.value.trim(), url: f.url.value.trim(), external_url: f.ext.value.trim(), description: f.desc.value.trim(), icon: f.icon.value.trim() };
    if (monitored) {
      next.check = {
        host: f.host.value.trim(), ip: f.ip.value.trim(), url: f.curl.value.trim(),
        tcp: list(f.tcp.value), expect_status: list(f.expect.value).map(Number),
        interval: f.interval.value.trim(), insecure: f.insecure.checked, no_ping: f.noping.checked,
      };
    } else next.check = null;
    const gi = Number(f.group.value);
    const ok = await mutate((c) => {
      if (id) {
        const [g, i] = locate(c, id);
        if (g === gi) c.groups[g].items[i] = next;
        else { c.groups[g].items.splice(i, 1); c.groups[gi].items.push(next); }
      } else c.groups[gi].items.push(next);
    }, (e) => errBox.replaceChildren(problemsEl(e)));
    if (ok) { closeModal(); toast(id ? "Saved" : "Added", "ok"); }
  };

  const del = async () => {
    if (!confirm(`Delete “${orig.name}”?`)) return;
    if (await mutate((c) => { const [g, i] = locate(c, id); c.groups[g].items.splice(i, 1); })) { closeModal(); toast("Deleted"); }
  };
  const shift = (d) => mutate((c) => {
    const [g, i] = locate(c, id);
    const j = i + d;
    if (j < 0 || j >= c.groups[g].items.length) return false;
    const items = c.groups[g].items;
    [items[i], items[j]] = [items[j], items[i]];
  });

  for (const el of Object.values(f)) if (el.tagName === "INPUT" && el.type !== "checkbox" && el.type !== "file") el.addEventListener("keydown", (e) => { if (e.key === "Enter") save(); });

  openModal(id ? `Edit ${orig.name}` : "Add shortcut", body, [
    id ? h("button", { class: "btn danger", onclick: del }, "Delete") : null,
    id ? h("button", { class: "btn ghost", title: "Move earlier", onclick: () => shift(-1) }, "←") : null,
    id ? h("button", { class: "btn ghost", title: "Move later", onclick: () => shift(1) }, "→") : null,
    h("span", { class: "grow" }),
    h("button", { class: "btn", onclick: closeModal }, "Cancel"),
    h("button", { class: "btn primary", onclick: save }, id ? "Save" : "Add"),
  ].filter(Boolean));
}

function promptModal(title, value, onOk) {
  const inp = input(value);
  const err = h("div");
  const go = async () => { const ok = await onOk(inp.value.trim(), (e) => err.replaceChildren(problemsEl(e))); if (ok) closeModal(); };
  inp.addEventListener("keydown", (e) => { if (e.key === "Enter") go(); });
  openModal(title, h("div", { class: "stack" }, inp, err), [h("span", { class: "grow" }), h("button", { class: "btn", onclick: closeModal }, "Cancel"), h("button", { class: "btn primary", onclick: go }, "Save")]);
}

const addGroup = () => promptModal("New group", "", (name, onErr) => mutate((c) => { c.groups.push({ name, items: [] }); }, onErr));
const renameGroup = (gi) => promptModal("Rename group", S.admin.config.groups[gi].name, (name, onErr) => mutate((c) => { c.groups[gi].name = name; }, onErr));
const moveGroup = (gi, d) => mutate((c) => { const j = gi + d; if (j < 0 || j >= c.groups.length) return false; [c.groups[gi], c.groups[j]] = [c.groups[j], c.groups[gi]]; });
function deleteGroup(gi) {
  const g = S.admin.config.groups[gi];
  if (g.items.length && !confirm(`Delete “${g.name}” and its ${g.items.length} shortcuts?`)) return;
  mutate((c) => { c.groups.splice(gi, 1); });
}

// drag and drop (desktop); the editor's ← → buttons cover touch screens
let dragId = null;
let dropTarget = null;
function clearDropMarks() { $$(".drop-before").forEach((e) => e.classList.remove("drop-before")); $$(".drop-into").forEach((e) => e.classList.remove("drop-into")); }
function wireDrag(el) {
  el.addEventListener("dragstart", (e) => { dragId = el.dataset.id; e.dataTransfer.effectAllowed = "move"; e.dataTransfer.setData("text/plain", dragId); el.classList.add("dragging"); });
  el.addEventListener("dragend", () => { el.classList.remove("dragging"); clearDropMarks(); dragId = null; });
  el.addEventListener("dragover", (e) => {
    if (!dragId || el.dataset.id === dragId) return;
    e.preventDefault(); e.stopPropagation();
    clearDropMarks(); el.classList.add("drop-before");
    dropTarget = { group: Number(el.dataset.group), before: el.dataset.id };
  });
  el.addEventListener("drop", (e) => { e.preventDefault(); e.stopPropagation(); doDrop(); });
}
function wireGridDrop(grid) {
  grid.addEventListener("dragover", (e) => {
    if (!dragId) return;
    e.preventDefault(); clearDropMarks(); grid.classList.add("drop-into");
    dropTarget = { group: Number(grid.dataset.group), before: null };
  });
  grid.addEventListener("drop", (e) => { e.preventDefault(); doDrop(); });
}
function doDrop() {
  clearDropMarks();
  const id = dragId, t = dropTarget;
  if (!id || !t) return;
  mutate((c) => {
    const [g, i] = locate(c, id);
    const [item] = c.groups[g].items.splice(i, 1);
    const items = c.groups[t.group].items;
    const at = t.before ? items.findIndex((x) => x.id === t.before) : -1;
    if (at < 0) items.push(item); else items.splice(at, 0, item);
  });
}

// settings
function openSettings(tab = "general") {
  const cfg = clone(S.admin.config);
  cfg.search ||= {}; cfg.checks ||= {}; cfg.network ||= {}; cfg.notify ||= {};
  const f = {
    title: input(cfg.title), subtitle: input(cfg.subtitle),
    theme: h("select", { class: "input" }, ["auto", "dark", "light"].map((t) => h("option", { selected: (cfg.theme || "auto") === t }, t))),
    accent: input(cfg.accent || BRAND_ACCENT, { type: "color", style: { padding: "4px", width: "70px" } }),
    background: input(cfg.background, { placeholder: "https://… image URL (optional)" }),
    engine: input(cfg.search.engine, { placeholder: "https://duckduckgo.com/?q={q}" }),
    bangs: h("textarea", { class: "input code", rows: 6, placeholder: "yt https://www.youtube.com/results?search_query={q}" }, (cfg.search.bangs || []).map((b) => `${b.key} ${b.url}`).join("\n")),
    interval: input(cfg.checks.interval, { placeholder: "60s" }),
    timeout: input(cfg.checks.timeout, { placeholder: "5s" }),
    certwarn: input(cfg.checks.cert_warn_days || "", { type: "number", placeholder: "21", min: 1 }),
    histdays: input(cfg.checks.history_days || "", { type: "number", placeholder: "30", min: 1, max: 400 }),
    dns: input(cfg.checks.dns_server, { placeholder: "system resolver" }),
    cidrs: h("textarea", { class: "input code", rows: 3 }, (cfg.network.internal_cidrs || []).join("\n")),
    webhook: input(cfg.notify.webhook_url, { placeholder: "https://ntfy.sh/your-topic" }),
    format: h("select", { class: "input" }, ["ntfy", "json"].map((t) => h("option", { selected: (cfg.notify.format || "ntfy") === t }, t))),
  };
  const test = h("button", { class: "btn", type: "button" }, "Send test");
  test.addEventListener("click", async () => {
    try { await api("POST", "/api/admin/notify-test", { webhook_url: f.webhook.value.trim(), format: f.format.value }); toast("Test sent", "ok"); }
    catch (e) { toast(e.message, "err"); }
  });

  const panes = {
    general: h("div", { class: "stack" },
      h("div", { class: "row" }, field("Title", f.title), field("Footer text", f.subtitle)),
      h("div", { class: "row" }, field("Default theme", f.theme, "Each device can override it with the theme button"), field("Accent colour", f.accent)),
      field("Background image", f.background)),
    search: h("div", { class: "stack" },
      field("Search engine", f.engine, "Use {q} where the query goes"),
      field("Bangs", f.bangs, "One per line: key URL. Typing “!key words” uses that URL.")),
    monitoring: h("div", { class: "stack" },
      h("div", { class: "row" }, field("Check interval", f.interval), field("Timeout", f.timeout)),
      h("div", { class: "row" }, field("Warn when a certificate has fewer days than", f.certwarn), field("DNS server for checks", f.dns, "e.g. your Pi-hole: 10.0.0.53")),
      h("div", { class: "row" }, field("Keep check history (days)", f.histdays, "Results and state changes in data/beacon.db"), h("div")),
      field("Internal networks", f.cidrs, "One CIDR per line. Visitors from these get each item's URL; everyone else gets its external URL.")),
    notifications: h("div", { class: "stack" },
      field("Webhook URL", f.webhook, "Called when a service goes down, recovers, or its certificate nears expiry"),
      h("div", { class: "row" }, field("Format", f.format, "ntfy: plain text body. json: a JSON object (n8n, Home Assistant, Gotify bridge…)"), h("div", { class: "field" }, h("div", { class: "lbl" }, " "), test))),
  };
  const tabs = h("div", { class: "tabs" });
  const paneBox = h("div");
  const show = (k) => { $$("button", tabs).forEach((b) => b.classList.toggle("on", b.dataset.k === k)); paneBox.replaceChildren(panes[k]); };
  for (const k of Object.keys(panes)) tabs.append(h("button", { "data-k": k, onclick: () => show(k) }, k[0].toUpperCase() + k.slice(1)));
  // Panes are built once, so edits survive switching tabs.
  show(tab);

  const errBox = h("div", { style: { marginTop: "14px" } });
  const save = async () => {
    const bangs = f.bangs.value.split("\n").map((l) => l.trim()).filter(Boolean).map((l) => { const [key, ...u] = l.split(/\s+/); return { key: key.replace(/^!/, ""), url: u.join(" ") }; });
    const ok = await mutate((c) => {
      c.title = f.title.value.trim(); c.subtitle = f.subtitle.value.trim();
      c.theme = f.theme.value; c.accent = f.accent.value === BRAND_ACCENT && !cfg.accent ? "" : f.accent.value; c.background = f.background.value.trim();
      c.search = { engine: f.engine.value.trim(), bangs };
      c.checks = { interval: f.interval.value.trim(), timeout: f.timeout.value.trim(), cert_warn_days: Number(f.certwarn.value) || 0, history_days: Number(f.histdays.value) || 0, dns_server: f.dns.value.trim() };
      c.network = { internal_cidrs: list(f.cidrs.value) };
      c.notify = { webhook_url: f.webhook.value.trim(), format: f.format.value };
    }, (e) => errBox.replaceChildren(problemsEl(e)));
    if (ok) { closeModal(); toast("Settings saved", "ok"); }
  };
  openModal("Settings", h("div", {}, tabs, paneBox, errBox), [h("span", { class: "grow" }), h("button", { class: "btn", onclick: closeModal }, "Cancel"), h("button", { class: "btn primary", onclick: save }, "Save")]);
}

async function openYaml() {
  let data;
  try { data = await api("GET", "/api/admin/raw"); } catch (e) { return toast(e.message, "err"); }
  const ta = h("textarea", { class: "input code", rows: 26, spellcheck: "false" }, data.yaml);
  ta.addEventListener("keydown", (e) => {
    if (e.key === "Tab") { e.preventDefault(); const s = ta.selectionStart; ta.setRangeText("  ", s, ta.selectionEnd, "end"); }
    if ((e.ctrlKey || e.metaKey) && e.key === "s") { e.preventDefault(); save(); }
  });
  const msg = h("div", { style: { marginTop: "10px" } });
  if (data.load_error) msg.replaceChildren(problemsEl({ message: data.load_error }));
  const validate = async () => {
    try { await api("POST", "/api/admin/validate", { yaml: ta.value }); msg.replaceChildren(h("div", { class: "muted small" }, "✓ Valid")); return true; }
    catch (e) { msg.replaceChildren(problemsEl(e)); return false; }
  };
  const save = async () => {
    try {
      const res = await api("PUT", "/api/admin/raw", { version: data.version, yaml: ta.value });
      data.version = res.version;
      await Promise.all([loadAdmin(), loadPage(), loadStatus()]);
      render(); closeModal(); toast("YAML saved", "ok");
    } catch (e) {
      if (e.status === 409) msg.replaceChildren(problemsEl({ message: "The file changed on disk since you opened it. Copy your edits, close and reopen." }));
      else msg.replaceChildren(problemsEl(e));
    }
  };
  openModal("Edit config.yaml", h("div", {}, h("div", { class: "muted small", style: { marginBottom: "10px" } }, `${S.admin.path} · saved exactly as written, comments included · Ctrl+S saves`), ta, msg),
    [h("button", { class: "btn", onclick: validate }, "Validate"), h("span", { class: "grow" }), h("button", { class: "btn", onclick: closeModal }, "Cancel"), h("button", { class: "btn primary", onclick: save }, "Save")], true);
}

async function openHistory() {
  let entries;
  try { entries = await api("GET", "/api/admin/history"); } catch (e) { return toast(e.message, "err"); }
  const viewer = h("div");
  const rows = entries.map((e) => h("div", { class: "hist-row" },
    h("span", { class: "when" }, new Date(e.time).toLocaleString(), h("span", { class: "muted small" }, `  ·  ${e.version} · ${e.size} bytes`)),
    h("button", { class: "mini-btn", onclick: async () => {
      const res = await api("GET", `/api/admin/history/${encodeURIComponent(e.name)}`, undefined, true);
      viewer.replaceChildren(h("textarea", { class: "input code", rows: 14, readonly: true, style: { marginTop: "12px" } }, await res.text()));
    } }, "View"),
    h("button", { class: "mini-btn", onclick: async () => {
      if (!confirm("Restore this version? The current config is backed up first.")) return;
      try {
        await api("POST", "/api/admin/rollback", { name: e.name });
        await Promise.all([loadAdmin(), loadPage(), loadStatus()]);
        render(); closeModal(); toast("Restored", "ok");
      } catch (err) { toast(err.message, "err"); }
    } }, "Restore")));
  openModal("Config history", h("div", {},
    h("p", { class: "muted small", style: { marginTop: 0 } }, "Every save keeps the previous file (the last 50). Restoring also backs up the current one, so it can be undone. CLI: beacon history / beacon rollback 1"),
    rows.length ? h("div", { class: "hist" }, rows) : h("p", { class: "muted" }, "No saved versions yet."), viewer), [], true);
}

async function logout() {
  await api("POST", "/api/logout").catch(() => {});
  exitEdit();
  await loadPage();
  toast("Signed out");
}

// ---------------------------------------------------------------- events
function wire() {
  const q = $("#q");
  q.addEventListener("input", () => { S.query = q.value; S.sel = 0; applyFilter(); });
  q.addEventListener("keydown", (e) => {
    const vis = visibleTiles();
    if (e.key === "Enter") { e.preventDefault(); runSearch(e.ctrlKey || e.metaKey); }
    else if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      if (!vis.length) return;
      e.preventDefault();
      S.sel = (S.sel + (e.key === "ArrowDown" ? 1 : -1) + vis.length) % vis.length;
      applyFilter();
      vis[S.sel]?.scrollIntoView({ block: "nearest" });
    } else if (e.key === "Escape") { q.value = ""; S.query = ""; applyFilter(); q.blur(); }
  });

  document.addEventListener("keydown", (e) => {
    const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName);
    if (e.key === "Escape") {
      if (popFor) return closeProbe();
      if (modalOpen()) return closeModal();
      if (S.drawerId) return closeDrawer();
    }
    if (typing || modalOpen() || e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === "/") { e.preventDefault(); q.focus(); return; }
    // Typing anywhere starts a search.
    if (e.key.length === 1 && /\S/.test(e.key)) q.focus();
  });

  $("#theme-btn").addEventListener("click", cycleTheme);
  $("#edit-btn").addEventListener("click", toggleEdit);
  $("#editbar").addEventListener("click", (e) => {
    const act = e.target.closest("[data-act]")?.dataset.act;
    ({ settings: () => openSettings(), yaml: openYaml, history: openHistory, logout, done: exitEdit })[act]?.();
  });
  $("#drawer").addEventListener("click", (e) => { if (e.target.id === "drawer" || e.target.closest("[data-close]")) closeDrawer(); });
  // The popover closes on a click outside it (its anchor toggles it itself).
  document.addEventListener("pointerdown", (e) => {
    if (popFor && !e.target.closest("#pop") && e.target.closest("[data-key], .probe.clickable") !== popFor.anchor) closeProbe();
  }, true);
  addEventListener("resize", placeProbe);
  document.addEventListener("scroll", (e) => { if (popFor && !(e.target instanceof Node && $("#pop").contains(e.target))) placeProbe(); }, true);
  $("#modal").addEventListener("mousedown", (e) => { if (e.target.id === "modal") closeModal(); });
  $("#modal").addEventListener("click", (e) => { if (e.target.closest("[data-close]")) closeModal(); });
  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", applyTheme);
  document.addEventListener("visibilitychange", () => { if (!document.hidden) { tickClock(); refresh(); } });
}

async function main() {
  wire();
  tickClock();
  setInterval(tickClock, 1000);
  applyTheme();
  try {
    await Promise.all([loadPage(), loadStatus()]);
  } catch {
    S.offline = true;
    showBanner("Can't reach the beacon server.");
  }
  render();
  setInterval(() => { if (!document.hidden) refresh(); }, 15000);
  if ("serviceWorker" in navigator && window.isSecureContext) navigator.serviceWorker.register("/sw.js").catch(() => {});
  // Autofocus search on desktop only (on phones it would pop the keyboard).
  if (matchMedia("(pointer: fine)").matches) $("#q").focus();
}

main();
