(() => {
  "use strict";

  // Guard against duplicate execution if the watchdog is evaluated after app.js already initialized.
  if (window.__mbxWeb) return;

  const APP_SRC = "/app.js?v=__MBX_SHELL__";
  const BOOT_GRACE_MS = 3500;
  const ATTEMPT_TIMEOUT_MS = 8000;
  const RETRY_DELAYS_MS = [500, 1200, 2500, 4000, 6000];
  let attempt = 0;
  let attemptSeq = 0;
  let bootTimer = null;
  let retryTimer = null;
  let attemptTimer = null;
  let loading = false;
  let startedRecovery = false;
  let cleanedLegacySW = false;
  let disarmed = false;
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

  function cleanupLegacySW() {
    const tasks = [];
    if ("serviceWorker" in navigator && typeof navigator.serviceWorker.getRegistrations === "function") {
      tasks.push(
        navigator.serviceWorker.getRegistrations()
          .then((regs) => Promise.allSettled(regs.filter(isOwnSWRegistration).map((r) => r.unregister())))
          .catch(() => {})
      );
    }
    if ("caches" in window && typeof window.caches.keys === "function") {
      tasks.push(
        window.caches.keys()
          .then((keys) => Promise.allSettled(
            keys.filter((k) => k.startsWith("mbx-web-shell-")).map((k) => window.caches.delete(k))
          ))
          .catch(() => {})
      );
    }
    return Promise.allSettled(tasks);
  }

  function disarm() {
    if (disarmed) return;
    disarmed = true;
    clearBootTimer();
    clearRetryTimer();
    clearAttemptTimer();
    window.removeEventListener("online", onWake);
    window.removeEventListener("pageshow", onWake);
    window.removeEventListener("focus", onWake);
    document.removeEventListener("visibilitychange", onWake);
  }

  window.__mbxBootDisarm = disarm;

  function updateStatus(text) {
    if (statusEl) statusEl.textContent = text;
  }

  function forceCleanReload() {
    clearBootTimer();
    clearRetryTimer();
    clearAttemptTimer();
    updateStatus("Reloading mbx-web…");
    let settled = false;
    const finish = () => {
      if (settled) return;
      settled = true;
      window.location.reload();
    };
    setTimeout(finish, 600);
    cleanupLegacySW().then(finish, finish);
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

  function showBootErrorIfAny() {
    const errText = typeof window.__mbxBootError === "string" ? window.__mbxBootError.trim() : "";
    if (!errText) return false;
    clearBootTimer();
    clearRetryTimer();
    clearAttemptTimer();
    startedRecovery = true;
    renderRecoveryUI();
    updateStatus(`mbx-web failed to start (${errText}). Tap Reload to recover.`);
    return true;
  }

  function scheduleNextRetry() {
    clearRetryTimer();
    if (disarmed || window.__mbxWeb) {
      disarm();
      return;
    }
    if (showBootErrorIfAny()) return;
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
    if (disarmed || window.__mbxWeb || loading) {
      if (window.__mbxWeb) disarm();
      return;
    }
    if (showBootErrorIfAny()) return;
    clearBootTimer();
    startedRecovery = true;
    loading = true;
    attempt += 1;
    const mySeq = ++attemptSeq;
    renderRecoveryUI();
    updateStatus(`Reconnecting to mbx-web (attempt ${attempt})…`);
    if (!cleanedLegacySW) {
      cleanedLegacySW = true;
      cleanupLegacySW();
    }

    const finishAttempt = () => {
      if (mySeq !== attemptSeq) return;
      clearAttemptTimer();
      loading = false;
      if (window.__mbxWeb) {
        disarm();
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

  function startRecovery(immediate = false) {
    clearBootTimer();
    if (disarmed || window.__mbxWeb) {
      disarm();
      return;
    }
    if (showBootErrorIfAny()) return;
    if (startedRecovery) return;
    startedRecovery = true;
    renderRecoveryUI();
    if (!cleanedLegacySW) {
      cleanedLegacySW = true;
      cleanupLegacySW();
    }
    if (immediate) {
      retryLoadApp();
      return;
    }
    scheduleNextRetry();
  }

  function onWake() {
    if (disarmed || window.__mbxWeb) {
      disarm();
      return;
    }
    if (document.visibilityState === "visible") {
      if (!startedRecovery) {
        startRecovery(true);
        return;
      }
      if (attempt >= RETRY_DELAYS_MS.length) attempt = RETRY_DELAYS_MS.length - 1;
      retryLoadApp();
    }
  }

  const appScript = document.getElementById("mbx-app-script");
  if (appScript) {
    appScript.addEventListener("error", () => startRecovery(true), { once: true });
  }

  window.addEventListener("online", onWake);
  window.addEventListener("pageshow", onWake);
  window.addEventListener("focus", onWake);
  document.addEventListener("visibilitychange", onWake);
  // Arm watchdog for hung initial fetches that prevent DOMContentLoaded from firing.
  bootTimer = setTimeout(() => startRecovery(false), BOOT_GRACE_MS);
  window.addEventListener("DOMContentLoaded", () => {
    if (window.__mbxWeb) {
      disarm();
      return;
    }
    // A deferred app.js runs before DOMContentLoaded; reaching this event without
    // window.__mbxWeb means the initial script failed to load or threw during startup.
    startRecovery(true);
  }, { once: true });
})();
