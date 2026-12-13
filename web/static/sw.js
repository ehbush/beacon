// beacon service worker. Everything is network-first: the server is on the
// LAN, so the network is fast and an upgrade shows up on the very next load.
// The cache is only the fallback for when the server can't be reached.
const CACHE = "beacon-v2";
const SHELL = ["/", "/style.css", "/app.js", "/brand/mark.png", "/brand/favicon-64.png", "/manifest.webmanifest"];
// A host that is down doesn't refuse connections, it just never answers:
// give up on the network after this long and show the cached copy.
const NETWORK_TIMEOUT = 3000;

self.addEventListener("install", (e) => {
  e.waitUntil(caches.open(CACHE).then((c) => c.addAll(SHELL)).then(() => self.skipWaiting()));
});
self.addEventListener("activate", (e) => {
  e.waitUntil(caches.keys().then((ks) => Promise.all(ks.filter((k) => k !== CACHE).map((k) => caches.delete(k)))).then(() => self.clients.claim()));
});

self.addEventListener("fetch", (e) => {
  const url = new URL(e.request.url);
  if (e.request.method !== "GET" || url.origin !== location.origin) return;
  if (url.pathname.startsWith("/api/") && url.pathname !== "/api/page" && url.pathname !== "/api/status") return;
  if (url.pathname === "/metrics") return;
  e.respondWith(networkFirst(e.request));
});

async function networkFirst(req) {
  const cache = await caches.open(CACHE);
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), NETWORK_TIMEOUT);
  try {
    const res = await fetch(req, { signal: ctrl.signal });
    if (res.ok) cache.put(req, res.clone());
    return res;
  } catch (err) {
    const hit = await cache.match(req);
    if (hit) return hit;
    throw err;
  } finally {
    clearTimeout(timer);
  }
}
