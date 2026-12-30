const SHELL_CACHE = "mbx-web-shell-__MBX_SHELL__";
const CORE_ASSETS = [
  "/style.css?v=__MBX_SHELL__",
  "/app.js?v=__MBX_SHELL__",
  "/boot.js?v=__MBX_SHELL__",
];
const OPTIONAL_ASSETS = [
  "/manifest.webmanifest",
  "/icon.svg",
  "/icon-180.png",
  "/icon-192.png",
  "/icon-512.png",
  "/icon-maskable-512.png",
];
const SHELL_ASSETS = [...CORE_ASSETS, ...OPTIONAL_ASSETS];
const RETRY_DELAYS_MS = [350, 900];

function isCacheFirstAsset(url) {
  const p = url.pathname;
  if ((p === "/style.css" || p === "/app.js" || p === "/boot.js") && url.searchParams.has("v")) {
    return true;
  }
  return p === "/icon.svg" || p.startsWith("/icon-");
}

function isValidAssetResponse(url, res) {
  if (!res || !res.ok) return false;
  const ct = String(res.headers.get("content-type") || "").toLowerCase();
  const p = url.pathname;
  if (p.endsWith(".js") && ct.includes("text/html")) return false;
  if (p.endsWith(".css") && ct.includes("text/html")) return false;
  return true;
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function fetchWithRetry(req) {
  let lastErr = null;
  for (let i = 0; i <= RETRY_DELAYS_MS.length; i++) {
    try {
      const res = await fetch(req);
      if (res.status !== 502 && res.status !== 503 && res.status !== 504) {
        return res;
      }
      if (i === RETRY_DELAYS_MS.length) return res;
    } catch (err) {
      lastErr = err;
      if (i === RETRY_DELAYS_MS.length) throw lastErr;
    }
    await sleep(RETRY_DELAYS_MS[i]);
  }
  throw lastErr || new Error("fetch failed");
}

async function matchShellCache(req) {
  try {
    const cache = await caches.open(SHELL_CACHE);
    const hit = await cache.match(req);
    if (hit) return { cache, hit };
    const anyHit = await caches.match(req);
    return { cache, hit: anyHit || null };
  } catch {
    return { cache: null, hit: null };
  }
}

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches.open(SHELL_CACHE).then(async (cache) => {
      await cache.addAll(CORE_ASSETS);
      await Promise.allSettled(OPTIONAL_ASSETS.map((u) => cache.add(u)));
    }).then(() => self.skipWaiting())
  );
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches.keys().then((keys) =>
      Promise.all(
        keys
          .filter((k) => k.startsWith("mbx-web-shell-") && k !== SHELL_CACHE)
          .map((k) => caches.delete(k))
      )
    ).then(() => self.clients.claim())
  );
});

self.addEventListener("fetch", (event) => {
  const req = event.request;
  if (req.method !== "GET") return;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;
  // Never intercept API, auth/OIDC, or uploaded media requests.
  if (url.pathname.startsWith("/api/") || url.pathname.startsWith("/auth/")) return;
  if (url.searchParams.has("retry")) return;
  if (req.mode === "navigate") return;

  if (isCacheFirstAsset(url)) {
    event.respondWith((async () => {
      const { cache, hit } = await matchShellCache(req);
      if (hit && isValidAssetResponse(url, hit)) return hit;
      try {
        const res = await fetchWithRetry(req);
        if (cache && isValidAssetResponse(url, res)) {
          cache.put(req, res.clone()).catch(() => {});
        }
        return res;
      } catch {
        if (hit) return hit;
        return Response.error();
      }
    })());
    return;
  }

  event.respondWith(
    fetchWithRetry(req)
      .then((res) => {
        if (isValidAssetResponse(url, res) && SHELL_ASSETS.includes(url.pathname)) {
          const copy = res.clone();
          caches.open(SHELL_CACHE).then((cache) => cache.put(req, copy)).catch(() => {});
        }
        return res;
      })
      .catch(() => caches.match(req).then((cached) => cached || Response.error()).catch(() => Response.error()))
  );
});
