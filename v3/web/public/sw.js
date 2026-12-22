// Build pins only. Never persist a navigation, credential, API reply or error.
const prefix = "darkfactory-shell-";
const version = prefix + "static-__REVISION__";
const shell = ["/manifest.webmanifest", /* built files */];
const types = {
  webmanifest: ["application/manifest+json"],
  js: ["text/javascript", "application/javascript"],
  css: ["text/css"],
  woff2: ["font/woff2"],
  png: ["image/png"],
  svg: ["image/svg+xml"],
};

function asset(path) {
  return path === "/manifest.webmanifest" || /^\/(assets|icons)\/[\w.-]+$/.test(path);
}

self.addEventListener("install", (event) => {
  event.waitUntil((async () => {
    const cache = await caches.open(version);
    await Promise.all(shell.filter(asset).map(async (path) => {
      const response = await fetch(path, {
        credentials: "same-origin", redirect: "error", cache: "no-store",
      });
      const mime = response.headers.get("Content-Type")?.split(";")[0].trim();
      if (response.status !== 200 || response.redirected || response.type !== "basic" ||
          !types[path.split(".").pop()]?.includes(mime)) return;
      await cache.put(path, response);
    }));
    await self.skipWaiting();
  })());
});

self.addEventListener("activate", (event) => {
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(keys.filter((key) => key.startsWith(prefix) && key !== version)
      .map((key) => caches.delete(key)));
    await self.clients.claim();
  })());
});

// No saved HTML, even for '/'. With no network, boot only the pinned client
// into its empty offline state. A fresh owner read is required after recovery.
function offline() {
  const script = shell.find((path) => /^\/assets\/index-[\w-]+\.js$/.test(path));
  const css = shell.find((path) => /^\/assets\/index-[\w-]+\.css$/.test(path));
  return new Response(`<!doctype html><html lang="ru"><meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
    <meta name="theme-color" content="#f4f4f2"><title>Darkfactory</title>
    ${css ? `<link rel="stylesheet" href="${css}">` : ""}
    <div id="root"><p role="alert">Нет связи с сервером.</p><a href="">Повторить</a></div>
    ${script ? `<script type="module" src="${script}"></script>` : ""}</html>`, {
    headers: {
      "Content-Type": "text/html; charset=utf-8",
      "Cache-Control": "no-store",
      "Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; connect-src 'self'; worker-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
      "Referrer-Policy": "no-referrer",
      "X-Content-Type-Options": "nosniff",
      "X-Frame-Options": "DENY",
    },
  });
}

self.addEventListener("fetch", (event) => {
  const request = event.request;
  if (request.method !== "GET" || request.headers.has("Authorization")) return;
  const url = new URL(request.url);
  if (url.origin !== self.location.origin) return;
  // All API, Mini App, health and unlisted URLs bypass this worker. Never
  // substitute a cached response for an HTTP denial or service failure.
  const network = () => fetch(request, { credentials: "same-origin" });
  if (url.pathname === "/" && request.mode === "navigate") {
    event.respondWith(network().catch(offline));
  } else if (!url.search && asset(url.pathname) && shell.includes(url.pathname)) {
    event.respondWith(network().catch(async (error) => {
      const cached = await caches.match(url.pathname, { cacheName: version });
      if (!cached) throw error;
      return cached;
    }));
  }
});
