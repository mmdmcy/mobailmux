// Cleanup-only service worker: mbx-web relies on immutable HTTP caching and an
// inline boot recovery watchdog rather than SW fetch interception, avoiding
// iOS standalone PWA Service Worker suspension freezes.
const SHELL_VERSION = "mbx-web-shell-__MBX_SHELL__";

self.addEventListener("install", () => {
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil((async () => {
    try {
      const keys = await caches.keys();
      await Promise.all(
        keys
          .filter((k) => k.startsWith("mbx-web-shell-"))
          .map((k) => caches.delete(k))
      );
    } catch {
      // Ignore cache cleanup errors.
    }
    try {
      await self.registration.unregister();
    } catch {
      // Ignore unregister errors.
    }
  })());
});
