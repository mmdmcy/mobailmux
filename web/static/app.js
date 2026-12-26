(() => {
  "use strict";

  const COLLAPSED_GROUPS_KEY = "mbx-web-collapsed-groups";
  const VOICE_LANG_KEY = "mbx-web-voice-lang";
  const VALID_VOICE_LANGS = new Set(["", "en-US", "nl-NL"]);
  const MESSAGE_PAGE_SIZE = 40;

  function loadVoiceLang() {
    try {
      const v = localStorage.getItem(VOICE_LANG_KEY);
      return v && VALID_VOICE_LANGS.has(v) ? v : "";
    } catch {
      return "";
    }
  }

  function saveVoiceLang(lang) {
    try {
      localStorage.setItem(VOICE_LANG_KEY, VALID_VOICE_LANGS.has(lang) ? lang : "");
    } catch {
      // ignore storage errors
    }
  }

  function loadCollapsedGroups() {
    try {
      const raw = localStorage.getItem(COLLAPSED_GROUPS_KEY);
      if (!raw) return new Set();
      const parsed = JSON.parse(raw);
      return Array.isArray(parsed)
        ? new Set(parsed.filter((x) => typeof x === "string"))
        : new Set();
    } catch {
      return new Set();
    }
  }

  function saveCollapsedGroups(set) {
    try {
      localStorage.setItem(COLLAPSED_GROUPS_KEY, JSON.stringify([...set]));
    } catch {
      // ignore storage errors
    }
  }

  const state = {
    authInfo: { host: "", oidc: false, oidc_auto: false, oidc_start: "/auth/oidc/start" },
    host: "",
    devices: [],
    meta: { harnesses: [], roots: [], dirs: [], workspace_groups: [] },
    sessions: [],
    activeId: null,
    activeSession: null,
    messages: [],
    totalMessages: 0,
    hasMoreMessages: false,
    nextBefore: 0,
    loadingEarlier: false,
    streaming: false,
    streamAbort: null,
    liveRun: null, // { startedAtMs, phase, currentTool, reconnecting }
    liveTimer: null,
    pendingImages: [], // {id, url, name, mime}
    followBottom: true,
    pollTimer: null,
    recovering: false,
    recoveryCancel: null,
    recoveryTriggerNow: null,
    dismissedTerminalNotices: new Set(),
    selectedHarness: "agy",
    selectedEffort: "medium",
    filter: "",
    collapsedGroups: loadCollapsedGroups(),
    selectedCwd: "",
    cwdFilter: "",
    cwdActiveIdx: -1,
    cwdVisibleItems: [],
  };

  const voice = {
    lang: loadVoiceLang(),
    dictating: false,
    dictationRec: null,
    dictationPrefix: "",
    callActive: false,
    callPhase: "idle", // idle | listening | thinking | speaking | paused
    callMuted: false,
    callGeneration: 0,
    callRec: null,
    callTimer: null,
    wakeLock: null,
    transcript: "",
  };

  const el = {
    app: document.getElementById("app"),
    sidebar: document.getElementById("sidebar"),
    drawerScrim: document.getElementById("drawer-scrim"),
    sessionList: document.getElementById("session-list"),
    sessionSearch: document.getElementById("session-search"),
    sidebarHostBadge: document.getElementById("sidebar-host-badge"),
    sidebarDeviceBar: document.getElementById("sidebar-device-bar"),
    sidebarDeviceSelect: document.getElementById("sidebar-device-select"),
    headerHostBadge: document.getElementById("header-host-badge"),
    headerDeviceSelect: document.getElementById("header-device-select"),
    chatTitle: document.getElementById("chat-title"),
    chatSubtitle: document.getElementById("chat-subtitle"),
    chatTerminalBadge: document.getElementById("chat-terminal-badge"),
    chatBadge: document.getElementById("chat-badge"),
    btnCall: document.getElementById("btn-call"),
    btnDeleteSession: document.getElementById("btn-delete-session"),
    messagesWrap: document.getElementById("messages-wrap"),
    messages: document.getElementById("messages"),
    btnLatest: document.getElementById("btn-latest"),
    callBar: document.getElementById("call-bar"),
    callStatusText: document.getElementById("call-status-text"),
    callLangGroup: document.getElementById("call-lang-group"),
    callTranscript: document.getElementById("call-transcript"),
    btnCallAction: document.getElementById("btn-call-action"),
    btnCallEnd: document.getElementById("btn-call-end"),
    terminalNotice: document.getElementById("terminal-notice"),
    btnNewSameFolder: document.getElementById("btn-new-same-folder"),
    btnDismissTerminalNotice: document.getElementById("btn-dismiss-terminal-notice"),
    attachmentStrip: document.getElementById("attachment-strip"),
    codexControls: document.getElementById("codex-controls"),
    codexModelGroup: document.getElementById("codex-model-group"),
    codexEffortGroup: document.getElementById("codex-effort-group"),
    dropHint: document.getElementById("drop-hint"),
    fileInput: document.getElementById("file-input"),
    btnAttach: document.getElementById("btn-attach"),
    promptInput: document.getElementById("prompt-input"),
    btnMic: document.getElementById("btn-mic"),
    btnSend: document.getElementById("btn-send"),
    btnStop: document.getElementById("btn-stop"),
    statusLine: document.getElementById("status-line"),
    authDialog: document.getElementById("auth-dialog"),
    authForm: document.getElementById("auth-form"),
    authHostPill: document.getElementById("auth-host-pill"),
    authSsoWrap: document.getElementById("auth-sso-wrap"),
    btnAuthSso: document.getElementById("btn-auth-sso"),
    authToken: document.getElementById("auth-token"),
    authError: document.getElementById("auth-error"),
    newDialog: document.getElementById("new-dialog"),
    newForm: document.getElementById("new-form"),
    harnessOptions: document.getElementById("harness-options"),
    newCwdInput: document.getElementById("new-cwd-input"),
    newCwdSearch: document.getElementById("new-cwd-search"),
    newCwdSelected: document.getElementById("new-cwd-selected"),
    newCwdSelectedName: document.getElementById("new-cwd-selected-name"),
    newCwdSelectedPath: document.getElementById("new-cwd-selected-path"),
    newCwdList: document.getElementById("new-cwd-list"),
    newModelSelect: document.getElementById("new-model-select"),
    newEffortField: document.getElementById("new-effort-field"),
    effortOptions: document.getElementById("effort-options"),
    newTitleInput: document.getElementById("new-title-input"),
    newError: document.getElementById("new-error"),
    lightbox: document.getElementById("lightbox"),
    lightboxImg: document.getElementById("lightbox-img"),
  };

  function registerSW() {
    if ("serviceWorker" in navigator) {
      navigator.serviceWorker.register("/sw.js").catch(() => {});
    }
  }

  function isToolInProgress(status) {
    const s = String(status || "").trim().toLowerCase();
    return s === "" || s === "active" || s === "running" || s === "started" || s === "in_progress" || s === "pending" || s === "waiting";
  }

  function finalizeToolStatuses(tools, cancelled = false) {
    if (!Array.isArray(tools)) return;
    const finalStatus = cancelled ? "stopped" : "done";
    for (const t of tools) {
      if (t && isToolInProgress(t.status)) {
        t.status = finalStatus;
      }
    }
  }

  function truncateHint(raw, maxLen) {
    const s = String(raw || "").replace(/\s+/g, " ").trim();
    if (!s) return "";
    return s.length <= maxLen ? s : s.slice(0, maxLen - 1) + "…";
  }

  function unquoteToolValue(raw) {
    let s = String(raw || "").trim();
    if (s.length >= 2 && s.startsWith('"') && s.endsWith('"')) {
      try {
        const parsed = JSON.parse(s);
        if (typeof parsed === "string") s = parsed.trim();
      } catch {
        s = s.slice(1, -1).trim();
      }
    }
    return s;
  }

  function extractToolTargetHint(input) {
    const s = String(input || "").trim();
    if (!s) return "";
    if (s.startsWith("{")) {
      try {
        const obj = JSON.parse(s);
        if (obj && typeof obj === "object") {
          for (const k of ["toolSummary", "summary"]) {
            if (typeof obj[k] === "string") {
              const v = unquoteToolValue(obj[k]);
              if (v) return truncateHint(v, 44);
            }
          }
          for (const k of ["Path", "path", "file_path", "TargetFile", "DirectoryPath", "SearchPath"]) {
            if (typeof obj[k] === "string") {
              const v = unquoteToolValue(obj[k]);
              if (v) return truncateHint(basename(v), 40);
            }
          }
          for (const k of ["CommandLine", "command", "cmd", "Query", "query", "Pattern", "pattern"]) {
            if (typeof obj[k] === "string") {
              const v = unquoteToolValue(obj[k]);
              if (v) {
                const firstLine = v.split(/\r?\n/).find((l) => l.trim()) || v;
                return truncateHint(firstLine, 44);
              }
            }
          }
        }
      } catch {
        return "";
      }
      return "";
    }
    const firstLine = s.split(/\r?\n/).find((l) => l.trim()) || s;
    return truncateHint(firstLine, 44);
  }

  function formatToolDisplay(name, input) {
    const n = String(name || "").trim();
    const hint = extractToolTargetHint(input);
    if (!n) return hint;
    return hint ? `${n} · ${hint}` : n;
  }

  function formatElapsed(sec) {
    const s = Math.max(0, Math.floor(sec || 0));
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    const rem = s % 60;
    return `${m}m ${rem}s`;
  }

  function formatLiveRunLabel(lr) {
    if (!lr) return "";
    const sec = Math.max(0, Math.floor((Date.now() - lr.startedAtMs) / 1000));
    const t = formatElapsed(sec);
    const prefix = lr.reconnecting ? "Reconnecting · " : "";
    if (lr.phase === "tool") {
      const toolLabel = lr.currentTool ? `Running ${lr.currentTool}` : "Running tool";
      return `${prefix || "Working · "}${toolLabel} (${t})`;
    }
    if (lr.phase === "streaming") {
      return `${prefix}Writing reply… (${t})`;
    }
    if (lr.phase === "thinking") {
      return `${prefix}Thinking… (${t})`;
    }
    return `${prefix}Starting… (${t})`;
  }

  function setStatus(text, isError = false, livePhase = "") {
    if (!text) {
      el.statusLine.hidden = true;
      el.statusLine.textContent = "";
      el.statusLine.classList.remove("error", "running");
      delete el.statusLine.dataset.phase;
      return;
    }
    el.statusLine.classList.toggle("error", Boolean(isError));
    if (livePhase) {
      el.statusLine.classList.add("running");
      el.statusLine.dataset.phase = livePhase;
      let dot = el.statusLine.querySelector(".status-dot");
      let txt = el.statusLine.querySelector(".status-text");
      if (!dot || !txt) {
        el.statusLine.textContent = "";
        dot = document.createElement("span");
        dot.className = "status-dot";
        dot.setAttribute("aria-hidden", "true");
        txt = document.createElement("span");
        txt.className = "status-text";
        el.statusLine.append(dot, txt);
      }
      txt.textContent = text;
    } else {
      el.statusLine.classList.remove("running");
      delete el.statusLine.dataset.phase;
      el.statusLine.textContent = text;
    }
    el.statusLine.hidden = false;
  }

  function renderLiveTick() {
    const lr = state.liveRun;
    if (!lr) return;
    const label = formatLiveRunLabel(lr);
    const phase = lr.phase || "starting";
    setStatus(label, false, phase);
    const indicators = el.messages.querySelectorAll(".live-run-indicator");
    indicators.forEach((ind) => {
      ind.dataset.phase = phase;
      const lbl = ind.querySelector(".live-run-label");
      if (lbl) lbl.textContent = label;
    });
  }

  function startLiveRun(opts = {}) {
    const startedAtMs = typeof opts.startedAtMs === "number" && Number.isFinite(opts.startedAtMs)
      ? opts.startedAtMs
      : Date.now();
    state.liveRun = {
      startedAtMs,
      phase: opts.phase || "starting",
      currentTool: opts.currentTool || "",
      reconnecting: Boolean(opts.reconnecting),
    };
    if (!state.liveTimer) {
      state.liveTimer = setInterval(renderLiveTick, 1000);
    }
    renderLiveTick();
  }

  function updateLiveRun(patch) {
    if (!state.liveRun) {
      startLiveRun(patch);
      return;
    }
    if (patch.phase !== undefined) state.liveRun.phase = patch.phase;
    if (patch.currentTool !== undefined) state.liveRun.currentTool = patch.currentTool;
    if (patch.reconnecting !== undefined) state.liveRun.reconnecting = Boolean(patch.reconnecting);
    if (typeof patch.startedAtMs === "number" && Number.isFinite(patch.startedAtMs)) {
      state.liveRun.startedAtMs = patch.startedAtMs;
    }
    renderLiveTick();
  }

  function stopLiveRun() {
    if (state.liveTimer) {
      clearInterval(state.liveTimer);
      state.liveTimer = null;
    }
    state.liveRun = null;
    if (el.statusLine.classList.contains("running")) {
      setStatus("");
    }
  }

  function openDrawer(open) {
    el.sidebar.classList.toggle("open", open);
    el.drawerScrim.hidden = !open;
  }

  function formatFetchError(err, fallback) {
    const raw = err && err.message ? String(err.message) : "";
    if (!raw || /load failed|failed to fetch|networkerror|network request failed/i.test(raw)) {
      return "Network error — server unreachable or reconnecting. Tap Refresh to retry.";
    }
    return fallback || raw;
  }

  function authErrorMessage(code) {
    switch (String(code || "").trim()) {
      case "provider_unavailable":
        return "SSO sign-in is unreachable right now. You can use your local access token.";
      case "login_cancelled":
        return "SSO sign-in was cancelled.";
      case "flow_expired":
        return "SSO sign-in timed out. Please try again.";
      case "not_allowed":
        return "This account is not permitted to access this device.";
      case "invalid_response":
      case "exchange_failed":
      case "verify_failed":
      case "session_failed":
      case "start_failed":
        return "SSO sign-in could not be completed. Try again or use your access token.";
      default:
        return "";
    }
  }

  function currentAuthQuery() {
    const params = new URLSearchParams(window.location.search || "");
    return {
      local: Boolean(params.get("local")),
      loggedOut: Boolean(params.get("logged_out")),
      authError: params.get("auth_error") || "",
    };
  }

  async function fetchAuthInfo() {
    try {
      const res = await fetch("/api/auth/info", { credentials: "same-origin" });
      if (res.ok) {
        const info = await res.json();
        state.authInfo = {
          host: String(info.host || ""),
          oidc: Boolean(info.oidc),
          oidc_auto: Boolean(info.oidc_auto),
          oidc_start: String(info.oidc_start || "/auth/oidc/start"),
        };
        if (state.authInfo.host && !state.host) {
          state.host = state.authInfo.host;
          renderDeviceControls();
        }
      }
    } catch {
      // keep defaults
    }
    return state.authInfo;
  }

  function renderDeviceControls() {
    const host = String(state.host || state.authInfo.host || "").trim();
    const devices = Array.isArray(state.devices) ? state.devices : [];
    document.title = host ? `mbx-web · ${host}` : "mbx-web";

    if (el.authHostPill) {
      el.authHostPill.textContent = host;
      el.authHostPill.hidden = !host;
    }

    const multi = devices.length > 1;
    if (el.sidebarHostBadge) {
      el.sidebarHostBadge.textContent = host;
      el.sidebarHostBadge.hidden = multi || !host;
    }
    if (el.headerHostBadge) {
      el.headerHostBadge.textContent = host;
      el.headerHostBadge.hidden = multi || !host;
    }
    if (el.sidebarDeviceBar) {
      el.sidebarDeviceBar.hidden = !multi;
    }
    if (el.headerDeviceSelect) {
      el.headerDeviceSelect.hidden = !multi;
    }

    if (!multi) return;

    const options = [];
    let hasCurrent = false;
    for (const d of devices) {
      if (!d || !d.name || !d.url) continue;
      const isCur = Boolean(d.current) || (host && d.name.toLowerCase() === host.toLowerCase());
      if (isCur) hasCurrent = true;
      options.push({ name: d.name, url: d.url, current: isCur });
    }
    if (!hasCurrent && host) {
      options.unshift({ name: host, url: "", current: true });
    }

    for (const sel of [el.sidebarDeviceSelect, el.headerDeviceSelect]) {
      if (!sel) continue;
      sel.textContent = "";
      for (const opt of options) {
        const o = document.createElement("option");
        o.value = opt.current ? "" : opt.url;
        o.textContent = opt.current ? `${opt.name} (this device)` : opt.name;
        o.selected = opt.current;
        sel.appendChild(o);
      }
    }
  }

  function handleDeviceSwitch(selectEl) {
    if (!selectEl) return;
    const targetUrl = String(selectEl.value || "").trim();
    if (!targetUrl) return;
    // Navigate directly without cancelling or interrupting any active turn on this device.
    window.location.assign(targetUrl);
  }

  async function apiFetch(path, opts = {}) {
    const res = await fetch(path, {
      credentials: "same-origin",
      ...opts,
    });
    if (res.status === 401 && path !== "/api/auth/login") {
      await showAuth();
      throw new Error("Authentication required");
    }
    return res;
  }

  async function showAuth(msg = "") {
    await fetchAuthInfo();
    const q = currentAuthQuery();
    if (state.authInfo.oidc && state.authInfo.oidc_auto && !q.local && !q.loggedOut && !q.authError && !msg) {
      window.location.replace(state.authInfo.oidc_start || "/auth/oidc/start");
      return;
    }
    if (el.authSsoWrap) {
      el.authSsoWrap.hidden = !state.authInfo.oidc;
    }
    if (el.btnAuthSso) {
      el.btnAuthSso.href = state.authInfo.oidc_start || "/auth/oidc/start";
    }
    const displayMsg = msg || authErrorMessage(q.authError);
    el.authError.textContent = displayMsg;
    el.authError.hidden = !displayMsg;
    if (!el.authDialog.open) {
      el.authDialog.showModal();
      if (!state.authInfo.oidc) {
        setTimeout(() => el.authToken.focus(), 40);
      }
    }
  }

  function formatRelative(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    const t = d.getTime();
    if (!Number.isFinite(t) || t <= 0) return "";
    const diff = Math.max(0, Math.floor((Date.now() - t) / 1000));
    if (diff < 60) return "now";
    if (diff < 3600) return `${Math.floor(diff / 60)}m`;
    if (diff < 86400) return `${Math.floor(diff / 3600)}h`;
    const now = new Date();
    const opts = d.getFullYear() === now.getFullYear()
      ? { month: "short", day: "numeric" }
      : { month: "short", day: "numeric", year: "numeric" };
    return d.toLocaleDateString("en-US", opts);
  }

  function sessionTimestamp(s) {
    if (!s || !s.updated_at) return 0;
    const t = new Date(s.updated_at).getTime();
    return Number.isFinite(t) ? t : 0;
  }

  function sessionGroupName(s) {
    const base = s && s.cwd ? basename(s.cwd) : "";
    return base || "General";
  }

  function buildFolderIcon() {
    const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("class", "session-group-icon");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("width", "13");
    svg.setAttribute("height", "13");
    svg.setAttribute("fill", "none");
    svg.setAttribute("stroke", "currentColor");
    svg.setAttribute("stroke-width", "1.8");
    svg.setAttribute("stroke-linecap", "round");
    svg.setAttribute("stroke-linejoin", "round");
    svg.setAttribute("aria-hidden", "true");
    const path = document.createElementNS("http://www.w3.org/2000/svg", "path");
    path.setAttribute("d", "M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V7z");
    svg.appendChild(path);
    return svg;
  }

  function formatUsage(u) {
    if (!u) return "";
    const parts = [];
    if (u.input_tokens) parts.push(`${u.input_tokens.toLocaleString()} in`);
    if (u.cache_read_tokens) parts.push(`${u.cache_read_tokens.toLocaleString()} cached`);
    if (u.output_tokens) parts.push(`${u.output_tokens.toLocaleString()} out`);
    return parts.join(" / ");
  }

  function basename(p) {
    if (!p) return "";
    const clean = p.replace(/\/+$/, "");
    if (clean === "") return "/";
    const idx = clean.lastIndexOf("/");
    return idx >= 0 ? clean.slice(idx + 1) : clean;
  }

  function normalizePath(p) {
    if (!p) return "";
    const trimmed = String(p).trim();
    if (!trimmed) return "";
    const stripped = trimmed.replace(/\/+$/, "");
    return stripped === "" ? "/" : stripped;
  }

  function dirname(p) {
    const clean = normalizePath(p);
    if (!clean || clean === "/") return "/";
    const idx = clean.lastIndexOf("/");
    if (idx <= 0) return "/";
    return clean.slice(0, idx);
  }

  function isWithinAnyRoot(p, roots) {
    const clean = normalizePath(p);
    if (!clean || !Array.isArray(roots) || roots.length === 0) return false;
    return roots.some((r) => {
      const cr = normalizePath(r);
      if (!cr) return false;
      if (cr === "/") return clean.startsWith("/");
      return clean === cr || clean.startsWith(cr + "/");
    });
  }

  // --- Safe DOM Markdown renderer (zero innerHTML with untrusted data) ---
  function renderMarkdown(text) {
    const frag = document.createDocumentFragment();
    if (!text) return frag;

    const lines = text.replace(/\r\n/g, "\n").split("\n");
    let i = 0;

    while (i < lines.length) {
      const line = lines[i];

      // Fenced code block
      const fence = line.match(/^```([^`]*)$/);
      if (fence) {
        const lang = fence[1].trim();
        const codeLines = [];
        i++;
        while (i < lines.length && !/^```/.test(lines[i])) {
          codeLines.push(lines[i]);
          i++;
        }
        if (i < lines.length) i++;
        frag.appendChild(buildCodeBlock(codeLines.join("\n"), lang));
        continue;
      }

      // Blank line
      if (line.trim() === "") {
        i++;
        continue;
      }

      // Heading
      const heading = line.match(/^(#{1,6})\s+(.*)$/);
      if (heading) {
        const h = document.createElement(`h${heading[1].length}`);
        appendInline(h, heading[2]);
        frag.appendChild(h);
        i++;
        continue;
      }

      // Horizontal rule
      if (/^(\*\s*){3,}$|^(-{3,})$|^(_\s*){3,}$/.test(line.trim())) {
        frag.appendChild(document.createElement("hr"));
        i++;
        continue;
      }

      // Table
      if (line.includes("|") && i + 1 < lines.length && /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)+\|?\s*$/.test(lines[i + 1])) {
        const headerCells = splitTableRow(line);
        i += 2;
        const rows = [];
        while (i < lines.length && lines[i].includes("|") && lines[i].trim() !== "") {
          rows.push(splitTableRow(lines[i]));
          i++;
        }
        const wrap = document.createElement("div");
        wrap.className = "md-table-wrap";
        const table = document.createElement("table");
        const thead = document.createElement("thead");
        const htr = document.createElement("tr");
        for (const cell of headerCells) {
          const th = document.createElement("th");
          appendInline(th, cell);
          htr.appendChild(th);
        }
        thead.appendChild(htr);
        table.appendChild(thead);
        if (rows.length > 0) {
          const tbody = document.createElement("tbody");
          for (const row of rows) {
            const tr = document.createElement("tr");
            for (const cell of row) {
              const td = document.createElement("td");
              appendInline(td, cell);
              tr.appendChild(td);
            }
            tbody.appendChild(tr);
          }
          table.appendChild(tbody);
        }
        wrap.appendChild(table);
        frag.appendChild(wrap);
        continue;
      }

      // Blockquote
      if (/^>\s?/.test(line)) {
        const qLines = [];
        while (i < lines.length && /^>\s?/.test(lines[i])) {
          qLines.push(lines[i].replace(/^>\s?/, ""));
          i++;
        }
        const bq = document.createElement("blockquote");
        bq.appendChild(renderMarkdown(qLines.join("\n")));
        frag.appendChild(bq);
        continue;
      }

      // Unordered list
      if (/^\s*[-*+]\s+/.test(line)) {
        const ul = document.createElement("ul");
        while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
          const li = document.createElement("li");
          appendInline(li, lines[i].replace(/^\s*[-*+]\s+/, ""));
          ul.appendChild(li);
          i++;
        }
        frag.appendChild(ul);
        continue;
      }

      // Ordered list
      if (/^\s*\d+\.\s+/.test(line)) {
        const ol = document.createElement("ol");
        while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
          const li = document.createElement("li");
          appendInline(li, lines[i].replace(/^\s*\d+\.\s+/, ""));
          ol.appendChild(li);
          i++;
        }
        frag.appendChild(ol);
        continue;
      }

      // Paragraph
      const pLines = [];
      while (
        i < lines.length &&
        lines[i].trim() !== "" &&
        !/^```/.test(lines[i]) &&
        !/^#{1,6}\s+/.test(lines[i]) &&
        !/^>\s?/.test(lines[i]) &&
        !/^\s*[-*+]\s+/.test(lines[i]) &&
        !/^\s*\d+\.\s+/.test(lines[i])
      ) {
        pLines.push(lines[i]);
        i++;
      }
      const p = document.createElement("p");
      for (let k = 0; k < pLines.length; k++) {
        if (k > 0) p.appendChild(document.createElement("br"));
        appendInline(p, pLines[k]);
      }
      frag.appendChild(p);
    }

    return frag;
  }

  function splitTableRow(row) {
    let trimmed = row.trim();
    if (trimmed.startsWith("|")) trimmed = trimmed.slice(1);
    if (trimmed.endsWith("|")) trimmed = trimmed.slice(0, -1);
    return trimmed.split("|").map((c) => c.trim());
  }

  function buildCodeBlock(code, lang) {
    const wrap = document.createElement("div");
    wrap.className = "code-block";

    const header = document.createElement("div");
    header.className = "code-header";

    const label = document.createElement("span");
    label.className = "code-lang";
    label.textContent = lang || "code";

    const copyBtn = document.createElement("button");
    copyBtn.type = "button";
    copyBtn.className = "copy-btn";
    copyBtn.textContent = "Copy";
    copyBtn.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(code);
        copyBtn.textContent = "Copied";
        setTimeout(() => { copyBtn.textContent = "Copy"; }, 1400);
      } catch {
        copyBtn.textContent = "Failed";
        setTimeout(() => { copyBtn.textContent = "Copy"; }, 1400);
      }
    });

    header.append(label, copyBtn);

    const pre = document.createElement("pre");
    const codeEl = document.createElement("code");
    codeEl.textContent = code;
    pre.appendChild(codeEl);

    wrap.append(header, pre);
    return wrap;
  }

  function safeURL(raw) {
    try {
      const u = new URL(raw, window.location.origin);
      if (u.protocol === "http:" || u.protocol === "https:" || u.protocol === "mailto:") {
        return u.href;
      }
    } catch {
      return "";
    }
    return "";
  }

  function appendInline(parent, text) {
    // Handles inline code, links, bold, italic, strikethrough safely.
    const re = /(`[^`\n]+`)|(\[([^\]\n]+)\]\(([^)\s]+)\))|(\*\*([^*\n]+)\*\*)|(~~([^~\n]+)~~)|(\*([^*\n]+)\*)/g;
    let last = 0;
    let m;
    while ((m = re.exec(text)) !== null) {
      if (m.index > last) {
        parent.appendChild(document.createTextNode(text.slice(last, m.index)));
      }
      if (m[1]) {
        const code = document.createElement("code");
        code.textContent = m[1].slice(1, -1);
        parent.appendChild(code);
      } else if (m[2]) {
        const href = safeURL(m[4]);
        if (href) {
          const a = document.createElement("a");
          a.href = href;
          a.target = "_blank";
          a.rel = "noopener noreferrer";
          a.textContent = m[3];
          parent.appendChild(a);
        } else {
          parent.appendChild(document.createTextNode(m[2]));
        }
      } else if (m[5]) {
        const strong = document.createElement("strong");
        strong.textContent = m[6];
        parent.appendChild(strong);
      } else if (m[7]) {
        const del = document.createElement("del");
        del.textContent = m[8];
        parent.appendChild(del);
      } else if (m[9]) {
        const em = document.createElement("em");
        em.textContent = m[10];
        parent.appendChild(em);
      }
      last = re.lastIndex;
    }
    if (last < text.length) {
      parent.appendChild(document.createTextNode(text.slice(last)));
    }
  }

  // --- Scrollback control (never yank user when scrolled up) ---
  function isNearBottom() {
    const w = el.messagesWrap;
    return w.scrollHeight - w.scrollTop - w.clientHeight < 96;
  }

  function updateLatestPill() {
    el.btnLatest.hidden = state.followBottom || el.messagesWrap.scrollHeight <= el.messagesWrap.clientHeight + 40;
  }

  function scrollToBottom(force = false) {
    if (!force && !state.followBottom) {
      updateLatestPill();
      return;
    }
    el.messagesWrap.scrollTop = el.messagesWrap.scrollHeight;
    state.followBottom = true;
    updateLatestPill();
  }

  el.messagesWrap.addEventListener("scroll", () => {
    state.followBottom = isNearBottom();
    updateLatestPill();
  }, { passive: true });

  el.btnLatest.addEventListener("click", () => {
    state.followBottom = true;
    el.messagesWrap.scrollTo({ top: el.messagesWrap.scrollHeight, behavior: "smooth" });
    el.btnLatest.hidden = true;
  });

  // --- Render functions ---
  function renderSessions() {
    const q = state.filter.trim().toLowerCase();
    const list = state.sessions.filter((s) => {
      if (!q) return true;
      return (s.title || "").toLowerCase().includes(q) ||
        (s.cwd || "").toLowerCase().includes(q) ||
        sessionGroupName(s).toLowerCase().includes(q) ||
        (s.harness || "").toLowerCase().includes(q);
    });

    el.sessionList.textContent = "";
    if (list.length === 0) {
      const empty = document.createElement("div");
      empty.className = "session-empty";
      empty.textContent = state.sessions.length === 0 ? "No conversations yet." : "No matches.";
      el.sessionList.appendChild(empty);
      return;
    }

    const byGroup = new Map();
    for (const s of list) {
      const name = sessionGroupName(s);
      const ts = sessionTimestamp(s);
      let grp = byGroup.get(name);
      if (!grp) {
        grp = { name, latestTs: ts, items: [] };
        byGroup.set(name, grp);
      } else if (ts > grp.latestTs) {
        grp.latestTs = ts;
      }
      grp.items.push(s);
    }

    const groups = Array.from(byGroup.values()).sort((a, b) => {
      if (b.latestTs !== a.latestTs) return b.latestTs - a.latestTs;
      return a.name.toLowerCase().localeCompare(b.name.toLowerCase());
    });

    for (const group of groups) {
      group.items.sort((a, b) => sessionTimestamp(b) - sessionTimestamp(a));

      const det = document.createElement("details");
      det.className = "session-group";
      const shouldOpen = q !== "" || !state.collapsedGroups.has(group.name);
      let lastOpen = shouldOpen;
      det.open = shouldOpen;
      det.addEventListener("toggle", () => {
        if (state.filter.trim() !== "") return;
        if (det.open === lastOpen) return;
        lastOpen = det.open;
        if (det.open) state.collapsedGroups.delete(group.name);
        else state.collapsedGroups.add(group.name);
        saveCollapsedGroups(state.collapsedGroups);
      });

      const sum = document.createElement("summary");
      sum.className = "session-group-header";

      const left = document.createElement("span");
      left.className = "session-group-left";

      const nameEl = document.createElement("span");
      nameEl.className = "session-group-name";
      nameEl.textContent = group.name;

      left.append(buildFolderIcon(), nameEl);

      const countEl = document.createElement("span");
      countEl.className = "session-group-count";
      countEl.textContent = String(group.items.length);

      sum.append(left, countEl);
      det.appendChild(sum);

      const itemsWrap = document.createElement("div");
      itemsWrap.className = "session-group-items";

      for (const s of group.items) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "session-item" + (s.id === state.activeId ? " active" : "");
        const displayTitle = s.title || "Untitled session";
        const shortID = (s.external_id || s.id || "").slice(0, 8);
        btn.title = displayTitle === "Untitled session" && shortID
          ? `${displayTitle} (${shortID})`
          : displayTitle;
        btn.addEventListener("click", () => {
          openDrawer(false);
          selectSession(s.id);
        });

        const title = document.createElement("span");
        title.className = "session-item-title";
        title.textContent = displayTitle;

        const meta = document.createElement("span");
        meta.className = "session-item-meta";

        const metaLeft = document.createElement("span");
        metaLeft.className = "session-item-meta-left";

        const badge = document.createElement("span");
        badge.className = "harness-pill " + s.harness;
        badge.textContent = s.harness;
        metaLeft.appendChild(badge);
        if (s.open_in_terminal) {
          const termBadge = document.createElement("span");
          termBadge.className = "terminal-pill";
          termBadge.textContent = "In terminal";
          metaLeft.appendChild(termBadge);
        }
        if (s.active) {
          const dot = document.createElement("span");
          dot.className = "active-dot";
          dot.setAttribute("aria-label", "Running");
          metaLeft.appendChild(dot);
        }

        const right = document.createElement("span");
        right.className = "session-item-time";
        right.textContent = formatRelative(s.updated_at);

        meta.append(metaLeft, right);
        btn.append(title, meta);
        itemsWrap.appendChild(btn);
      }

      det.appendChild(itemsWrap);
      el.sessionList.appendChild(det);
    }
  }

  function renderTerminalNotice() {
    const s = state.activeSession;
    const show = Boolean(s && s.open_in_terminal && !state.dismissedTerminalNotices.has(s.id));
    el.terminalNotice.hidden = !show;
  }

  function getHarnessMeta(id) {
    return (state.meta.harnesses || []).find((x) => x.id === id) || null;
  }

  function renderCodexControls() {
    const s = state.activeSession;
    const h = getHarnessMeta("codex");
    const models = (h && h.models && h.models.length > 0) ? h.models : [
      { id: "gpt-6-luna", label: "GPT-6 Luna" },
      { id: "gpt-6.1-terra", label: "GPT-6.1 Terra" },
    ];
    const efforts = (h && h.efforts && h.efforts.length > 0) ? h.efforts : [
      { id: "medium", label: "Medium" },
      { id: "high", label: "High" },
    ];
    if (!s || s.harness !== "codex") {
      el.codexControls.hidden = true;
      return;
    }
    const curModel = models.some((m) => m.id === s.model) ? s.model : models[0].id;
    const curEffort = efforts.some((e) => e.id === s.effort) ? s.effort : efforts[0].id;
    s.model = curModel;
    s.effort = curEffort;

    el.codexModelGroup.textContent = "";
    for (const m of models) {
      const btn = document.createElement("button");
      btn.type = "button";
      const isSel = m.id === curModel;
      btn.className = "compact-seg-btn" + (isSel ? " selected" : "");
      btn.setAttribute("role", "radio");
      btn.setAttribute("aria-checked", isSel ? "true" : "false");
      btn.dataset.model = m.id;
      btn.textContent = m.label || m.id;
      btn.addEventListener("click", () => {
        if (!state.activeSession || state.activeSession.harness !== "codex") return;
        state.activeSession.model = m.id;
        renderHeader();
        renderCodexControls();
      });
      el.codexModelGroup.appendChild(btn);
    }

    el.codexEffortGroup.textContent = "";
    for (const ef of efforts) {
      const btn = document.createElement("button");
      btn.type = "button";
      const isSel = ef.id === curEffort;
      btn.className = "compact-seg-btn" + (isSel ? " selected" : "");
      btn.setAttribute("role", "radio");
      btn.setAttribute("aria-checked", isSel ? "true" : "false");
      btn.dataset.effort = ef.id;
      btn.textContent = ef.label || ef.id;
      btn.addEventListener("click", () => {
        if (!state.activeSession || state.activeSession.harness !== "codex") return;
        state.activeSession.effort = ef.id;
        renderHeader();
        renderCodexControls();
      });
      el.codexEffortGroup.appendChild(btn);
    }

    el.codexControls.hidden = false;
  }

  function renderHeader() {
    const s = state.activeSession;
    if (!s) {
      el.chatTitle.textContent = "mbx-web";
      el.chatSubtitle.textContent = "";
      el.chatTerminalBadge.hidden = true;
      el.chatBadge.hidden = true;
      el.btnDeleteSession.hidden = true;
      renderTerminalNotice();
      renderCodexControls();
      return;
    }
    el.chatTitle.textContent = s.title || "Untitled session";
    const subParts = [];
    if (s.cwd) subParts.push(basename(s.cwd));
    if (s.model) subParts.push(s.model);
    if (s.effort) subParts.push(s.effort);
    if (s.source === "agy-db") subParts.push("imported");
    el.chatSubtitle.textContent = subParts.join("  ");
    el.chatTerminalBadge.hidden = !Boolean(s.open_in_terminal);
    el.chatBadge.textContent = s.harness;
    el.chatBadge.className = "harness-pill " + s.harness;
    el.chatBadge.hidden = false;
    el.btnDeleteSession.hidden = s.source !== "managed";
    renderTerminalNotice();
    renderCodexControls();
  }

  function buildDisclosure(summaryText, statusText, sections, hintText = "") {
    const det = document.createElement("details");
    det.className = "disclosure";
    const sum = document.createElement("summary");
    const left = document.createElement("span");
    left.className = "disclosure-summary-left";
    const nameSpan = document.createElement("span");
    nameSpan.textContent = summaryText;
    left.appendChild(nameSpan);
    if (hintText) {
      const hintSpan = document.createElement("span");
      hintSpan.className = "disclosure-hint";
      hintSpan.textContent = `· ${hintText}`;
      left.appendChild(hintSpan);
    }
    sum.appendChild(left);
    if (statusText) {
      const st = document.createElement("span");
      const norm = String(statusText).trim().toLowerCase();
      let cls = "disclosure-status";
      if (isToolInProgress(norm)) cls += " running";
      else if (norm === "error" || norm === "failed") cls += " error";
      else if (norm === "stopped" || norm === "cancelled" || norm === "canceled") cls += " stopped";
      st.className = cls;
      st.textContent = statusText;
      sum.appendChild(st);
    }
    det.appendChild(sum);

    const body = document.createElement("div");
    body.className = "disclosure-body";
    for (const sec of sections) {
      if (!sec.text) continue;
      if (sec.label) {
        const lbl = document.createElement("span");
        lbl.className = "disclosure-label";
        lbl.textContent = sec.label;
        body.appendChild(lbl);
      }
      body.appendChild(document.createTextNode(sec.text));
    }
    det.appendChild(body);
    return det;
  }

  function buildMessageEl(msg, isStreamingLast = false, nextMsg = null) {
    const wrap = document.createElement("article");
    wrap.className = `msg msg-${msg.role}`;

    if (msg.role === "user") {
      if (msg.images && msg.images.length > 0) {
        const imgRow = document.createElement("div");
        imgRow.className = "msg-images";
        for (const img of msg.images) {
          const im = document.createElement("img");
          im.src = img.url;
          im.alt = img.name || "Attached image";
          im.className = "msg-thumb";
          im.loading = "lazy";
          im.addEventListener("click", () => {
            el.lightboxImg.src = img.url;
            el.lightbox.hidden = false;
          });
          imgRow.appendChild(im);
        }
        wrap.appendChild(imgRow);
      }
      if (msg.text) {
        const bubble = document.createElement("div");
        bubble.className = "msg-bubble";
        bubble.textContent = msg.text;
        wrap.appendChild(bubble);
      }
      return wrap;
    }

    if (msg.role === "error") {
      const bubble = document.createElement("div");
      bubble.className = "msg-bubble";
      bubble.textContent = msg.text;
      wrap.appendChild(bubble);
      return wrap;
    }

    // Assistant message
    const hasDetails = Boolean(msg.thinking) || (msg.tools && msg.tools.length > 0);
    if (hasDetails) {
      const group = document.createElement("div");
      group.className = "disclosure-group";
      if (msg.thinking) {
        group.appendChild(buildDisclosure("Reasoning", "", [{ text: msg.thinking }]));
      }
      if (msg.tools && msg.tools.length > 0) {
        for (const t of msg.tools) {
          group.appendChild(buildDisclosure(
            t.name || "Tool call",
            t.status || "",
            [
              { label: "Input", text: t.input || "" },
              { label: "Output", text: t.output || "" },
            ],
            extractToolTargetHint(t.input)
          ));
        }
      }
      wrap.appendChild(group);
    }

    const body = document.createElement("div");
    body.className = "msg-body md";
    if (msg.text) {
      body.appendChild(renderMarkdown(msg.text));
    }
    if (isStreamingLast) {
      if (msg.text) {
        const cur = document.createElement("span");
        cur.className = "stream-cursor";
        cur.setAttribute("aria-hidden", "true");
        const target = body.lastElementChild && body.lastElementChild.tagName === "P" ? body.lastElementChild : body;
        target.appendChild(cur);
      }
      const liveInd = document.createElement("div");
      liveInd.className = "live-run-indicator";
      liveInd.dataset.phase = (state.liveRun && state.liveRun.phase) || "starting";
      const dot = document.createElement("span");
      dot.className = "live-dot";
      dot.setAttribute("aria-hidden", "true");
      const lbl = document.createElement("span");
      lbl.className = "live-run-label";
      lbl.textContent = state.liveRun ? formatLiveRunLabel(state.liveRun) : "Working…";
      liveInd.append(dot, lbl);
      body.appendChild(liveInd);
    } else if (!msg.text && msg.tools && msg.tools.length > 0 && !(nextMsg && (nextMsg.role === "error" || nextMsg.role === "assistant"))) {
      const stopped = msg.tools.some((t) => {
        const st = String((t && t.status) || "").toLowerCase();
        return st === "stopped" || st === "cancelled" || st === "canceled";
      });
      const note = document.createElement("p");
      note.className = "msg-empty-done";
      const n = msg.tools.length;
      note.textContent = `${stopped ? "Stopped" : "Done"} — ${n} tool ${n === 1 ? "step" : "steps"}, no final text reply`;
      body.appendChild(note);
    }
    wrap.appendChild(body);

    const usageText = formatUsage(msg.usage);
    if (usageText) {
      const meta = document.createElement("div");
      meta.className = "msg-meta";
      meta.textContent = usageText;
      wrap.appendChild(meta);
    }

    return wrap;
  }

  function buildLoadEarlierEl() {
    if (!state.hasMoreMessages || state.nextBefore <= 0) return null;
    const wrap = document.createElement("div");
    wrap.className = "load-earlier-wrap";
    wrap.id = "load-earlier-wrap";
    const btn = document.createElement("button");
    btn.type = "button";
    btn.id = "btn-load-earlier";
    btn.className = "load-earlier-btn";
    btn.disabled = state.loadingEarlier;
    btn.textContent = state.loadingEarlier
      ? "Loading earlier messages…"
      : `Load earlier messages (${state.nextBefore} older)`;
    btn.addEventListener("click", loadEarlierMessages);
    wrap.appendChild(btn);
    return wrap;
  }

  function renderMessages() {
    el.messages.textContent = "";
    if (!state.activeSession && state.messages.length === 0) {
      const empty = document.createElement("div");
      empty.className = "empty-state";
      const h2 = document.createElement("h2");
      h2.textContent = "Start a session from any device";
      const p = document.createElement("p");
      p.textContent = "Pick a local coding agent and workspace folder, paste screenshots directly, and keep reading while responses stream.";
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "btn btn-primary";
      btn.textContent = "New conversation";
      btn.addEventListener("click", openNewDialog);
      empty.append(h2, p, btn);
      el.messages.appendChild(empty);
      updateLatestPill();
      return;
    }

    if (state.messages.length === 0) {
      const empty = document.createElement("div");
      empty.className = "empty-state";
      const h2 = document.createElement("h2");
      h2.textContent = state.activeSession.title || "Ready";
      const p = document.createElement("p");
      p.textContent = `Connected to ${state.activeSession.harness} in ${state.activeSession.cwd || "workspace"}. Send a message below to begin.`;
      empty.append(h2, p);
      el.messages.appendChild(empty);
      updateLatestPill();
      return;
    }

    const frag = document.createDocumentFragment();
    const loadMoreEl = buildLoadEarlierEl();
    if (loadMoreEl) frag.appendChild(loadMoreEl);
    for (let i = 0; i < state.messages.length; i++) {
      const isLast = i === state.messages.length - 1;
      const streamingCursor = isLast && state.streaming && state.messages[i].role === "assistant";
      const nextMsg = i + 1 < state.messages.length ? state.messages[i + 1] : null;
      frag.appendChild(buildMessageEl(state.messages[i], streamingCursor, nextMsg));
    }
    el.messages.appendChild(frag);
    scrollToBottom(false);
  }

  async function loadEarlierMessages() {
    if (!state.activeId || !state.hasMoreMessages || state.loadingEarlier || state.nextBefore <= 0) return;
    const sessionId = state.activeId;
    const before = state.nextBefore;
    state.loadingEarlier = true;
    const existingBtn = document.getElementById("btn-load-earlier");
    if (existingBtn) {
      existingBtn.disabled = true;
      existingBtn.textContent = "Loading earlier messages…";
    }
    try {
      const res = await apiFetch(
        `/api/sessions/${encodeURIComponent(sessionId)}?limit=${MESSAGE_PAGE_SIZE}&before=${before}`
      );
      if (!res.ok) {
        setStatus("Could not load earlier messages.", true);
        return;
      }
      const data = await res.json();
      if (state.activeId !== sessionId && state.activeId !== (data.session && data.session.id)) {
        return;
      }
      const older = Array.isArray(data.messages) ? data.messages : [];
      state.hasMoreMessages = Boolean(data.has_more);
      state.nextBefore = typeof data.next_before === "number" ? data.next_before : 0;
      if (typeof data.total_messages === "number") {
        state.totalMessages = data.total_messages;
      }

      const prevScrollHeight = el.messagesWrap.scrollHeight;
      const prevScrollTop = el.messagesWrap.scrollTop;

      if (older.length > 0) {
        state.messages = older.concat(state.messages);
      }

      const oldBar = document.getElementById("load-earlier-wrap");
      const insertRef = oldBar ? oldBar.nextSibling : el.messages.firstChild;
      if (older.length > 0) {
        const frag = document.createDocumentFragment();
        for (const msg of older) {
          frag.appendChild(buildMessageEl(msg, false));
        }
        el.messages.insertBefore(frag, insertRef);
      }
      if (state.hasMoreMessages && state.nextBefore > 0) {
        const nextBtn = document.getElementById("btn-load-earlier");
        if (nextBtn) {
          nextBtn.disabled = false;
          nextBtn.textContent = `Load earlier messages (${state.nextBefore} older)`;
        }
      } else if (oldBar) {
        oldBar.remove();
      }

      const delta = el.messagesWrap.scrollHeight - prevScrollHeight;
      el.messagesWrap.scrollTop = prevScrollTop + delta;
      state.followBottom = isNearBottom();
      updateLatestPill();
    } catch (err) {
      if (err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, "Could not load earlier messages."), true);
      }
    } finally {
      state.loadingEarlier = false;
      const btn = document.getElementById("btn-load-earlier");
      if (btn && state.hasMoreMessages && state.nextBefore > 0) {
        btn.disabled = false;
        btn.textContent = `Load earlier messages (${state.nextBefore} older)`;
      }
    }
  }

  function renderAttachments() {
    el.attachmentStrip.textContent = "";
    if (state.pendingImages.length === 0) {
      el.attachmentStrip.hidden = true;
      return;
    }
    el.attachmentStrip.hidden = false;
    for (const img of state.pendingImages) {
      const chip = document.createElement("div");
      chip.className = "attach-chip";
      const im = document.createElement("img");
      im.src = img.url;
      im.alt = img.name || "Pending image";
      const rm = document.createElement("button");
      rm.type = "button";
      rm.className = "attach-remove";
      rm.setAttribute("aria-label", "Remove image");
      rm.textContent = "×";
      rm.addEventListener("click", () => {
        state.pendingImages = state.pendingImages.filter((x) => x.id !== img.id);
        renderAttachments();
      });
      chip.append(im, rm);
      el.attachmentStrip.appendChild(chip);
    }
  }

  function setStreaming(active) {
    state.streaming = active;
    el.btnSend.hidden = active;
    el.btnStop.hidden = !active;
  }

  function autoResizePrompt() {
    el.promptInput.style.height = "auto";
    const maxH = (window.innerWidth <= 820 && el.app.classList.contains("keyboard-open")) ? 104 : 180;
    el.promptInput.style.height = Math.min(el.promptInput.scrollHeight, maxH) + "px";
  }

  // --- Data loading ---
  async function bootstrap() {
    try {
      await fetchAuthInfo();
      const metaRes = await apiFetch("/api/meta");
      if (metaRes.ok) {
        state.meta = await metaRes.json();
        if (state.meta.host) state.host = String(state.meta.host);
        state.devices = Array.isArray(state.meta.devices) ? state.meta.devices : [];
        renderDeviceControls();
        const avail = state.meta.harnesses.find((h) => h.available);
        if (avail) state.selectedHarness = avail.id;
      }
      // Clean transient auth query parameters once signed in.
      const q = currentAuthQuery();
      if (q.local || q.loggedOut || q.authError) {
        window.history.replaceState({}, "", window.location.pathname);
      }
      await loadSessions();
    } catch (err) {
      if (err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, "Could not connect to mbx-web."), true);
      }
    }
  }

  async function loadSessions() {
    try {
      const res = await apiFetch("/api/sessions");
      if (!res.ok) {
        setStatus("Could not refresh conversations.", true);
        return;
      }
      const data = await res.json();
      state.sessions = data.sessions || [];
      renderSessions();
    } catch (err) {
      if (err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, "Could not refresh conversations."), true);
      }
    }
  }

  function stopPoll() {
    if (state.pollTimer) {
      clearTimeout(state.pollTimer);
      state.pollTimer = null;
    }
  }

  function cancelRecovery() {
    if (state.recoveryCancel) {
      const fn = state.recoveryCancel;
      state.recoveryCancel = null;
      state.recoveryTriggerNow = null;
      state.recovering = false;
      fn();
    }
  }

  function buildMessagesWithActiveRun(data, reconnecting = false) {
    const serverMsgs = Array.isArray(data.messages) ? data.messages.slice() : [];
    if (data.active) {
      const ar = data.active_run || null;
      serverMsgs.push({
        role: "assistant",
        text: (ar && ar.text) || "",
        thinking: (ar && ar.thinking) || "",
        tools: (ar && Array.isArray(ar.tools)) ? ar.tools : [],
        usage: (ar && ar.usage) || null,
        live: true,
      });
      const elapsedSec = ar && typeof ar.elapsed_sec === "number" ? Math.max(0, ar.elapsed_sec) : 0;
      const startedAtMs = ar
        ? (Date.now() - elapsedSec * 1000)
        : (state.liveRun ? state.liveRun.startedAtMs : Date.now());
      startLiveRun({
        startedAtMs,
        phase: (ar && ar.phase) || "starting",
        currentTool: (ar && ar.current_tool) || "",
        reconnecting,
      });
    } else {
      stopLiveRun();
    }
    return serverMsgs;
  }

  async function selectSession(id, keepScroll = false) {
    stopPoll();
    cancelRecovery();
    state.loadingEarlier = false;
    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(id)}?limit=${MESSAGE_PAGE_SIZE}`);
      if (!res.ok) {
        setStatus("Could not load conversation.", true);
        return;
      }
      const data = await res.json();
      state.activeId = data.session.id;
      state.activeSession = data.session;
      state.activeSession.active = Boolean(data.active);
      state.totalMessages = typeof data.total_messages === "number" ? data.total_messages : (data.messages || []).length;
      state.hasMoreMessages = Boolean(data.has_more);
      state.nextBefore = typeof data.next_before === "number" ? data.next_before : 0;

      if (data.active) {
        state.messages = buildMessagesWithActiveRun(data, false);
        setStreaming(true);
      } else {
        stopLiveRun();
        state.messages = data.messages || [];
        setStatus("");
        setStreaming(false);
      }

      renderHeader();
      renderSessions();
      if (!keepScroll) state.followBottom = true;
      renderMessages();
      if (!keepScroll) scrollToBottom(true);

      if (data.active && !state.streamAbort) {
        state.pollTimer = setTimeout(() => selectSession(state.activeId, true), 1500);
      } else if (!data.active && keepScroll) {
        loadSessions();
      }
    } catch (err) {
      if (err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, "Could not load conversation."), true);
      }
    }
  }

  async function createNewChatInSameFolder() {
    const cur = state.activeSession;
    const roots = state.meta.roots || [];
    const cwd = (cur && cur.cwd) || roots[0] || "";
    if (!cwd) {
      openNewDialog();
      return;
    }
    el.btnNewSameFolder.disabled = true;
    try {
      const res = await apiFetch("/api/sessions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          harness: "agy",
          cwd,
          model: (cur && cur.model) || "",
          title: "",
        }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        setStatus(data.error || "Could not start new chat in folder.", true);
        openNewDialog();
        return;
      }
      stopPoll();
      cancelRecovery();
      stopLiveRun();
      setStreaming(false);
      state.activeId = data.id;
      state.activeSession = data;
      state.messages = [];
      state.totalMessages = 0;
      state.hasMoreMessages = false;
      state.nextBefore = 0;
      setStatus("");
      renderHeader();
      renderMessages();
      await loadSessions();
      if (window.matchMedia && window.matchMedia("(pointer: fine)").matches) {
        el.promptInput.focus();
      }
    } catch {
      setStatus("Could not start new chat in folder.", true);
    } finally {
      el.btnNewSameFolder.disabled = false;
    }
  }

  // --- New session dialog ---
  function renderHarnessControls() {
    el.harnessOptions.textContent = "";
    for (const h of state.meta.harnesses || []) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "seg-btn" + (state.selectedHarness === h.id ? " selected" : "");
      btn.disabled = !h.available;
      btn.textContent = h.available ? h.label : `${h.label} (missing)`;
      btn.addEventListener("click", () => {
        state.selectedHarness = h.id;
        renderHarnessControls();
        renderModelOptions();
        renderEffortControls();
      });
      el.harnessOptions.appendChild(btn);
    }
  }

  function renderModelOptions() {
    el.newModelSelect.textContent = "";
    const h = getHarnessMeta(state.selectedHarness);
    const models = (h && h.models && h.models.length > 0) ? h.models : [{ id: "", label: "Default" }];
    for (const m of models) {
      const opt = document.createElement("option");
      opt.value = m.id;
      opt.textContent = m.label || m.id || "Default";
      el.newModelSelect.appendChild(opt);
    }
  }

  function renderEffortControls() {
    const h = getHarnessMeta(state.selectedHarness);
    const efforts = (h && Array.isArray(h.efforts)) ? h.efforts : [];
    el.effortOptions.textContent = "";
    if (efforts.length === 0) {
      el.newEffortField.hidden = true;
      return;
    }
    if (!efforts.some((ef) => ef.id === state.selectedEffort)) {
      state.selectedEffort = efforts[0].id;
    }
    for (const ef of efforts) {
      const btn = document.createElement("button");
      btn.type = "button";
      const isSel = state.selectedEffort === ef.id;
      btn.className = "seg-btn" + (isSel ? " selected" : "");
      btn.setAttribute("role", "radio");
      btn.setAttribute("aria-checked", isSel ? "true" : "false");
      btn.dataset.effort = ef.id;
      btn.textContent = ef.label || ef.id;
      btn.addEventListener("click", () => {
        state.selectedEffort = ef.id;
        renderEffortControls();
      });
      el.effortOptions.appendChild(btn);
    }
    el.newEffortField.hidden = false;
  }

  function getWorkspaceGroups() {
    if (Array.isArray(state.meta.workspace_groups) && state.meta.workspace_groups.length > 0) {
      return state.meta.workspace_groups
        .map((g) => ({
          label: g.label || basename(g.root) || g.root,
          root: normalizePath(g.root),
          items: (g.items || []).map((it) => ({
            name: it.name || basename(it.path),
            path: normalizePath(it.path),
            group: it.group || g.label || basename(g.root),
            is_root: Boolean(it.is_root),
          })),
        }))
        .filter((g) => g.items.length > 0);
    }

    // Backward-compatible fallback when only flat dirs are returned.
    const byParent = new Map();
    const seen = new Set();
    for (const raw of state.meta.dirs || []) {
      const p = normalizePath(raw);
      if (!p || seen.has(p)) continue;
      seen.add(p);
      const parent = dirname(p);
      const label = basename(parent) || parent;
      if (!byParent.has(parent)) {
        byParent.set(parent, { label, root: parent, items: [] });
      }
      byParent.get(parent).items.push({
        name: basename(p),
        path: p,
        group: label,
        is_root: false,
      });
    }
    return Array.from(byParent.values()).sort((a, b) =>
      a.label.toLowerCase().localeCompare(b.label.toLowerCase())
    );
  }

  function buildWorkspaceIndex(groups) {
    const idx = new Map();
    for (const g of groups) {
      for (const it of g.items) {
        if (!idx.has(it.path)) idx.set(it.path, it);
      }
    }
    return idx;
  }

  function getRecentWorkspaces(index) {
    const roots = state.meta.roots || [];
    const sorted = [...(state.sessions || [])].sort((a, b) => {
      const ta = a && a.updated_at ? new Date(a.updated_at).getTime() : 0;
      const tb = b && b.updated_at ? new Date(b.updated_at).getTime() : 0;
      return tb - ta;
    });
    const seen = new Set();
    const recent = [];
    for (const s of sorted) {
      if (recent.length >= 5) break;
      const p = normalizePath(s && s.cwd);
      if (!p || seen.has(p)) continue;
      const known = index.get(p);
      if (!known && !isWithinAnyRoot(p, roots)) continue;
      seen.add(p);
      if (known) {
        recent.push({ ...known });
      } else {
        const parent = dirname(p);
        recent.push({
          name: basename(p),
          path: p,
          group: basename(parent) || parent,
          is_root: false,
        });
      }
    }
    return recent;
  }

  function workspaceLabel(item) {
    if (!item) return "";
    if (item.group && item.name && item.group !== item.name) {
      return `${item.group} / ${item.name}`;
    }
    return item.name || basename(item.path) || item.path;
  }

  function renderSelectedCwd(index) {
    const p = normalizePath(state.selectedCwd);
    el.newCwdInput.value = p;
    if (!p) {
      el.newCwdSelected.hidden = true;
      el.newCwdSelectedName.textContent = "";
      el.newCwdSelectedPath.textContent = "";
      return;
    }
    const item = index ? index.get(p) : null;
    const display = item || { name: basename(p), group: basename(dirname(p)), path: p };
    el.newCwdSelectedName.textContent = workspaceLabel(display);
    el.newCwdSelectedPath.textContent = p;
    el.newCwdSelectedPath.title = p;
    el.newCwdSelected.hidden = false;
  }

  function matchesCwdTokens(item, tokens) {
    if (tokens.length === 0) return true;
    const hay = `${item.group || ""}/${item.name || ""} ${item.path || ""}`.toLowerCase();
    return tokens.every((tok) => hay.includes(tok));
  }

  function setCwdActiveIndex(nextIdx, scroll = false) {
    const total = state.cwdVisibleItems.length;
    if (total === 0) {
      state.cwdActiveIdx = -1;
      el.newCwdSearch.removeAttribute("aria-activedescendant");
      return;
    }
    const clamped = Math.max(0, Math.min(total - 1, nextIdx));
    state.cwdActiveIdx = clamped;
    const prev = el.newCwdList.querySelector(".cwd-option.active");
    if (prev) prev.classList.remove("active");
    const optEl = document.getElementById(`cwd-opt-${clamped}`);
    if (optEl) {
      optEl.classList.add("active");
      el.newCwdSearch.setAttribute("aria-activedescendant", optEl.id);
      if (scroll) optEl.scrollIntoView({ block: "nearest" });
    }
  }

  function selectCwd(path, index) {
    state.selectedCwd = normalizePath(path);
    el.newError.hidden = true;
    renderSelectedCwd(index);
    const buttons = el.newCwdList.querySelectorAll(".cwd-option");
    buttons.forEach((btn) => {
      const isSel = btn.dataset.path === state.selectedCwd;
      btn.classList.toggle("selected", isSel);
      btn.setAttribute("aria-selected", isSel ? "true" : "false");
      const tag = btn.querySelector(".cwd-option-tag");
      if (tag) {
        tag.textContent = isSel ? "Selected" : (btn.dataset.defaultTag || "");
      }
    });
  }

  function renderCwdPicker(resetActive = false) {
    const groups = getWorkspaceGroups();
    const index = buildWorkspaceIndex(groups);
    const recent = getRecentWorkspaces(index);
    const tokens = state.cwdFilter.trim().toLowerCase().split(/\s+/).filter(Boolean);
    const hasQuery = tokens.length > 0;

    renderSelectedCwd(index);
    el.newCwdList.textContent = "";
    state.cwdVisibleItems = [];

    const appendSection = (label, items, showGroupTag) => {
      if (items.length === 0) return;
      const section = document.createElement("div");
      section.className = "cwd-group";
      section.setAttribute("role", "group");
      section.setAttribute("aria-label", label);

      const hdr = document.createElement("div");
      hdr.className = "cwd-group-header";
      hdr.setAttribute("role", "presentation");

      const title = document.createElement("span");
      title.textContent = label;
      const count = document.createElement("span");
      count.className = "cwd-group-count";
      count.textContent = String(items.length);
      hdr.append(title, count);
      section.appendChild(hdr);

      for (const item of items) {
        const idx = state.cwdVisibleItems.length;
        state.cwdVisibleItems.push(item);

        const isSel = item.path === state.selectedCwd;
        const defaultTag = showGroupTag
          ? (item.group || "")
          : (item.is_root ? "root" : "");

        const btn = document.createElement("button");
        btn.type = "button";
        btn.id = `cwd-opt-${idx}`;
        btn.className = "cwd-option" + (isSel ? " selected" : "");
        btn.setAttribute("role", "option");
        btn.setAttribute("aria-selected", isSel ? "true" : "false");
        btn.dataset.path = item.path;
        btn.dataset.defaultTag = defaultTag;
        btn.title = item.path;

        const row = document.createElement("div");
        row.className = "cwd-option-row";

        const name = document.createElement("span");
        name.className = "cwd-option-name";
        name.textContent = item.name || basename(item.path);

        const tag = document.createElement("span");
        tag.className = "cwd-option-tag";
        tag.textContent = isSel ? "Selected" : defaultTag;

        row.append(name, tag);

        const sub = document.createElement("span");
        sub.className = "cwd-option-path";
        sub.textContent = item.path;

        btn.append(row, sub);
        btn.addEventListener("mouseenter", () => setCwdActiveIndex(idx, false));
        btn.addEventListener("click", () => {
          setCwdActiveIndex(idx, false);
          selectCwd(item.path, index);
        });
        section.appendChild(btn);
      }

      el.newCwdList.appendChild(section);
    };

    const filteredRecent = recent.filter((it) => matchesCwdTokens(it, tokens));
    const shownInSearch = new Set(hasQuery ? filteredRecent.map((it) => it.path) : []);
    appendSection("Recent", filteredRecent, true);

    for (const g of groups) {
      const items = g.items.filter((it) => {
        if (hasQuery && shownInSearch.has(it.path)) return false;
        return matchesCwdTokens(it, tokens);
      });
      appendSection(g.label, items, false);
    }

    if (state.cwdVisibleItems.length === 0) {
      const empty = document.createElement("div");
      empty.className = "cwd-empty";
      empty.textContent = groups.length === 0 && recent.length === 0
        ? "No workspace folders configured."
        : "No matching folders.";
      el.newCwdList.appendChild(empty);
      setCwdActiveIndex(-1, false);
      return;
    }

    if (resetActive || state.cwdActiveIdx < 0 || state.cwdActiveIdx >= state.cwdVisibleItems.length) {
      const selIdx = hasQuery ? -1 : state.cwdVisibleItems.findIndex((it) => it.path === state.selectedCwd);
      setCwdActiveIndex(selIdx >= 0 ? selIdx : 0, false);
    } else {
      setCwdActiveIndex(state.cwdActiveIdx, false);
    }
  }

  function openNewDialog() {
    el.newError.hidden = true;
    el.newTitleInput.value = "";
    state.cwdFilter = "";
    el.newCwdSearch.value = "";
    state.selectedEffort = "medium";
    renderHarnessControls();
    renderModelOptions();
    renderEffortControls();

    const groups = getWorkspaceGroups();
    const index = buildWorkspaceIndex(groups);
    const recent = getRecentWorkspaces(index);
    if (recent.length > 0) {
      state.selectedCwd = recent[0].path;
    } else {
      let fallback = "";
      for (const g of groups) {
        const nonRoot = g.items.find((it) => !it.is_root);
        if (nonRoot) {
          fallback = nonRoot.path;
          break;
        }
      }
      if (!fallback && groups.length > 0 && groups[0].items.length > 0) {
        fallback = groups[0].items[0].path;
      }
      state.selectedCwd = fallback;
    }

    renderCwdPicker(true);
    if (!el.newDialog.open) el.newDialog.showModal();
    if (window.matchMedia && window.matchMedia("(pointer: fine)").matches) {
      setTimeout(() => el.newCwdSearch.focus(), 0);
    }
  }

  // --- Uploads ---
  async function uploadImageFile(file) {
    if (!file || !file.type.startsWith("image/")) {
      setStatus("Only image files can be attached.", true);
      return;
    }
    setStatus(`Uploading ${file.name || "image"}…`);
    const form = new FormData();
    form.append("file", file, file.name || "image.png");
    try {
      const res = await apiFetch("/api/upload", { method: "POST", body: form });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        setStatus(data.error || "Upload failed.", true);
        return;
      }
      state.pendingImages.push(data);
      renderAttachments();
      setStatus("");
    } catch {
      setStatus("Upload failed.", true);
    }
  }

  // --- SSE reconnect recovery ---
  async function recoverActiveTurn(sessionId, preSendTotal) {
    cancelRecovery();
    state.recovering = true;
    let cancelled = false;
    let wakeWait = null;

    state.recoveryCancel = () => {
      cancelled = true;
      if (wakeWait) {
        const fn = wakeWait;
        wakeWait = null;
        fn();
      }
    };
    state.recoveryTriggerNow = () => {
      if (wakeWait) {
        const fn = wakeWait;
        wakeWait = null;
        fn();
      }
    };

    const waitMs = (ms) => new Promise((resolve) => {
      if (cancelled) {
        resolve();
        return;
      }
      const tid = setTimeout(() => {
        wakeWait = null;
        resolve();
      }, ms);
      wakeWait = () => {
        clearTimeout(tid);
        resolve();
      };
    });

    updateLiveRun({ reconnecting: true });
    const deadline = Date.now() + 180000;
    let consecutiveFailures = 0;

    try {
      while (!cancelled && Date.now() < deadline) {
        try {
          const res = await apiFetch(`/api/sessions/${encodeURIComponent(sessionId)}?limit=${MESSAGE_PAGE_SIZE}`);
          if (!res.ok) {
            consecutiveFailures++;
            if (consecutiveFailures > 10) {
              stopLiveRun();
              setStatus("Connection lost — tap Refresh to sync.", true);
              return "error";
            }
          } else {
            consecutiveFailures = 0;
            const data = await res.json();
            if (cancelled) return "cancelled";
            if (state.activeId && state.activeId !== sessionId && state.activeId !== data.session.id) {
              return "switched";
            }
            state.activeId = data.session.id;
            state.activeSession = data.session;
            state.activeSession.active = Boolean(data.active);
            renderHeader();

            const serverMsgs = Array.isArray(data.messages) ? data.messages : [];
            const serverTotal = typeof data.total_messages === "number" ? data.total_messages : serverMsgs.length;
            state.totalMessages = serverTotal;
            state.hasMoreMessages = Boolean(data.has_more);
            state.nextBefore = typeof data.next_before === "number" ? data.next_before : 0;

            if (!data.active) {
              stopLiveRun();
              state.messages = serverMsgs;
              const lastMsg = serverMsgs.length > 0 ? serverMsgs[serverMsgs.length - 1] : null;
              if (serverTotal > preSendTotal + 1 || (lastMsg && (lastMsg.role === "assistant" || lastMsg.role === "error"))) {
                setStatus("");
              } else if (serverTotal > preSendTotal) {
                setStatus("Turn interrupted on server before reply completed — resend or tap Refresh.", true);
              } else {
                setStatus("Connection interrupted before server received message.", true);
              }
              setStreaming(false);
              renderMessages();
              scrollToBottom(false);
              loadSessions();
              return "done";
            }

            state.messages = buildMessagesWithActiveRun(data, true);
            setStreaming(true);
            renderMessages();
            scrollToBottom(false);
          }
        } catch (err) {
          if (err && err.message === "Authentication required") {
            stopLiveRun();
            return "error";
          }
          consecutiveFailures++;
          if (consecutiveFailures > 10) {
            stopLiveRun();
            setStatus("Connection lost — tap Refresh to sync.", true);
            return "error";
          }
        }
        await waitMs(1500);
      }

      if (!cancelled && state.activeId) {
        updateLiveRun({ reconnecting: false });
        state.pollTimer = setTimeout(() => selectSession(state.activeId, true), 1500);
        return "still_active";
      }
      return "cancelled";
    } finally {
      state.recovering = false;
      state.recoveryCancel = null;
      state.recoveryTriggerNow = null;
    }
  }

  // --- Sending & SSE streaming ---
  async function sendMessage() {
    if (state.streaming) return;
    if (voice.dictating) stopDictation();
    const text = el.promptInput.value.trim();
    const images = [...state.pendingImages];
    if (!text && images.length === 0) return;

    if (!state.activeSession) {
      openNewDialog();
      return;
    }

    stopPoll();
    cancelRecovery();

    const targetId = state.activeSession.id;
    const preSendTotal = Math.max(state.totalMessages, state.messages.length);
    el.promptInput.value = "";
    autoResizePrompt();
    state.pendingImages = [];
    renderAttachments();
    setStatus("");

    state.messages.push({
      role: "user",
      text,
      images,
      created_at: new Date().toISOString(),
    });
    state.totalMessages = preSendTotal + 1;
    const assistantMsg = {
      role: "assistant",
      text: "",
      thinking: "",
      tools: [],
      usage: null,
      created_at: new Date().toISOString(),
    };
    state.messages.push(assistantMsg);
    state.followBottom = true;
    const ac = new AbortController();
    state.streamAbort = ac;
    setStreaming(true);
    startLiveRun({ startedAtMs: Date.now(), phase: "starting", currentTool: "", reconnecting: false });
    renderMessages();
    scrollToBottom(true);

    let rafQueued = false;
    const scheduleRender = () => {
      if (rafQueued) return;
      rafQueued = true;
      requestAnimationFrame(() => {
        rafQueued = false;
        const nodes = el.messages.children;
        const last = nodes[nodes.length - 1];
        if (last) {
          const updated = buildMessageEl(assistantMsg, state.streaming);
          el.messages.replaceChild(updated, last);
          scrollToBottom(false);
        } else {
          renderMessages();
        }
      });
    };

    let recoveryTargetId = targetId;
    let sawDone = false;
    let sawCancelled = false;
    let needsRecovery = false;
    let httpFailed = false;

    try {
      const sendPayload = {
        text,
        image_ids: images.map((i) => i.id),
      };
      if (state.activeSession.harness === "codex") {
        if (state.activeSession.model) sendPayload.model = state.activeSession.model;
        if (state.activeSession.effort) sendPayload.effort = state.activeSession.effort;
      }
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(targetId)}/send`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(sendPayload),
        signal: ac.signal,
      });

      if (!res.ok || !res.body) {
        httpFailed = true;
        const errData = await res.json().catch(() => ({}));
        state.messages.pop();
        state.messages.push({ role: "error", text: errData.error || `Request failed (${res.status})` });
        return;
      }

      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buf = "";

      const handleEvent = (evType, rawData) => {
        let ev;
        try {
          ev = JSON.parse(rawData);
        } catch {
          return;
        }
        switch (evType || ev.type) {
          case "meta":
            if (ev.session_id) {
              recoveryTargetId = ev.session_id;
              if (ev.session_id !== state.activeId) {
                state.activeId = ev.session_id;
                state.activeSession.id = ev.session_id;
                state.activeSession.source = "managed";
              }
            }
            if (ev.external_id) state.activeSession.external_id = ev.external_id;
            if (ev.title) state.activeSession.title = ev.title;
            if (ev.model) state.activeSession.model = ev.model;
            if (ev.effort) state.activeSession.effort = ev.effort;
            renderHeader();
            break;
          case "delta":
            if (ev.text) {
              assistantMsg.text += ev.text;
              updateLiveRun({ phase: "streaming", currentTool: "" });
            }
            scheduleRender();
            break;
          case "thinking":
            if (ev.text) {
              assistantMsg.thinking += ev.text;
              updateLiveRun({ phase: "thinking", currentTool: "" });
            }
            scheduleRender();
            break;
          case "tool":
            if (ev.tool) {
              const idx = ev.tool.id ? assistantMsg.tools.findIndex((t) => t.id === ev.tool.id) : -1;
              let merged = ev.tool;
              if (idx >= 0) {
                merged = { ...assistantMsg.tools[idx], ...ev.tool };
                assistantMsg.tools[idx] = merged;
              } else {
                assistantMsg.tools.push(ev.tool);
              }
              if (isToolInProgress(merged.status)) {
                updateLiveRun({ phase: "tool", currentTool: formatToolDisplay(merged.name, merged.input) });
              } else {
                let activeTool = "";
                for (let k = assistantMsg.tools.length - 1; k >= 0; k--) {
                  if (isToolInProgress(assistantMsg.tools[k].status)) {
                    activeTool = formatToolDisplay(assistantMsg.tools[k].name, assistantMsg.tools[k].input);
                    break;
                  }
                }
                if (activeTool) {
                  updateLiveRun({ phase: "tool", currentTool: activeTool });
                } else {
                  updateLiveRun({ phase: "thinking", currentTool: "" });
                }
              }
              scheduleRender();
            }
            break;
          case "usage":
            if (ev.usage) assistantMsg.usage = ev.usage;
            break;
          case "error":
            if (ev.error) {
              state.messages.push({ role: "error", text: ev.error });
            }
            break;
          case "done":
            sawDone = true;
            if (ev.cancelled) {
              sawCancelled = true;
            }
            break;
        }
      };

      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        let sep;
        while ((sep = buf.indexOf("\n\n")) !== -1) {
          const frame = buf.slice(0, sep);
          buf = buf.slice(sep + 2);
          let evType = "";
          const dataLines = [];
          for (const line of frame.split("\n")) {
            if (line.startsWith(":")) continue;
            if (line.startsWith("event:")) evType = line.slice(6).trim();
            else if (line.startsWith("data:")) dataLines.push(line.slice(5).trim());
          }
          if (dataLines.length > 0) {
            handleEvent(evType, dataLines.join("\n"));
          }
        }
      }

      if (!sawDone && !ac.signal.aborted) {
        needsRecovery = true;
      }
    } catch (err) {
      if (err && err.name !== "AbortError" && err.message !== "Authentication required") {
        needsRecovery = true;
      }
    } finally {
      state.streamAbort = null;
    }

    if (needsRecovery && !httpFailed) {
      const outcome = await recoverActiveTurn(recoveryTargetId, preSendTotal);
      if (outcome !== "still_active") {
        stopLiveRun();
        setStreaming(false);
        renderMessages();
        loadSessions();
      }
      return;
    }

    finalizeToolStatuses(assistantMsg.tools, sawCancelled || ac.signal.aborted);
    stopLiveRun();
    setStreaming(false);
    if (sawCancelled || ac.signal.aborted) {
      setStatus("Stopped.");
    }
    // Drop empty placeholder assistant turn if only an error came back.
    if (!assistantMsg.text && !assistantMsg.thinking && assistantMsg.tools.length === 0) {
      const idx = state.messages.indexOf(assistantMsg);
      if (idx >= 0) state.messages.splice(idx, 1);
    } else {
      state.totalMessages = Math.max(state.totalMessages, preSendTotal + 2);
    }
    renderMessages();
    loadSessions();
  }

  async function stopTurn() {
    if (!state.activeSession) return;
    const id = state.activeSession.id;
    stopLiveRun();
    setStatus("Stopping…");
    stopPoll();
    cancelRecovery();
    try {
      await apiFetch(`/api/sessions/${encodeURIComponent(id)}/cancel`, { method: "POST" });
    } catch {
      // ignore
    }
    if (state.streamAbort) {
      state.streamAbort.abort();
    } else {
      setTimeout(() => {
        if (state.activeId === id) selectSession(id, true);
      }, 350);
    }
  }

  // --- Viewport & mobile keyboard handling ---
  function setupViewportHandling() {
    let promptFocused = false;
    let wasKeyboardOpen = false;
    let rafId = 0;

    const applyViewport = () => {
      rafId = 0;
      const vv = window.visualViewport;
      const isMobile = window.innerWidth <= 820;
      let kbOpen = false;
      if (vv && vv.height > 0) {
        kbOpen = (window.innerHeight - vv.height > 110) || (isMobile && promptFocused);
        // iOS Safari scrolls the layout viewport when focusing a bottom textarea;
        // reset document scroll and pin .app-shell to the exact visual viewport.
        if (kbOpen && window.scrollY !== 0) {
          window.scrollTo(0, 0);
        }
        const top = Math.max(0, Math.round(vv.offsetTop));
        const height = Math.max(200, Math.round(vv.height));
        el.app.style.setProperty("--app-top", `${top}px`);
        el.app.style.setProperty("--app-height", `${height}px`);
      } else {
        el.app.style.setProperty("--app-top", "0px");
        el.app.style.removeProperty("--app-height");
        kbOpen = isMobile && promptFocused;
      }
      el.app.classList.toggle("keyboard-open", kbOpen);
      if (kbOpen !== wasKeyboardOpen) {
        autoResizePrompt();
      }
      if (kbOpen && !wasKeyboardOpen && state.followBottom) {
        el.messagesWrap.scrollTo({ top: el.messagesWrap.scrollHeight, behavior: "auto" });
      }
      wasKeyboardOpen = kbOpen;
    };

    const syncViewport = () => {
      if (rafId) cancelAnimationFrame(rafId);
      rafId = requestAnimationFrame(applyViewport);
    };

    if (window.visualViewport) {
      window.visualViewport.addEventListener("resize", syncViewport);
      window.visualViewport.addEventListener("scroll", syncViewport);
    }
    window.addEventListener("resize", syncViewport);
    window.addEventListener("scroll", syncViewport, { passive: true });
    el.promptInput.addEventListener("focusin", () => {
      promptFocused = true;
      applyViewport();
      setTimeout(syncViewport, 60);
      setTimeout(syncViewport, 250);
    });
    el.promptInput.addEventListener("focusout", () => {
      promptFocused = false;
      setTimeout(syncViewport, 50);
      setTimeout(syncViewport, 250);
    });
    applyViewport();
  }

  // --- Voice: Dictation & Hands-Free Call Mode ---
  function getSpeechRecognitionCtor() {
    return window.SpeechRecognition || window.webkitSpeechRecognition || null;
  }

  function updateVoiceAvailability() {
    const supported = Boolean(getSpeechRecognitionCtor());
    el.btnMic.hidden = !supported;
    el.btnCall.hidden = !supported;
  }

  function speakableText(md) {
    if (!md) return "";
    let s = String(md).replace(/\r\n/g, "\n");
    // Replace fenced code blocks (including unclosed fences at EOF)
    s = s.replace(/```[\s\S]*?```/g, " code omitted. ");
    s = s.replace(/```[\s\S]*$/g, " code omitted. ");
    // Images and links
    s = s.replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1");
    s = s.replace(/\[([^\]]+)\]\([^)]*\)/g, "$1");
    // Unwrap inline code backticks
    s = s.replace(/`([^`\n]+)`/g, "$1");
    // Strip URLs
    s = s.replace(/\b(?:https?|file):\/\/[^\s<>()]+/gi, "");
    s = s.replace(/\bwww\.[^\s<>()]+/gi, "");
    // Strip file paths (~/, ./, ../, /abs/path) without mangling simple prose
    s = s.replace(/(^|[\s([{"'])~\/[^\s,;)\]}"']+/g, "$1");
    s = s.replace(/(^|[\s([{"'])(?:\.\.?\/|\/)[\w.@+-]+(?:\/[\w.@+-]+)*\/?/g, "$1");
    s = s.replace(/(^|[\s([{"'])[\w.-]+(?:\/[\w.@+-]+){2,}\/?/g, "$1");
    // Strip markdown table divider rows and pipes
    s = s.replace(/^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)+\|?\s*$/gm, "");
    s = s.replace(/\|/g, ", ");
    // Strip block syntax (headings, blockquotes, horizontal rules, bullets)
    s = s.replace(/^\s*#{1,6}\s+/gm, "");
    s = s.replace(/^\s*>\s?/gm, "");
    s = s.replace(/^\s*([-*_]\s*){3,}$/gm, "");
    s = s.replace(/^\s*[-*+]\s+/gm, "");
    // Strip inline markdown punctuation
    s = s.replace(/\*\*([^*]+)\*\*/g, "$1");
    s = s.replace(/__([^_]+)__/g, "$1");
    s = s.replace(/~~([^~]+)~~/g, "$1");
    s = s.replace(/\*([^*\n]+)\*/g, "$1");
    s = s.replace(/(^|\s)_([^_\n]+)_(?=\s|[.,!?;:]|$)/g, "$1$2");
    s = s.replace(/[`*_~#]/g, "");
    // Normalize whitespace and punctuation spacing
    s = s.replace(/\s+/g, " ");
    s = s.replace(/\s+([.,!?;:])/g, "$1");
    s = s.replace(/\.{2,}/g, ".");
    s = s.replace(/,\s*,+/g, ",");
    return s.trim();
  }

  function splitSpeechChunks(text, maxLen = 220) {
    const clean = String(text || "").trim();
    if (!clean) return [];
    const sentences = clean.match(/[^.!?]+[.!?]*\s*/g) || [clean];
    const chunks = [];
    let cur = "";

    const pushLong = (seg) => {
      let rem = seg.trim();
      while (rem.length > maxLen) {
        let cut = rem.lastIndexOf(", ", maxLen);
        if (cut < maxLen * 0.4) cut = rem.lastIndexOf(" ", maxLen);
        if (cut < 20) cut = maxLen;
        chunks.push(rem.slice(0, cut).trim());
        rem = rem.slice(cut).replace(/^[,\s]+/, "").trim();
      }
      if (rem) chunks.push(rem);
    };

    for (const raw of sentences) {
      const part = raw.trim();
      if (!part) continue;
      if (part.length > maxLen) {
        if (cur) {
          chunks.push(cur.trim());
          cur = "";
        }
        pushLong(part);
        continue;
      }
      if (!cur) {
        cur = part;
      } else if (cur.length + 1 + part.length <= maxLen) {
        cur += " " + part;
      } else {
        chunks.push(cur.trim());
        cur = part;
      }
    }
    if (cur) chunks.push(cur.trim());
    return chunks;
  }

  function pickSpeechVoice(langPref) {
    if (!("speechSynthesis" in window)) return null;
    const voices = window.speechSynthesis.getVoices ? window.speechSynthesis.getVoices() : [];
    if (!voices || voices.length === 0) return null;
    const target = (langPref || navigator.language || "en-US").toLowerCase();
    const prefix = target.split("-")[0];
    const exactLocal = voices.find((v) => v.lang && v.lang.toLowerCase() === target && v.localService);
    if (exactLocal) return exactLocal;
    const exact = voices.find((v) => v.lang && v.lang.toLowerCase() === target);
    if (exact) return exact;
    const prefLocal = voices.find((v) => v.lang && v.lang.toLowerCase().startsWith(prefix) && v.localService);
    if (prefLocal) return prefLocal;
    const pref = voices.find((v) => v.lang && v.lang.toLowerCase().startsWith(prefix));
    return pref || null;
  }

  function cancelSpeech() {
    if ("speechSynthesis" in window) {
      try {
        window.speechSynthesis.cancel();
      } catch {
        // ignore
      }
    }
  }

  function primeSpeechSynthesis() {
    if (!("speechSynthesis" in window) || typeof SpeechSynthesisUtterance === "undefined") return;
    try {
      window.speechSynthesis.cancel();
      const u = new SpeechSynthesisUtterance(" ");
      u.volume = 0;
      u.rate = 10;
      window.speechSynthesis.speak(u);
    } catch {
      // ignore
    }
  }

  async function acquireWakeLock() {
    if (!voice.callActive || !navigator.wakeLock || typeof navigator.wakeLock.request !== "function") return;
    if (voice.wakeLock) return;
    try {
      const sentinel = await navigator.wakeLock.request("screen");
      if (!voice.callActive) {
        sentinel.release().catch(() => {});
        return;
      }
      voice.wakeLock = sentinel;
      sentinel.addEventListener("release", () => {
        if (voice.wakeLock === sentinel) voice.wakeLock = null;
      });
    } catch {
      // wake lock optional
    }
  }

  function releaseWakeLock() {
    if (voice.wakeLock) {
      const sentinel = voice.wakeLock;
      voice.wakeLock = null;
      sentinel.release().catch(() => {});
    }
  }

  function clearCallTimer() {
    if (voice.callTimer) {
      clearTimeout(voice.callTimer);
      voice.callTimer = null;
    }
  }

  function stopCallRecognition() {
    if (voice.callRec) {
      const rec = voice.callRec;
      voice.callRec = null;
      rec.onresult = null;
      rec.onerror = null;
      rec.onend = null;
      try {
        rec.stop();
      } catch {
        try { rec.abort(); } catch { /* ignore */ }
      }
    }
  }

  // --- Composer Mic Dictation ---
  function renderMicButton() {
    el.btnMic.classList.toggle("listening", voice.dictating);
    el.btnMic.setAttribute("aria-pressed", voice.dictating ? "true" : "false");
    el.btnMic.title = voice.dictating ? "Stop dictation" : "Dictate message";
  }

  function stopDictation() {
    voice.dictating = false;
    if (voice.dictationRec) {
      const rec = voice.dictationRec;
      voice.dictationRec = null;
      rec.onresult = null;
      rec.onerror = null;
      rec.onend = null;
      try {
        rec.stop();
      } catch {
        // ignore
      }
    }
    renderMicButton();
  }

  function toggleDictation() {
    if (voice.callActive) {
      endCallMode();
    }
    if (voice.dictating) {
      stopDictation();
      return;
    }
    const Ctor = getSpeechRecognitionCtor();
    if (!Ctor) return;

    const rec = new Ctor();
    rec.continuous = false;
    rec.interimResults = true;
    rec.maxAlternatives = 1;
    if (voice.lang) rec.lang = voice.lang;

    const existing = el.promptInput.value.trim();
    voice.dictationPrefix = existing ? existing + " " : "";
    voice.dictationRec = rec;
    voice.dictating = true;
    renderMicButton();
    setStatus("Listening…");

    let finalText = "";
    rec.onresult = (event) => {
      if (voice.dictationRec !== rec) return;
      let interim = "";
      for (let i = event.resultIndex; i < event.results.length; i++) {
        const res = event.results[i];
        const seg = res[0] ? res[0].transcript : "";
        if (res.isFinal) finalText += seg;
        else interim += seg;
      }
      el.promptInput.value = voice.dictationPrefix + (finalText + interim).trimStart();
      autoResizePrompt();
    };

    rec.onerror = (event) => {
      if (voice.dictationRec !== rec) return;
      const err = event && event.error;
      if (err === "not-allowed" || err === "service-not-allowed") {
        setStatus("Microphone permission denied. Allow mic access in browser settings.", true);
      } else if (err && err !== "aborted" && err !== "no-speech") {
        setStatus(`Voice input error: ${err}`, true);
      }
      stopDictation();
    };

    rec.onend = () => {
      if (voice.dictationRec !== rec) return;
      voice.dictationRec = null;
      voice.dictating = false;
      renderMicButton();
      if (el.statusLine.textContent === "Listening…") {
        setStatus("");
      }
    };

    try {
      rec.start();
    } catch {
      stopDictation();
      setStatus("Could not start microphone.", true);
    }
  }

  // --- Hands-Free Call Mode ---
  function renderCallLangButtons() {
    const btns = el.callLangGroup.querySelectorAll(".call-lang-btn");
    btns.forEach((btn) => {
      const sel = (btn.dataset.lang || "") === voice.lang;
      btn.classList.toggle("selected", sel);
      btn.setAttribute("aria-pressed", sel ? "true" : "false");
    });
  }

  function renderCallBar() {
    el.btnCall.classList.toggle("active", voice.callActive);
    el.btnCall.setAttribute("aria-pressed", voice.callActive ? "true" : "false");
    el.callBar.hidden = !voice.callActive;
    if (!voice.callActive) return;

    el.callBar.dataset.phase = voice.callPhase;
    renderCallLangButtons();

    const labels = {
      listening: "Listening…",
      thinking: "Thinking…",
      speaking: "Speaking…",
      paused: "Paused",
    };
    el.callStatusText.textContent = labels[voice.callPhase] || "Paused";

    if (voice.callPhase === "listening") {
      el.btnCallAction.textContent = "Mute";
      el.callTranscript.textContent = voice.transcript || "Speak now…";
    } else if (voice.callPhase === "thinking") {
      el.btnCallAction.textContent = voice.callMuted ? "Unmute" : "Mute";
      el.callTranscript.textContent = voice.transcript || "Waiting for reply…";
    } else if (voice.callPhase === "speaking") {
      el.btnCallAction.textContent = "Interrupt";
      el.callTranscript.textContent = voice.transcript || "Speaking reply…";
    } else {
      el.btnCallAction.textContent = "Tap to speak";
      el.callTranscript.textContent = voice.transcript || (state.activeSession ? "Paused — tap to speak." : "Select or start a chat, then tap to speak.");
    }
  }

  function setCallPhase(phase, transcriptText) {
    voice.callPhase = phase;
    if (typeof transcriptText === "string") {
      voice.transcript = transcriptText;
    }
    renderCallBar();
  }

  function scheduleCallStep(ms, gen, fn) {
    clearCallTimer();
    voice.callTimer = setTimeout(() => {
      voice.callTimer = null;
      if (!voice.callActive || gen !== voice.callGeneration) return;
      fn();
    }, ms);
  }

  function speakChunksSequential(chunks, gen) {
    return new Promise((resolve) => {
      if (!("speechSynthesis" in window) || typeof SpeechSynthesisUtterance === "undefined" || chunks.length === 0) {
        resolve(false);
        return;
      }
      let idx = 0;
      const chosenVoice = pickSpeechVoice(voice.lang);

      const speakNext = () => {
        if (!voice.callActive || voice.callMuted || gen !== voice.callGeneration) {
          resolve(false);
          return;
        }
        if (idx >= chunks.length) {
          resolve(true);
          return;
        }
        const chunk = chunks[idx++];
        voice.transcript = chunk;
        renderCallBar();

        const u = new SpeechSynthesisUtterance(chunk);
        if (voice.lang) u.lang = voice.lang;
        else if (chosenVoice && chosenVoice.lang) u.lang = chosenVoice.lang;
        if (chosenVoice) u.voice = chosenVoice;

        let settled = false;
        const done = () => {
          if (settled) return;
          settled = true;
          speakNext();
        };
        u.onend = done;
        u.onerror = done;

        try {
          window.speechSynthesis.speak(u);
        } catch {
          resolve(false);
        }
      };

      cancelSpeech();
      speakNext();
    });
  }

  function startCallListening(gen) {
    if (!voice.callActive || voice.callMuted || gen !== voice.callGeneration) return;
    if (!state.activeSession) {
      setCallPhase("paused", "Select or start a chat, then tap to speak.");
      return;
    }
    const Ctor = getSpeechRecognitionCtor();
    if (!Ctor) {
      endCallMode();
      return;
    }

    stopCallRecognition();
    cancelSpeech();
    setCallPhase("listening", "");

    const rec = new Ctor();
    rec.continuous = false;
    rec.interimResults = true;
    rec.maxAlternatives = 1;
    if (voice.lang) rec.lang = voice.lang;
    voice.callRec = rec;

    let finalTranscript = "";
    let sawNoSpeech = false;
    let fatalError = false;

    rec.onresult = (event) => {
      if (!voice.callActive || gen !== voice.callGeneration || voice.callRec !== rec) return;
      let interim = "";
      let gotFinal = false;
      for (let i = event.resultIndex; i < event.results.length; i++) {
        const res = event.results[i];
        const seg = res[0] ? res[0].transcript : "";
        if (res.isFinal) {
          finalTranscript += seg;
          gotFinal = true;
        } else {
          interim += seg;
        }
      }
      const preview = (finalTranscript + interim).trim();
      if (preview) {
        voice.transcript = preview;
        renderCallBar();
      }
      if (gotFinal && finalTranscript.trim()) {
        // Strictly stop recognition FIRST before sending.
        try {
          rec.stop();
        } catch {
          // ignore
        }
      }
    };

    rec.onerror = (event) => {
      if (!voice.callActive || gen !== voice.callGeneration || voice.callRec !== rec) return;
      const err = event && event.error;
      if (err === "no-speech") {
        sawNoSpeech = true;
        return;
      }
      if (err === "aborted") {
        return;
      }
      if (err === "not-allowed" || err === "service-not-allowed") {
        fatalError = true;
        setStatus("Microphone permission denied. Allow mic access in browser settings.", true);
        endCallMode();
        return;
      }
      fatalError = true;
      setStatus(`Voice error: ${err || "unavailable"}`, true);
      voice.callMuted = true;
      setCallPhase("paused", "Paused after voice error — tap to retry.");
    };

    rec.onend = () => {
      if (voice.callRec === rec) voice.callRec = null;
      if (!voice.callActive || gen !== voice.callGeneration || fatalError) return;

      const spoken = finalTranscript.trim();
      if (spoken) {
        // Wait 150ms after recognition stops before starting the turn.
        setCallPhase("thinking", spoken);
        scheduleCallStep(150, gen, async () => {
          if (!voice.callActive || gen !== voice.callGeneration) return;
          const prevCount = state.messages.length;
          el.promptInput.value = spoken;
          autoResizePrompt();
          await sendMessage();
          if (!voice.callActive || gen !== voice.callGeneration) return;

          // Find newest assistant reply from this turn.
          let replyText = "";
          for (let i = state.messages.length - 1; i >= prevCount; i--) {
            if (state.messages[i] && state.messages[i].role === "assistant" && state.messages[i].text) {
              replyText = state.messages[i].text;
              break;
            }
          }

          if (voice.callMuted) {
            setCallPhase("paused", "Muted — tap to speak.");
            return;
          }

          const spokenReply = speakableText(replyText);
          const chunks = splitSpeechChunks(spokenReply, 220);
          if (chunks.length > 0 && "speechSynthesis" in window) {
            setCallPhase("speaking", chunks[0]);
            const finished = await speakChunksSequential(chunks, gen);
            if (!voice.callActive || gen !== voice.callGeneration) return;
            if (!finished || voice.callMuted) {
              if (voice.callMuted) setCallPhase("paused", "Paused — tap to speak.");
              return;
            }
            // Critical 350ms iOS Safari audio-session release grace window.
            setCallPhase("listening", "");
            scheduleCallStep(350, gen, () => startCallListening(gen));
          } else {
            scheduleCallStep(350, gen, () => startCallListening(gen));
          }
        });
        return;
      }

      if (!voice.callMuted && (sawNoSpeech || voice.callPhase === "listening")) {
        scheduleCallStep(250, gen, () => startCallListening(gen));
      }
    };

    try {
      rec.start();
    } catch {
      voice.callRec = null;
      voice.callMuted = true;
      setCallPhase("paused", "Tap to start listening.");
    }
  }

  function startCallMode() {
    if (!getSpeechRecognitionCtor()) return;
    if (voice.dictating) stopDictation();
    voice.callGeneration++;
    const gen = voice.callGeneration;
    voice.callActive = true;
    voice.callMuted = false;
    voice.transcript = "";
    clearCallTimer();
    stopCallRecognition();
    primeSpeechSynthesis();
    acquireWakeLock();

    if (!state.activeSession) {
      voice.callMuted = true;
      setCallPhase("paused", "Select or start a chat, then tap to speak.");
      return;
    }
    if (state.streaming) {
      setCallPhase("thinking", "Waiting for active reply…");
      return;
    }
    startCallListening(gen);
  }

  function endCallMode() {
    voice.callGeneration++;
    voice.callActive = false;
    voice.callMuted = false;
    voice.callPhase = "idle";
    voice.transcript = "";
    clearCallTimer();
    stopCallRecognition();
    cancelSpeech();
    releaseWakeLock();
    renderCallBar();
  }

  function handleCallPrimaryAction() {
    if (!voice.callActive) return;
    if (voice.callPhase === "speaking") {
      // Interrupt speaking: cancel speech, wait 350ms iOS audio release, resume listening.
      voice.callGeneration++;
      const gen = voice.callGeneration;
      voice.callMuted = false;
      clearCallTimer();
      cancelSpeech();
      setCallPhase("listening", "");
      scheduleCallStep(350, gen, () => startCallListening(gen));
      return;
    }
    if (voice.callPhase === "listening") {
      voice.callGeneration++;
      voice.callMuted = true;
      clearCallTimer();
      stopCallRecognition();
      setCallPhase("paused", "Muted — tap to speak.");
      return;
    }
    if (voice.callPhase === "thinking") {
      voice.callMuted = !voice.callMuted;
      renderCallBar();
      return;
    }
    // Paused -> resume listening
    voice.callGeneration++;
    const gen = voice.callGeneration;
    voice.callMuted = false;
    clearCallTimer();
    primeSpeechSynthesis();
    startCallListening(gen);
  }

  // --- Wire events ---
  document.getElementById("btn-menu").addEventListener("click", () => openDrawer(true));
  el.drawerScrim.addEventListener("click", () => openDrawer(false));
  document.getElementById("btn-new-session").addEventListener("click", () => { openDrawer(false); openNewDialog(); });
  document.getElementById("btn-refresh").addEventListener("click", loadSessions);
  if (el.sidebarDeviceSelect) {
    el.sidebarDeviceSelect.addEventListener("change", () => handleDeviceSwitch(el.sidebarDeviceSelect));
  }
  if (el.headerDeviceSelect) {
    el.headerDeviceSelect.addEventListener("change", () => handleDeviceSwitch(el.headerDeviceSelect));
  }
  document.getElementById("btn-sign-out").addEventListener("click", async () => {
    stopPoll();
    cancelRecovery();
    stopLiveRun();
    setStreaming(false);
    stopDictation();
    endCallMode();
    await fetch("/api/auth/logout", { method: "POST", credentials: "same-origin" });
    if (state.authInfo.oidc) {
      window.history.replaceState({}, "", "/?logged_out=1");
    }
    state.sessions = [];
    state.activeSession = null;
    state.activeId = null;
    state.messages = [];
    state.totalMessages = 0;
    state.hasMoreMessages = false;
    state.nextBefore = 0;
    renderSessions();
    renderHeader();
    renderMessages();
    await showAuth();
  });

  el.btnNewSameFolder.addEventListener("click", createNewChatInSameFolder);
  el.btnDismissTerminalNotice.addEventListener("click", () => {
    if (state.activeSession) {
      state.dismissedTerminalNotices.add(state.activeSession.id);
    }
    renderTerminalNotice();
  });

  el.btnMic.addEventListener("click", toggleDictation);
  el.btnCall.addEventListener("click", () => {
    if (voice.callActive) endCallMode();
    else startCallMode();
  });
  el.btnCallAction.addEventListener("click", handleCallPrimaryAction);
  el.btnCallEnd.addEventListener("click", endCallMode);
  el.callLangGroup.addEventListener("click", (e) => {
    const btn = e.target.closest(".call-lang-btn");
    if (!btn) return;
    const nextLang = btn.dataset.lang || "";
    if (!VALID_VOICE_LANGS.has(nextLang)) return;
    voice.lang = nextLang;
    saveVoiceLang(nextLang);
    renderCallLangButtons();
    if (voice.callActive && voice.callPhase === "listening") {
      voice.callGeneration++;
      const gen = voice.callGeneration;
      stopCallRecognition();
      scheduleCallStep(150, gen, () => startCallListening(gen));
    }
  });

  function handlePageResume() {
    if (state.recoveryTriggerNow) {
      state.recoveryTriggerNow();
    } else if (state.activeId && !state.streamAbort) {
      selectSession(state.activeId, true);
    } else if (state.activeId && state.streamAbort) {
      const id = state.activeId;
      apiFetch(`/api/sessions/${encodeURIComponent(id)}?limit=1`)
        .then((r) => (r.ok ? r.json() : null))
        .then((data) => {
          if (!data || state.activeId !== id) return;
          if (!data.active && state.streamAbort) {
            // Stream stalled while backgrounded and turn already completed on server.
            state.streamAbort.abort();
            setTimeout(() => {
              if (state.activeId === id) selectSession(id, true);
            }, 60);
          } else if (data.active && data.active_run) {
            const ar = data.active_run;
            updateLiveRun({
              startedAtMs: Date.now() - Math.max(0, Number(ar.elapsed_sec || 0)) * 1000,
              phase: ar.phase || "starting",
              currentTool: ar.current_tool || "",
            });
          }
        })
        .catch(() => {});
    }
    if (voice.callActive) {
      acquireWakeLock();
    }
  }

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState !== "visible") return;
    handlePageResume();
  });
  window.addEventListener("pageshow", () => {
    handlePageResume();
  });

  el.btnDeleteSession.addEventListener("click", async () => {
    if (!state.activeSession || state.activeSession.source !== "managed") return;
    const id = state.activeSession.id;
    const res = await apiFetch(`/api/sessions/${encodeURIComponent(id)}`, { method: "DELETE" });
    if (res.ok) {
      stopPoll();
      cancelRecovery();
      stopLiveRun();
      setStreaming(false);
      state.activeId = null;
      state.activeSession = null;
      state.messages = [];
      state.totalMessages = 0;
      state.hasMoreMessages = false;
      state.nextBefore = 0;
      renderHeader();
      renderMessages();
      await loadSessions();
    }
  });

  el.sessionSearch.addEventListener("input", () => {
    state.filter = el.sessionSearch.value;
    renderSessions();
  });

  el.authForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    el.authError.hidden = true;
    const tok = el.authToken.value.trim();
    try {
      const res = await fetch("/api/auth/login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify({ token: tok }),
      });
      if (!res.ok) {
        const data = await res.json().catch(() => ({}));
        el.authError.textContent = data.error || "Invalid token.";
        el.authError.hidden = false;
        return;
      }
      el.authToken.value = "";
      el.authDialog.close();
      bootstrap();
    } catch (err) {
      el.authError.textContent = formatFetchError(err, "Could not reach server.");
      el.authError.hidden = false;
    }
  });

  document.getElementById("btn-close-new").addEventListener("click", () => el.newDialog.close());
  document.getElementById("btn-cancel-new").addEventListener("click", () => el.newDialog.close());

  el.newCwdSearch.addEventListener("input", () => {
    state.cwdFilter = el.newCwdSearch.value;
    renderCwdPicker(true);
  });

  el.newCwdSearch.addEventListener("keydown", (e) => {
    if (e.key === "ArrowDown") {
      e.preventDefault();
      setCwdActiveIndex(state.cwdActiveIdx + 1, true);
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      setCwdActiveIndex(state.cwdActiveIdx - 1, true);
    } else if (e.key === "Enter") {
      e.preventDefault();
      const picked = state.cwdVisibleItems[state.cwdActiveIdx];
      if (picked) {
        const index = buildWorkspaceIndex(getWorkspaceGroups());
        selectCwd(picked.path, index);
      }
    } else if (e.key === "Escape" && el.newCwdSearch.value !== "") {
      e.preventDefault();
      e.stopPropagation();
      el.newCwdSearch.value = "";
      state.cwdFilter = "";
      renderCwdPicker(true);
    }
  });

  el.newForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    el.newError.hidden = true;
    const cwd = el.newCwdInput.value.trim();
    if (!cwd) {
      el.newError.textContent = "Choose a workspace folder.";
      el.newError.hidden = false;
      el.newCwdSearch.focus();
      return;
    }
    const h = getHarnessMeta(state.selectedHarness);
    const hasEfforts = Boolean(h && Array.isArray(h.efforts) && h.efforts.length > 0);
    const res = await apiFetch("/api/sessions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        harness: state.selectedHarness,
        cwd,
        model: el.newModelSelect.value || "",
        effort: hasEfforts ? state.selectedEffort : "",
        title: el.newTitleInput.value.trim(),
      }),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      el.newError.textContent = data.error || "Failed to create session.";
      el.newError.hidden = false;
      return;
    }
    el.newDialog.close();
    stopPoll();
    cancelRecovery();
    stopLiveRun();
    setStreaming(false);
    state.activeId = data.id;
    state.activeSession = data;
    state.messages = [];
    state.totalMessages = 0;
    state.hasMoreMessages = false;
    state.nextBefore = 0;
    renderHeader();
    renderMessages();
    await loadSessions();
    el.promptInput.focus();
  });

  el.btnSend.addEventListener("click", sendMessage);
  el.btnStop.addEventListener("click", stopTurn);

  el.promptInput.addEventListener("input", autoResizePrompt);
  el.promptInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      sendMessage();
    }
  });

  el.btnAttach.addEventListener("click", () => el.fileInput.click());
  el.fileInput.addEventListener("change", async () => {
    for (const file of el.fileInput.files || []) {
      await uploadImageFile(file);
    }
    el.fileInput.value = "";
  });

  document.addEventListener("paste", async (e) => {
    const items = e.clipboardData && e.clipboardData.items;
    if (!items) return;
    for (const item of items) {
      if (item.kind === "file" && item.type.startsWith("image/")) {
        e.preventDefault();
        const file = item.getAsFile();
        if (file) await uploadImageFile(file);
      }
    }
  });

  // Drag and drop image support
  let dragDepth = 0;
  document.addEventListener("dragenter", (e) => {
    if (e.dataTransfer && Array.from(e.dataTransfer.types).includes("Files")) {
      dragDepth++;
      el.dropHint.hidden = false;
    }
  });
  document.addEventListener("dragleave", () => {
    dragDepth = Math.max(0, dragDepth - 1);
    if (dragDepth === 0) el.dropHint.hidden = true;
  });
  document.addEventListener("dragover", (e) => {
    if (e.dataTransfer && Array.from(e.dataTransfer.types).includes("Files")) {
      e.preventDefault();
    }
  });
  document.addEventListener("drop", async (e) => {
    dragDepth = 0;
    el.dropHint.hidden = true;
    const files = e.dataTransfer && e.dataTransfer.files;
    if (!files || files.length === 0) return;
    e.preventDefault();
    for (const file of files) {
      if (file.type.startsWith("image/")) await uploadImageFile(file);
    }
  });

  el.lightbox.addEventListener("click", () => {
    el.lightbox.hidden = true;
    el.lightboxImg.src = "";
  });

  window.__mbxWeb = Object.freeze({
    speakableText,
    splitSpeechChunks,
    updateVoiceAvailability,
    extractToolTargetHint,
    formatLiveRunLabel,
  });

  registerSW();
  setupViewportHandling();
  updateVoiceAvailability();
  renderCallLangButtons();
  renderHeader();
  renderMessages();
  bootstrap();
})();
