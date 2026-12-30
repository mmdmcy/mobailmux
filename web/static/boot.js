(() => {
  "use strict";

  // Guard against duplicate execution if boot.js retries while an initial script finishes late.
  if (window.__mbxWeb) return;

  const APP_SRC = "/app.js?v=__MBX_SHELL__";
  const BOOT_GRACE_MS = 3500;
  const ATTEMPT_TIMEOUT_MS = 8000;
  const RETRY_DELAYS_MS = [600, 1800, 3500];
  let attempt = 0;
  let attemptSeq = 0;
  let bootTimer = null;
  let retryTimer = null;
  let attemptTimer = null;
  let loading = false;
  let startedRecovery = false;
  let statusEl = null;

  function clearBootTimer() {
    if (bootTimer) {
      clearTimeout(bootTimer);
      bootTimer = null;
    }
  }

  function clearRetryTimer() {
    if (retryTimer) {
      clearTimeout(retryTimer);
      retryTimer = null;
    }
  }

  function clearAttemptTimer() {
    if (attemptTimer) {
      clearTimeout(attemptTimer);
      attemptTimer = null;
    }
  }

  function isOwnSWRegistration(reg) {
    if (!reg || !reg.scope) return false;
    try {
      const scopeUrl = new URL(reg.scope);
      if (scopeUrl.origin !== window.location.origin) return false;
      const worker = reg.active || reg.waiting || reg.installing;
      if (worker && worker.scriptURL) {
        const scriptUrl = new URL(worker.scriptURL);
        return scriptUrl.origin === window.location.origin && scriptUrl.pathname === "/sw.js";
      }
      return scopeUrl.pathname === "/";
    } catch {
      return false;
    }
  }

  function updateStatus(text) {
    if (statusEl) statusEl.textContent = text;
  }

  function forceCleanReload() {
    clearBootTimer();
    clearRetryTimer();
    clearAttemptTimer();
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
      .then((regs) => Promise.allSettled(regs.filter(isOwnSWRegistration).map((r) => r.unregister())))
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
    clearBootTimer();
    startedRecovery = true;
    loading = true;
    attempt += 1;
    const mySeq = ++attemptSeq;
    renderRecoveryUI();
    updateStatus(`Reconnecting to mbx-web (attempt ${attempt})…`);

    const finishAttempt = () => {
      if (mySeq !== attemptSeq) return;
      clearAttemptTimer();
      loading = false;
      if (window.__mbxWeb) {
        clearRetryTimer();
        return;
      }
      scheduleNextRetry();
    };

    const script = document.createElement("script");
    script.src = `${APP_SRC}&retry=${attempt}&t=${Date.now()}`;
    script.async = false;
    script.onload = finishAttempt;
    script.onerror = finishAttempt;
    attemptTimer = setTimeout(() => {
      script.onload = null;
      script.onerror = null;
      if (script.parentNode) script.parentNode.removeChild(script);
      finishAttempt();
    }, ATTEMPT_TIMEOUT_MS);
    (document.body || document.documentElement).appendChild(script);
  }

  const startRecovery = () => {
    clearBootTimer();
    if (window.__mbxWeb || startedRecovery) return;
    startedRecovery = true;
    renderRecoveryUI();
    scheduleNextRetry();
  };

  const onWake = () => {
    if (window.__mbxWeb) {
      clearBootTimer();
      clearRetryTimer();
      clearAttemptTimer();
      return;
    }
    if (document.visibilityState === "visible") {
      if (!startedRecovery) {
        startRecovery();
        return;
      }
      if (attempt >= RETRY_DELAYS_MS.length) attempt = RETRY_DELAYS_MS.length - 1;
      retryLoadApp();
    }
  };

  window.addEventListener("online", onWake);
  document.addEventListener("visibilitychange", onWake);
  // Arm watchdog before app.js starts downloading so a hanging first fetch still recovers.
  bootTimer = setTimeout(startRecovery, BOOT_GRACE_MS);
  window.addEventListener("DOMContentLoaded", () => {
    if (window.__mbxWeb) {
      clearBootTimer();
      clearRetryTimer();
      clearAttemptTimer();
    }
  }, { once: true });
})();
