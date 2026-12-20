// The build pins the exact assets for this shell, including the fonts and icons.
const prefix = "darkfactory-shell-";
const version = prefix + "__REVISION__";
const shell = ["/", "/manifest.webmanifest", /* built files */];

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches.open(version).then((cache) =>
      cache.addAll(shell.map((path) => new Request(path, {
        credentials: "same-origin", redirect: "error", cache: "reload",
      }))),
    ),
  );
});

self.addEventListener("activate", (event) => {
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(keys.filter((key) => key.startsWith(prefix) && key !== version)
      .map((key) => caches.delete(key)));
    await self.clients.claim();
  })());
});

self.addEventListener("fetch", (event) => {
  const request = event.request;
  const url = new URL(request.url);
  // Never intercept API, Mini App, health checks, writes or arbitrary URLs.
  if (request.method !== "GET" || url.origin !== self.location.origin || !shell.includes(url.pathname)) return;
  const network = () => fetch(request, { credentials: "same-origin" });
  const cached = () => caches.match(url.pathname, { cacheName: version });
  // Query parameters select a view, not a different HTML document.
  event.respondWith(url.pathname === "/"
    ? network().catch(cached)
    : cached().then((response) => response || network()));
});
