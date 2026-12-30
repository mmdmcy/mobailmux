(() => {
  "use strict";

  // Normal boot: app.js executed and registered its exports.
  if (window.__mbxWeb) return;

  const APP_SRC = "/app.js?v=__MBX_SHELL__";
  const RETRY_DELAYS_MS = [600, 1800, 3500];
  let attempt = 0;
  let retryTimer = null;
  let loading = false;
  let statusEl = null;

  function clearRetryTimer() {
    if (retryTimer) {
      clearTimeout(retryTimer);
      retryTimer = null;
    }
  }

  function updateStatus(text) {
    if (statusEl) statusEl.textContent = text;
  }

  function forceCleanReload() {
    clearRetryTimer();
    updateStatus("Reloading mbx-web…");
    const reloadNow = () => window.location.reload();
    if (!("serviceWorker" in navigator) || typeof navigator.serviceWorker.getRegistrations !== "function") {
      reloadNow();
      return;
    }
    let settled = false;
    const finish = () => {
      if (settled) return;
      settled = true;
      reloadNow();
    };
    setTimeout(finish, 600);
    navigator.serviceWorker.getRegistrations()
      .then((regs) => Promise.allSettled(regs.map((r) => r.unregister())))
      .then(finish, finish);
  }

  function renderRecoveryUI() {
    const messages = document.getElementById("messages");
    if (!messages || document.getElementById("mbx-boot-recovery")) return;
    messages.textContent = "";
    const wrap = document.createElement("div");
    wrap.id = "mbx-boot-recovery";
    wrap.className = "empty-state";
    const h2 = document.createElement("h2");
    h2.textContent = "Reconnecting to mbx-web";
    const p = document.createElement("p");
    p.textContent = "The app script did not finish loading after waking up. Retrying automatically…";
    statusEl = p;
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "btn btn-primary";
    btn.textContent = "Reload";
    btn.addEventListener("click", forceCleanReload);
    wrap.append(h2, p, btn);
    messages.appendChild(wrap);
  }

  function scheduleNextRetry() {
    clearRetryTimer();
    if (window.__mbxWeb) return;
    if (attempt >= RETRY_DELAYS_MS.length) {
      updateStatus("Could not load mbx-web after waking up. Tap Reload to reconnect.");
      return;
    }
    const delay = RETRY_DELAYS_MS[attempt];
    retryTimer = setTimeout(() => {
      retryTimer = null;
      retryLoadApp();
    }, delay);
  }

  function retryLoadApp() {
    if (window.__mbxWeb || loading) return;
    loading = true;
    attempt += 1;
    renderRecoveryUI();
    updateStatus(`Reconnecting to mbx-web (attempt ${attempt})…`);

    const script = document.createElement("script");
    script.src = `${APP_SRC}&retry=${attempt}&t=${Date.now()}`;
    script.async = false;
    script.onload = () => {
      loading = false;
      if (window.__mbxWeb) {
        clearRetryTimer();
        return;
      }
      scheduleNextRetry();
    };
    script.onerror = () => {
      loading = false;
      scheduleNextRetry();
    };
    document.body.appendChild(script);
  }

  const onWake = () => {
    if (window.__mbxWeb) return;
    if (document.visibilityState === "visible") {
      if (attempt >= RETRY_DELAYS_MS.length) attempt = RETRY_DELAYS_MS.length - 1;
      retryLoadApp();
    }
  };

  window.addEventListener("online", onWake);
  document.addEventListener("visibilitychange", onWake);
  renderRecoveryUI();
  scheduleNextRetry();
})();
