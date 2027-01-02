(() => {
  "use strict";

  if (window.__mbxWeb || window.__mbxWebInitialized) return;
  window.__mbxWebInitialized = true;
  try {

  const CLIENT_SHELL_VERSION = "mbx-web-shell-__MBX_SHELL__";
  const FOLDER_PREVIEW_LIMIT = 3;
  const RECENT_DONE_PREVIEW_LIMIT = 10;
  const JUST_FINISHED_PREVIEW_LIMIT = 5;
  const FOLDER_LOAD_MORE_STEP = 10;
  const RECENT_SESSION_WINDOW_MS = 24 * 60 * 60 * 1000;
  const JUST_FINISHED_WINDOW_MS = 2 * 60 * 60 * 1000;
  const VALID_SESSION_SORTS = new Set(["recent", "done", "oldest", "title"]);
  const DICTATION_START_TIMEOUT_MS = 15000;
  const DICTATION_IDLE_TIMEOUT_MS = 15000;
  const SHELL_RELOAD_GUARD_KEY = "mbx-web-reloaded-for";
  const REOPEN_SESSION_KEY = "mbx-web-reopen-session";
  const JUST_FINISHED_STORAGE_KEY = "mbx-web-just-finished";
  const COLLAPSED_GROUPS_KEY = "mbx-web-collapsed-groups";
  const STATUS_FILTER_KEY = "mbx-web-status-filter";
  const PREFS_STORAGE_KEY = "mbx-web-prefs";
  const VOICE_LANG_KEY = "mbx-web-voice-lang";
  const DRAFTS_STORAGE_KEY = "mbx-web-drafts";
  const MAX_STORED_DRAFTS = 40;
  const VALID_VOICE_LANGS = new Set(["", "en-US", "nl-NL"]);
  const VALID_STATUS_FILTERS = new Set(["all", "active", "done", "archived"]);
  const MESSAGE_PAGE_SIZE = 40;

  const DEFAULT_PREFS = Object.freeze({
    groupActivity: true,
    pinActive: true,
    showStatusFilter: true,
    showStepTimes: true,
  });

  function loadPrefs() {
    try {
      const raw = localStorage.getItem(PREFS_STORAGE_KEY);
      if (!raw) return { ...DEFAULT_PREFS };
      const parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== "object") return { ...DEFAULT_PREFS };
      return {
        groupActivity: typeof parsed.groupActivity === "boolean" ? parsed.groupActivity : DEFAULT_PREFS.groupActivity,
        pinActive: typeof parsed.pinActive === "boolean" ? parsed.pinActive : DEFAULT_PREFS.pinActive,
        showStatusFilter: typeof parsed.showStatusFilter === "boolean" ? parsed.showStatusFilter : DEFAULT_PREFS.showStatusFilter,
        showStepTimes: typeof parsed.showStepTimes === "boolean" ? parsed.showStepTimes : DEFAULT_PREFS.showStepTimes,
      };
    } catch {
      return { ...DEFAULT_PREFS };
    }
  }

  function savePrefs(prefs) {
    try {
      localStorage.setItem(PREFS_STORAGE_KEY, JSON.stringify(prefs));
    } catch {
      // ignore storage errors
    }
  }

  function loadStatusFilter() {
    try {
      const v = localStorage.getItem(STATUS_FILTER_KEY);
      return v && VALID_STATUS_FILTERS.has(v) ? v : "all";
    } catch {
      return "all";
    }
  }

  function saveStatusFilter(v) {
    try {
      localStorage.setItem(STATUS_FILTER_KEY, VALID_STATUS_FILTERS.has(v) ? v : "all");
    } catch {
      // ignore storage errors
    }
  }

  const NEW_DRAFT_KEY = "__new__";

  function sanitizeDraftImages(list) {
    if (!Array.isArray(list)) return [];
    const out = [];
    for (const img of list) {
      if (!img || typeof img !== "object") continue;
      const id = typeof img.id === "string" ? img.id.trim() : "";
      const url = typeof img.url === "string" ? img.url.trim() : "";
      if (!id || !url || !url.startsWith("/")) continue;
      out.push({
        id,
        url,
        name: typeof img.name === "string" ? img.name : "",
        mime: typeof img.mime === "string" ? img.mime : "",
      });
    }
    return out;
  }

  function serializeDraftValue(draft) {
    const text = draft && typeof draft.text === "string" ? draft.text : "";
    const images = sanitizeDraftImages(draft && draft.images);
    if (!images.length) return text;
    return { text, images };
  }

  function draftsEqual(a, b) {
    const at = a && typeof a.text === "string" ? a.text : "";
    const bt = b && typeof b.text === "string" ? b.text : "";
    if (at !== bt) return false;
    const ai = sanitizeDraftImages(a && a.images);
    const bi = sanitizeDraftImages(b && b.images);
    if (ai.length !== bi.length) return false;
    for (let i = 0; i < ai.length; i++) {
      if (ai[i].id !== bi[i].id || ai[i].url !== bi[i].url) return false;
    }
    return true;
  }

  function loadStoredDrafts() {
    const map = new Map();
    try {
      const raw = localStorage.getItem(DRAFTS_STORAGE_KEY);
      if (!raw) return map;
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        for (const [k, v] of Object.entries(parsed)) {
          if (typeof k !== "string" || !k) continue;
          if (typeof v === "string" && v !== "") {
            map.set(k, { text: v, images: [] });
          } else if (v && typeof v === "object" && !Array.isArray(v)) {
            const text = typeof v.text === "string" ? v.text : "";
            const images = sanitizeDraftImages(v.images);
            if (text !== "" || images.length > 0) {
              map.set(k, { text, images });
            }
          }
        }
      }
    } catch {
      // ignore storage errors
    }
    return map;
  }

  // Keep the last local snapshot separate from the shared browser storage.
  // A stale tab must never flush another tab's drafts on hide or reload.
  let savedDrafts = loadStoredDrafts();
  let draftPersistTimer = null;

  function persistStoredDraftsNow(draftsMap) {
    if (draftPersistTimer) {
      clearTimeout(draftPersistTimer);
      draftPersistTimer = null;
    }
    try {
      const changed = new Set([...savedDrafts.keys(), ...draftsMap.keys()]);
      for (const id of changed) {
        if (draftsEqual(savedDrafts.get(id), draftsMap.get(id))) changed.delete(id);
      }
      if (!changed.size) return;
      const merged = loadStoredDrafts();
      for (const id of changed) {
        const draft = draftsMap.get(id);
        merged.delete(id);
        const text = draft && typeof draft.text === "string" ? draft.text : "";
        const images = sanitizeDraftImages(draft && draft.images);
        if (id && (text || images.length)) merged.set(id, { text, images });
      }
      const entries = [...merged].slice(-MAX_STORED_DRAFTS).map(([id, draft]) => [id, serializeDraftValue(draft)]);
      if (entries.length === 0) {
        localStorage.removeItem(DRAFTS_STORAGE_KEY);
      } else {
        localStorage.setItem(DRAFTS_STORAGE_KEY, JSON.stringify(Object.fromEntries(entries)));
      }
      savedDrafts = new Map(draftsMap);
    } catch {
      // ignore storage errors
    }
  }

  function persistStoredDrafts(draftsMap, immediate = false) {
    if (immediate) {
      persistStoredDraftsNow(draftsMap);
      return;
    }
    if (draftPersistTimer) clearTimeout(draftPersistTimer);
    draftPersistTimer = setTimeout(() => {
      draftPersistTimer = null;
      persistStoredDraftsNow(draftsMap);
    }, 250);
  }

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
    authInfo: { host: "", authenticated: false, oidc: false, oidc_auto: false, oidc_start: "/auth/oidc/start" },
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
    loadingSession: false,
    streaming: false,
    streamAbort: null,
    streamStart: null,
    turnId: "",
    stops: new Map(),
    streamSessionId: null,
    detachActiveStream: null,
    lastStreamActivityAt: 0,
    lastResumeAt: 0,
    viewToken: 0,
    selectAbort: null,
    sessionsLoadSeq: 0,
    lastRenderedKey: "",
    lastRenderedSubagentsKey: "",
    lastRenderedSessionsKey: "",
    liveRun: null, // { startedAtMs, phase, currentTool, reconnecting }
    liveTimer: null,
    contextTimer: null,
    statusErrorUntil: 0,
    drainingQueue: false,
    pendingImages: [], // {id, url, name, mime}
    pendingUploads: new Map(), // Map<draftKey, number>
    selectRetryCount: 0,
    selectRetryTimer: null,
    selectLoadFailed: false,
    lightboxReturnFocus: null,
    drafts: new Map(savedDrafts), // Map<sessionId, { text, images }>
    pendingSubmissions: new Map(), // Map<sessionId, { text, images, draftRef }>
    openDisclosures: new Set(),
    subagents: [],
    subagentsExpanded: false,
    subagentsDoneExpanded: false,
    subagentSwitcherDoneExpanded: false,
    subagentsUserToggled: false,
    subagentsUserOpened: false,
    subagentsDismissed: false,
    subagentsSawRunningInView: false,
    subagentTimer: null,
    viewingSubagentId: null,
    subagentViewSeq: 0,
    subagentViewAbort: null,
    subagentViewPollTimer: null,
    subagentViewInfo: null,
    subagentViewMessages: [],
    subagentViewTotal: 0,
    subagentViewHasMore: false,
    subagentViewNextBefore: 0,
    subagentViewLoading: false,
    subagentViewError: "",
    subagentViewLastKey: "",
    motherScrollSnapshot: null,
    queuedMessages: [],
    editingQueueId: null,
    editingQueueDraft: "",
    savingQueueId: null,
    removingQueueIds: new Set(),
    lastRenderedQueueKey: "",
    followBottom: true,
    pollTimer: null,
    recovering: false,
    recoveryCancel: null,
    recoveryTriggerNow: null,
    dismissedTerminalNotices: new Set(),
    dismissedContextNotices: new Map(),
    lastTurnModel: "",
    lastTurnEffort: "",
    modelSwitchHintDismissed: false,
    selectedHarness: "agy",
    selectedEffort: "",
    newModelEdited: false,
    filter: "",
    statusFilter: loadStatusFilter(),
    prefs: loadPrefs(),
    sessionsRefreshTimer: null,
    sessionsController: null,
    scrollPositions: new Map(), // Map<sessionId, { atBottom: boolean, scrollTop: number }>
    collapsedGroups: loadCollapsedGroups(),
    openedOlderGroups: new Set(),
    folderLimits: new Map(),
    justFinished: loadJustFinishedState(),
    sessionViewCache: new Map(), // LRU Map<sessionId, responseData> for instant chat switches
    inFlightSends: new Map(), // Map<sessionId, Promise<string|null>> while POST /send awaits headers
    selectedCwd: "",
    cwdFilter: "",
    cwdActiveIdx: -1,
    cwdVisibleItems: [],
    newWorktreeEdited: false,
  };

  const voice = {
    lang: loadVoiceLang(),
    dictating: false,
    dictationRec: null,
    dictationPrefix: "",
    dictationTimer: null,
    dictationOwnsStatus: false,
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
    folderError: document.getElementById("folder-error"),
    sessionSort: document.getElementById("session-sort"),
    sessionAgent: document.getElementById("session-agent"),
    sessionSearch: document.getElementById("session-search"),
    sessionStatusFilter: document.getElementById("session-status-filter"),
    statusActiveCount: document.getElementById("status-active-count"),
    menuActiveBadge: document.getElementById("menu-active-badge"),
    btnSettings: document.getElementById("btn-settings"),
    settingsDialog: document.getElementById("settings-dialog"),
    btnCloseSettings: document.getElementById("btn-close-settings"),
    btnDoneSettings: document.getElementById("btn-done-settings"),
    btnUsage: document.getElementById("btn-usage"),
    usageDialog: document.getElementById("usage-dialog"),
    usageBody: document.getElementById("usage-body"),
    usageUpdated: document.getElementById("usage-updated"),
    btnRefreshUsage: document.getElementById("btn-refresh-usage"),
    btnCloseUsage: document.getElementById("btn-close-usage"),
    btnDoneUsage: document.getElementById("btn-done-usage"),
    commandsDialog: document.getElementById("commands-dialog"),
    commandsTabs: document.getElementById("commands-tabs"),
    commandsSearch: document.getElementById("commands-search"),
    commandsHint: document.getElementById("commands-hint"),
    commandsList: document.getElementById("commands-list"),
    btnCloseCommands: document.getElementById("btn-close-commands"),
    composerPalette: document.getElementById("composer-palette"),
    composerPaletteTitle: document.getElementById("composer-palette-title"),
    composerPaletteHint: document.getElementById("composer-palette-hint"),
    composerPaletteList: document.getElementById("composer-palette-list"),
    btnReloadApp: document.getElementById("btn-reload-app"),
    settingsShellVersion: document.getElementById("settings-shell-version"),
    appVersionTag: document.getElementById("app-version-tag"),
    btnUpdateApp: document.getElementById("btn-update-app"),
    prefGroupActivity: document.getElementById("pref-group-activity"),
    prefPinActive: document.getElementById("pref-pin-active"),
    prefShowStatusFilter: document.getElementById("pref-show-status-filter"),
    prefShowStepTimes: document.getElementById("pref-show-step-times"),
    sidebarHostBadge: document.getElementById("sidebar-host-badge"),
    sidebarDeviceBar: document.getElementById("sidebar-device-bar"),
    sidebarDeviceSelect: document.getElementById("sidebar-device-select"),
    headerHostBadge: document.getElementById("header-host-badge"),
    headerDeviceSelect: document.getElementById("header-device-select"),
    chatTitle: document.getElementById("chat-title"),
    chatSubtitleRow: document.getElementById("chat-subtitle-row"),
    chatSubtitle: document.getElementById("chat-subtitle"),
    btnSubtitleSubagents: document.getElementById("btn-subtitle-subagents"),
    chatTerminalBadge: document.getElementById("chat-terminal-badge"),
    chatWorktreeBadge: document.getElementById("chat-worktree-badge"),
    chatBadge: document.getElementById("chat-badge"),
    chatModelSelect: document.getElementById("chat-model-select"),
    chatModelLabel: document.getElementById("chat-model-label"),
    btnCall: document.getElementById("btn-call"),
    btnArchiveSession: document.getElementById("btn-archive-session"),
    btnDeleteSession: document.getElementById("btn-delete-session"),
    subagentSwitcher: document.getElementById("subagent-switcher"),
    messagesWrap: document.getElementById("messages-wrap"),
    messages: document.getElementById("messages"),
    btnLatest: document.getElementById("btn-latest"),
    subagentsPanel: document.getElementById("subagents-panel"),
    btnSubagentsToggle: document.getElementById("btn-subagents-toggle"),
    btnSubagentsDismiss: document.getElementById("btn-subagents-dismiss"),
    subagentsDot: document.getElementById("subagents-dot"),
    subagentsSummary: document.getElementById("subagents-summary"),
    subagentsChevron: document.getElementById("subagents-chevron"),
    subagentsList: document.getElementById("subagents-list"),
    queueStrip: document.getElementById("queue-strip"),
    callBar: document.getElementById("call-bar"),
    callStatusText: document.getElementById("call-status-text"),
    callLangGroup: document.getElementById("call-lang-group"),
    callTranscript: document.getElementById("call-transcript"),
    btnCallAction: document.getElementById("btn-call-action"),
    btnCallEnd: document.getElementById("btn-call-end"),
    terminalNotice: document.getElementById("terminal-notice"),
    btnNewSameFolder: document.getElementById("btn-new-same-folder"),
    btnDismissTerminalNotice: document.getElementById("btn-dismiss-terminal-notice"),
    contextNotice: document.getElementById("context-notice"),
    contextNoticeText: document.getElementById("context-notice-text"),
    btnContextNew: document.getElementById("btn-context-new"),
    btnDismissContextNotice: document.getElementById("btn-dismiss-context-notice"),
    modelSwitchHint: document.getElementById("model-switch-hint"),
    modelSwitchHintText: document.getElementById("model-switch-hint-text"),
    btnDismissModelHint: document.getElementById("btn-dismiss-model-hint"),
    attachmentStrip: document.getElementById("attachment-strip"),
    codexControls: document.getElementById("codex-controls"),
    codexModelWarning: document.getElementById("codex-model-warning"),
    codexModelGroup: document.getElementById("codex-model-group"),
    codexEffortGroup: document.getElementById("codex-effort-group"),
    dropHint: document.getElementById("drop-hint"),
    fileInput: document.getElementById("file-input"),
    btnAttach: document.getElementById("btn-attach"),
    promptInput: document.getElementById("prompt-input"),
    composerRow: document.querySelector(".composer-row"),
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
    newTitle: document.getElementById("new-title"),
    newForm: document.getElementById("new-form"),
    harnessOptions: document.getElementById("harness-options"),
    newCwdField: document.getElementById("new-cwd-field"),
    newCwdInput: document.getElementById("new-cwd-input"),
    newCwdSearch: document.getElementById("new-cwd-search"),
    newCwdSelected: document.getElementById("new-cwd-selected"),
    newCwdSelectedName: document.getElementById("new-cwd-selected-name"),
    newCwdSelectedPath: document.getElementById("new-cwd-selected-path"),
    newCwdList: document.getElementById("new-cwd-list"),
    newWorktreeField: document.getElementById("new-worktree-field"),
    newWorktreeRow: document.getElementById("new-worktree-row"),
    newWorktreeToggle: document.getElementById("new-worktree-toggle"),
    newWorktreeDesc: document.getElementById("new-worktree-desc"),
    newWorktreeBranchWrap: document.getElementById("new-worktree-branch-wrap"),
    newWorktreeBranch: document.getElementById("new-worktree-branch"),
    newModelWarning: document.getElementById("new-model-warning"),
    newModelSelect: document.getElementById("new-model-select"),
    newOptionsSummary: document.querySelector("#new-options > summary"),
    newEffortField: document.getElementById("new-effort-field"),
    effortOptions: document.getElementById("effort-options"),
    newTitleInput: document.getElementById("new-title-input"),
    newError: document.getElementById("new-error"),
    lightbox: document.getElementById("lightbox"),
    lightboxClose: document.getElementById("lightbox-close"),
    lightboxImg: document.getElementById("lightbox-img"),
    lightboxCaption: document.getElementById("lightbox-caption"),
    lightboxCounter: document.getElementById("lightbox-counter"),
    lightboxFolder: document.getElementById("lightbox-folder"),
    lightboxDownload: document.getElementById("lightbox-download"),
    lightboxPrev: document.getElementById("lightbox-prev"),
    lightboxNext: document.getElementById("lightbox-next"),
    lightboxError: document.getElementById("lightbox-error"),
    fileViewer: document.getElementById("file-viewer"),
    fileViewerBack: document.getElementById("file-viewer-back"),
    fileViewerForward: document.getElementById("file-viewer-forward"),
    fileViewerTitle: document.getElementById("file-viewer-title"),
    fileViewerMeta: document.getElementById("file-viewer-meta"),
    fileViewerFolder: document.getElementById("file-viewer-folder"),
    fileViewerCopy: document.getElementById("file-viewer-copy"),
    fileViewerOpen: document.getElementById("file-viewer-open"),
    fileViewerDownload: document.getElementById("file-viewer-download"),
    fileViewerClose: document.getElementById("file-viewer-close"),
    fileViewerBody: document.getElementById("file-viewer-body"),
    fileViewerNav: document.getElementById("file-viewer-nav"),
    fileViewerFrameBack: document.getElementById("file-viewer-frame-back"),
    fileViewerFrameForward: document.getElementById("file-viewer-frame-forward"),
    fileViewerFrameHome: document.getElementById("file-viewer-frame-home"),
    fileViewerFrameOpen: document.getElementById("file-viewer-frame-open"),
  };

  let pendingShellReload = false;
  let pendingShellTarget = "";
  let shellReloading = false;
  let shellReloadChecking = false;

  function renderUpdatePill() {
    if (!el.btnUpdateApp) return;
    el.btnUpdateApp.hidden = !pendingShellReload;
  }

  function hasAnyDraftImages() {
    if (Array.isArray(state.pendingImages) && state.pendingImages.length > 0) return true;
    for (const draft of state.drafts.values()) {
      if (draft && Array.isArray(draft.images) && draft.images.length > 0) return true;
    }
    return false;
  }

  function hasLocalDraft(sessionId) {
    if (!sessionId) return false;
    if (state.activeId === sessionId) {
      if ((el.promptInput && el.promptInput.value.trim() !== "") || state.pendingImages.length > 0) {
        return true;
      }
    }
    const draft = state.drafts.get(sessionId);
    return Boolean(draft && ((draft.text && draft.text.trim() !== "") || (Array.isArray(draft.images) && draft.images.length > 0)));
  }

  function canAutoReloadNow() {
    if (shellReloading) return false;
    if (state.stops.size || state.streaming || state.recovering || voice.callActive || voice.dictating || state.editingQueueId) return false;
    if (state.pendingUploads && state.pendingUploads.size > 0) return false;
    if (state.activeId && !state.followBottom) return false;
    if (el.promptInput && el.promptInput.value.trim() !== "") return false;
    if (hasAnyDraftImages()) return false;
    if (el.newDialog && el.newDialog.open) return false;
    if (el.settingsDialog && el.settingsDialog.open) return false;
    if (el.authDialog && el.authDialog.open) return false;
    return true;
  }

  function performShellReload(target, recordGuard) {
    if (shellReloading) return;
    if (recordGuard) {
      try {
        sessionStorage.setItem(SHELL_RELOAD_GUARD_KEY, JSON.stringify({ v: target, at: Date.now() }));
      } catch {
        // ignore storage errors
      }
    }
    shellReloading = true;
    saveCurrentDraft();
    persistStoredDraftsNow(state.drafts);
    if (state.activeId) {
      try {
        sessionStorage.setItem(REOPEN_SESSION_KEY, state.activeId);
      } catch {
        // ignore storage errors
      }
    }
    window.location.reload();
  }

  async function verifyServerReachableForReload(timeoutMs = 4000) {
    const ac = new AbortController();
    const timer = setTimeout(() => ac.abort(), timeoutMs);
    try {
      const res = await fetch("/api/health", {
        cache: "no-store",
        credentials: "same-origin",
        signal: ac.signal,
      });
      return res.ok;
    } catch {
      return false;
    } finally {
      clearTimeout(timer);
    }
  }

  function reloadIntoUpdatedShell(force = false) {
    if (shellReloading) return;
    const target = pendingShellTarget || "shell-update";
    if (force) {
      if (hasAnyDraftImages() || (state.pendingUploads && state.pendingUploads.size > 0)) {
        if (!window.confirm("Some drafts contain attached images or active uploads. Reload anyway?")) {
          return;
        }
      }
      performShellReload(target, false);
      return;
    }
    if (shellReloadChecking || !canAutoReloadNow()) return;
    try {
      const prev = JSON.parse(sessionStorage.getItem(SHELL_RELOAD_GUARD_KEY) || "null");
      if (prev && prev.v === target && Date.now() - Number(prev.at || 0) < 15000) {
        pendingShellReload = false;
        renderUpdatePill();
        return;
      }
    } catch {
      // ignore storage errors
    }
    shellReloadChecking = true;
    verifyServerReachableForReload()
      .then((reachable) => {
        if (!reachable || shellReloading || document.visibilityState !== "visible" || !canAutoReloadNow()) {
          return;
        }
        performShellReload(target, true);
      })
      .finally(() => {
        shellReloadChecking = false;
      });
  }

  function maybeApplyPendingReload() {
    renderUpdatePill();
    if (!pendingShellReload) return;
    reloadIntoUpdatedShell(false);
  }

  function noteServerShell(ver) {
    const v = String(ver || "").trim();
    if (!v || v === CLIENT_SHELL_VERSION) return;
    pendingShellReload = true;
    pendingShellTarget = v;
    renderUpdatePill();
    maybeApplyPendingReload();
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

  // Retire any legacy /sw.js registration and shell caches so iOS standalone PWAs
  // rely on native immutable HTTP caching instead of SW fetch interception.
  function cleanupLegacySW() {
    if ("serviceWorker" in navigator && typeof navigator.serviceWorker.getRegistrations === "function") {
      navigator.serviceWorker.getRegistrations()
        .then((regs) => Promise.allSettled(regs.filter(isOwnSWRegistration).map((r) => r.unregister())))
        .catch(() => {});
    }
    if ("caches" in window && typeof window.caches.keys === "function") {
      window.caches.keys()
        .then((keys) => Promise.allSettled(
          keys.filter((k) => k.startsWith("mbx-web-shell-")).map((k) => window.caches.delete(k))
        ))
        .catch(() => {});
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
          for (const k of ["Path", "path", "file_path", "target_file", "TargetFile", "target_directory", "relative_workspace_path", "DirectoryPath", "SearchPath"]) {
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

  function formatActivity(activity, compact = false) {
    if (!activity) return "";
    const r = activity.resources;
    const lines = [];
    if (!compact) {
      const phase = activity.phase === "tool" ? activity.current_tool || "Running tool"
        : activity.phase === "thinking" ? "Thinking"
        : activity.phase === "streaming" ? "Writing reply" : "Starting";
      const count = activity.tool_count;
      const steps = count ? ` · ${count} tool ${count === 1 ? "step" : "steps"}` : "";
      lines.push(`${phase}${steps} · ${formatElapsed(activity.elapsed_sec)}`);
    }
    if (r) {
      const stats = [];
      if (Number.isFinite(r.cpu_percent)) stats.push(`CPU ${Math.round(r.cpu_percent)}%`);
      if (Number.isFinite(r.memory_bytes)) {
        const mib = r.memory_bytes / 1048576;
        stats.push(mib >= 1024 ? `${(mib / 1024).toFixed(1)} GiB` : `${Math.ceil(mib)} MiB`);
      }
      if (!compact && r.processes > 0) stats.push(`${r.processes} ${r.processes === 1 ? "process" : "processes"}`);
      if (stats.length) lines.push(stats.join(" · "));
    }
    if (r?.input_wait) lines.push("May need terminal input");
    else if (!compact && activity.quiet_sec >= 60) lines.push(`No new events for ${formatElapsed(activity.quiet_sec)}`);
    return lines.join("\n");
  }

  function showActivity(node, activity, compact = false) {
    const text = formatActivity(activity, compact);
    if (node.textContent !== text) node.textContent = text;
    node.hidden = !text;
    node.classList.toggle("input-wait", Boolean(activity?.resources?.input_wait));
    node.title = activity?.resources
      ? `100% CPU = one core · ${activity.resources.isolated ? "Isolated scope" : "Process tree estimate"}`
      : "";
  }

  function refreshSelectedActivity(allowSync = false) {
    const selected = state.sessions.find(s => s.id === state.activeId && s.active);
    if (selected && selected.activity && state.liveRun && !state.streamAbort) {
      const act = selected.activity;
      const actStart = act.started_at ? Date.parse(act.started_at) : 0;
      if (Number.isFinite(actStart) && actStart > 0 && actStart < state.liveRun.startedAtMs - 1500) {
        state.liveRun.startedAtMs = actStart;
      }
      if (act.phase && (state.liveRun.phase === "starting" || act.phase !== "starting")) {
        state.liveRun.phase = act.phase;
        if (act.phase === "tool") {
          if (act.current_tool && (!state.liveRun.currentTool || !state.liveRun.currentTool.startsWith(act.current_tool))) {
            state.liveRun.currentTool = act.current_tool;
          }
        } else {
          state.liveRun.currentTool = "";
        }
      }
    }
    if (allowSync && !state.streamAbort && !state.stops.has(state.activeId) && !state.loadingSession && !document.hidden) {
      const pollIdle = !state.pollTimer && !state.selectAbort && !state.selectRetryTimer;
      const needsActiveSync = Boolean(selected && (!state.streaming || state.selectLoadFailed || pollIdle));
      const needsFinishedSync = Boolean(!selected && state.activeId && (state.selectLoadFailed || (state.streaming && pollIdle)));
      if (needsActiveSync || needsFinishedSync) {
        selectSession(state.activeId, true);
      }
    }
    const node = el.statusLine.querySelector(".status-activity");
    if (!node) return;
    showActivity(node, selected?.activity, true);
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
    voice.dictationOwnsStatus = false;
    el.statusLine.classList.remove("dictating");
    if (!text) {
      el.statusLine.hidden = true;
      el.statusLine.textContent = "";
      el.statusLine.classList.remove("error", "running");
      delete el.statusLine.dataset.phase;
      return;
    }
    el.statusLine.classList.toggle("error", Boolean(isError));
    if (isError) {
      state.statusErrorUntil = Date.now() + 4500;
    } else if (!livePhase) {
      state.statusErrorUntil = 0;
    }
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
        const metrics = document.createElement("span");
        metrics.className = "status-activity";
        el.statusLine.append(dot, txt, metrics);
        refreshSelectedActivity();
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
    if (document.hidden || state.stops.has(state.activeId) || voice.dictating) return;
    const lr = state.liveRun;
    if (!lr) return;
    const effective = (state.selectLoadFailed || state.selectRetryTimer) && !lr.reconnecting
      ? { ...lr, reconnecting: true }
      : lr;
    const label = formatLiveRunLabel(effective);
    const phase = effective.phase || "starting";
    if (Date.now() >= state.statusErrorUntil) {
      setStatus(label, false, phase);
    }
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
    if (!state.liveTimer && !document.hidden) {
      state.liveTimer = setInterval(renderLiveTick, 1000);
    }
    renderLiveTick();
    renderContextNotice();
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
    renderContextNotice();
  }

  const MOBILE_DRAWER_MAX_W = 820;
  const mobileDrawerMedia = window.matchMedia
    ? window.matchMedia(`(max-width: ${MOBILE_DRAWER_MAX_W}px)`)
    : null;

  function isMobileDrawerLayout() {
    if (mobileDrawerMedia) return mobileDrawerMedia.matches;
    return window.innerWidth <= MOBILE_DRAWER_MAX_W;
  }

  let lastMobileDrawerLayout = isMobileDrawerLayout();

  function isSidebarOpen() {
    if (isMobileDrawerLayout()) return el.sidebar.classList.contains("open");
    return !el.app.classList.contains("sidebar-collapsed");
  }

  function syncSidebarLayout() {
    if (!el.app || !el.sidebar || !el.drawerScrim) return;
    const mobile = isMobileDrawerLayout();
    const crossedBreakpoint = mobile !== lastMobileDrawerLayout;
    const menuBtn = document.getElementById("btn-menu");

    if (!mobile) {
      const wasDrawerOpen = el.sidebar.classList.contains("open");
      el.sidebar.classList.remove("open", "dragging");
      el.drawerScrim.classList.remove("dragging");
      el.sidebar.style.transform = "";
      el.drawerScrim.style.opacity = "";
      el.drawerScrim.hidden = true;
      if (crossedBreakpoint && wasDrawerOpen) {
        el.app.classList.remove("sidebar-collapsed");
      }
      const collapsed = el.app.classList.contains("sidebar-collapsed");
      el.sidebar.inert = collapsed;
      if (menuBtn) {
        menuBtn.setAttribute("aria-expanded", collapsed ? "false" : "true");
      }
    } else {
      if (crossedBreakpoint) {
        el.sidebar.classList.remove("open", "dragging");
        el.drawerScrim.classList.remove("dragging");
        el.sidebar.style.transform = "";
        el.drawerScrim.style.opacity = "";
        el.drawerScrim.hidden = true;
      }
      const open = el.sidebar.classList.contains("open");
      const dragging = el.sidebar.classList.contains("dragging");
      el.sidebar.inert = !open && !dragging;
      if (!dragging) {
        el.drawerScrim.hidden = !open;
      }
      if (menuBtn) {
        menuBtn.setAttribute("aria-expanded", open ? "true" : "false");
      }
    }
    lastMobileDrawerLayout = mobile;
  }

  function openDrawer(open) {
    if (!isMobileDrawerLayout()) {
      if (open) {
        setSidebarOpen(true);
      } else {
        el.sidebar.classList.remove("open", "dragging");
        el.drawerScrim.classList.remove("dragging");
        el.sidebar.style.transform = "";
        el.drawerScrim.style.opacity = "";
        el.drawerScrim.hidden = true;
        el.folderError.hidden = true;
        syncSidebarLayout();
      }
      return;
    }
    if (open && voice.dictating) stopDictation();
    const menuBtn = document.getElementById("btn-menu");
    el.sidebar.classList.remove("dragging");
    el.drawerScrim.classList.remove("dragging");
    el.sidebar.style.transform = "";
    el.drawerScrim.style.opacity = "";
    el.sidebar.classList.toggle("open", open);
    el.sidebar.inert = !open;
    if (menuBtn) {
      menuBtn.setAttribute("aria-expanded", open ? "true" : "false");
    }
    if (!open) {
      el.folderError.hidden = true;
      if (menuBtn && el.sidebar.contains(document.activeElement)) {
        menuBtn.focus();
      }
    } else {
      const firstFocusable = el.sidebar.querySelector("button:not([disabled]), input:not([disabled]), select:not([disabled]), a[href]");
      if (firstFocusable) firstFocusable.focus();
    }
    el.drawerScrim.hidden = !open;
    lastMobileDrawerLayout = true;
  }

  function setSidebarOpen(open) {
    if (isMobileDrawerLayout()) {
      openDrawer(open);
      return;
    }
    if (open && voice.dictating) stopDictation();
    const menuBtn = document.getElementById("btn-menu");
    el.app.classList.toggle("sidebar-collapsed", !open);
    el.sidebar.inert = !open;
    el.sidebar.classList.remove("open", "dragging");
    el.drawerScrim.classList.remove("dragging");
    el.sidebar.style.transform = "";
    el.drawerScrim.style.opacity = "";
    el.drawerScrim.hidden = true;
    if (menuBtn) {
      menuBtn.setAttribute("aria-expanded", open ? "true" : "false");
    }
    if (!open) el.folderError.hidden = true;
    lastMobileDrawerLayout = false;
  }

  function decideDrawerSwipe({ wasOpen, dx, elapsedMs, drawerWidth }) {
    const width = Math.max(200, Number(drawerWidth) || 300);
    const dt = Math.max(1, Number(elapsedMs) || 1);
    const vx = dx / dt; // px/ms
    if (!wasOpen) {
      return dx >= Math.min(72, width * 0.28) || (dx >= 32 && vx >= 0.35);
    }
    return !(dx <= -Math.min(64, width * 0.24) || (dx <= -28 && vx <= -0.35));
  }

  function setupDrawerSwipeGestures() {
    if (!el.app || !el.sidebar || !el.drawerScrim) return;
    const LOCK_DIST = 12;
    const SLOPE_RATIO = 0.75; // require clearly horizontal swipe (|dy| <= |dx| * 0.75)

    let tracking = false;
    let decided = false;
    let dragging = false;
    let wasOpen = false;
    let startX = 0;
    let startY = 0;
    let lastX = 0;
    let startAt = 0;
    let drawerWidth = 300;
    let startTarget = null;

    const isBlockingOverlayOpen = () =>
      Boolean(
        (el.authDialog && el.authDialog.open) ||
        (el.newDialog && el.newDialog.open) ||
        (el.settingsDialog && el.settingsDialog.open) ||
        (el.fileViewer && el.fileViewer.open) ||
        (el.lightbox && el.lightbox.open)
      );

    const hasHorizontalScrollRoom = (node, dx) => {
      let cur = node && node.nodeType === 1 ? node : node?.parentElement;
      while (cur && cur !== el.app && cur !== document.body) {
        if (cur.scrollWidth && cur.clientWidth && cur.scrollWidth > cur.clientWidth + 2) {
          const ox = window.getComputedStyle ? window.getComputedStyle(cur).overflowX : "auto";
          if (ox === "auto" || ox === "scroll" || ox === "overlay") {
            if (dx > 0 && cur.scrollLeft > 1) return true;
            if (dx < 0 && cur.scrollLeft < cur.scrollWidth - cur.clientWidth - 1) return true;
          }
        }
        cur = cur.parentElement;
      }
      return false;
    };

    const resetDragStyles = () => {
      el.sidebar.classList.remove("dragging");
      el.drawerScrim.classList.remove("dragging");
      el.sidebar.style.transform = "";
      el.drawerScrim.style.opacity = "";
    };

    const cancelGesture = () => {
      if (!tracking && !dragging) return;
      const shouldStayOpen = wasOpen;
      tracking = false;
      decided = false;
      if (dragging) {
        dragging = false;
        resetDragStyles();
        if (isMobileDrawerLayout()) openDrawer(shouldStayOpen);
        else syncSidebarLayout();
      }
      startTarget = null;
    };

    el.app.addEventListener("touchstart", (e) => {
      if (!isMobileDrawerLayout()) return;
      if (!e.touches || e.touches.length !== 1) {
        cancelGesture();
        return;
      }
      if (isBlockingOverlayOpen()) return;
      const target = e.target;
      if (target && target.closest && target.closest("input, textarea, select, [contenteditable='true']")) {
        return;
      }
      wasOpen = el.sidebar.classList.contains("open");
      if (!wasOpen && target && target.closest && target.closest(".composer-bar")) {
        return;
      }
      const touch = e.touches[0];
      tracking = true;
      decided = false;
      dragging = false;
      startX = touch.clientX;
      startY = touch.clientY;
      lastX = startX;
      startAt = Date.now();
      drawerWidth = Math.max(200, el.sidebar.offsetWidth || Math.min(300, Math.round(window.innerWidth * 0.84)));
      startTarget = target;
    }, { passive: true });

    el.app.addEventListener("touchmove", (e) => {
      if (!tracking) return;
      if (!e.touches || e.touches.length !== 1) {
        cancelGesture();
        return;
      }
      const touch = e.touches[0];
      const dx = touch.clientX - startX;
      const dy = touch.clientY - startY;
      lastX = touch.clientX;

      if (!decided) {
        if (Math.hypot(dx, dy) < LOCK_DIST) return;
        decided = true;
        // Abort if gesture is predominantly vertical or moving in the wrong direction.
        if (Math.abs(dy) > Math.abs(dx) * SLOPE_RATIO) {
          tracking = false;
          return;
        }
        if ((!wasOpen && dx <= 0) || (wasOpen && dx >= 0)) {
          tracking = false;
          return;
        }
        if (!wasOpen && hasHorizontalScrollRoom(startTarget, dx)) {
          tracking = false;
          return;
        }
        dragging = true;
        el.sidebar.classList.add("dragging");
        el.drawerScrim.classList.add("dragging");
        el.drawerScrim.hidden = false;
      }

      if (!dragging) return;
      if (e.cancelable) e.preventDefault();
      let offset;
      let progress;
      if (!wasOpen) {
        const clamped = Math.max(0, Math.min(drawerWidth, dx));
        offset = -drawerWidth + clamped;
        progress = clamped / drawerWidth;
      } else {
        const clamped = Math.min(0, Math.max(-drawerWidth, dx));
        offset = clamped;
        progress = 1 + clamped / drawerWidth;
      }
      el.sidebar.style.transform = `translateX(${Math.round(offset)}px)`;
      el.drawerScrim.style.opacity = String(Math.max(0, Math.min(1, progress)));
    }, { passive: false });

    el.app.addEventListener("touchend", () => {
      if (!tracking) return;
      const dx = lastX - startX;
      const elapsedMs = Date.now() - startAt;
      const wasDragging = dragging;
      tracking = false;
      decided = false;
      dragging = false;
      startTarget = null;
      if (!wasDragging) return;
      const nextOpen = decideDrawerSwipe({ wasOpen, dx, elapsedMs, drawerWidth });
      resetDragStyles();
      openDrawer(nextOpen);
      if (nextOpen && !wasOpen && el.promptInput && document.activeElement === el.promptInput) {
        el.promptInput.blur();
      }
    }, { passive: true });

    el.app.addEventListener("touchcancel", cancelGesture, { passive: true });
    window.addEventListener("blur", cancelGesture);
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "hidden") cancelGesture();
    });
    if (mobileDrawerMedia) {
      if (typeof mobileDrawerMedia.addEventListener === "function") {
        mobileDrawerMedia.addEventListener("change", () => {
          cancelGesture();
          syncSidebarLayout();
        });
      } else if (typeof mobileDrawerMedia.addListener === "function") {
        mobileDrawerMedia.addListener(() => {
          cancelGesture();
          syncSidebarLayout();
        });
      }
    }

    // Two-finger trackpad horizontal swipe (macOS / laptop touchpads):
    // Under natural scrolling, swiping left -> right produces deltaX < 0
    // (open left sidebar) and right -> left produces deltaX > 0 (close it).
    const WHEEL_TRIGGER_PX = 56;
    const WHEEL_SLOPE_RATIO = 1.45;
    const WHEEL_IDLE_RESET_MS = 160;
    const WHEEL_LOCK_MAX_MS = 700;
    let wheelSumX = 0;
    let wheelSumY = 0;
    let wheelResetTimer = 0;
    let wheelLockedDir = 0;
    let wheelLockUntil = 0;
    let wheelUnlockTimer = 0;

    const resetWheelGesture = () => {
      wheelSumX = 0;
      wheelSumY = 0;
      if (wheelResetTimer) {
        clearTimeout(wheelResetTimer);
        wheelResetTimer = 0;
      }
    };

    const unlockWheelCooldown = () => {
      wheelLockedDir = 0;
      wheelLockUntil = 0;
      if (wheelUnlockTimer) {
        clearTimeout(wheelUnlockTimer);
        wheelUnlockTimer = 0;
      }
    };

    el.app.addEventListener("wheel", (e) => {
      // Ignore pinch-to-zoom (ctrlKey) and non-pixel wheel steps.
      if (e.ctrlKey || e.deltaMode !== 0) return;
      if (isBlockingOverlayOpen()) {
        resetWheelGesture();
        return;
      }
      const dx = Number(e.deltaX) || 0;
      const dy = Number(e.deltaY) || 0;
      if (dx === 0 && dy === 0) return;

      const now = Date.now();
      const absX = Math.abs(dx);
      const absY = Math.abs(dy);

      // Absorb macOS momentum tail after a toggle so it neither double-triggers
      // nor leaks into browser Back/Forward swipe navigation.
      if (wheelLockedDir !== 0) {
        if (now < wheelLockUntil && Math.sign(dx) === wheelLockedDir && absX >= absY) {
          if (e.cancelable) e.preventDefault();
          if (wheelUnlockTimer) clearTimeout(wheelUnlockTimer);
          wheelUnlockTimer = setTimeout(unlockWheelCooldown, WHEEL_IDLE_RESET_MS);
          return;
        }
        if (absY > absX * 1.2 || now >= wheelLockUntil) {
          unlockWheelCooldown();
        } else if (Math.sign(dx) === -wheelLockedDir) {
          if (e.cancelable) e.preventDefault();
          return;
        }
      }

      // Vertical scrolling always wins and resets any horizontal accumulation.
      if (absY > absX * 0.85) {
        resetWheelGesture();
        return;
      }
      if (absX < 1) return;

      // Let horizontally scrollable code blocks, tables, and tab strips scroll first.
      if (hasHorizontalScrollRoom(e.target, -dx)) {
        resetWheelGesture();
        return;
      }

      const open = isSidebarOpen();
      const wantsOpen = dx < 0 && !open;
      const wantsClose = dx > 0 && open;
      if (!wantsOpen && !wantsClose) {
        if (dx < 0 && open && absX > absY * WHEEL_SLOPE_RATIO && e.cancelable) {
          e.preventDefault();
        }
        resetWheelGesture();
        return;
      }

      if (wheelSumX !== 0 && Math.sign(dx) !== Math.sign(wheelSumX)) {
        wheelSumX = 0;
        wheelSumY = 0;
      }

      wheelSumX += dx;
      wheelSumY += dy;
      if (wheelResetTimer) clearTimeout(wheelResetTimer);
      wheelResetTimer = setTimeout(resetWheelGesture, WHEEL_IDLE_RESET_MS);

      if (e.cancelable && Math.abs(wheelSumX) >= Math.abs(wheelSumY) * WHEEL_SLOPE_RATIO) {
        e.preventDefault();
      }

      if (Math.abs(wheelSumX) >= WHEEL_TRIGGER_PX && Math.abs(wheelSumX) >= Math.abs(wheelSumY) * WHEEL_SLOPE_RATIO) {
        const nextOpen = wheelSumX < 0;
        const dir = Math.sign(wheelSumX);
        resetWheelGesture();
        wheelLockedDir = dir;
        wheelLockUntil = now + WHEEL_LOCK_MAX_MS;
        if (wheelUnlockTimer) clearTimeout(wheelUnlockTimer);
        wheelUnlockTimer = setTimeout(unlockWheelCooldown, WHEEL_IDLE_RESET_MS);
        setSidebarOpen(nextOpen);
        if (nextOpen && el.promptInput && document.activeElement === el.promptInput) {
          el.promptInput.blur();
        }
      }
    }, { passive: false });
  }

  function formatFetchError(err, fallback) {
    if (err && err.name === "AbortError") {
      return fallback || "Request timed out — retrying…";
    }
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

  async function fetchAuthInfo(signal) {
    const controller = new AbortController();
    const onAbort = () => controller.abort();
    if (signal) {
      if (signal.aborted) {
        controller.abort();
      } else {
        signal.addEventListener("abort", onAbort, { once: true });
      }
    }
    let timedOut = false;
    const timer = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, 10000);
    try {
      const res = await fetch("/api/auth/info", {
        credentials: "same-origin",
        cache: "no-store",
        signal: controller.signal,
      });
      if (!res.ok) {
        return { ok: false, status: res.status, timedOut: false, info: state.authInfo };
      }
      const info = await res.json();
      state.authInfo = {
        host: String(info.host || ""),
        authenticated: Boolean(info.authenticated),
        oidc: Boolean(info.oidc),
        oidc_auto: Boolean(info.oidc_auto),
        oidc_start: String(info.oidc_start || "/auth/oidc/start"),
      };
      if (state.authInfo.host && !state.host) {
        state.host = state.authInfo.host;
        renderDeviceControls();
      }
      return { ok: true, status: res.status, timedOut: false, info: state.authInfo };
    } catch (err) {
      return { ok: false, status: 0, timedOut, error: err, info: state.authInfo };
    } finally {
      clearTimeout(timer);
      if (signal) signal.removeEventListener("abort", onAbort);
    }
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
      const isHeader = sel === el.headerDeviceSelect;
      sel.textContent = "";
      for (const opt of options) {
        const o = document.createElement("option");
        o.value = opt.current ? "" : opt.url;
        o.textContent = opt.current && !isHeader ? `${opt.name} (this device)` : opt.name;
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
    if (res.headers) {
      noteServerShell(res.headers.get("X-MBX-Shell"));
    }
    if (res.status === 401 && path !== "/api/auth/login") {
      await showAuth("", opts.signal);
      throw new Error("Authentication required");
    }
    return res;
  }

  async function showAuth(msg = "", signal) {
    await fetchAuthInfo(signal);
    if (signal?.aborted) throw new Error("Aborted");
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

  function sessionActiveTimestamp(s) {
    if (!s) return 0;
    const raw = s.active_at || (s.activity && s.activity.started_at) || s.updated_at || s.created_at;
    if (!raw) return 0;
    const t = new Date(raw).getTime();
    return Number.isFinite(t) ? t : 0;
  }

  function sessionRecency(s) {
    if (!s) return 0;
    if (isSessionRunning(s)) return sessionActiveTimestamp(s);
    return sessionTimestamp(s);
  }

  function compareSessions(a, b, order = "recent") {
    const idCmp = String((a && a.id) || "").localeCompare(String((b && b.id) || ""));
    if (order === "title") {
      return ((a && a.title) || "").localeCompare((b && b.title) || "") || idCmp;
    }
    if (order === "oldest") {
      return (sessionRecency(a) - sessionRecency(b)) || idCmp;
    }
    return (sessionRecency(b) - sessionRecency(a)) || idCmp;
  }

  function isRecentSession(s, nowMs = Date.now()) {
    if (!s) return false;
    if (isSessionRunning(s) || s.id === state.activeId) return true;
    const ts = sessionRecency(s);
    return ts > 0 && (nowMs - ts) <= RECENT_SESSION_WINDOW_MS;
  }

  function sessionProjectPath(s) {
    return (s && (s.repo_root || s.cwd)) || "";
  }

  function sessionGroupName(s) {
    const projectPath = sessionProjectPath(s);
    const base = projectPath ? basename(projectPath) : "";
    return base || "General";
  }

  function buildWorktreeIconSvg() {
    const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("viewBox", "0 0 16 16");
    svg.setAttribute("width", "11");
    svg.setAttribute("height", "11");
    svg.setAttribute("fill", "none");
    svg.setAttribute("stroke", "currentColor");
    svg.setAttribute("stroke-width", "1.6");
    svg.setAttribute("stroke-linecap", "round");
    svg.setAttribute("stroke-linejoin", "round");
    svg.setAttribute("aria-hidden", "true");
    const c1 = document.createElementNS("http://www.w3.org/2000/svg", "circle");
    c1.setAttribute("cx", "4.5");
    c1.setAttribute("cy", "3.5");
    c1.setAttribute("r", "1.8");
    const c2 = document.createElementNS("http://www.w3.org/2000/svg", "circle");
    c2.setAttribute("cx", "4.5");
    c2.setAttribute("cy", "12.5");
    c2.setAttribute("r", "1.8");
    const c3 = document.createElementNS("http://www.w3.org/2000/svg", "circle");
    c3.setAttribute("cx", "11.5");
    c3.setAttribute("cy", "5.5");
    c3.setAttribute("r", "1.8");
    const p1 = document.createElementNS("http://www.w3.org/2000/svg", "path");
    p1.setAttribute("d", "M4.5 5.3v5.4M11.5 7.3c0 2.6-2 3.2-7 3.2");
    svg.append(c1, c2, c3, p1);
    return svg;
  }

  function buildWorktreePill(branch, removed, wtPath) {
    const pill = document.createElement("span");
    pill.className = "worktree-pill" + (removed ? " is-removed" : "");
    pill.appendChild(buildWorktreeIconSvg());
    const text = document.createElement("span");
    text.className = "worktree-pill-text";
    text.textContent = branch;
    pill.appendChild(text);
    pill.title = removed
      ? `Worktree removed (${branch}): ${wtPath || ""}`.trim()
      : `Git worktree (${branch}): ${wtPath || ""}`.trim();
    return pill;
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

  function formatUsage(u, harness) {
    if (!u) return "";
    const parts = [];
    if (u.input_tokens) parts.push(`${u.input_tokens.toLocaleString()} in`);
    if (u.cache_read_tokens) parts.push(`${u.cache_read_tokens.toLocaleString()} cached`);
    if (u.output_tokens) parts.push(`${u.output_tokens.toLocaleString()} out`);
    const ctx = computeContextTokens(u, harness);
    const rawIn = Math.max(0, Number(u.input_tokens || 0)) + Math.max(0, Number(u.cache_read_tokens || u.cached_input_tokens || 0));
    const isCumulative = harness === "codex" || harness === "grok" ||
      (Number.isSafeInteger(u.context_tokens) && u.context_tokens > 0 && rawIn > u.context_tokens * 2);
    if (isCumulative && parts.length) {
      return (ctx ? ctx.toLocaleString() + " ctx · " : "") + "Cumulative " + parts.join(" / ");
    }
    return parts.join(" / ");
  }

  function computeContextTokens(u, harness) {
    if (!u || typeof u !== "object") return 0;
    // Codex and Grok aggregate multi-call input totals; only per-call context_tokens is accurate.
    if (harness === "codex" || harness === "grok") {
      return Number.isSafeInteger(u.context_tokens) && u.context_tokens > 0 ? u.context_tokens : 0;
    }
    if (Number.isSafeInteger(u.context_tokens) && u.context_tokens > 0) return u.context_tokens;
    const inp = Math.max(0, Number(u.input_tokens || 0));
    const cached = Math.max(0, Number(u.cache_read_tokens || u.cached_input_tokens || 0));
    const out = Math.max(0, Number(u.output_tokens || 0));
    const tot = Math.max(0, Number(u.total_tokens || 0));
    if (inp > 0 || cached > 0) {
      return inp + cached;
    }
    return Math.max(0, tot - out);
  }

  function formatCompactTokens(tokens) {
    const n = Math.max(0, Math.floor(Number(tokens || 0)));
    if (n < 1000) return String(n);
    return `${Math.floor(n / 1000)}k`;
  }

  function formatIdleDuration(ms) {
    const mins = Math.max(0, Math.floor(ms / 60000));
    if (mins < 60) return `${mins}m`;
    const hours = Math.floor(mins / 60);
    const rem = mins % 60;
    return rem > 0 ? `${hours}h ${rem}m` : `${hours}h`;
  }

  function buildContextNotice(messages, session, isStreaming, nowMs = Date.now()) {
    if (!session || !Array.isArray(messages) || messages.length === 0) return null;
    const harness = session.harness || "";
    let usageMsg = null;
    let tokens = 0;
    let latestAssistantTs = 0;
    for (let i = messages.length - 1; i >= 0; i--) {
      const m = messages[i];
      if (!m || m.role !== "assistant") continue;
      if (harness === "codex" && !m.usage) return null;
      if (!latestAssistantTs && m.created_at) {
        const ts = new Date(m.created_at).getTime();
        if (Number.isFinite(ts) && ts > 0) latestAssistantTs = ts;
      }
      if (!usageMsg && m.usage) {
        const t = computeContextTokens(m.usage, harness);
        if (!t && harness === "codex") return null;
        if (t > 0) {
          usageMsg = m;
          tokens = t;
        }
      }
      if (latestAssistantTs && usageMsg) break;
    }
    if (!usageMsg || tokens < 160000) return null;

    const tokLabel = formatCompactTokens(tokens);
    let tier = "info";
    let text = `${tokLabel} ctx`;
    let showNew = false;
    if (tokens >= 400000) {
      tier = "danger";
      text = `${tokLabel} ctx · nearing compaction`;
      showNew = true;
    } else if (tokens >= 180000) {
      tier = "warn";
      text = `${tokLabel} ctx · fresh chat advised`;
      showNew = true;
    }

    let cold = false;
    const active = Boolean(isStreaming || session.active);
    if (tokens >= 200000 && !active) {
      const refTs = latestAssistantTs || (usageMsg.created_at ? new Date(usageMsg.created_at).getTime() : 0);
      if (Number.isFinite(refTs) && refTs > 0) {
        const idleMs = nowMs - refTs;
        if (idleMs >= 15 * 60 * 1000) {
          cold = true;
          text += ` · idle ${formatIdleDuration(idleMs)} (cold prefill)`;
        }
      }
    }

    return {
      tier,
      text,
      showNew,
      cold,
      tokens,
      dismissKey: `${tier}${cold ? ":cold" : ""}`,
    };
  }

  let activeContextDismissKey = "";

  function renderContextNotice() {
    if (!el.contextNotice || !el.contextNoticeText) return;
    const s = state.activeSession;
    const info = buildContextNotice(state.messages, s, state.streaming);
    if (!info) {
      activeContextDismissKey = "";
      el.contextNotice.hidden = true;
      return;
    }
    activeContextDismissKey = info.dismissKey;
    if (s && state.dismissedContextNotices.get(s.id) === info.dismissKey) {
      el.contextNotice.hidden = true;
      return;
    }
    el.contextNotice.className = `context-notice tier-${info.tier}`;
    el.contextNoticeText.textContent = info.text;
    el.contextNoticeText.title = info.text;
    if (el.btnContextNew) el.btnContextNew.hidden = !info.showNew;
    el.contextNotice.hidden = false;
  }

  function startContextTimer() {
    if (state.contextTimer || document.hidden) return;
    state.contextTimer = setInterval(renderContextNotice, 60000);
  }

  function stopContextTimer() {
    if (state.contextTimer) {
      clearInterval(state.contextTimer);
      state.contextTimer = null;
    }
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

  function isTableSeparatorLine(line) {
    return /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/.test(line) && line.includes("-");
  }

  function isTableStart(lines, idx) {
    if (idx + 1 >= lines.length) return false;
    const head = lines[idx];
    const sep = lines[idx + 1];
    if (!head || !sep) return false;
    if (!head.includes("|")) return false;
    if (!sep.includes("|") && !head.trim().startsWith("|")) return false;
    return isTableSeparatorLine(sep);
  }

  function parseTableAlignments(sepLine) {
    return splitTableRow(sepLine).map((cell) => {
      const c = cell.trim();
      const left = c.startsWith(":");
      const right = c.endsWith(":");
      if (left && right) return "center";
      if (right) return "right";
      if (left) return "left";
      return "";
    });
  }

  async function copyPlainText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      return;
    }
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    document.execCommand("copy");
    ta.remove();
  }

  function appendListItemContent(li, rawText, ctx) {
    const task = rawText.match(/^\[([ xX])\]\s+(.*)$/);
    if (task) {
      li.classList.add("md-task-item");
      const box = document.createElement("span");
      const checked = task[1].toLowerCase() === "x";
      box.className = "md-task-box" + (checked ? " checked" : "");
      box.setAttribute("aria-hidden", "true");
      box.textContent = checked ? "✓" : "";
      li.appendChild(box);
      const span = document.createElement("span");
      span.className = "md-task-text";
      appendInline(span, task[2], 0, ctx);
      li.appendChild(span);
      return;
    }
    appendInline(li, rawText, 0, ctx);
  }

  function parseFenceOpen(line) {
    const m = line.match(/^([ \t]*)(`{3,}|~{3,})(.*)$/);
    if (!m) return null;
    const ch = m[2][0];
    const info = m[3];
    // CommonMark: backtick fence info strings cannot contain backticks.
    if (ch === "`" && info.includes("`")) return null;
    return {
      indentLen: m[1].length,
      ch,
      len: m[2].length,
      lang: info.trim(),
    };
  }

  function isFenceClose(line, ch, len) {
    const trimmed = line.trim();
    if (trimmed.length < len) return false;
    for (let k = 0; k < trimmed.length; k++) {
      if (trimmed[k] !== ch) return false;
    }
    return true;
  }

  function stripFenceIndent(line, indentLen) {
    if (indentLen <= 0 || !line) return line;
    let drop = 0;
    while (drop < indentLen && drop < line.length && (line[drop] === " " || line[drop] === "\t")) {
      drop++;
    }
    return drop > 0 ? line.slice(drop) : line;
  }

  // --- Local file/media link parsing and safe viewer helpers (backed by shared /aiview.js) ---
  const MEDIA_SHELF_INITIAL_LIMIT = 6;
  const aiView = () => globalThis.AIView || {};
  const fileBaseName = (p) => (aiView().fileBaseName ? aiView().fileBaseName(p) : String(p || "").split("/").pop() || "");
  const parseLocalFileTarget = (rawUrl, baseDir = "") => (aiView().parseLocalFileTarget ? aiView().parseLocalFileTarget(rawUrl, baseDir) : null);
  const formatByteSize = (bytes) => (aiView().formatByteSize ? aiView().formatByteSize(bytes) : `${Number(bytes) || 0} B`);
  const fileKindGlyph = (kind) => (aiView().fileKindGlyph ? aiView().fileKindGlyph(kind) : "FILE");

  function buildFileAPIURL(endpoint, target, extraParams = null) {
    const params = new URLSearchParams();
    params.set("path", target.path);
    if (target.base) params.set("base", target.base);
    if (extraParams) {
      for (const [k, v] of Object.entries(extraParams)) {
        params.set(k, String(v));
      }
    }
    return `/api/files/${endpoint}?${params.toString()}`;
  }

  function createMarkdownContext(opts = {}) {
    return {
      baseDir: opts.baseDir || "",
      inViewer: Boolean(opts.inViewer),
      mediaRefs: [],
      mediaSeen: new Set(),
      inlineSeen: new Set(),
      gallery: [],
      galleryIndexByKey: new Map(),
    };
  }

  function registerGalleryImage(ctx, target, label) {
    if (!ctx || !target || target.kind !== "image") return -1;
    if (ctx.galleryIndexByKey.has(target.key)) {
      return ctx.galleryIndexByKey.get(target.key);
    }
    const idx = ctx.gallery.length;
    ctx.gallery.push({
      url: buildFileAPIURL("raw", target),
      alt: label || target.name,
      path: target.path,
      base: target.base,
      dir: target.dir,
      downloadUrl: buildFileAPIURL("raw", target, { download: 1 }),
    });
    ctx.galleryIndexByKey.set(target.key, idx);
    return idx;
  }

  function registerMediaRef(ctx, target, label) {
    if (!ctx || !target) return;
    if (target.kind !== "image" && target.kind !== "video" && target.kind !== "html") return;
    if (ctx.mediaSeen.has(target.key)) return;
    ctx.mediaSeen.add(target.key);
    const galleryIndex = target.kind === "image" ? registerGalleryImage(ctx, target, label) : -1;
    ctx.mediaRefs.push({ target, label: label || target.name, galleryIndex });
  }

  // --- Safe DOM Markdown renderer (zero innerHTML with untrusted data) ---
  function renderMarkdown(text, opts = null) {
    const ctx = opts && opts.mediaRefs ? opts : createMarkdownContext(opts || {});
    const frag = document.createDocumentFragment();
    if (!text) return frag;

    const lines = text.replace(/\r\n/g, "\n").split("\n");
    let i = 0;

    while (i < lines.length) {
      const line = lines[i];

      // Fenced code block (supports optional leading indentation, 3+ backticks, or 3+ tildes)
      const fence = parseFenceOpen(line);
      if (fence) {
        const codeLines = [];
        i++;
        while (i < lines.length && !isFenceClose(lines[i], fence.ch, fence.len)) {
          codeLines.push(stripFenceIndent(lines[i], fence.indentLen));
          i++;
        }
        if (i < lines.length) i++;
        frag.appendChild(buildCodeBlock(codeLines.join("\n"), fence.lang));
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
        appendInline(h, heading[2], 0, ctx);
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
      if (isTableStart(lines, i)) {
        const headerCells = splitTableRow(lines[i]);
        const aligns = parseTableAlignments(lines[i + 1]);
        i += 2;
        const rows = [];
        while (i < lines.length && lines[i].includes("|") && lines[i].trim() !== "") {
          rows.push(splitTableRow(lines[i]));
          i++;
        }
        const colCount = Math.max(headerCells.length, ...rows.map((r) => r.length));
        const wrap = document.createElement("div");
        wrap.className = "md-table-wrap";
        wrap.setAttribute("tabindex", "0");
        wrap.setAttribute("role", "region");
        wrap.setAttribute("aria-label", "Scrollable table");
        const table = document.createElement("table");
        const thead = document.createElement("thead");
        const htr = document.createElement("tr");
        for (let c = 0; c < colCount; c++) {
          const th = document.createElement("th");
          if (aligns[c]) th.style.textAlign = aligns[c];
          appendInline(th, headerCells[c] || "", 0, ctx);
          htr.appendChild(th);
        }
        thead.appendChild(htr);
        table.appendChild(thead);
        if (rows.length > 0) {
          const tbody = document.createElement("tbody");
          for (const row of rows) {
            const tr = document.createElement("tr");
            for (let c = 0; c < colCount; c++) {
              const td = document.createElement("td");
              if (aligns[c]) td.style.textAlign = aligns[c];
              appendInline(td, row[c] || "", 0, ctx);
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
        bq.appendChild(renderMarkdown(qLines.join("\n"), ctx));
        frag.appendChild(bq);
        continue;
      }

      // Unordered list (preserving nested indentation levels)
      if (/^\s*[-*+]\s+/.test(line)) {
        const baseIndent = (line.match(/^(\s*)/) || ["", ""])[1].length;
        const ul = document.createElement("ul");
        while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
          const indent = (lines[i].match(/^(\s*)/) || ["", ""])[1].length;
          const li = document.createElement("li");
          const level = Math.min(3, Math.max(0, Math.floor((indent - baseIndent) / 2)));
          if (level > 0) li.classList.add(`md-indent-${level}`);
          appendListItemContent(li, lines[i].replace(/^\s*[-*+]\s+/, ""), ctx);
          ul.appendChild(li);
          i++;
        }
        frag.appendChild(ul);
        continue;
      }

      // Ordered list (preserving nested indentation levels)
      if (/^\s*\d+\.\s+/.test(line)) {
        const baseIndent = (line.match(/^(\s*)/) || ["", ""])[1].length;
        const ol = document.createElement("ol");
        while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
          const indent = (lines[i].match(/^(\s*)/) || ["", ""])[1].length;
          const li = document.createElement("li");
          const level = Math.min(3, Math.max(0, Math.floor((indent - baseIndent) / 2)));
          if (level > 0) li.classList.add(`md-indent-${level}`);
          appendListItemContent(li, lines[i].replace(/^\s*\d+\.\s+/, ""), ctx);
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
        !parseFenceOpen(lines[i]) &&
        !/^#{1,6}\s+/.test(lines[i]) &&
        !/^(\*\s*){3,}$|^(-{3,})$|^(_\s*){3,}$/.test(lines[i].trim()) &&
        !isTableStart(lines, i) &&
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
        appendInline(p, pLines[k], 0, ctx);
      }
      frag.appendChild(p);
    }

    return frag;
  }

  function splitTableRow(row) {
    let trimmed = row.trim();
    if (trimmed.startsWith("|")) trimmed = trimmed.slice(1);
    if (trimmed.endsWith("|") && !trimmed.endsWith("\\|")) trimmed = trimmed.slice(0, -1);
    const cells = [];
    let cur = "";
    for (let i = 0; i < trimmed.length; i++) {
      if (trimmed[i] === "\\" && i + 1 < trimmed.length && trimmed[i + 1] === "|") {
        cur += "|";
        i++;
      } else if (trimmed[i] === "|") {
        cells.push(cur.trim());
        cur = "";
      } else {
        cur += trimmed[i];
      }
    }
    cells.push(cur.trim());
    return cells;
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
        await copyPlainText(code);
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

  function appendInline(parent, text, depth = 0, ctx = null) {
    // Handles inline code, images, links, local file previews, bold, italic, strikethrough safely (no innerHTML).
    const re = /(`[^`\n]+`)|(!\[([^\]\n]*)\]\(([^)\s]+)\))|(\[([^\]\n]+)\]\(([^)\s]+)\))|(\*\*((?:[^*\n]|\*(?!\*))+)\*\*)|(~~([^~\n]+)~~)|(\*([^*\n]+)\*)/g;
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
        const alt = m[3] || "";
        const rawUrl = m[4];
        const target = parseLocalFileTarget(rawUrl, ctx?.baseDir || "");
        if (target && target.kind === "image") {
          const gIdx = registerGalleryImage(ctx, target, alt || target.name);
          if (ctx) ctx.inlineSeen.add(target.key);
          const btn = document.createElement("button");
          btn.type = "button";
          btn.className = "md-inline-media";
          btn.title = target.path;
          btn.setAttribute("aria-label", `Preview image ${alt || target.name}`);
          const im = document.createElement("img");
          im.src = buildFileAPIURL("raw", target);
          im.alt = alt || target.name;
          im.loading = "lazy";
          im.addEventListener("error", () => {
            const fallback = document.createElement("code");
            fallback.className = "file-link-ref";
            fallback.textContent = alt || target.name;
            fallback.title = target.path;
            btn.replaceWith(fallback);
          });
          btn.appendChild(im);
          if (alt) {
            const cap = document.createElement("span");
            cap.className = "md-inline-media-cap";
            cap.textContent = alt;
            btn.appendChild(cap);
          }
          btn.addEventListener("click", () => {
            openLightbox(buildFileAPIURL("raw", target), alt || target.name, btn, {
              gallery: ctx && ctx.gallery.length ? ctx.gallery : null,
              index: gIdx >= 0 ? gIdx : 0,
              downloadUrl: buildFileAPIURL("raw", target, { download: 1 }),
              dir: target.dir,
            });
          });
          parent.appendChild(btn);
        } else {
          const href = safeURL(rawUrl);
          if (href) {
            const a = document.createElement("a");
            a.href = href;
            a.target = "_blank";
            a.rel = "noopener noreferrer";
            a.textContent = alt || rawUrl;
            parent.appendChild(a);
          } else {
            parent.appendChild(document.createTextNode(m[2]));
          }
        }
      } else if (m[5]) {
        const label = m[6];
        const rawUrl = m[7];
        const target = parseLocalFileTarget(rawUrl, ctx?.baseDir || "");
        const href = target ? "" : safeURL(rawUrl);
        if (href) {
          const a = document.createElement("a");
          a.href = href;
          a.target = "_blank";
          a.rel = "noopener noreferrer";
          if (depth < 3) appendInline(a, label, depth + 1, ctx);
          else a.textContent = label;
          parent.appendChild(a);
        } else if (target) {
          registerMediaRef(ctx, target, label);
          const gIdx = target.kind === "image" ? registerGalleryImage(ctx, target, label) : -1;
          const btn = document.createElement("button");
          btn.type = "button";
          btn.className = "file-link-btn";
          btn.dataset.fileKind = target.kind;
          btn.title = target.lineStart ? `${target.path}#L${target.lineStart}` : target.path;
          const badge = document.createElement("span");
          badge.className = "file-link-badge";
          badge.setAttribute("aria-hidden", "true");
          badge.textContent = fileKindGlyph(target.kind);
          const textEl = document.createElement("span");
          textEl.className = "file-link-label";
          textEl.textContent = label;
          btn.append(badge, textEl);
          btn.addEventListener("click", () => {
            if (target.kind === "image") {
              openLightbox(buildFileAPIURL("raw", target), label || target.name, btn, {
                gallery: ctx && ctx.gallery.length ? ctx.gallery : null,
                index: gIdx >= 0 ? gIdx : 0,
                downloadUrl: buildFileAPIURL("raw", target, { download: 1 }),
                dir: target.dir,
              });
            } else {
              openFileViewer(target, btn, { pushHistory: Boolean(ctx?.inViewer) });
            }
          });
          parent.appendChild(btn);
        } else {
          parent.appendChild(document.createTextNode(m[5]));
        }
      } else if (m[8]) {
        const strong = document.createElement("strong");
        if (depth < 3) appendInline(strong, m[9], depth + 1, ctx);
        else strong.textContent = m[9];
        parent.appendChild(strong);
      } else if (m[10]) {
        const del = document.createElement("del");
        if (depth < 3) appendInline(del, m[11], depth + 1, ctx);
        else del.textContent = m[11];
        parent.appendChild(del);
      } else if (m[12]) {
        const em = document.createElement("em");
        if (depth < 3) appendInline(em, m[13], depth + 1, ctx);
        else em.textContent = m[13];
        parent.appendChild(em);
      }
      last = re.lastIndex;
    }
    if (last < text.length) {
      parent.appendChild(document.createTextNode(text.slice(last)));
    }
  }

  function buildMediaShelf(ctx) {
    if (!ctx || !ctx.mediaRefs || ctx.mediaRefs.length === 0) return null;
    const items = ctx.mediaRefs.filter((item) => !ctx.inlineSeen.has(item.target.key));
    if (items.length === 0) return null;

    const shelf = document.createElement("div");
    shelf.className = "msg-media-shelf";
    shelf.setAttribute("aria-label", "Visual previews");

    const grid = document.createElement("div");
    grid.className = "msg-media-grid";
    shelf.appendChild(grid);

    let activeCards = 0;
    const pruneEmptyShelf = () => {
      if (activeCards <= 0 && shelf.isConnected) {
        shelf.hidden = true;
      }
    };

    const appendCard = (item) => {
      const { target, label, galleryIndex } = item;
      const card = document.createElement("div");
      card.className = `media-card media-card--${target.kind}`;
      activeCards++;

      if (target.kind === "image") {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "media-card-img-btn";
        btn.title = target.path;
        btn.setAttribute("aria-label", `Open image ${label}`);
        const im = document.createElement("img");
        im.src = buildFileAPIURL("raw", target);
        im.alt = label;
        im.loading = "lazy";
        im.addEventListener("error", () => {
          card.remove();
          activeCards--;
          pruneEmptyShelf();
        });
        btn.appendChild(im);
        btn.addEventListener("click", () => {
          openLightbox(buildFileAPIURL("raw", target), label, btn, {
            gallery: ctx.gallery.length ? ctx.gallery : null,
            index: galleryIndex >= 0 ? galleryIndex : 0,
            downloadUrl: buildFileAPIURL("raw", target, { download: 1 }),
            dir: target.dir,
          });
        });
        card.appendChild(btn);
      } else if (target.kind === "video") {
        const vid = document.createElement("video");
        vid.className = "media-card-video";
        vid.controls = true;
        vid.playsInline = true;
        vid.setAttribute("playsinline", "");
        vid.preload = "metadata";
        vid.src = buildFileAPIURL("raw", target);
        vid.addEventListener("error", () => {
          vid.replaceWith(Object.assign(document.createElement("div"), {
            className: "media-card-unavail",
            textContent: "Video unavailable",
          }));
        });
        card.appendChild(vid);
      } else if (target.kind === "html") {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "media-card-html-btn";
        const tag = document.createElement("span");
        tag.className = "media-card-html-tag";
        tag.textContent = "</> HTML Preview";
        const sub = document.createElement("span");
        sub.className = "media-card-html-sub";
        sub.textContent = target.name;
        btn.append(tag, sub);
        btn.addEventListener("click", () => {
          openFileViewer(target, btn, { pushHistory: Boolean(ctx.inViewer) });
        });
        card.appendChild(btn);
      }

      const foot = document.createElement("div");
      foot.className = "media-card-foot";
      const cap = document.createElement("span");
      cap.className = "media-card-cap";
      cap.textContent = label !== target.name ? `${label} · ${target.name}` : target.name;
      cap.title = target.path;
      foot.appendChild(cap);

      if (target.kind === "html") {
        const openLink = document.createElement("a");
        openLink.className = "media-card-dl media-card-open";
        openLink.href = buildFileAPIURL("open", target);
        openLink.target = "_blank";
        openLink.rel = "noopener noreferrer";
        openLink.title = `Open ${target.name} in new browser tab`;
        openLink.setAttribute("aria-label", `Open ${target.name} in new browser tab`);
        openLink.textContent = "↗";
        foot.appendChild(openLink);
      }

      const dl = document.createElement("a");
      dl.className = target.kind === "html" ? "media-card-dl media-card-dl--file" : "media-card-dl";
      dl.href = buildFileAPIURL("raw", target, { download: 1 });
      dl.download = target.name;
      dl.target = "_blank";
      dl.rel = "noopener noreferrer";
      dl.dataset.safeDownload = "1";
      dl.dataset.fetchUrl = buildFileAPIURL("raw", target);
      dl.title = `Download ${target.name}`;
      dl.setAttribute("aria-label", `Download ${target.name}`);
      dl.textContent = "↓";
      foot.appendChild(dl);

      card.appendChild(foot);
      grid.appendChild(card);
    };

    const initialCount = Math.min(items.length, MEDIA_SHELF_INITIAL_LIMIT);
    for (let idx = 0; idx < initialCount; idx++) {
      appendCard(items[idx]);
    }

    if (items.length > initialCount) {
      const moreBtn = document.createElement("button");
      moreBtn.type = "button";
      moreBtn.className = "btn btn-ghost btn-sm media-shelf-more";
      moreBtn.textContent = `Show ${items.length - initialCount} more visual${items.length - initialCount === 1 ? "" : "s"}`;
      moreBtn.addEventListener("click", () => {
        for (let idx = initialCount; idx < items.length; idx++) {
          appendCard(items[idx]);
        }
        moreBtn.remove();
      });
      shelf.appendChild(moreBtn);
    }

    return shelf;
  }

  // --- Scrollback control (never yank user when scrolled up) ---
  let suppressScrollTrack = false;
  let suppressScrollGen = 0;
  let lastObservedScrollTop = 0;
  let lastObservedScrollHeight = 0;
  let lastObservedClientHeight = 0;
  let lastObservedWrapWidth = 0;
  let lastObservedWrapHeight = 0;
  let latestJumpGen = 0;
  let cancelLatestJump = null;

  function beginSuppressScrollTrack() {
    suppressScrollTrack = true;
    return ++suppressScrollGen;
  }

  function endSuppressScrollTrackNextFrame(gen) {
    requestAnimationFrame(() => {
      if (gen === suppressScrollGen) {
        suppressScrollTrack = false;
      }
      noteScrollMetrics(el.messagesWrap);
    });
  }

  function isNearBottom(threshold = 48) {
    const w = el.messagesWrap;
    return w.scrollHeight - w.scrollTop - w.clientHeight <= threshold;
  }

  function updateLatestPill() {
    el.btnLatest.hidden = state.followBottom || el.messagesWrap.scrollHeight <= el.messagesWrap.clientHeight + 40;
  }

  function noteScrollMetrics(w) {
    const box = w || el.messagesWrap;
    const maxTop = Math.max(0, box.scrollHeight - box.clientHeight);
    lastObservedScrollTop = Math.min(Math.max(0, box.scrollTop), maxTop);
    lastObservedScrollHeight = box.scrollHeight;
    lastObservedClientHeight = box.clientHeight;
  }

  function setScrollTopSafely(top) {
    if (cancelLatestJump) cancelLatestJump();
    const w = el.messagesWrap;
    const gen = beginSuppressScrollTrack();
    w.scrollTop = top;
    noteScrollMetrics(w);
    endSuppressScrollTrackNextFrame(gen);
  }

  function withScrollPreserved(fn) {
    const w = el.messagesWrap;
    const prevTop = w.scrollTop;
    const shouldFollow = state.followBottom;
    const gen = beginSuppressScrollTrack();
    try {
      fn();
      if (shouldFollow) {
        w.scrollTop = w.scrollHeight;
      } else {
        w.scrollTop = prevTop;
      }
      noteScrollMetrics(w);
    } finally {
      endSuppressScrollTrackNextFrame(gen);
    }
    updateLatestPill();
  }

  function scrollToBottom(force = false) {
    if (!force && !state.followBottom) {
      updateLatestPill();
      return;
    }
    state.followBottom = true;
    setScrollTopSafely(el.messagesWrap.scrollHeight);
    updateLatestPill();
  }

  el.messagesWrap.addEventListener("scroll", () => {
    if (suppressScrollTrack) return;
    const w = el.messagesWrap;
    const maxTop = Math.max(0, w.scrollHeight - w.clientHeight);
    const curTop = Math.min(Math.max(0, w.scrollTop), maxTop);
    const heightShrank = w.scrollHeight < lastObservedScrollHeight;
    // Keyboard and header resize change clientHeight and clamp scrollTop.
    // That is not a user scroll, so it must not pause follow.
    const clientChanged = lastObservedClientHeight > 0 && w.clientHeight !== lastObservedClientHeight;
    if (isNearBottom(24)) {
      state.followBottom = true;
    } else if (!heightShrank && !clientChanged && curTop < lastObservedScrollTop - 2) {
      // Any genuine upward user scroll away from the bottom immediately pauses auto-follow.
      state.followBottom = false;
    }
    lastObservedScrollTop = curTop;
    lastObservedScrollHeight = w.scrollHeight;
    lastObservedClientHeight = w.clientHeight;
    updateLatestPill();
  }, { passive: true });

  function handleMessagesWrapResize() {
    const w = el.messagesWrap;
    if (!w) return;
    const curW = w.clientWidth;
    const curH = w.clientHeight;
    if (curH <= 0) return;
    const prevW = lastObservedWrapWidth;
    const prevH = lastObservedWrapHeight;
    lastObservedWrapWidth = curW;
    lastObservedWrapHeight = curH;
    if (prevW === 0 && prevH === 0) {
      noteScrollMetrics(w);
      return;
    }
    if (curW === prevW && curH === prevH) return;
    if (state.followBottom && !cancelLatestJump) {
      setScrollTopSafely(w.scrollHeight);
    } else {
      noteScrollMetrics(w);
      updateLatestPill();
    }
  }

  if (typeof ResizeObserver === "function" && el.messagesWrap) {
    const wrapResizeObserver = new ResizeObserver(handleMessagesWrapResize);
    wrapResizeObserver.observe(el.messagesWrap);
  }

  el.btnLatest.addEventListener("click", () => {
    const w = el.messagesWrap;
    if (cancelLatestJump) cancelLatestJump();
    const gen = ++latestJumpGen;
    let rafId = 0;
    let fallbackId = 0;
    let lastTarget = -1;
    let lastCur = -1;
    let stillFrames = 0;
    let settled = false;

    const still = () => !settled && gen === latestJumpGen;

    const detach = () => {
      w.removeEventListener("scrollend", onScrollEnd);
      w.removeEventListener("wheel", onUserNudge, true);
      w.removeEventListener("touchstart", onUserNudge, true);
      w.removeEventListener("pointerdown", onUserNudge, true);
      if (rafId) cancelAnimationFrame(rafId);
      if (fallbackId) clearTimeout(fallbackId);
      rafId = 0;
      fallbackId = 0;
    };

    const distanceToLiveBottom = () => {
      const maxTop = Math.max(0, w.scrollHeight - w.clientHeight);
      const cur = Math.min(Math.max(0, w.scrollTop), maxTop);
      return { maxTop, cur, dist: maxTop - cur };
    };

    const syncSettled = (abortFollow) => {
      if (!still()) {
        detach();
        return;
      }
      settled = true;
      detach();
      if (cancelLatestJump) cancelLatestJump = null;
      ++suppressScrollGen;
      suppressScrollTrack = false;
      if (abortFollow) state.followBottom = false;
      noteScrollMetrics(w);
      updateLatestPill();
    };

    const chase = () => {
      if (!still()) return;
      const target = w.scrollHeight;
      if (target === lastTarget) return;
      lastTarget = target;
      stillFrames = 0;
      beginSuppressScrollTrack();
      w.scrollTo({ top: target, behavior: "smooth" });
    };

    const settleCheck = () => {
      rafId = 0;
      if (!still()) return;
      const { cur, dist } = distanceToLiveBottom();
      if (w.scrollHeight !== lastTarget) {
        chase();
        armFallback();
        rafId = requestAnimationFrame(settleCheck);
        return;
      }
      if (dist <= 2) {
        syncSettled(false);
        return;
      }
      stillFrames = cur === lastCur ? stillFrames + 1 : 0;
      lastCur = cur;
      if (stillFrames >= 8) {
        beginSuppressScrollTrack();
        w.scrollTop = w.scrollHeight;
        syncSettled(false);
        return;
      }
      rafId = requestAnimationFrame(settleCheck);
    };

    const onScrollEnd = () => {
      if (!still()) return;
      if (rafId) cancelAnimationFrame(rafId);
      rafId = requestAnimationFrame(settleCheck);
    };

    const onUserNudge = (ev) => {
      if (!still()) return;
      if (ev.type === "wheel" && !(ev.deltaY < 0)) return;
      syncSettled(true);
    };

    function armFallback() {
      if (fallbackId) clearTimeout(fallbackId);
      fallbackId = setTimeout(() => {
        fallbackId = 0;
        if (!still()) return;
        if (rafId) cancelAnimationFrame(rafId);
        rafId = requestAnimationFrame(settleCheck);
      }, 700);
    }

    cancelLatestJump = () => {
      if (settled) return;
      settled = true;
      detach();
    };

    state.followBottom = true;
    beginSuppressScrollTrack();
    el.btnLatest.hidden = true;
    w.addEventListener("scrollend", onScrollEnd);
    w.addEventListener("wheel", onUserNudge, true);
    w.addEventListener("touchstart", onUserNudge, true);
    w.addEventListener("pointerdown", onUserNudge, true);
    chase();
    armFallback();
    rafId = requestAnimationFrame(settleCheck);
  });

  function isSessionRunning(s) {
    return Boolean(s && (s.active || s.open_in_terminal || s.running_subagents > 0 || s.queued_count > 0));
  }

  function hasActiveMessageSelection() {
    const sel = window.getSelection ? window.getSelection() : null;
    if (!sel || sel.isCollapsed || !String(sel).trim()) return false;
    const anchor = sel.anchorNode;
    return Boolean(anchor && el.messages && el.messages.contains(anchor));
  }

  function loadJustFinishedState() {
    const empty = { finished: {}, dismissed: {} };
    try {
      const raw = JSON.parse(localStorage.getItem(JUST_FINISHED_STORAGE_KEY) || "null");
      if (!raw || typeof raw !== "object") return empty;
      const now = Date.now();
      const cutoff = now - RECENT_SESSION_WINDOW_MS;
      const finished = {};
      const dismissed = {};
      for (const [id, ts] of Object.entries(raw.finished || {})) {
        const n = Number(ts);
        if (id && Number.isFinite(n) && n > cutoff) finished[id] = n;
      }
      for (const [id, ts] of Object.entries(raw.dismissed || {})) {
        const n = Number(ts);
        if (id && Number.isFinite(n) && n > cutoff) dismissed[id] = n;
      }
      return { finished, dismissed };
    } catch {
      return empty;
    }
  }

  function saveJustFinishedState() {
    try {
      localStorage.setItem(JUST_FINISHED_STORAGE_KEY, JSON.stringify(state.justFinished));
    } catch {}
  }

  function recordSessionTransitions(prevList, nextList) {
    if (!Array.isArray(nextList)) return;
    const prevRunning = new Set();
    for (const s of prevList || []) {
      if (s && s.id && isSessionRunning(s)) prevRunning.add(s.id);
    }
    const now = Date.now();
    let changed = false;
    for (const s of nextList) {
      if (!s || !s.id) continue;
      const running = isSessionRunning(s);
      if (running) {
        if (state.justFinished.dismissed[s.id]) {
          delete state.justFinished.dismissed[s.id];
          changed = true;
        }
      } else if (prevRunning.has(s.id) && !s.archived && !s.empty) {
        state.justFinished.finished[s.id] = now;
        delete state.justFinished.dismissed[s.id];
        changed = true;
      }
    }
    if (changed) saveJustFinishedState();
  }

  function justFinishedTimestamp(s) {
    const base = sessionTimestamp(s);
    const tracked = s && s.id ? Number(state.justFinished.finished[s.id] || 0) : 0;
    return Math.max(base, Number.isFinite(tracked) ? tracked : 0);
  }

  function isJustFinishedSession(s, nowMs = Date.now()) {
    if (!s || !s.id || isSessionRunning(s) || s.archived || s.empty) return false;
    const doneAt = justFinishedTimestamp(s);
    if (doneAt <= 0 || (nowMs - doneAt) > JUST_FINISHED_WINDOW_MS) return false;
    const disAt = Number(state.justFinished.dismissed[s.id] || 0);
    if (disAt > 0 && doneAt <= disAt) return false;
    return true;
  }

  function dismissJustFinishedSessions(items) {
    const now = Date.now();
    for (const s of items || []) {
      if (!s || !s.id) continue;
      state.justFinished.dismissed[s.id] = Math.max(justFinishedTimestamp(s), now);
    }
    state.folderLimits.delete("__just_finished__");
    saveJustFinishedState();
    renderSessions(true);
  }

  function patchSessionInList(matchId, patch) {
    if (!matchId || !patch) return;
    const prevList = state.sessions.slice();
    let found = false;
    for (let i = 0; i < state.sessions.length; i++) {
      const s = state.sessions[i];
      if (s && (s.id === matchId || (patch.id && s.id === patch.id))) {
        state.sessions[i] = { ...s, ...patch };
        found = true;
        break;
      }
    }
    if (!found && patch.id) {
      state.sessions = [patch, ...state.sessions];
    }
    recordSessionTransitions(prevList, state.sessions);
    renderSessions();
    scheduleSessionsRefresh();
  }

  function ensureFolderExpandedForSession(sess) {
    if (!sess) return;
    const grp = sess.cwd || sessionGroupName(sess);
    if (state.collapsedGroups.has(grp)) {
      state.collapsedGroups.delete(grp);
      saveCollapsedGroups(state.collapsedGroups);
    }
    if (state.statusFilter === "active" || state.statusFilter === "archived") {
      state.statusFilter = "all";
      saveStatusFilter("all");
      renderStatusFilterControls();
    }
  }

  function applyDisplayPrefs() {
    const p = state.prefs || DEFAULT_PREFS;
    if (el.app) {
      el.app.classList.toggle("hide-step-times", !p.showStepTimes);
    }
    if (el.sessionStatusFilter) {
      el.sessionStatusFilter.hidden = !p.showStatusFilter;
    }
    if (!p.showStatusFilter && state.statusFilter !== "all") {
      state.statusFilter = "all";
      saveStatusFilter("all");
    }
    if (el.prefGroupActivity) el.prefGroupActivity.checked = Boolean(p.groupActivity);
    if (el.prefPinActive) el.prefPinActive.checked = Boolean(p.pinActive);
    if (el.prefShowStatusFilter) el.prefShowStatusFilter.checked = Boolean(p.showStatusFilter);
    if (el.prefShowStepTimes) el.prefShowStepTimes.checked = Boolean(p.showStepTimes);
  }

  function renderStatusFilterControls() {
    const activeTotal = (state.sessions || []).filter((s) => !s.archived && isSessionRunning(s)).length;
    if (el.menuActiveBadge) {
      el.menuActiveBadge.textContent = String(activeTotal);
      el.menuActiveBadge.hidden = activeTotal === 0;
    }
    if (!el.sessionStatusFilter) return;
    el.sessionStatusFilter.hidden = !state.prefs.showStatusFilter;
    if (el.statusActiveCount) {
      const count = el.sessionAgent.value
        ? state.sessions.filter(s => !s.archived && s.harness === el.sessionAgent.value && isSessionRunning(s)).length
        : activeTotal;
      el.statusActiveCount.textContent = String(count);
      el.statusActiveCount.hidden = count === 0;
    }
    el.sessionStatusFilter.querySelectorAll(".status-filter-btn").forEach((btn) => {
      const isSel = btn.dataset.status === state.statusFilter;
      btn.classList.toggle("selected", isSel);
      btn.setAttribute("aria-selected", isSel ? "true" : "false");
      btn.tabIndex = isSel ? 0 : -1;
    });
  }

  // --- Render functions ---
  function computeSessionsRenderKey(q, list) {
    const minuteBucket = Math.floor(Date.now() / 60000);
    const parts = [
      q,
      state.statusFilter || "all",
      el.sessionSort.value || "recent",
      state.prefs.pinActive ? "p1" : "p0",
      state.activeId || "",
      String(minuteBucket),
      String(state.collapsedGroups.size),
      String(state.openedOlderGroups.size),
      Array.from(state.folderLimits.entries()).map(([k, v]) => `${k}:${v}`).join(","),
    ];
    for (let i = 0; i < list.length; i++) {
      const s = list[i];
      parts.push(
        `${s.id}|${s.title || ""}|${s.updated_at || ""}|${s.active_at || (s.activity && s.activity.started_at) || ""}|${s.harness || ""}|${s.cwd || ""}|${s.repo_root || ""}|${s.worktree_branch || ""}|${s.worktree_removed ? 1 : 0}|` +
        `${s.active ? 1 : 0}|${s.archived ? 1 : 0}|${s.empty ? 1 : 0}|${s.open_in_terminal ? 1 : 0}|${s.running_subagents || 0}|${s.queued_count || 0}`
      );
    }
    return parts.join("\n");
  }

  async function archiveSession(sess, archived) {
    if (!sess || !sess.id) return;
    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(sess.id)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ archived: Boolean(archived) }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        setStatus(data.error || (archived ? "Could not archive session." : "Could not restore session."), true);
        return;
      }
      if (state.activeSession && (state.activeSession.id === sess.id || state.activeSession.id === data.id)) {
        if (archived) {
          beginViewTransition(null, { skipSaveDraft: false });
          setStreaming(false);
          state.activeId = null;
          state.activeSession = null;
          state.messages = [];
          state.totalMessages = 0;
          state.hasMoreMessages = false;
          state.nextBefore = 0;
          renderHeader();
          renderMessages();
        } else {
          state.activeSession = { ...state.activeSession, ...data, archived: false };
          state.activeId = data.id || state.activeId;
          renderHeader();
        }
      }
      await loadSessions(true);
    } catch (err) {
      if (err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, archived ? "Could not archive session." : "Could not restore session."), true);
      }
    }
  }

  async function deleteSession(sess, { skipConfirm = false, skipReload = false, emptyOnly = false } = {}) {
    if (!sess || sess.source !== "managed") return false;
    const isEmpty = Boolean(sess.empty);
    const enforceEmpty = emptyOnly || (skipConfirm && isEmpty);
    if (enforceEmpty && hasLocalDraft(sess.id)) {
      if (!skipReload) {
        setStatus("Kept conversation because it has an unsent local draft.", true);
      }
      return false;
    }
    if (!skipConfirm && !isEmpty) {
      const label = sess.title || "this conversation";
      if (!window.confirm(`Delete "${label}" from Mobailmux? (Tip: use Archive if you may want it back.)`)) {
        return false;
      }
    }
    const id = sess.id;
    try {
      const url = `/api/sessions/${encodeURIComponent(id)}${enforceEmpty ? "?empty_only=1" : ""}`;
      const res = await apiFetch(url, { method: "DELETE" });
      const delData = await res.json().catch(() => ({}));
      if (!res.ok) {
        setStatus(delData.error || "Could not delete session.", true);
        if (res.status === 409 && !skipReload) {
          await loadSessions(true);
        }
        return false;
      }
      if (!hasLocalDraft(id)) {
        clearDraft(id);
      }
      state.sessionViewCache.delete(id);
      state.dismissedTerminalNotices.delete(id);
      state.dismissedContextNotices.delete(id);
      if (state.activeSession && state.activeSession.id === id) {
        beginViewTransition(null, { skipSaveDraft: true, skipCacheSnapshot: true });
        setStreaming(false);
        state.activeId = null;
        state.activeSession = null;
        state.messages = [];
        state.totalMessages = 0;
        state.hasMoreMessages = false;
        state.nextBefore = 0;
        renderHeader();
        renderMessages();
      }
      if (!skipReload) {
        if (delData.worktree_kept) {
          const reason = delData.worktree_reason ? ` (${delData.worktree_reason})` : "";
          setStatus(`Chat deleted — worktree kept${reason}: ${delData.worktree_path || sess.cwd}`, false);
        } else if (delData.worktree_removed) {
          setStatus("Chat and isolated worktree removed.", false);
        }
        await loadSessions(true);
      }
      return true;
    } catch (err) {
      if (err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, "Could not delete session."), true);
      }
      return false;
    }
  }

  async function cleanUpEmptySessions(emptyList, btn) {
    if (!Array.isArray(emptyList) || emptyList.length === 0) return;
    if (btn) {
      btn.disabled = true;
      btn.textContent = "Cleaning…";
    }
    for (const s of emptyList) {
      if (hasLocalDraft(s.id)) continue;
      await deleteSession(s, { skipConfirm: true, skipReload: true, emptyOnly: true });
    }
    await loadSessions(true);
  }

  function renderSessions(force = false) {
    renderStatusFilterControls();
    const q = state.filter.trim().toLowerCase();
    const sf = state.statusFilter || "all";
    const order = el.sessionSort.value;
    const nowMs = Date.now();
    const compareChats = (a, b) => compareSessions(a, b, order);
    const list = state.sessions.filter((s) => {
      if (el.sessionAgent.value && s.harness !== el.sessionAgent.value) return false;
      if (sf === "archived") {
        if (!s.archived) return false;
      } else {
        if (s.archived) return false;
        if (sf === "active" && !isSessionRunning(s)) return false;
        if (sf === "done" && isSessionRunning(s)) return false;
      }
      if (!q) return true;
      return (s.title || "").toLowerCase().includes(q) ||
        (s.cwd || "").toLowerCase().includes(q) ||
        sessionGroupName(s).toLowerCase().includes(q) ||
        (s.harness || "").toLowerCase().includes(q);
    });

    const nextKey = computeSessionsRenderKey(q, list);
    if (!force && nextKey === state.lastRenderedSessionsKey) {
      // Refresh changing samples in place, including the pinned copy of each row.
      const active = new Map(list.filter(s => s.active).map(s => [s.id, s.activity]));
      for (const node of el.sessionList.querySelectorAll(".session-activity")) {
        showActivity(node, active.get(node.dataset.id));
      }
      return;
    }
    state.lastRenderedSessionsKey = nextKey;

    el.sessionList.textContent = "";
    if (list.length === 0) {
      const empty = document.createElement("div");
      empty.className = "session-empty";
      if (state.sessions.length === 0) {
        empty.textContent = "No conversations yet.";
      } else if (sf === "archived" && !q) {
        empty.textContent = "No archived conversations.";
      } else if (sf === "active" && !q) {
        empty.textContent = "No active sessions.";
      } else if (sf === "done" && !q) {
        empty.textContent = "No finished sessions.";
      } else {
        empty.textContent = "No matches.";
      }
      el.sessionList.appendChild(empty);
      return;
    }

    const buildArchiveIconSvg = () => {
      const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
      svg.setAttribute("viewBox", "0 0 24 24");
      svg.setAttribute("width", "14");
      svg.setAttribute("height", "14");
      svg.setAttribute("fill", "none");
      svg.setAttribute("stroke", "currentColor");
      svg.setAttribute("stroke-width", "1.9");
      svg.setAttribute("stroke-linecap", "round");
      svg.setAttribute("stroke-linejoin", "round");
      svg.setAttribute("aria-hidden", "true");
      const poly = document.createElementNS("http://www.w3.org/2000/svg", "polyline");
      poly.setAttribute("points", "21 8 21 21 3 21 3 8");
      const rect = document.createElementNS("http://www.w3.org/2000/svg", "rect");
      rect.setAttribute("x", "1");
      rect.setAttribute("y", "3");
      rect.setAttribute("width", "22");
      rect.setAttribute("height", "5");
      const line = document.createElementNS("http://www.w3.org/2000/svg", "line");
      line.setAttribute("x1", "10");
      line.setAttribute("y1", "12");
      line.setAttribute("x2", "14");
      line.setAttribute("y2", "12");
      svg.append(poly, rect, line);
      return svg;
    };

    const buildSessionRow = (s, showFolderChip = false) => {
      const row = document.createElement("div");
      row.className = "session-item-row";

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
      if (showFolderChip) {
        const fChip = document.createElement("span");
        fChip.className = "session-folder-chip";
        fChip.textContent = sessionGroupName(s);
        fChip.title = sessionProjectPath(s) || sessionGroupName(s);
        metaLeft.appendChild(fChip);
      }
      if (s.worktree_branch) {
        metaLeft.appendChild(buildWorktreePill(s.worktree_branch, Boolean(s.worktree_removed), s.cwd));
      }
      if (s.open_in_terminal) {
        const termBadge = document.createElement("span");
        termBadge.className = "terminal-pill";
        termBadge.textContent = "In terminal";
        metaLeft.appendChild(termBadge);
      }
      if (s.running_subagents > 0) {
        const subBadge = document.createElement("span");
        subBadge.className = "session-subagent-pill";
        subBadge.textContent = s.running_subagents === 1 ? "1 subagent" : `${s.running_subagents} subagents`;
        metaLeft.appendChild(subBadge);
      }
      if (s.queued_count > 0) {
        const qBadge = document.createElement("span");
        qBadge.className = "session-queue-pill";
        qBadge.textContent = `${s.queued_count} queued`;
        metaLeft.appendChild(qBadge);
      }
      if (s.active) {
        const runPill = document.createElement("span");
        runPill.className = "running-pill";
        const dot = document.createElement("span");
        dot.className = "active-dot";
        dot.setAttribute("aria-hidden", "true");
        runPill.append(dot, document.createTextNode("Running"));
        metaLeft.appendChild(runPill);
      }

      const right = document.createElement("span");
      right.className = "session-item-time";
      right.textContent = formatRelative(s.updated_at);

      meta.append(metaLeft, right);
      btn.append(title, meta);
      if (s.active) {
        const metrics = document.createElement("span");
        metrics.className = "session-activity";
        metrics.dataset.id = s.id;
        showActivity(metrics, s.activity);
        btn.appendChild(metrics);
      }
      row.appendChild(btn);

      if (!isSessionRunning(s)) {
        const actions = document.createElement("div");
        actions.className = "session-item-actions";
        if (s.archived) {
          const restoreBtn = document.createElement("button");
          restoreBtn.type = "button";
          restoreBtn.className = "session-item-action restore";
          restoreBtn.textContent = "Restore";
          restoreBtn.title = "Restore conversation";
          restoreBtn.setAttribute("aria-label", "Restore conversation");
          restoreBtn.addEventListener("click", (e) => {
            e.stopPropagation();
            archiveSession(s, false);
          });
          actions.appendChild(restoreBtn);
          if (s.source === "managed") {
            const delBtn = document.createElement("button");
            delBtn.type = "button";
            delBtn.className = "session-item-action danger";
            delBtn.textContent = "×";
            delBtn.title = s.empty ? "Delete empty chat" : "Delete conversation";
            delBtn.setAttribute("aria-label", delBtn.title);
            delBtn.addEventListener("click", (e) => {
              e.stopPropagation();
              deleteSession(s);
            });
            actions.appendChild(delBtn);
          }
        } else if (s.empty && s.source === "managed") {
          const delBtn = document.createElement("button");
          delBtn.type = "button";
          delBtn.className = "session-item-action danger";
          delBtn.textContent = "×";
          delBtn.title = "Delete empty chat";
          delBtn.setAttribute("aria-label", "Delete empty chat");
          delBtn.addEventListener("click", (e) => {
            e.stopPropagation();
            deleteSession(s, { skipConfirm: true, emptyOnly: true });
          });
          actions.appendChild(delBtn);
        } else {
          const archBtn = document.createElement("button");
          archBtn.type = "button";
          archBtn.className = "session-item-action archive";
          archBtn.title = "Archive conversation";
          archBtn.setAttribute("aria-label", "Archive conversation");
          archBtn.appendChild(buildArchiveIconSvg());
          archBtn.addEventListener("click", (e) => {
            e.stopPropagation();
            archiveSession(s, true);
          });
          actions.appendChild(archBtn);
        }
        row.appendChild(actions);
      }

      return row;
    };

    if (sf === "archived") {
      const archivedItems = list.slice().sort((a, b) => sessionTimestamp(b) - sessionTimestamp(a));
      const sec = document.createElement("div");
      sec.className = "recent-done-section";
      const hdr = document.createElement("div");
      hdr.className = "recent-done-header";
      const hdrLeft = document.createElement("span");
      hdrLeft.className = "recent-done-header-left";
      hdrLeft.textContent = "Archived";
      const hdrCount = document.createElement("span");
      hdrCount.className = "session-group-count";
      hdrCount.textContent = String(archivedItems.length);
      hdr.append(hdrLeft, hdrCount);
      sec.appendChild(hdr);
      const itemsWrap = document.createElement("div");
      itemsWrap.className = "session-group-items";
      for (const s of archivedItems) {
        itemsWrap.appendChild(buildSessionRow(s, true));
      }
      sec.appendChild(itemsWrap);
      el.sessionList.appendChild(sec);
      return;
    }

    const emptyManaged = list.filter((s) => s.empty && s.source === "managed" && !isSessionRunning(s) && !hasLocalDraft(s.id));
    if (emptyManaged.length > 0 && sf !== "active" && !q) {
      const bar = document.createElement("div");
      bar.className = "clean-empty-bar";
      const label = document.createElement("span");
      label.textContent = emptyManaged.length === 1
        ? "1 empty unstarted chat"
        : `${emptyManaged.length} empty unstarted chats`;
      const cleanBtn = document.createElement("button");
      cleanBtn.type = "button";
      cleanBtn.className = "clean-empty-btn";
      cleanBtn.textContent = "Clean up";
      cleanBtn.addEventListener("click", () => cleanUpEmptySessions(emptyManaged, cleanBtn));
      bar.append(label, cleanBtn);
      el.sessionList.appendChild(bar);
    }

    // Pinned cross-folder Active now section when enabled in Settings.
    let renderedPinnedActive = false;
    if (state.prefs.pinActive && sf === "all" && !q) {
      const pinnedActive = list.filter(isSessionRunning).sort(compareChats);
      if (pinnedActive.length > 0) {
        renderedPinnedActive = true;
        const pinSec = document.createElement("div");
        pinSec.className = "pinned-active-section";
        const pinHdr = document.createElement("div");
        pinHdr.className = "pinned-active-header";
        const pinLeft = document.createElement("span");
        pinLeft.className = "pinned-active-header-left";
        const pinDot = document.createElement("span");
        pinDot.className = "session-group-running-dot";
        pinDot.setAttribute("aria-hidden", "true");
        pinLeft.append(pinDot, document.createTextNode("Active now"));
        const pinCount = document.createElement("span");
        pinCount.className = "session-group-running";
        pinCount.textContent = String(pinnedActive.length);
        pinHdr.append(pinLeft, pinCount);
        pinSec.appendChild(pinHdr);
        const pinItems = document.createElement("div");
        pinItems.className = "session-group-items";
        for (const s of pinnedActive) {
          pinItems.appendChild(buildSessionRow(s, true));
        }
        pinSec.appendChild(pinItems);
        el.sessionList.appendChild(pinSec);
      }
    }

    // Pinned cross-folder Just finished section so recently completed sessions stay easy to jump back to.
    if (state.prefs.pinActive && sf === "all" && !q && order !== "done") {
      const justFinished = list
        .filter((s) => isJustFinishedSession(s, nowMs))
        .sort((a, b) => justFinishedTimestamp(b) - justFinishedTimestamp(a));
      if (justFinished.length > 0) {
        const jfKey = "__just_finished__";
        const baseLimit = state.folderLimits.get(jfKey) || JUST_FINISHED_PREVIEW_LIMIT;
        const expanded = baseLimit > JUST_FINISHED_PREVIEW_LIMIT;
        let visibleItems = justFinished;
        let hiddenCount = 0;
        if (justFinished.length > baseLimit) {
          visibleItems = justFinished.slice(0, baseLimit);
          hiddenCount = justFinished.length - visibleItems.length;
        }
        const jfSec = document.createElement("div");
        jfSec.className = "pinned-finished-section";
        const jfHdr = document.createElement("div");
        jfHdr.className = "pinned-finished-header";
        const jfLeft = document.createElement("span");
        jfLeft.className = "pinned-finished-header-left";
        const jfDot = document.createElement("span");
        jfDot.className = "session-group-done-dot";
        jfDot.setAttribute("aria-hidden", "true");
        jfLeft.append(jfDot, document.createTextNode("Just finished"));
        const jfRight = document.createElement("span");
        jfRight.className = "pinned-finished-actions";
        const jfCount = document.createElement("span");
        jfCount.className = "session-group-count";
        jfCount.textContent = String(justFinished.length);
        const jfClear = document.createElement("button");
        jfClear.type = "button";
        jfClear.className = "pinned-clear-btn";
        jfClear.textContent = "Clear";
        jfClear.title = "Dismiss recently finished list (sessions remain in their folders)";
        jfClear.addEventListener("click", () => dismissJustFinishedSessions(justFinished));
        jfRight.append(jfCount, jfClear);
        jfHdr.append(jfLeft, jfRight);
        jfSec.appendChild(jfHdr);

        const jfItems = document.createElement("div");
        jfItems.className = "session-group-items";
        for (const s of visibleItems) {
          jfItems.appendChild(buildSessionRow(s, true));
        }
        if (hiddenCount > 0 || (expanded && justFinished.length > JUST_FINISHED_PREVIEW_LIMIT)) {
          const moreRow = document.createElement("div");
          moreRow.className = "folder-more-row";
          if (hiddenCount > 0) {
            const moreBtn = document.createElement("button");
            moreBtn.type = "button";
            moreBtn.className = "folder-more-btn";
            moreBtn.textContent = `Show more (${hiddenCount})`;
            moreBtn.addEventListener("click", () => {
              state.folderLimits.set(jfKey, visibleItems.length + FOLDER_LOAD_MORE_STEP);
              renderSessions(true);
            });
            moreRow.appendChild(moreBtn);
          }
          if (expanded) {
            const lessBtn = document.createElement("button");
            lessBtn.type = "button";
            lessBtn.className = "folder-more-btn folder-less-btn";
            lessBtn.textContent = hiddenCount > 0 ? "Less" : "Show fewer";
            lessBtn.addEventListener("click", () => {
              state.folderLimits.delete(jfKey);
              renderSessions(true);
            });
            moreRow.appendChild(lessBtn);
          }
          jfItems.appendChild(moreRow);
        }
        jfSec.appendChild(jfItems);
        el.sessionList.appendChild(jfSec);
      }
    }

    if (order === "done") {
      if (!renderedPinnedActive && sf === "all" && !q) {
        const runningItems = list.filter(isSessionRunning).sort(compareChats);
        if (runningItems.length > 0) {
          renderedPinnedActive = true;
          const pinSec = document.createElement("div");
          pinSec.className = "pinned-active-section";
          const pinHdr = document.createElement("div");
          pinHdr.className = "pinned-active-header";
          const pinLeft = document.createElement("span");
          pinLeft.className = "pinned-active-header-left";
          const pinDot = document.createElement("span");
          pinDot.className = "session-group-running-dot";
          pinDot.setAttribute("aria-hidden", "true");
          pinLeft.append(pinDot, document.createTextNode("Active now"));
          const pinCount = document.createElement("span");
          pinCount.className = "session-group-running";
          pinCount.textContent = String(runningItems.length);
          pinHdr.append(pinLeft, pinCount);
          pinSec.appendChild(pinHdr);
          const pinItems = document.createElement("div");
          pinItems.className = "session-group-items";
          for (const s of runningItems) {
            pinItems.appendChild(buildSessionRow(s, true));
          }
          pinSec.appendChild(pinItems);
          el.sessionList.appendChild(pinSec);
        }
      }
      const doneItems = list
        .filter((s) => !isSessionRunning(s))
        .sort((a, b) => sessionTimestamp(b) - sessionTimestamp(a));
      if (doneItems.length === 0) {
        if (!renderedPinnedActive) {
          const empty = document.createElement("div");
          empty.className = "session-empty";
          empty.textContent = "No finished sessions.";
          el.sessionList.appendChild(empty);
        }
        return;
      }
      const doneKey = "__recent_done__";
      const baseLimit = state.folderLimits.get(doneKey) || RECENT_DONE_PREVIEW_LIMIT;
      const expanded = baseLimit > RECENT_DONE_PREVIEW_LIMIT;
      const showAll = q !== "";
      let visibleItems = doneItems;
      let hiddenCount = 0;
      if (!showAll && doneItems.length > baseLimit) {
        const picked = new Set();
        for (let i = 0; i < Math.min(baseLimit, doneItems.length); i++) {
          picked.add(doneItems[i].id);
        }
        for (const s of doneItems) {
          if (s.id === state.activeId) picked.add(s.id);
        }
        visibleItems = doneItems.filter((s) => picked.has(s.id));
        hiddenCount = doneItems.length - visibleItems.length;
      }

      const sec = document.createElement("div");
      sec.className = "recent-done-section";
      const hdr = document.createElement("div");
      hdr.className = "recent-done-header";
      const hdrLeft = document.createElement("span");
      hdrLeft.className = "recent-done-header-left";
      hdrLeft.textContent = "Recently done";
      const hdrCount = document.createElement("span");
      hdrCount.className = "session-group-count";
      hdrCount.textContent = String(doneItems.length);
      hdr.append(hdrLeft, hdrCount);
      sec.appendChild(hdr);

      const itemsWrap = document.createElement("div");
      itemsWrap.className = "session-group-items";
      for (const s of visibleItems) {
        itemsWrap.appendChild(buildSessionRow(s, true));
      }
      if (!showAll && (hiddenCount > 0 || (expanded && doneItems.length > RECENT_DONE_PREVIEW_LIMIT))) {
        const moreRow = document.createElement("div");
        moreRow.className = "folder-more-row";
        if (hiddenCount > 0) {
          const moreBtn = document.createElement("button");
          moreBtn.type = "button";
          moreBtn.className = "folder-more-btn";
          moreBtn.textContent = `Show more (${hiddenCount})`;
          moreBtn.addEventListener("click", () => {
            const nextLimit = Math.max(baseLimit, visibleItems.length) + FOLDER_LOAD_MORE_STEP;
            state.folderLimits.set(doneKey, nextLimit);
            renderSessions(true);
          });
          moreRow.appendChild(moreBtn);
        }
        if (expanded) {
          const lessBtn = document.createElement("button");
          lessBtn.type = "button";
          lessBtn.className = "folder-more-btn folder-less-btn";
          lessBtn.textContent = hiddenCount > 0 ? "Less" : "Show fewer";
          lessBtn.addEventListener("click", () => {
            state.folderLimits.delete(doneKey);
            renderSessions(true);
          });
          moreRow.appendChild(lessBtn);
        }
        itemsWrap.appendChild(moreRow);
      }
      sec.appendChild(itemsWrap);
      el.sessionList.appendChild(sec);
      return;
    }

    const byGroup = new Map();
    const names = new Map();
    for (const s of state.sessions) {
      const name = sessionGroupName(s);
      if (!names.has(name)) names.set(name, new Set());
      names.get(name).add(sessionProjectPath(s));
    }
    for (const s of list) {
      const name = sessionGroupName(s);
      const key = sessionProjectPath(s) || name;
      if (!byGroup.has(key)) {
        byGroup.set(key, { key, name, activeCount: 0, items: [] });
      }
      const group = byGroup.get(key);
      if (isSessionRunning(s)) group.activeCount++;
      group.items.push(s);
    }

    const groups = Array.from(byGroup.values());
    for (const group of groups) group.items.sort(compareChats);
    groups.sort((a, b) => {
      const byName = a.name.localeCompare(b.name);
      if (order === "title") return byName;
      if (order === "oldest") return sessionRecency(a.items[0]) - sessionRecency(b.items[0]) || byName;
      return sessionRecency(b.items[0]) - sessionRecency(a.items[0]) || byName;
    });

    for (const group of groups) {
      const hasRecent = group.items.some((s) => isRecentSession(s, nowMs));
      const use24hWindow = order === "recent" && q === "" && sf === "all" && !el.sessionAgent.value;
      const staleFolder = use24hWindow && !hasRecent;

      const det = document.createElement("details");
      det.className = "session-group" + (staleFolder ? " is-stale" : "");
      const shouldOpen = q !== "" || Boolean(el.sessionAgent.value) || sf !== "all" || order !== "recent"
        ? true
        : (staleFolder ? state.openedOlderGroups.has(group.key) : !state.collapsedGroups.has(group.key));
      let lastOpen = shouldOpen;
      det.open = shouldOpen;
      det.addEventListener("toggle", () => {
        if (state.filter.trim() !== "" || el.sessionAgent.value || state.statusFilter !== "all" || el.sessionSort.value !== "recent") return;
        if (det.open === lastOpen) return;
        lastOpen = det.open;
        if (staleFolder) {
          if (det.open) state.openedOlderGroups.add(group.key);
          else state.openedOlderGroups.delete(group.key);
        } else {
          if (det.open) state.collapsedGroups.delete(group.key);
          else state.collapsedGroups.add(group.key);
          saveCollapsedGroups(state.collapsedGroups);
        }
      });

      const sum = document.createElement("summary");
      sum.className = "session-group-header";

      const left = document.createElement("span");
      left.className = "session-group-left";

      const nameEl = document.createElement("span");
      nameEl.className = "session-group-name";
      nameEl.textContent = names.get(group.name).size > 1 ? group.key : group.name;
      nameEl.title = group.key;
      if (names.get(group.name).size > 1) nameEl.classList.add("full-path");

      left.append(buildFolderIcon(), nameEl);

      const rightWrap = document.createElement("span");
      rightWrap.className = "session-group-right";
      if (group.activeCount > 0) {
        const runEl = document.createElement("span");
        runEl.className = "session-group-running";
        runEl.title = `${group.activeCount} active in ${group.name}`;
        const rdot = document.createElement("span");
        rdot.className = "session-group-running-dot";
        rdot.setAttribute("aria-hidden", "true");
        runEl.append(rdot, document.createTextNode(String(group.activeCount)));
        rightWrap.appendChild(runEl);
      }

      const countEl = document.createElement("span");
      countEl.className = "session-group-count";
      countEl.textContent = String(group.items.length);
      rightWrap.appendChild(countEl);

      const latest = group.items.reduce((a, b) => sessionTimestamp(a) >= sessionTimestamp(b) ? a : b);
      const targetCwd = sessionProjectPath(latest);
      if (targetCwd) {
        const add = document.createElement("button");
        add.type = "button";
        add.className = "folder-new";
        add.textContent = "+";
        add.title = "New chat in " + targetCwd;
        add.setAttribute("aria-label", add.title);
        add.addEventListener("click", event => {
          event.preventDefault();
          event.stopPropagation();
          const preferredHarness = el.sessionAgent.value || latest.harness;
          const selection = preferredHarness === latest.harness ? turnSelection(latest) : {};
          openDrawer(false);
          openNewDialog({
            cwd: targetCwd,
            harness: preferredHarness,
            ...selection,
          });
        });
        rightWrap.appendChild(add);
      }
      sum.append(left, rightWrap);
      det.appendChild(sum);

      const itemsWrap = document.createElement("div");
      itemsWrap.className = "session-group-items";

      const expandedLimit = state.folderLimits.get(group.key) || 0;
      const expanded = expandedLimit > 0;
      const showAll = q !== "" || sf === "active";
      let visibleItems = group.items;
      let hiddenCount = 0;
      let hiddenAllOlder = false;
      if (!showAll) {
        const picked = new Set();
        if (expanded) {
          for (let i = 0; i < Math.min(expandedLimit, group.items.length); i++) {
            picked.add(group.items[i].id);
          }
        } else if (order === "recent" && hasRecent) {
          // Only show recent (<24h) chats by default, up to FOLDER_PREVIEW_LIMIT (3),
          // without padding with older chats from previous days.
          let recentShown = 0;
          for (const s of group.items) {
            if (recentShown >= FOLDER_PREVIEW_LIMIT) break;
            if (isRecentSession(s, nowMs)) {
              picked.add(s.id);
              recentShown++;
            }
          }
        } else {
          for (let i = 0; i < Math.min(FOLDER_PREVIEW_LIMIT, group.items.length); i++) {
            picked.add(group.items[i].id);
          }
        }
        for (const s of group.items) {
          if (isSessionRunning(s) || s.id === state.activeId) {
            picked.add(s.id);
          }
        }
        visibleItems = group.items.filter((s) => picked.has(s.id));
        hiddenCount = group.items.length - visibleItems.length;
        if (hiddenCount > 0 && order === "recent" && hasRecent && !expanded) {
          hiddenAllOlder = group.items.every((s) => picked.has(s.id) || !isRecentSession(s, nowMs));
        }
      }

      for (const s of visibleItems) {
        itemsWrap.appendChild(buildSessionRow(s, false));
      }

      const defaultCount = (!showAll && order === "recent" && hasRecent)
        ? Math.min(FOLDER_PREVIEW_LIMIT, group.items.filter((s) => isRecentSession(s, nowMs)).length)
        : Math.min(FOLDER_PREVIEW_LIMIT, group.items.length);
      if (!showAll && (hiddenCount > 0 || (expanded && group.items.length > defaultCount))) {
        const moreRow = document.createElement("div");
        moreRow.className = "folder-more-row";
        if (hiddenCount > 0) {
          const moreBtn = document.createElement("button");
          moreBtn.type = "button";
          moreBtn.className = "folder-more-btn";
          moreBtn.textContent = hiddenAllOlder
            ? `Show ${hiddenCount} older`
            : `Show more (${hiddenCount})`;
          moreBtn.addEventListener("click", () => {
            const nextLimit = Math.max(expandedLimit, visibleItems.length) + FOLDER_LOAD_MORE_STEP;
            state.folderLimits.set(group.key, nextLimit);
            renderSessions(true);
          });
          moreRow.appendChild(moreBtn);
        }
        if (expanded) {
          const lessBtn = document.createElement("button");
          lessBtn.type = "button";
          lessBtn.className = "folder-more-btn folder-less-btn";
          lessBtn.textContent = hiddenCount > 0 ? "Less" : "Show fewer";
          lessBtn.addEventListener("click", () => {
            state.folderLimits.delete(group.key);
            renderSessions(true);
          });
          moreRow.appendChild(lessBtn);
        }
        itemsWrap.appendChild(moreRow);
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

  function formatModelLabel(harness, rawModel, fallbackLabel = "") {
    const raw = String(rawModel || "").trim();
    if (!raw) return fallbackLabel || harnessDefaultLabel(harness);
    const h = getHarnessMeta(harness);
    const models = (h && Array.isArray(h.models)) ? h.models : [];
    const lower = raw.toLowerCase();
    for (const m of models) {
      if (!m) continue;
      if (String(m.id || "").toLowerCase() === lower || String(m.label || "").toLowerCase() === lower) {
        return m.label || m.id || raw;
      }
    }
    if (fallbackLabel && String(fallbackLabel).trim()) return String(fallbackLabel).trim();
    return raw;
  }

  function effortChoices(harness, modelId, preferred) {
    const model = harness?.models?.find(m => m.id === modelId);
    const efforts = model?.efforts || [];
    const configured = modelId === harness?.default_model ? harness?.default_effort : "";
    const selected = [preferred, configured, model?.default_effort].find(
      id => id && efforts.some(e => e.id === id)
    ) || efforts[0]?.id || "";
    return { efforts, selected };
  }

  function harnessSupportsEffort(harnessId) {
    const h = getHarnessMeta(harnessId);
    if (h?.has_effort) return true;
    return harnessId === "codex" || harnessId === "grok";
  }

  function harnessDefaultLabel(harnessId) {
    const h = getHarnessMeta(harnessId);
    const emptyOpt = (h?.models || []).find(m => m && String(m.id || "").trim() === "" && String(m.label || "").trim());
    if (emptyOpt) return String(emptyOpt.label).trim();
    if (h?.default_model) {
      const resolved = formatModelLabel(harnessId, h.default_model);
      if (resolved) return `Default (${resolved})`;
    }
    if (harnessId === "codex") return "Codex CLI default";
    if (harnessId === "grok") return "Grok CLI default";
    return "Default";
  }

  // Keep the subtitle, picker and sent arguments in agreement when a saved
  // effort disappears. Preserve explicit settings if discovery is offline.
  function turnSelection(session) {
    const h = getHarnessMeta(session?.harness);
    if (!harnessSupportsEffort(session?.harness)) {
      const model = session?.model || h?.default_model || "";
      return model ? { model } : {};
    }
    const model = session.model || h?.default_model || "";
    const effort = h?.models?.some(m => m.id === model)
      ? effortChoices(h, model, session.effort).selected
      : session.effort || "";
    return { model, effort };
  }

  function renderEffortButtons(group, choices, className, onChange) {
    group.textContent = "";
    group.hidden = !choices.efforts.length;
    for (const ef of choices.efforts) {
      const btn = document.createElement("button");
      btn.type = "button";
      const selected = ef.id === choices.selected;
      btn.className = className + (selected ? " selected" : "");
      btn.setAttribute("role", "radio");
      btn.setAttribute("aria-checked", String(selected));
      btn.dataset.effort = ef.id;
      btn.textContent = ef.label || ef.id;
      btn.addEventListener("click", () => onChange(ef.id));
      group.appendChild(btn);
    }
  }

  function fillModels(select, warning, harness, preferred, savedLabel = "") {
    const models = harness?.models || [];
    const current = preferred || harness?.default_model || "";
    select.textContent = "";
    if (current && !models.some(m => m.id === current)) {
      select.add(new Option(savedLabel || current, current));
    }
    for (const model of models) select.add(new Option(model.label || model.id, model.id));
    if (!select.length) select.add(new Option(harnessDefaultLabel(harness?.id), ""));
    if (current) select.value = current;
    warning.textContent = harness?.model_warning || "";
    warning.hidden = !warning.textContent;
  }

  function latestContextTokens(messages, harness) {
    if (!Array.isArray(messages) || messages.length === 0) return 0;
    for (let i = messages.length - 1; i >= 0; i--) {
      const m = messages[i];
      if (!m || m.role !== "assistant") continue;
      const t = computeContextTokens(m.usage, harness || "");
      if (t > 0 || harness === "codex") return t;
    }
    return 0;
  }

  function syncModelSwitchBaseline(session) {
    state.lastTurnModel = session && session.model ? String(session.model) : "";
    state.lastTurnEffort = session && session.effort ? String(session.effort) : "";
    state.modelSwitchHintDismissed = false;
  }

  function renderModelSwitchHint() {
    if (!el.modelSwitchHint) return;
    const s = state.activeSession;
    if (!s || state.modelSwitchHintDismissed) {
      el.modelSwitchHint.hidden = true;
      return;
    }
    const ctxTokens = latestContextTokens(state.messages, s.harness);
    const curModel = String(s.model || "");
    const curEffort = String(s.effort || "");
    const changed = curModel !== state.lastTurnModel || (harnessSupportsEffort(s.harness) && curEffort !== state.lastTurnEffort);
    const show = ctxTokens >= 100000 && changed;
    el.modelSwitchHint.hidden = !show;
  }

  // Serialize writes per conversation so a slow request cannot revert a later choice.
  const modelWrites = new Map();
  let selectionRevision = 0;
  function mergeSelection(session, revision) {
    const pending = modelWrites.get(session.id);
    if (pending) return { ...session, ...pending.selection };
    // A GET issued before a successful PATCH may arrive after it.
    if (revision !== selectionRevision && state.activeSession?.id === session.id) {
      const { model, model_label, effort } = state.activeSession;
      return { ...session, model, model_label, effort };
    }
    return session;
  }

  async function persistSessionModelSelection(sessionId, patch) {
    if (!sessionId || !patch || typeof patch !== "object") return;
    const previous = modelWrites.get(sessionId);
    let finish;
    const done = new Promise(resolve => { finish = resolve; });
    const selection = { ...patch };
    if (patch.model !== undefined) selection.model_label = state.activeSession.model_label;
    const current = { done, selection };
    modelWrites.set(sessionId, current);
    const myToken = state.viewToken;
    try {
      if (previous) await previous.done;
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(sessionId)}`, {
        method: "PATCH",
        signal: AbortSignal.timeout?.(15000),
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(patch),
      });
      if (!res.ok) {
        const errData = await res.json().catch(() => ({}));
        refreshRejectedSelection(errData.error);
        if (myToken === state.viewToken && modelWrites.get(sessionId) === current) {
          setStatus(errData.error || "Could not save model choice.", true);
        }
        return;
      }
      const updated = await res.json().catch(() => null);
      if (!updated || modelWrites.get(sessionId) !== current) return;
      if (updated.id && updated.id !== sessionId) {
        migrateDraft(sessionId, updated.id);
      }
      if (state.activeId === sessionId || state.activeId === updated.id) {
        selectionRevision++;
        state.activeId = updated.id || state.activeId;
        state.activeSession = {
          ...(state.activeSession || {}),
          ...updated,
        };
        patchSessionInList(sessionId, state.activeSession);
        renderHeader();
      } else {
        patchSessionInList(sessionId, updated);
      }
    } catch (err) {
      if (myToken === state.viewToken && modelWrites.get(sessionId) === current && err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, "Could not save model choice."), true);
      }
    } finally {
      finish();
      if (modelWrites.get(sessionId) === current) modelWrites.delete(sessionId);
    }
  }

  function handleModelOrEffortChange(nextModel, nextEffort) {
    const s = state.activeSession;
    if (!s) return;
    const patch = {};
    if (nextModel !== undefined) {
      const val = String(nextModel || "").trim();
      if (val !== String(s.model || "")) {
        s.model = val;
        s.model_label = val ? formatModelLabel(s.harness, val) : "";
        state.modelSwitchHintDismissed = false;
      }
      patch.model = val;
    }
    if (harnessSupportsEffort(s.harness) && nextEffort !== undefined) {
      const val = String(nextEffort || "").trim();
      if (val !== String(s.effort || "")) {
        s.effort = val;
        state.modelSwitchHintDismissed = false;
      }
      patch.effort = val;
    }
    renderHeader();
    persistSessionModelSelection(s.id, patch);
  }

  function renderChatModelControls() {
    const s = state.activeSession;
    if (!el.chatModelSelect || !el.chatModelLabel) return;
    if (!s) {
      el.chatModelSelect.hidden = true;
      el.chatModelSelect.textContent = "";
      el.chatModelLabel.hidden = true;
      el.chatModelLabel.textContent = "";
      return;
    }
    if (harnessSupportsEffort(s.harness)) {
      el.chatModelSelect.hidden = true;
      const h = getHarnessMeta(s.harness);
      const { model, effort } = turnSelection(s);
      const mLabel = formatModelLabel(s.harness, model, s.model_label || (model ? "" : harnessDefaultLabel(s.harness)));
      const { efforts } = effortChoices(h, model, effort);
      const eLabel = efforts.find(e => e.id === effort)?.label || effort;
      const text = eLabel ? `${mLabel} · ${eLabel}` : mLabel;
      el.chatModelLabel.textContent = text;
      el.chatModelLabel.title = text;
      el.chatModelLabel.hidden = false;
      return;
    }

    el.chatModelLabel.hidden = true;
    const h = getHarnessMeta(s.harness);
    const rawModels = (h && Array.isArray(h.models)) ? h.models : [];
    const curModel = String(s.model || "").trim();
    const defaultLabel = harnessDefaultLabel(s.harness);
    const curLabel = curModel ? formatModelLabel(s.harness, curModel, s.model_label) : defaultLabel;
    const opts = [];
    const seen = new Set();
    for (const m of rawModels) {
      if (!m) continue;
      const id = String(m.id || "").trim();
      const label = String(m.label || id || defaultLabel).trim();
      if (seen.has(id)) continue;
      seen.add(id);
      opts.push({ id, label });
    }
    if (curModel && !seen.has(curModel)) {
      opts.unshift({ id: curModel, label: curLabel });
      seen.add(curModel);
    }
    if (opts.length === 0) {
      opts.push({ id: "", label: defaultLabel });
    }

    el.chatModelSelect.textContent = "";
    for (const opt of opts) {
      const o = document.createElement("option");
      o.value = opt.id;
      o.textContent = opt.label;
      o.selected = opt.id === curModel;
      el.chatModelSelect.appendChild(o);
    }
    el.chatModelSelect.value = curModel;
    el.chatModelSelect.title = `Model: ${curLabel}`;
    el.chatModelSelect.hidden = false;
  }

  function showModelSettings(open) {
    el.chatModelLabel.setAttribute("aria-expanded", String(open));
    el.codexControls.hidden = !open;
  }
  el.chatModelLabel.addEventListener("click", () => showModelSettings(el.codexControls.hidden));
  el.promptInput.addEventListener("focus", () => showModelSettings(false));
  el.codexControls.addEventListener("keydown", event => {
    if (event.key === "Escape") {
      showModelSettings(false);
      el.chatModelLabel.focus();
    }
  });

  function renderCodexControls() {
    const s = state.activeSession;
    const hasEffort = harnessSupportsEffort(s?.harness);
    if (!hasEffort || el.codexControls.dataset.session !== s.id) {
      showModelSettings(false);
      el.codexControls.dataset.session = s?.id || "";
      el.codexControls.dataset.warning = "";
    }
    if (!hasEffort) return;
    const h = getHarnessMeta(s.harness);
    fillModels(el.codexModelGroup, el.codexModelWarning, h, s.model, s.model_label);
    const { model, effort } = turnSelection(s);
    const choices = effortChoices(h, model, effort);
    if (s.effort && s.effort !== effort) {
      el.codexModelWarning.textContent = effort
        ? "The saved effort is unavailable. The next message will use " + effort + "."
        : "This model no longer offers a reasoning effort. The next message will omit it.";
      el.codexModelWarning.hidden = false;
    } else if (model && h?.models?.length && !h.models.some(m => m.id === model)) {
      el.codexModelWarning.textContent = "The saved model is unavailable. Choose a model before sending.";
      el.codexModelWarning.hidden = false;
    }
    if (!el.codexModelWarning.hidden && el.codexControls.dataset.warning !== el.codexModelWarning.textContent) {
      showModelSettings(true);
    }
    el.codexControls.dataset.warning = el.codexModelWarning.textContent;
    renderEffortButtons(el.codexEffortGroup, choices, "compact-seg-btn", effort => {
      if (s === state.activeSession) handleModelOrEffortChange(model, effort);
    });
  }

  function renderHeader() {
    const s = state.activeSession;
    if (!s) {
      el.chatTitle.textContent = "mbx-web";
      el.chatSubtitle.textContent = "";
      if (el.chatSubtitleRow) el.chatSubtitleRow.hidden = true;
      el.chatTerminalBadge.hidden = true;
      if (el.chatWorktreeBadge) el.chatWorktreeBadge.hidden = true;
      el.chatBadge.hidden = true;
      if (el.btnArchiveSession) el.btnArchiveSession.hidden = true;
      el.btnDeleteSession.hidden = true;
      renderChatModelControls();
      renderTerminalNotice();
      renderContextNotice();
      renderModelSwitchHint();
      renderCodexControls();
      return;
    }
    el.chatTitle.textContent = s.title || "Untitled session";
    const subParts = [];
    const projPath = sessionProjectPath(s);
    if (projPath) subParts.push(basename(projPath));
    if (s.source === "agy-db") subParts.push("imported");
    if (s.archived) subParts.push("archived");
    el.chatSubtitle.textContent = subParts.join("  ");
    el.chatSubtitle.title = s.cwd || projPath || "";
    if (el.chatSubtitleRow) el.chatSubtitleRow.hidden = false;
    el.chatTerminalBadge.hidden = !Boolean(s.open_in_terminal);
    if (el.chatWorktreeBadge) {
      if (s.worktree_branch) {
        el.chatWorktreeBadge.textContent = "";
        el.chatWorktreeBadge.className = "worktree-pill" + (s.worktree_removed ? " is-removed" : "");
        el.chatWorktreeBadge.appendChild(buildWorktreeIconSvg());
        const wtText = document.createElement("span");
        wtText.className = "worktree-pill-text";
        wtText.textContent = s.worktree_branch;
        el.chatWorktreeBadge.appendChild(wtText);
        el.chatWorktreeBadge.title = s.worktree_removed
          ? `Worktree removed (${s.worktree_branch}): ${s.cwd || ""}`.trim()
          : `Git worktree (${s.worktree_branch}): ${s.cwd || ""}`.trim();
        el.chatWorktreeBadge.hidden = false;
      } else {
        el.chatWorktreeBadge.hidden = true;
      }
    }
    el.chatBadge.textContent = s.harness;
    el.chatBadge.className = "harness-pill " + s.harness;
    el.chatBadge.hidden = false;
    if (el.btnArchiveSession) {
      el.btnArchiveSession.hidden = false;
      const isArch = Boolean(s.archived);
      const isBusy = isSessionRunning(s) && !isArch;
      el.btnArchiveSession.disabled = isBusy;
      el.btnArchiveSession.classList.toggle("archived", isArch);
      const archLabel = isBusy
        ? "Stop the running turn before archiving"
        : (isArch ? "Restore conversation" : "Archive conversation");
      el.btnArchiveSession.title = archLabel;
      el.btnArchiveSession.setAttribute("aria-label", archLabel);
    }
    el.btnDeleteSession.hidden = s.source !== "managed";
    const delLabel = s.empty ? "Delete empty chat" : "Delete conversation";
    el.btnDeleteSession.title = delLabel;
    el.btnDeleteSession.setAttribute("aria-label", delLabel);
    renderChatModelControls();
    renderTerminalNotice();
    renderContextNotice();
    renderModelSwitchHint();
    renderCodexControls();
  }

  function buildDisclosure(summaryText, statusText, sections, hintText = "", disclosureKey = "") {
    const det = document.createElement("details");
    det.className = "disclosure";
    if (disclosureKey) {
      det.dataset.disclosureKey = disclosureKey;
      if (state.openDisclosures.has(disclosureKey)) {
        det.open = true;
      }
      det.addEventListener("toggle", () => {
        if (det.open) state.openDisclosures.add(disclosureKey);
        else state.openDisclosures.delete(disclosureKey);
      });
    }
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

  function formatClockTime(iso) {
    if (!iso) return "";
    const t = Date.parse(iso);
    if (!Number.isFinite(t)) return "";
    const d = new Date(t);
    const hh = String(d.getHours()).padStart(2, "0");
    const mm = String(d.getMinutes()).padStart(2, "0");
    return `${hh}:${mm}`;
  }

  const SHORT_MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

  function formatFullDateTime(iso) {
    if (!iso) return "";
    const t = Date.parse(iso);
    if (!Number.isFinite(t)) return "";
    const d = new Date(t);
    const yyyy = d.getFullYear();
    const mo = String(d.getMonth() + 1).padStart(2, "0");
    const dd = String(d.getDate()).padStart(2, "0");
    const hh = String(d.getHours()).padStart(2, "0");
    const mm = String(d.getMinutes()).padStart(2, "0");
    const ss = String(d.getSeconds()).padStart(2, "0");
    return `${yyyy}-${mo}-${dd} ${hh}:${mm}:${ss}`;
  }

  function formatMessageTime(iso, nowDate) {
    if (!iso) return "";
    const t = Date.parse(iso);
    if (!Number.isFinite(t)) return "";
    const d = new Date(t);
    const now = nowDate instanceof Date ? nowDate : new Date();
    const hh = String(d.getHours()).padStart(2, "0");
    const mm = String(d.getMinutes()).padStart(2, "0");
    const hm = `${hh}:${mm}`;
    const sameDay =
      d.getFullYear() === now.getFullYear() &&
      d.getMonth() === now.getMonth() &&
      d.getDate() === now.getDate();
    if (sameDay) return hm;
    const yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
    const isYesterday =
      d.getFullYear() === yesterday.getFullYear() &&
      d.getMonth() === yesterday.getMonth() &&
      d.getDate() === yesterday.getDate();
    if (isYesterday) return `Yesterday ${hm}`;
    if (d.getFullYear() === now.getFullYear()) {
      return `${SHORT_MONTHS[d.getMonth()]} ${d.getDate()}, ${hm}`;
    }
    const mo = String(d.getMonth() + 1).padStart(2, "0");
    const dd = String(d.getDate()).padStart(2, "0");
    return `${d.getFullYear()}-${mo}-${dd} ${hm}`;
  }

  function buildMessageTimeEl(iso) {
    const label = formatMessageTime(iso);
    if (!label) return null;
    const timeEl = document.createElement("time");
    timeEl.className = "msg-time";
    timeEl.setAttribute("datetime", String(iso));
    const full = formatFullDateTime(iso);
    if (full) timeEl.title = full;
    timeEl.textContent = label;
    return timeEl;
  }

  function isActivityOnlyAssistantMsg(msg) {
    if (!msg || msg.role !== "assistant") return false;
    // CRITICAL INVARIANT: Any assistant message with actual reply text is NEVER collapsed!
    if (String(msg.text || "").trim() !== "") return false;
    if (msg.stop_reason) return false;
    return Boolean(msg.thinking) || (Array.isArray(msg.tools) && msg.tools.length > 0);
  }

  function groupDisplayItems(messages, streaming, groupActivity) {
    const out = [];
    if (!Array.isArray(messages) || messages.length === 0) return out;
    if (!groupActivity) {
      for (let i = 0; i < messages.length; i++) {
        out.push({ kind: "message", msg: messages[i], index: i, compactTools: false });
      }
      return out;
    }
    let pending = [];
    const flushPending = () => {
      if (pending.length === 0) return;
      out.push({ kind: "activity", items: pending });
      pending = [];
    };
    for (let i = 0; i < messages.length; i++) {
      const msg = messages[i];
      const isLast = i === messages.length - 1;
      const isStreamingLast = isLast && Boolean(streaming) && msg.role === "assistant";
      if (!isStreamingLast && isActivityOnlyAssistantMsg(msg)) {
        pending.push({ msg, index: i });
      } else {
        // Merge immediately preceding activity-only steps into an assistant message
        // so one turn never renders two stacked Activity folds above its reply.
        let leadingActivity = [];
        if (msg && msg.role === "assistant" && pending.length > 0) {
          leadingActivity = pending;
          pending = [];
        } else {
          flushPending();
        }
        out.push({ kind: "message", msg, index: i, compactTools: true, leadingActivity });
      }
    }
    flushPending();
    return out;
  }

  function formatActivitySummary(tools, thinkingCount, runningTool = null) {
    const toolCounts = new Map();
    for (const t of tools) {
      const name = (t && t.name) ? String(t.name) : "tool";
      toolCounts.set(name, (toolCounts.get(name) || 0) + 1);
    }
    const parts = [];
    if (tools.length > 0) {
      parts.push(`${tools.length} ${tools.length === 1 ? "step" : "steps"}`);
    }
    if (thinkingCount > 0) {
      parts.push(thinkingCount === 1 ? "reasoning" : `${thinkingCount} reasoning`);
    }
    const head = parts.length > 0 ? `Activity · ${parts.join(", ")}` : "Activity";
    if (runningTool) {
      const name = runningTool.name ? String(runningTool.name) : "tool";
      const hint = extractToolTargetHint(runningTool.input);
      return hint ? `${head} · ${name} (${hint})` : `${head} · running ${name}`;
    }
    const topTools = Array.from(toolCounts.entries())
      .sort((a, b) => b[1] - a[1])
      .slice(0, 3)
      .map(([n, c]) => (c > 1 ? `${c} ${n}` : n));
    return topTools.length > 0 ? `${head} (${topTools.join(", ")})` : head;
  }

  function appendMessageDisclosures(container, msg, baseKey) {
    if (msg.thinking) {
      container.appendChild(buildDisclosure(
        "Reasoning",
        "",
        [{ text: msg.thinking }],
        "",
        baseKey ? `${state.activeId || ""}:${baseKey}:thinking` : ""
      ));
    }
    if (msg.tools && msg.tools.length > 0) {
      for (let ti = 0; ti < msg.tools.length; ti++) {
        const t = msg.tools[ti];
        const toolKey = baseKey ? `${state.activeId || ""}:${baseKey}:tool:${t.id || ti}` : "";
        container.appendChild(buildDisclosure(
          t.name || "Tool call",
          t.status || "",
          [
            { label: "Input", text: t.input || "" },
            { label: "Output", text: t.output || "" },
          ],
          extractToolTargetHint(t.input),
          toolKey
        ));
      }
    }
  }

  function buildActivityFoldEl({ className = "activity-fold", foldKey = "", items = [], showTimeRange = false }) {
    const allTools = [];
    let thinkingCount = 0;
    let runningTool = null;
    let firstTime = "";
    let lastTime = "";
    for (const it of items) {
      if (it.msg.thinking) thinkingCount++;
      if (Array.isArray(it.msg.tools)) {
        for (const t of it.msg.tools) {
          allTools.push(t);
          if (t && isToolInProgress(String(t.status || "").trim().toLowerCase())) {
            runningTool = t;
          }
        }
      }
      if (showTimeRange) {
        const tm = formatClockTime(it.msg.created_at);
        if (tm) {
          if (!firstTime) firstTime = tm;
          lastTime = tm;
        }
      }
    }

    const det = document.createElement("details");
    det.className = className + (runningTool ? " is-live" : "");
    if (foldKey && state.openDisclosures.has(foldKey)) det.open = true;

    const sum = document.createElement("summary");
    const left = document.createElement("span");
    left.className = "activity-summary-left";
    if (runningTool) {
      const dot = document.createElement("span");
      dot.className = "activity-live-dot";
      dot.setAttribute("aria-hidden", "true");
      left.appendChild(dot);
    }
    const txt = document.createElement("span");
    txt.className = "activity-summary-text";
    txt.textContent = formatActivitySummary(allTools, thinkingCount, runningTool);
    left.appendChild(txt);
    sum.appendChild(left);

    const right = document.createElement("span");
    right.className = "activity-summary-right";
    if (firstTime) {
      const tmEl = document.createElement("span");
      tmEl.className = "activity-summary-time";
      tmEl.textContent = lastTime && lastTime !== firstTime ? `${firstTime}–${lastTime}` : firstTime;
      right.appendChild(tmEl);
    }
    const pill = document.createElement("span");
    pill.className = "activity-toggle-pill";
    const showLbl = document.createElement("span");
    showLbl.className = "activity-label-show";
    showLbl.textContent = "Show";
    const hideLbl = document.createElement("span");
    hideLbl.className = "activity-label-hide";
    hideLbl.textContent = "Hide";
    pill.append(showLbl, hideLbl);
    right.appendChild(pill);
    sum.appendChild(right);
    det.appendChild(sum);

    const body = document.createElement("div");
    body.className = className === "activity-group" ? "activity-group-body" : "activity-fold-body";
    let bodyPopulated = false;
    const populateBody = () => {
      if (bodyPopulated) return;
      bodyPopulated = true;
      for (const it of items) {
        const baseKey = it.baseKey || it.msg.id || `idx-${it.index}`;
        appendMessageDisclosures(body, it.msg, baseKey);
      }

      const collapseBtn = document.createElement("button");
      collapseBtn.type = "button";
      collapseBtn.className = "activity-collapse-btn";
      const totalCount = allTools.length + thinkingCount;
      collapseBtn.textContent = totalCount > 1 ? `Group ${totalCount} steps` : "Collapse activity";
      collapseBtn.addEventListener("click", () => {
        det.open = false;
        if (foldKey) state.openDisclosures.delete(foldKey);
        const wrapRect = el.messagesWrap.getBoundingClientRect();
        const detRect = det.getBoundingClientRect();
        if (detRect.top < wrapRect.top) {
          det.scrollIntoView({ block: "nearest" });
        }
      });
      body.appendChild(collapseBtn);
    };

    if (det.open) {
      populateBody();
    }
    sum.addEventListener("click", () => {
      if (!det.open) populateBody();
    });
    det.addEventListener("toggle", () => {
      if (det.open) {
        populateBody();
        if (foldKey) state.openDisclosures.add(foldKey);
      } else if (foldKey) {
        state.openDisclosures.delete(foldKey);
      }
    });

    det.appendChild(body);
    return det;
  }

  function buildActivityGroupEl(items) {
    const firstKey = items[0].msg.id || `idx-${items[0].index}`;
    const lastKey = items[items.length - 1].msg.id || `idx-${items[items.length - 1].index}`;
    const groupKey = `${state.activeId || ""}:actgrp:${firstKey}:${lastKey}`;
    return buildActivityFoldEl({
      className: "activity-group",
      foldKey: groupKey,
      items,
      showTimeRange: true,
    });
  }

  function buildMessageEl(msg, isStreamingLast = false, nextMsg = null, msgKey = "", compactTools = false, leadingActivity = []) {
    const wrap = document.createElement("article");
    wrap.className = `msg msg-${msg.role}`;

    if (msg.role === "user") {
      if (msg.images && msg.images.length > 0) {
        const imgRow = document.createElement("div");
        imgRow.className = "msg-images";
        const userGallery = msg.images
          .filter((item) => isImageAttachment(item))
          .map((item) => ({
            url: item.url,
            alt: item.name || "Attached preview",
            path: item.name || "",
            dir: "",
            downloadUrl: item.url,
          }));
        let userImgIdx = 0;
        for (const img of msg.images) {
          if (isImageAttachment(img)) {
            const gIdx = userImgIdx++;
            const btn = document.createElement("button");
            btn.type = "button";
            btn.className = "msg-thumb-btn";
            btn.setAttribute("aria-label", img.name ? `Open ${img.name}` : "Open attached image");
            const im = document.createElement("img");
            im.src = img.url;
            im.alt = img.name || "Attached image";
            im.className = "msg-thumb";
            im.loading = "lazy";
            btn.addEventListener("click", () => {
              openLightbox(img.url, img.name || "Attached preview", btn, {
                gallery: userGallery.length > 1 ? userGallery : null,
                index: gIdx,
                downloadUrl: img.url,
                path: img.name || "",
              });
            });
            btn.appendChild(im);
            imgRow.appendChild(btn);
          } else {
            const link = document.createElement("a");
            link.className = "msg-file-chip";
            link.href = img.url;
            link.target = "_blank";
            link.rel = "noopener noreferrer";
            const badge = document.createElement("span");
            badge.className = "msg-file-badge";
            badge.textContent = attachmentBadge(img);
            const label = document.createElement("span");
            label.className = "msg-file-name";
            label.textContent = img.name || attachmentFallbackName(img);
            link.append(badge, label);
            imgRow.appendChild(link);
          }
        }
        wrap.appendChild(imgRow);
      }
      if (msg.text) {
        const bubble = document.createElement("div");
        bubble.className = "msg-bubble";
        bubble.textContent = msg.text;
        wrap.appendChild(bubble);
      }
      const userTime = buildMessageTimeEl(msg.created_at);
      if (userTime) {
        wrap.appendChild(userTime);
      }
      return wrap;
    }

    if (msg.role === "error") {
      const bubble = document.createElement("div");
      bubble.className = "msg-bubble";
      bubble.textContent = msg.text;
      wrap.appendChild(bubble);
      const errTime = buildMessageTimeEl(msg.created_at);
      if (errTime) {
        wrap.appendChild(errTime);
      }
      return wrap;
    }

    // Assistant message
    const clockLabel = formatClockTime(msg.created_at);
    if (clockLabel && (msg.text || (msg.tools && msg.tools.length > 0))) {
      const stamp = document.createElement("div");
      stamp.className = "msg-step-time";
      stamp.textContent = clockLabel;
      wrap.appendChild(stamp);
    }
    const baseKey = msgKey || msg.id || (msg.live ? "live" : "");
    const hasOwnDetails = Boolean(msg.thinking) || (msg.tools && msg.tools.length > 0);
    const hasLeading = Array.isArray(leadingActivity) && leadingActivity.length > 0;
    if (hasOwnDetails || hasLeading) {
      if (compactTools) {
        const foldItems = hasLeading ? [...leadingActivity] : [];
        if (hasOwnDetails) foldItems.push({ msg, baseKey });
        const foldKey = baseKey ? `${state.activeId || ""}:actfold:${baseKey}` : "";
        wrap.appendChild(buildActivityFoldEl({
          className: "activity-fold",
          foldKey,
          items: foldItems,
          showTimeRange: hasLeading,
        }));
      } else {
        const group = document.createElement("div");
        group.className = "disclosure-group";
        if (hasLeading) {
          for (const it of leadingActivity) {
            appendMessageDisclosures(group, it.msg, it.msg.id || `idx-${it.index}`);
          }
        }
        if (hasOwnDetails) {
          appendMessageDisclosures(group, msg, baseKey);
        }
        wrap.appendChild(group);
      }
    }

    const body = document.createElement("div");
    body.className = "msg-body md";
    let mdCtx = null;
    if (msg.text) {
      mdCtx = createMarkdownContext();
      body.appendChild(renderMarkdown(msg.text, mdCtx));
    }
    if (isStreamingLast) {
      if (msg.text) {
        const cur = document.createElement("span");
        cur.className = "stream-cursor";
        cur.setAttribute("aria-hidden", "true");
        const target = body.lastElementChild && body.lastElementChild.tagName === "P" ? body.lastElementChild : body;
        target.appendChild(cur);
      }
    } else if (mdCtx) {
      const shelf = buildMediaShelf(mdCtx);
      if (shelf) body.appendChild(shelf);
    } else if (msg.stop_reason === "cancelled") {
      const note = document.createElement("p");
      note.className = "msg-empty-done";
      note.textContent = "Stopped";
      body.appendChild(note);
    } else if (!msg.text && msg.tools && msg.tools.length > 0 && !(nextMsg && (nextMsg.role === "error" || nextMsg.role === "assistant"))) {
      const stopReason = String(msg.stop_reason || "").toLowerCase();
      const stopped = stopReason === "server_restart" || msg.tools.some((t) => {
        const st = String((t && t.status) || "").toLowerCase();
        return st === "stopped" || st === "cancelled" || st === "canceled";
      });
      const note = document.createElement("p");
      note.className = "msg-empty-done";
      const n = msg.tools.length;
      if (stopReason === "server_restart") {
        note.textContent = `Interrupted by server restart — ${n} tool ${n === 1 ? "step" : "steps"} completed`;
      } else {
        note.textContent = `${stopped ? "Stopped" : "Done"} — ${n} tool ${n === 1 ? "step" : "steps"}, no final text reply`;
      }
      body.appendChild(note);
    } else if (!isStreamingLast && String(msg.stop_reason || "").toLowerCase() === "server_restart" && !(nextMsg && nextMsg.role === "error")) {
      const note = document.createElement("p");
      note.className = "msg-empty-done";
      note.textContent = "Interrupted by server restart";
      body.appendChild(note);
    }
    wrap.appendChild(body);

    const usageText = formatUsage(msg.usage, state.activeSession?.harness);
    const assistantTime = !isStreamingLast ? buildMessageTimeEl(msg.created_at) : null;
    if (!isStreamingLast && (assistantTime || usageText || msg.text)) {
      const footer = document.createElement("div");
      footer.className = "msg-footer";
      if (assistantTime || usageText) {
        const meta = document.createElement("div");
        meta.className = "msg-meta";
        if (assistantTime) {
          meta.appendChild(assistantTime);
        }
        if (assistantTime && usageText) {
          const sep = document.createElement("span");
          sep.className = "msg-meta-sep";
          sep.setAttribute("aria-hidden", "true");
          sep.textContent = "·";
          meta.appendChild(sep);
        }
        if (usageText) {
          const usageSpan = document.createElement("span");
          usageSpan.textContent = usageText;
          meta.appendChild(usageSpan);
        }
        footer.appendChild(meta);
      }
      if (msg.text) {
        const copyBtn = document.createElement("button");
        copyBtn.type = "button";
        copyBtn.className = "msg-copy-btn";
        copyBtn.textContent = "Copy";
        copyBtn.setAttribute("aria-label", "Copy message");
        copyBtn.addEventListener("click", async () => {
          try {
            await copyPlainText(msg.text);
            copyBtn.textContent = "Copied";
            setTimeout(() => { copyBtn.textContent = "Copy"; }, 1400);
          } catch {
            copyBtn.textContent = "Failed";
            setTimeout(() => { copyBtn.textContent = "Copy"; }, 1400);
          }
        });
        footer.appendChild(copyBtn);
      }
      wrap.appendChild(footer);
    } else if (usageText) {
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

  function messageFingerprint(m) {
    if (!m) return "";
    const txt = m.text || "";
    const thk = m.thinking || "";
    const tools = Array.isArray(m.tools) ? m.tools : [];
    let toolSig = String(tools.length);
    for (let i = 0; i < tools.length; i++) {
      const t = tools[i];
      toolSig += `,${t.id || i}:${t.name || ""}:${t.status || ""}:${(t.input || "").length}:${(t.output || "").length}:${(t.error || "").length}`;
    }
    const u = m.usage;
    const usageSig = u ? `${u.input_tokens || 0}/${u.output_tokens || 0}/${u.context_tokens || 0}` : "";
    return `${m.id || ""}|${m.role || ""}|${m.live ? 1 : 0}|${m.stop_reason || ""}|c${m.created_at || ""}|t${txt.length}:${txt.slice(-32)}|k${thk.length}:${thk.slice(-24)}|${toolSig}|${usageSig}`;
  }

  function computeMessagesRenderKey() {
    const msgs = state.messages || [];
    const n = msgs.length;
    const firstId = n > 0 ? (msgs[0].id || `${msgs[0].role}:${(msgs[0].text || "").length}`) : "";
    const tail1 = n >= 2 ? messageFingerprint(msgs[n - 2]) : "";
    const tail2 = n >= 1 ? messageFingerprint(msgs[n - 1]) : "";
    return `${state.activeId || ""}|${state.loadingSession ? 1 : 0}|${state.streaming ? 1 : 0}|${state.prefs.groupActivity ? 1 : 0}|${state.hasMoreMessages ? 1 : 0}|${state.nextBefore || 0}|${n}|${firstId}|${tail1}|${tail2}`;
  }

  function renderMessages(incremental = false) {
    if (state.viewingSubagentId) {
      state.lastRenderedKey = "";
      renderContextNotice();
      renderSubagentSwitcher();
      return;
    }
    const nextKey = computeMessagesRenderKey();
    if (incremental && nextKey === state.lastRenderedKey) {
      return;
    }
    if (incremental && hasActiveMessageSelection()) {
      return;
    }

    if (state.loadingSession && state.messages.length === 0) {
      state.lastRenderedKey = nextKey;
      el.messages.textContent = "";
      const empty = document.createElement("div");
      empty.className = "empty-state";
      const h2 = document.createElement("h2");
      h2.textContent = (state.activeSession && state.activeSession.title) || "Loading…";
      const p = document.createElement("p");
      p.textContent = "Loading conversation…";
      empty.append(h2, p);
      el.messages.appendChild(empty);
      updateLatestPill();
      return;
    }

    // Fast path for active-turn polling: if only the trailing live assistant bubble changed,
    // patch that single DOM node in place so mobile touch scrolling & text selection stay smooth.
    if (
      incremental &&
      state.streaming &&
      state.messages.length > 0 &&
      state.messages[state.messages.length - 1].role === "assistant"
    ) {
      const lastNode = el.messages.lastElementChild;
      if (lastNode && lastNode.classList.contains("msg-assistant") &&
          lastNode.dataset.liveFor === state.messages.at(-2)?.id && state.messages.at(-2)?.id) {
        const idx = state.messages.length - 1;
        const msg = state.messages[idx];
        const msgKey = msg.id || (msg.live ? "live" : `idx-${idx}`);
        const updated = buildMessageEl(msg, true, null, msgKey, Boolean(state.prefs.groupActivity));
        updated.dataset.liveFor = lastNode.dataset.liveFor;
        withScrollPreserved(() => {
          el.messages.replaceChild(updated, lastNode);
        });
        state.lastRenderedKey = nextKey;
        renderContextNotice();
        return;
      }
    }

    state.lastRenderedKey = nextKey;
    if (!state.activeSession && state.messages.length === 0) {
      el.messages.textContent = "";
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
      renderContextNotice();
      updateLatestPill();
      return;
    }

    if (state.messages.length === 0) {
      el.messages.textContent = "";
      const empty = document.createElement("div");
      empty.className = "empty-state";
      const h2 = document.createElement("h2");
      h2.textContent = state.activeSession.title || "Ready";
      const p = document.createElement("p");
      const projPath = sessionProjectPath(state.activeSession);
      const folderLabel = projPath ? basename(projPath) : "workspace";
      const wtLabel = state.activeSession.worktree_branch
        ? ` (worktree ${state.activeSession.worktree_branch})`
        : "";
      p.textContent = `Connected to ${state.activeSession.harness} in ${folderLabel}${wtLabel}. Send a message below to begin.`;
      if (state.activeSession.cwd) p.title = state.activeSession.cwd;
      empty.append(h2, p);
      el.messages.appendChild(empty);
      renderContextNotice();
      updateLatestPill();
      return;
    }

    const frag = document.createDocumentFragment();
    const loadMoreEl = buildLoadEarlierEl();
    if (loadMoreEl) frag.appendChild(loadMoreEl);
    const displayItems = groupDisplayItems(state.messages, state.streaming, state.prefs.groupActivity);
    for (let di = 0; di < displayItems.length; di++) {
      const item = displayItems[di];
      if (item.kind === "activity") {
        frag.appendChild(buildActivityGroupEl(item.items));
      } else {
        const i = item.index;
        const isLast = i === state.messages.length - 1;
        const streamingCursor = isLast && state.streaming && item.msg.role === "assistant";
        const nextMsg = i + 1 < state.messages.length ? state.messages[i + 1] : null;
        const msgKey = item.msg.id || (item.msg.live ? "live" : `idx-${i}`);
        const leading = item.leadingActivity || [];
        const node = buildMessageEl(item.msg, streamingCursor, nextMsg, msgKey, Boolean(item.compactTools), leading);
        if (streamingCursor && leading.length === 0 && state.messages[i - 1]?.id) {
          node.dataset.liveFor = state.messages[i - 1].id;
        }
        frag.appendChild(node);
      }
    }
    withScrollPreserved(() => {
      el.messages.replaceChildren(frag);
    });
    renderContextNotice();
  }

  async function loadEarlierMessages() {
    if (!state.activeId || !state.hasMoreMessages || state.loadingEarlier || state.nextBefore <= 0) return;
    const sessionId = state.activeId;
    const myToken = state.viewToken;
    const before = state.nextBefore;
    state.loadingEarlier = true;
    const existingBtn = document.getElementById("btn-load-earlier");
    if (existingBtn) {
      existingBtn.disabled = true;
      existingBtn.textContent = "Loading earlier messages…";
    }
    try {
      const res = await apiFetch(
        `/api/sessions/${encodeURIComponent(sessionId)}?limit=${MESSAGE_PAGE_SIZE}&before=${before}&min_prose=2`
      );
      if (myToken !== state.viewToken) return;
      if (!res.ok) {
        setStatus("Could not load earlier messages.", true);
        return;
      }
      const data = await res.json();
      if (myToken !== state.viewToken) return;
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

      // Full re-render keeps activity-group boundaries accurate across page boundaries.
      const savedFollow = state.followBottom;
      state.followBottom = false;
      renderMessages(false);
      const delta = el.messagesWrap.scrollHeight - prevScrollHeight;
      setScrollTopSafely(prevScrollTop + delta);
      state.followBottom = savedFollow && isNearBottom(24);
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

  function attachmentExt(item) {
    const src = String((item && (item.name || item.id || item.url)) || "").toLowerCase();
    const dot = src.lastIndexOf(".");
    return dot >= 0 ? src.slice(dot) : "";
  }

  function isImageAttachment(item) {
    if (!item) return false;
    const mime = String(item.mime || item.type || "").toLowerCase();
    if (mime.startsWith("image/")) return true;
    return [".png", ".jpg", ".jpeg", ".webp", ".gif"].includes(attachmentExt(item));
  }

  function isAllowedUploadFile(file) {
    if (!file) return false;
    const mime = String(file.type || "").toLowerCase();
    if (mime.startsWith("image/") || mime === "application/pdf") return true;
    const ext = attachmentExt({ name: file.name });
    return [".png", ".jpg", ".jpeg", ".webp", ".gif", ".pdf", ".csv", ".tsv", ".txt", ".md", ".json", ".xml", ".log"].includes(ext);
  }

  function attachmentBadge(item) {
    const ext = attachmentExt(item).replace(/^\./, "").toUpperCase();
    if (ext) return ext.slice(0, 4);
    const mime = String((item && item.mime) || "").toLowerCase();
    if (mime === "application/pdf") return "PDF";
    return "FILE";
  }

  function attachmentFallbackName(item) {
    const ext = attachmentExt(item);
    if (ext === ".pdf") return "PDF document";
    if (ext === ".csv") return "CSV file";
    return ext ? `${ext.slice(1).toUpperCase()} file` : "Attached file";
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
      if (isImageAttachment(img)) {
        chip.className = "attach-chip";
        const im = document.createElement("img");
        im.src = img.url;
        im.alt = img.name || "Pending image";
        chip.appendChild(im);
      } else {
        chip.className = "attach-chip is-file";
        chip.title = img.name || attachmentFallbackName(img);
        const badge = document.createElement("span");
        badge.className = "attach-file-badge";
        badge.textContent = attachmentBadge(img);
        const name = document.createElement("span");
        name.className = "attach-file-name";
        name.textContent = img.name || attachmentFallbackName(img);
        chip.append(badge, name);
      }
      const rm = document.createElement("button");
      rm.type = "button";
      rm.className = "attach-remove";
      rm.setAttribute("aria-label", `Remove ${img.name || "attachment"}`);
      rm.textContent = "×";
      rm.addEventListener("click", () => {
        state.pendingImages = state.pendingImages.filter((x) => x.id !== img.id);
        saveCurrentDraft();
        renderAttachments();
      });
      chip.appendChild(rm);
      el.attachmentStrip.appendChild(chip);
    }
  }

  // --- Per-session composer drafts ---
  function saveCurrentDraft(sessionId = state.activeId, immediate = false) {
    if (!sessionId) return;
    const text = el.promptInput.value;
    const images = state.pendingImages.slice();
    const pending = state.pendingSubmissions && state.pendingSubmissions.get(sessionId);
    if (!text && images.length === 0) {
      if (pending && !pending.userEdited && state.drafts.get(sessionId) === pending.draftRef) {
        return;
      }
      state.drafts.delete(sessionId);
    } else {
      state.drafts.set(sessionId, { text, images });
      if (pending) {
        pending.userEdited = true;
      }
    }
    persistStoredDrafts(state.drafts, immediate);
  }

  function restoreDraft(sessionId) {
    const draft = sessionId ? state.drafts.get(sessionId) : null;
    el.promptInput.value = draft && typeof draft.text === "string" ? draft.text : "";
    state.pendingImages = draft && Array.isArray(draft.images) ? draft.images.slice() : [];
    autoResizePrompt();
    renderAttachments();
  }

  function clearDraft(sessionId) {
    if (!sessionId) return;
    state.drafts.delete(sessionId);
    persistStoredDrafts(state.drafts, true);
  }

  function migrateDraft(oldId, newId) {
    if (!oldId || !newId || oldId === newId) return;
    if (state.drafts.has(oldId) && !state.drafts.has(newId)) {
      state.drafts.set(newId, state.drafts.get(oldId));
      state.drafts.delete(oldId);
      persistStoredDrafts(state.drafts, true);
    }
  }

  function clearAllDrafts() {
    state.drafts.clear();
    savedDrafts.clear();
    clearTimeout(draftPersistTimer);
    draftPersistTimer = null;
    try {
      localStorage.removeItem(DRAFTS_STORAGE_KEY);
    } catch {
      // Storage may be disabled.
    }
    el.promptInput.value = "";
    state.pendingImages = [];
    autoResizePrompt();
    renderAttachments();
  }

  // --- Antigravity subagents panel ---
  function isSubagentActiveStatus(status) {
    return status === "running" || status === "waiting";
  }

  function hasActiveSubagents(subs) {
    return Array.isArray(subs) && subs.some((s) => s && isSubagentActiveStatus(s.status));
  }

  function subagentStatusLabelText(status) {
    const st = String(status || "done").toLowerCase();
    if (st === "running") return "running";
    if (st === "waiting") return "waiting";
    if (st === "error") return "failed";
    if (st === "cancelled") return "cancelled";
    return "done";
  }

  function formatInactiveSubagentsLabel(items) {
    let done = 0;
    let cancelled = 0;
    let failed = 0;
    for (const s of items) {
      const st = String((s && s.status) || "done").toLowerCase();
      if (st === "error") failed += 1;
      else if (st === "cancelled") cancelled += 1;
      else done += 1;
    }
    const parts = [];
    if (done > 0) parts.push(`${done} done`);
    if (cancelled > 0) parts.push(`${cancelled} cancelled`);
    if (failed > 0) parts.push(`${failed} failed`);
    return parts.length > 0 ? parts.join(" · ") : "0 done";
  }

  function subagentSortRank(status) {
    if (status === "running") return 0;
    if (status === "waiting") return 1;
    if (status === "error") return 2;
    return 3;
  }

  function normalizeSubagents(raw) {
    if (!Array.isArray(raw)) return [];
    const now = Date.now();
    const mapped = raw.map((s) => {
      const elapsedSec = typeof s.elapsed_sec === "number" && Number.isFinite(s.elapsed_sec)
        ? Math.max(0, Math.floor(s.elapsed_sec))
        : 0;
      const anchorMs = isSubagentActiveStatus(s.status)
        ? (now - elapsedSec * 1000)
        : 0;
      return {
        ...s,
        elapsed_sec: elapsedSec,
        _anchorMs: anchorMs,
      };
    });
    mapped.sort((a, b) => {
      const ra = subagentSortRank(a.status);
      const rb = subagentSortRank(b.status);
      if (ra !== rb) return ra - rb;
      const ta = Date.parse(a.updated_at || a.started_at || "") || 0;
      const tb = Date.parse(b.updated_at || b.started_at || "") || 0;
      if (ta !== tb) return tb - ta;
      return String(a.id || "").localeCompare(String(b.id || ""));
    });
    return mapped;
  }

  function stopSubagentTimer() {
    if (state.subagentTimer) {
      clearInterval(state.subagentTimer);
      state.subagentTimer = null;
    }
  }

  function tickSubagentElapsed() {
    if (document.hidden) return;
    if (!hasActiveSubagents(state.subagents)) {
      stopSubagentTimer();
      return;
    }
    const now = Date.now();
    const nodes = el.subagentsList.querySelectorAll(".subagent-elapsed[data-anchor-ms]");
    nodes.forEach((node) => {
      const anchor = Number(node.dataset.anchorMs);
      if (Number.isFinite(anchor) && anchor > 0) {
        const sec = Math.max(0, Math.floor((now - anchor) / 1000));
        node.textContent = formatElapsed(sec);
      }
    });
  }

  const SUBAGENT_RECENT_MS = 5 * 60 * 1000;

  function latestUserMessageMs() {
    const msgs = state.messages || [];
    for (let i = msgs.length - 1; i >= 0; i--) {
      if (msgs[i] && msgs[i].role === "user" && msgs[i].created_at) {
        const ms = Date.parse(msgs[i].created_at);
        if (Number.isFinite(ms)) return ms;
      }
    }
    return 0;
  }

  function isSubagentRecent(sub, lastUserMs) {
    if (!sub) return false;
    if (isSubagentActiveStatus(sub.status)) return true;
    const rawTs = sub.updated_at || sub.started_at;
    if (!rawTs) return false;
    const tsMs = Date.parse(rawTs);
    if (!Number.isFinite(tsMs)) return false;
    if (Date.now() - tsMs > SUBAGENT_RECENT_MS) return false;
    // If a newer user turn started well after this subagent finished, treat it as historical.
    if (lastUserMs > 0 && lastUserMs > tsMs + 10000) return false;
    return true;
  }

  function shouldShowSubagentsDock(subs) {
    if (!Array.isArray(subs) || subs.length === 0) return false;
    const hasRunning = hasActiveSubagents(subs);
    if (hasRunning) return true;
    if (state.subagentsUserOpened) return true;
    if (state.subagentsDismissed) return false;
    if (state.subagentsSawRunningInView) return true;
    const lastUserMs = latestUserMessageMs();
    return subs.some((s) => isSubagentRecent(s, lastUserMs));
  }

  function setSubagents(raw) {
    const prevRunning = (state.subagents || []).filter((s) => isSubagentActiveStatus(s.status)).length;
    state.subagents = normalizeSubagents(raw);
    const nextRunning = state.subagents.filter((s) => isSubagentActiveStatus(s.status)).length;
    if (nextRunning > 0) {
      state.subagentsSawRunningInView = true;
      state.subagentsDismissed = false;
      if (!state.subagentsUserToggled) {
        // Auto-expand when subagents are running; keep open when they finish so results stay visible.
        state.subagentsExpanded = true;
      }
    }
    renderSubagents();
    renderSubagentSwitcher();
    if (state.viewingSubagentId) {
      const liveMatch = state.subagents.find((s) => s.id === state.viewingSubagentId);
      if (liveMatch) {
        state.subagentViewInfo = { ...(state.subagentViewInfo || {}), ...liveMatch };
      }
    }
    if (prevRunning !== nextRunning) {
      loadSessions();
    }
  }

  function stopSubagentViewPoll() {
    if (state.subagentViewPollTimer) {
      clearTimeout(state.subagentViewPollTimer);
      state.subagentViewPollTimer = null;
    }
  }

  function renderSubagentSwitcher() {
    if (!el.subagentSwitcher) return;
    const subs = (state.subagents || []).filter((s) => s && s.id);
    if (!state.activeSession || (subs.length === 0 && !state.viewingSubagentId)) {
      el.subagentSwitcher.hidden = true;
      el.subagentSwitcher.textContent = "";
      return;
    }
    el.subagentSwitcher.hidden = false;
    el.subagentSwitcher.textContent = "";

    const mainBtn = document.createElement("button");
    mainBtn.type = "button";
    mainBtn.className = "thread-tab" + (!state.viewingSubagentId ? " active" : "");
    mainBtn.dataset.thread = "main";
    mainBtn.setAttribute("aria-pressed", !state.viewingSubagentId ? "true" : "false");
    const mainDot = document.createElement("span");
    mainDot.className = "thread-tab-dot" + (state.streaming ? " running" : " done");
    mainDot.setAttribute("aria-hidden", "true");
    const mainLbl = document.createElement("span");
    mainLbl.className = "thread-tab-label";
    mainLbl.textContent = state.viewingSubagentId ? "← Main chat" : "Main chat";
    mainBtn.append(mainDot, mainLbl);
    mainBtn.addEventListener("click", () => {
      if (state.viewingSubagentId) closeSubagentView();
    });
    el.subagentSwitcher.appendChild(mainBtn);

    const buildSubPill = (sub) => {
      const isActive = state.viewingSubagentId === sub.id;
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "thread-tab" + (isActive ? " active" : "");
      btn.dataset.thread = sub.id;
      btn.setAttribute("aria-pressed", isActive ? "true" : "false");
      const st = String(sub.status || "done").toLowerCase();
      const stText = subagentStatusLabelText(st);
      const baseTitle = sub.role || sub.type_name || sub.id;
      btn.title = `${baseTitle} (${stText})`;
      btn.setAttribute("aria-label", `${baseTitle}, ${stText}`);
      const dot = document.createElement("span");
      const dotStatus = st === "running" || st === "waiting" || st === "error" || st === "cancelled" ? st : "done";
      dot.className = "thread-tab-dot " + dotStatus;
      dot.setAttribute("aria-hidden", "true");
      const lbl = document.createElement("span");
      lbl.className = "thread-tab-label";
      lbl.textContent = sub.role || sub.type_name || "Subagent";
      btn.append(dot, lbl);
      btn.addEventListener("click", () => {
        if (state.viewingSubagentId === sub.id) return;
        openSubagentView(sub.id);
      });
      return btn;
    };

    const activeSubs = subs.filter((s) => isSubagentActiveStatus(s.status));
    const inactiveSubs = subs.filter((s) => !isSubagentActiveStatus(s.status));
    const collapseInactive = inactiveSubs.length > 0 && (activeSubs.length > 0 || inactiveSubs.length > 2);

    for (const sub of activeSubs) {
      el.subagentSwitcher.appendChild(buildSubPill(sub));
    }

    if (!collapseInactive) {
      for (const sub of inactiveSubs) {
        el.subagentSwitcher.appendChild(buildSubPill(sub));
      }
      return;
    }

    // Keep the currently viewed finished subagent pinned as a visible pill even when Done is collapsed.
    const viewedInactive = !state.subagentSwitcherDoneExpanded && state.viewingSubagentId
      ? inactiveSubs.find((s) => s.id === state.viewingSubagentId)
      : null;
    if (viewedInactive) {
      el.subagentSwitcher.appendChild(buildSubPill(viewedInactive));
    }

    const hiddenInactive = viewedInactive
      ? inactiveSubs.filter((s) => s.id !== viewedInactive.id)
      : inactiveSubs;
    const hiddenCount = hiddenInactive.length;
    if (hiddenCount > 0 || state.subagentSwitcherDoneExpanded) {
      const pool = state.subagentSwitcherDoneExpanded ? inactiveSubs : hiddenInactive;
      const hasError = pool.some((s) => String(s.status || "").toLowerCase() === "error");
      const allCancelled = pool.length > 0 && pool.every((s) => String(s.status || "").toLowerCase() === "cancelled");
      const groupBtn = document.createElement("button");
      groupBtn.type = "button";
      groupBtn.className = "thread-tab thread-tab-group" + (state.subagentSwitcherDoneExpanded ? " expanded" : "");
      groupBtn.dataset.threadGroup = "done";
      groupBtn.setAttribute("aria-expanded", state.subagentSwitcherDoneExpanded ? "true" : "false");
      const gDot = document.createElement("span");
      gDot.className = "thread-tab-dot " + (hasError ? "error" : (allCancelled ? "cancelled" : "done"));
      gDot.setAttribute("aria-hidden", "true");
      const gLbl = document.createElement("span");
      gLbl.className = "thread-tab-label";
      const groupText = formatInactiveSubagentsLabel(pool);
      gLbl.textContent = state.subagentSwitcherDoneExpanded
        ? `${groupText} ▴`
        : `${groupText} ▾`;
      groupBtn.append(gDot, gLbl);
      groupBtn.addEventListener("click", () => {
        state.subagentSwitcherDoneExpanded = !state.subagentSwitcherDoneExpanded;
        renderSubagentSwitcher();
      });
      el.subagentSwitcher.appendChild(groupBtn);
    }

    if (state.subagentSwitcherDoneExpanded) {
      for (const sub of inactiveSubs) {
        el.subagentSwitcher.appendChild(buildSubPill(sub));
      }
    }
  }

  function renderSubagentMessages(incremental = false) {
    if (!state.viewingSubagentId) return;
    if (incremental && hasActiveMessageSelection()) return;

    const sub = state.subagentViewInfo || state.subagents.find((s) => s.id === state.viewingSubagentId) || { id: state.viewingSubagentId };
    const msgs = state.subagentViewMessages || [];
    const last = msgs.length > 0 ? msgs[msgs.length - 1] : null;
    const renderKey = [
      state.viewingSubagentId,
      state.subagentViewLoading ? "1" : "0",
      state.subagentViewError || "",
      sub.status || "",
      sub.current_activity || "",
      String(msgs.length),
      state.subagentViewHasMore ? "1" : "0",
      state.prefs.groupActivity ? "1" : "0",
      last ? messageFingerprint(last) : "",
    ].join("|");
    if (incremental && renderKey === state.subagentViewLastKey) return;
    state.subagentViewLastKey = renderKey;

    const frag = document.createDocumentFragment();
    const banner = document.createElement("div");
    banner.className = "subagent-view-banner";
    const meta = document.createElement("div");
    meta.className = "subagent-view-meta";
    const title = document.createElement("div");
    title.className = "subagent-view-title";
    title.textContent = `Subagent · ${sub.role || sub.type_name || sub.id}`;
    const subParts = [];
    if (sub.model) subParts.push(sub.model);
    if (sub.status) subParts.push(sub.status);
    if (sub.step_count > 0) subParts.push(`${sub.step_count} steps`);
    if (sub.current_activity && isSubagentActiveStatus(sub.status)) subParts.push(sub.current_activity);
    const subLine = document.createElement("div");
    subLine.className = "subagent-view-sub";
    subLine.textContent = subParts.join(" · ") || "Read-only subagent view (composer sends to main chat)";
    meta.append(title, subLine);

    const backBtn = document.createElement("button");
    backBtn.type = "button";
    backBtn.className = "subagent-back-btn";
    backBtn.textContent = "← Main chat";
    backBtn.addEventListener("click", () => closeSubagentView());
    banner.append(meta, backBtn);
    frag.appendChild(banner);

    if (state.subagentViewError) {
      const errDiv = document.createElement("div");
      errDiv.className = "empty-state";
      const p = document.createElement("p");
      p.textContent = state.subagentViewError;
      errDiv.appendChild(p);
      frag.appendChild(errDiv);
    } else if (state.subagentViewLoading && msgs.length === 0) {
      const ld = document.createElement("div");
      ld.className = "empty-state";
      const p = document.createElement("p");
      p.textContent = "Loading subagent conversation…";
      ld.appendChild(p);
      frag.appendChild(ld);
    } else if (msgs.length === 0) {
      const em = document.createElement("div");
      em.className = "empty-state";
      const p = document.createElement("p");
      p.textContent = isSubagentActiveStatus(sub.status)
        ? "Subagent is starting… updates appear automatically."
        : "No transcript messages recorded for this subagent yet.";
      em.appendChild(p);
      frag.appendChild(em);
    } else {
      if (state.subagentViewHasMore && state.subagentViewNextBefore > 0) {
        const moreWrap = document.createElement("div");
        moreWrap.className = "load-earlier-wrap";
        const moreBtn = document.createElement("button");
        moreBtn.type = "button";
        moreBtn.className = "btn btn-ghost btn-sm load-earlier-btn";
        moreBtn.textContent = `Load earlier (${state.subagentViewNextBefore} more)`;
        moreBtn.addEventListener("click", () => loadEarlierSubagentMessages());
        moreWrap.appendChild(moreBtn);
        frag.appendChild(moreWrap);
      }
      const displayItems = groupDisplayItems(msgs, isSubagentActiveStatus(sub.status), state.prefs.groupActivity);
      for (let di = 0; di < displayItems.length; di++) {
        const item = displayItems[di];
        if (item.kind === "activity") {
          frag.appendChild(buildActivityGroupEl(item.items));
        } else {
          const i = item.index;
          const isLast = i === msgs.length - 1;
          const streamingCursor = isLast && isSubagentActiveStatus(sub.status) && item.msg.role === "assistant";
          const nextMsg = i + 1 < msgs.length ? msgs[i + 1] : null;
          const msgKey = `sub:${state.viewingSubagentId}:${item.msg.id || `idx-${i}`}`;
          const leading = item.leadingActivity || [];
          frag.appendChild(buildMessageEl(item.msg, streamingCursor, nextMsg, msgKey, Boolean(item.compactTools), leading));
        }
      }
    }

    withScrollPreserved(() => {
      el.messages.replaceChildren(frag);
    });
  }

  async function fetchSubagentTranscript(subId, { poll = false, keepScroll = false } = {}) {
    if (!state.activeSession || !subId || state.viewingSubagentId !== subId) return;
    if (state.subagentViewAbort) {
      state.subagentViewAbort.abort();
      state.subagentViewAbort = null;
    }
    const ac = new AbortController();
    state.subagentViewAbort = ac;
    const seq = ++state.subagentViewSeq;
    const viewSeq = state.viewToken;
    const motherId = state.activeSession.id;

    try {
      const res = await apiFetch(
        `/api/sessions/${encodeURIComponent(motherId)}/subagents/${encodeURIComponent(subId)}?limit=${MESSAGE_PAGE_SIZE}&min_prose=3`,
        { signal: ac.signal }
      );
      if (seq !== state.subagentViewSeq || viewSeq !== state.viewToken || state.viewingSubagentId !== subId) return;
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        state.subagentViewLoading = false;
        state.subagentViewError = data.error || "Could not load subagent conversation.";
        renderSubagentMessages(false);
        return;
      }
      state.subagentViewLoading = false;
      state.subagentViewError = "";
      if (data.subagent) state.subagentViewInfo = data.subagent;
      state.subagentViewMessages = Array.isArray(data.messages) ? data.messages : [];
      state.subagentViewTotal = Number(data.total_messages || state.subagentViewMessages.length);
      state.subagentViewHasMore = Boolean(data.has_more);
      state.subagentViewNextBefore = Number(data.next_before || 0);
      renderSubagentSwitcher();
      renderSubagentMessages(poll);
      if (!keepScroll && !poll) {
        state.followBottom = true;
        scrollToBottom(true);
      }
      const st = state.subagentViewInfo && state.subagentViewInfo.status;
      if (isSubagentActiveStatus(st) && !document.hidden) {
        stopSubagentViewPoll();
        state.subagentViewPollTimer = setTimeout(() => {
          state.subagentViewPollTimer = null;
          if (state.viewingSubagentId === subId && viewSeq === state.viewToken && !document.hidden) {
            fetchSubagentTranscript(subId, { poll: true, keepScroll: true });
          }
        }, 2000);
      }
    } catch (err) {
      if (err && err.name === "AbortError") return;
      if (seq !== state.subagentViewSeq || viewSeq !== state.viewToken || state.viewingSubagentId !== subId) return;
      state.subagentViewLoading = false;
      if (!poll) {
        state.subagentViewError = formatFetchError(err, "Could not load subagent conversation.");
        renderSubagentMessages(false);
      }
    } finally {
      if (state.subagentViewAbort === ac) state.subagentViewAbort = null;
    }
  }

  async function loadEarlierSubagentMessages() {
    const subId = state.viewingSubagentId;
    if (!state.activeSession || !subId || !state.subagentViewHasMore || state.subagentViewNextBefore <= 0) return;
    const motherId = state.activeSession.id;
    const viewSeq = state.viewToken;
    const before = state.subagentViewNextBefore;
    try {
      const res = await apiFetch(
        `/api/sessions/${encodeURIComponent(motherId)}/subagents/${encodeURIComponent(subId)}?limit=${MESSAGE_PAGE_SIZE}&before=${before}&min_prose=2`
      );
      if (viewSeq !== state.viewToken || state.viewingSubagentId !== subId || !res.ok) return;
      const data = await res.json().catch(() => ({}));
      const older = Array.isArray(data.messages) ? data.messages : [];
      const prevH = el.messagesWrap.scrollHeight;
      const prevTop = el.messagesWrap.scrollTop;
      state.subagentViewMessages = older.concat(state.subagentViewMessages);
      state.subagentViewHasMore = Boolean(data.has_more);
      state.subagentViewNextBefore = Number(data.next_before || 0);
      state.subagentViewLastKey = "";
      state.followBottom = false;
      renderSubagentMessages(false);
      setScrollTopSafely(prevTop + (el.messagesWrap.scrollHeight - prevH));
      updateLatestPill();
    } catch {
      // ignore
    }
  }

  function openSubagentView(subId) {
    if (!state.activeSession || !subId) return;
    if (!state.viewingSubagentId) {
      state.motherScrollSnapshot = {
        scrollTop: el.messagesWrap.scrollTop,
        atBottom: state.followBottom,
      };
    }
    stopSubagentViewPoll();
    if (state.subagentViewAbort) {
      state.subagentViewAbort.abort();
      state.subagentViewAbort = null;
    }
    state.viewingSubagentId = subId;
    state.subagentViewInfo = state.subagents.find((s) => s.id === subId) || { id: subId };
    state.subagentViewMessages = [];
    state.subagentViewTotal = 0;
    state.subagentViewHasMore = false;
    state.subagentViewNextBefore = 0;
    state.subagentViewLoading = true;
    state.subagentViewError = "";
    state.subagentViewLastKey = "";
    // Tuck the bottom dock out of the way on narrow viewports so the transcript gets full height.
    if (window.innerWidth <= 820 && state.subagentsExpanded) {
      state.subagentsExpanded = false;
      state.subagentsUserToggled = true;
    }
    renderSubagentSwitcher();
    renderSubagents(true);
    renderSubagentMessages(false);
    fetchSubagentTranscript(subId, { poll: false, keepScroll: false });
  }

  function closeSubagentView({ skipScrollRestore = false } = {}) {
    if (!state.viewingSubagentId) return;
    stopSubagentViewPoll();
    if (state.subagentViewAbort) {
      state.subagentViewAbort.abort();
      state.subagentViewAbort = null;
    }
    state.subagentViewSeq++;
    state.viewingSubagentId = null;
    state.subagentViewInfo = null;
    state.subagentViewMessages = [];
    state.subagentViewTotal = 0;
    state.subagentViewHasMore = false;
    state.subagentViewNextBefore = 0;
    state.subagentViewLoading = false;
    state.subagentViewError = "";
    state.subagentViewLastKey = "";
    const snap = state.motherScrollSnapshot;
    state.motherScrollSnapshot = null;
    renderSubagentSwitcher();
    renderSubagents(true);
    state.lastRenderedKey = "";
    renderMessages(false);
    if (!skipScrollRestore && snap) {
      if (snap.atBottom) {
        state.followBottom = true;
        scrollToBottom(true);
      } else {
        state.followBottom = false;
        setScrollTopSafely(snap.scrollTop);
        updateLatestPill();
      }
    }
  }

  function renderSubagents(force = false) {
    const subs = state.subagents || [];
    if (subs.length === 0) {
      state.lastRenderedSubagentsKey = "";
      stopSubagentTimer();
      el.subagentsPanel.hidden = true;
      el.subagentsPanel.classList.remove("has-running");
      el.subagentsSummary.textContent = "";
      el.subagentsList.textContent = "";
      el.subagentsList.hidden = true;
      el.btnSubagentsToggle.setAttribute("aria-expanded", "false");
      if (el.btnSubagentsDismiss) el.btnSubagentsDismiss.hidden = true;
      if (el.btnSubtitleSubagents) {
        el.btnSubtitleSubagents.hidden = true;
        el.btnSubtitleSubagents.textContent = "";
        el.btnSubtitleSubagents.setAttribute("aria-expanded", "false");
      }
      return;
    }

    const runningCount = subs.filter((s) => isSubagentActiveStatus(s.status)).length;
    const showDock = shouldShowSubagentsDock(subs);

    // Keep a compact on-demand pill in the subtitle row whenever historical subagents are tucked away
    // (or when the user explicitly opened them from the header pill).
    if (el.btnSubtitleSubagents) {
      const showPill = !showDock || (state.subagentsUserOpened && runningCount === 0);
      el.btnSubtitleSubagents.hidden = !showPill;
      if (showPill) {
        el.btnSubtitleSubagents.textContent = subs.length === 1 ? "1 subagent" : `${subs.length} subagents`;
        el.btnSubtitleSubagents.setAttribute("aria-expanded", showDock ? "true" : "false");
        el.btnSubtitleSubagents.title = showDock ? "Hide past subagents" : "View past subagents";
      }
    }

    if (!showDock) {
      state.lastRenderedSubagentsKey = "";
      stopSubagentTimer();
      el.subagentsPanel.hidden = true;
      el.subagentsPanel.classList.remove("has-running");
      el.subagentsSummary.textContent = "";
      el.subagentsList.textContent = "";
      el.subagentsList.hidden = true;
      el.btnSubagentsToggle.setAttribute("aria-expanded", "false");
      if (el.btnSubagentsDismiss) el.btnSubagentsDismiss.hidden = true;
      return;
    }

    const subParts = [
      state.activeId || "",
      state.subagentsExpanded ? "1" : "0",
      state.subagentsDoneExpanded ? "1" : "0",
      runningCount === 0 ? "1" : "0",
      String(subs.length),
    ];
    for (let i = 0; i < subs.length; i++) {
      const s = subs[i];
      const tLen = Array.isArray(s.tools) ? s.tools.length : 0;
      const lastTool = tLen > 0 ? s.tools[tLen - 1] : null;
      subParts.push(
        `${s.id || ""}|${s.role || ""}|${s.type_name || ""}|${s.model || ""}|${s.status || ""}|` +
        `${s.step_count || 0}|${s.current_activity || ""}|p${(s.prompt || "").length}|` +
        `o${(s.latest_output || "").length}:${(s.latest_output || "").slice(-24)}|` +
        `e${(s.error || "").length}|t${tLen}:${lastTool ? `${lastTool.name}:${lastTool.status}` : ""}`
      );
    }
    const subKey = subParts.join("\n");
    if (!force && subKey === state.lastRenderedSubagentsKey) {
      return;
    }
    state.lastRenderedSubagentsKey = subKey;

    const activeRunningCount = subs.filter((s) => s.status === "running").length;
    const waitingCount = subs.filter((s) => s.status === "waiting").length;
    const errorCount = subs.filter((s) => s.status === "error").length;
    const cancelledCount = subs.filter((s) => s.status === "cancelled").length;
    const doneCount = Math.max(0, subs.length - activeRunningCount - waitingCount - errorCount - cancelledCount);

    const parts = [];
    if (activeRunningCount > 0) parts.push(`${activeRunningCount} running`);
    if (waitingCount > 0) parts.push(`${waitingCount} waiting`);
    if (doneCount > 0) parts.push(`${doneCount} done`);
    if (cancelledCount > 0) parts.push(`${cancelledCount} cancelled`);
    if (errorCount > 0) parts.push(`${errorCount} failed`);
    el.subagentsSummary.textContent = parts.join(" · ");

    el.subagentsPanel.hidden = false;
    el.subagentsPanel.classList.toggle("has-running", runningCount > 0);
    el.btnSubagentsToggle.setAttribute("aria-expanded", state.subagentsExpanded ? "true" : "false");
    el.subagentsList.hidden = !state.subagentsExpanded;
    if (el.btnSubagentsDismiss) {
      el.btnSubagentsDismiss.hidden = runningCount > 0;
    }

    if (runningCount > 0) {
      if (!state.subagentTimer && !document.hidden) {
        state.subagentTimer = setInterval(tickSubagentElapsed, 1000);
      }
    } else {
      stopSubagentTimer();
    }

    el.subagentsList.textContent = "";
    if (!state.subagentsExpanded) return;

    const now = Date.now();
    const frag = document.createDocumentFragment();
    const buildSubagentCard = (sub) => {
      const card = document.createElement("div");
      card.className = "subagent-card";
      card.dataset.status = sub.status || "done";
      card.dataset.subagentId = sub.id || "";

      const top = document.createElement("div");
      top.className = "subagent-card-top";

      const ident = document.createElement("div");
      ident.className = "subagent-card-ident";

      const dot = document.createElement("span");
      dot.className = "subagent-status-dot";
      dot.setAttribute("aria-hidden", "true");
      ident.appendChild(dot);

      const roleEl = document.createElement("span");
      roleEl.className = "subagent-role";
      roleEl.textContent = sub.role || sub.type_name || "Subagent";
      roleEl.title = sub.role || sub.id || "Subagent";
      ident.appendChild(roleEl);

      if (sub.type_name && sub.type_name !== sub.role) {
        const typePill = document.createElement("span");
        typePill.className = "subagent-pill";
        typePill.textContent = sub.type_name;
        ident.appendChild(typePill);
      }
      if (sub.model) {
        const modelPill = document.createElement("span");
        modelPill.className = "subagent-pill";
        modelPill.textContent = sub.model;
        ident.appendChild(modelPill);
      }
      if (sub.step_count > 0) {
        const stepPill = document.createElement("span");
        stepPill.className = "subagent-pill";
        stepPill.textContent = `${sub.step_count} ${sub.step_count === 1 ? "step" : "steps"}`;
        ident.appendChild(stepPill);
      }

      const right = document.createElement("div");
      right.className = "subagent-card-right";

      const stLabel = document.createElement("span");
      stLabel.className = "subagent-status-label";
      stLabel.textContent = subagentStatusLabelText(sub.status);
      right.appendChild(stLabel);

      const elapsedEl = document.createElement("span");
      elapsedEl.className = "subagent-elapsed";
      if (isSubagentActiveStatus(sub.status) && sub._anchorMs > 0) {
        elapsedEl.dataset.anchorMs = String(sub._anchorMs);
        elapsedEl.textContent = formatElapsed(Math.max(0, Math.floor((now - sub._anchorMs) / 1000)));
      } else {
        elapsedEl.textContent = formatElapsed(sub.elapsed_sec || 0);
      }
      right.appendChild(elapsedEl);

      if (!isSubagentActiveStatus(sub.status) && sub.updated_at) {
        const rel = formatRelative(sub.updated_at);
        if (rel) {
          const ageEl = document.createElement("span");
          ageEl.className = "subagent-age";
          ageEl.textContent = `· ${rel}`;
          right.appendChild(ageEl);
        }
      }

      if (sub.id) {
        const openBtn = document.createElement("button");
        openBtn.type = "button";
        const isViewing = state.viewingSubagentId === sub.id;
        openBtn.className = "subagent-open-btn" + (isViewing ? " viewing" : "");
        openBtn.textContent = isViewing ? "Viewing" : "View chat";
        openBtn.title = isViewing ? "Return to main chat" : "View subagent conversation";
        openBtn.addEventListener("click", (e) => {
          e.stopPropagation();
          if (state.viewingSubagentId === sub.id) closeSubagentView();
          else openSubagentView(sub.id);
        });
        right.appendChild(openBtn);
      }

      top.append(ident, right);
      card.appendChild(top);

      if (sub.current_activity) {
        const act = document.createElement("div");
        act.className = "subagent-activity";
        act.textContent = sub.current_activity;
        act.title = sub.current_activity;
        card.appendChild(act);
      }

      const hasExtra = Boolean(sub.prompt || sub.latest_output || sub.error || (sub.tools && sub.tools.length > 0));
      if (hasExtra) {
        const det = document.createElement("details");
        det.className = "subagent-details";
        const dKey = `subagent:${state.activeId || ""}:${sub.id}`;
        if (state.openDisclosures.has(dKey)) {
          det.open = true;
        }
        det.addEventListener("toggle", () => {
          if (det.open) state.openDisclosures.add(dKey);
          else state.openDisclosures.delete(dKey);
        });

        const sum = document.createElement("summary");
        sum.textContent = "Details";
        det.appendChild(sum);

        const body = document.createElement("div");
        body.className = "subagent-details-body";

        if (sub.prompt) {
          const wrap = document.createElement("div");
          const lbl = document.createElement("span");
          lbl.className = "subagent-detail-label";
          lbl.textContent = "Task";
          const txt = document.createElement("pre");
          txt.className = "subagent-detail-text";
          txt.textContent = sub.prompt;
          wrap.append(lbl, txt);
          body.appendChild(wrap);
        }

        if (sub.tools && sub.tools.length > 0) {
          const wrap = document.createElement("div");
          const lbl = document.createElement("span");
          lbl.className = "subagent-detail-label";
          lbl.textContent = "Recent tool calls";
          const ul = document.createElement("ul");
          ul.className = "subagent-tools-list";
          for (const t of sub.tools) {
            const li = document.createElement("li");
            li.className = "subagent-tool-row";
            const nameEl = document.createElement("span");
            nameEl.className = "subagent-tool-name";
            nameEl.textContent = formatToolDisplay(t.name, t.input) || t.name || "tool";
            const stEl = document.createElement("span");
            const stNorm = String(t.status || "").toLowerCase();
            stEl.className = "subagent-tool-status" + (isToolInProgress(stNorm) ? " running" : "");
            stEl.textContent = t.status || "done";
            li.append(nameEl, stEl);
            ul.appendChild(li);
          }
          wrap.append(lbl, ul);
          body.appendChild(wrap);
        }

        if (sub.latest_output) {
          const wrap = document.createElement("div");
          const lbl = document.createElement("span");
          lbl.className = "subagent-detail-label";
          lbl.textContent = "Latest output";
          const txt = document.createElement("pre");
          txt.className = "subagent-detail-text";
          txt.textContent = sub.latest_output;
          wrap.append(lbl, txt);
          body.appendChild(wrap);
        }

        if (sub.error) {
          const wrap = document.createElement("div");
          const lbl = document.createElement("span");
          lbl.className = "subagent-detail-label";
          lbl.textContent = "Error";
          const txt = document.createElement("pre");
          txt.className = "subagent-detail-text subagent-detail-error";
          txt.textContent = sub.error;
          wrap.append(lbl, txt);
          body.appendChild(wrap);
        }

        det.appendChild(body);
        card.appendChild(det);
      }

      return card;
    };

    const activeSubs = subs.filter((s) => isSubagentActiveStatus(s.status));
    const inactiveSubs = subs.filter((s) => !isSubagentActiveStatus(s.status));
    const groupInactive = inactiveSubs.length > 0 && (activeSubs.length > 0 || inactiveSubs.length > 2);

    for (const sub of activeSubs) {
      frag.appendChild(buildSubagentCard(sub));
    }

    if (!groupInactive) {
      for (const sub of inactiveSubs) {
        frag.appendChild(buildSubagentCard(sub));
      }
    } else {
      const doneGroup = document.createElement("details");
      doneGroup.className = "subagents-done-group";
      doneGroup.open = Boolean(state.subagentsDoneExpanded);
      const doneSum = document.createElement("summary");
      doneSum.className = "subagents-done-summary";
      const doneLeft = document.createElement("span");
      doneLeft.className = "subagents-done-left";
      const doneDot = document.createElement("span");
      const groupErrors = inactiveSubs.filter((s) => String(s.status || "").toLowerCase() === "error").length;
      const groupAllCancelled = inactiveSubs.length > 0 && inactiveSubs.every((s) => String(s.status || "").toLowerCase() === "cancelled");
      doneDot.className = "thread-tab-dot " + (groupErrors > 0 ? "error" : (groupAllCancelled ? "cancelled" : "done"));
      doneDot.setAttribute("aria-hidden", "true");
      const doneLabel = document.createElement("span");
      doneLabel.textContent = formatInactiveSubagentsLabel(inactiveSubs);
      doneLeft.append(doneDot, doneLabel);
      const doneToggleLbl = document.createElement("span");
      doneToggleLbl.className = "subagents-done-toggle";
      doneToggleLbl.textContent = doneGroup.open ? "Hide" : "Show";
      doneSum.append(doneLeft, doneToggleLbl);
      doneGroup.appendChild(doneSum);

      const doneBody = document.createElement("div");
      doneBody.className = "subagents-done-list";
      for (const sub of inactiveSubs) {
        doneBody.appendChild(buildSubagentCard(sub));
      }
      doneGroup.appendChild(doneBody);
      doneGroup.addEventListener("toggle", () => {
        state.subagentsDoneExpanded = doneGroup.open;
        doneToggleLbl.textContent = doneGroup.open ? "Hide" : "Show";
      });
      frag.appendChild(doneGroup);
    }
    el.subagentsList.appendChild(frag);
  }

  // --- Queued follow-up messages UI ---
  function setQueuedMessages(items) {
    state.queuedMessages = Array.isArray(items) ? items.slice() : [];
    const present = new Set(state.queuedMessages.map((x) => x && x.id));
    if (state.editingQueueId && !present.has(state.editingQueueId)) {
      state.editingQueueId = null;
      state.editingQueueDraft = "";
      state.savingQueueId = null;
    }
    for (const rid of Array.from(state.removingQueueIds)) {
      if (!present.has(rid)) state.removingQueueIds.delete(rid);
    }
    if (!state.queuedMessages.length && state.activeSession) state.activeSession.queue_paused = false;
    renderQueueStrip();
  }

  function computeQueueRenderKey(items) {
    const paused = Boolean(!state.streaming || state.stops.has(state.activeId) || state.activeSession?.queue_paused);
    const canDrain = Boolean(!state.streaming && state.activeSession && !state.stops.has(state.activeId));
    const parts = [
      state.activeId || "",
      state.streaming ? "1" : "0",
      paused ? "1" : "0",
      canDrain ? "1" : "0",
      state.drainingQueue ? "1" : "0",
      state.editingQueueId || "",
      state.savingQueueId || "",
      Array.from(state.removingQueueIds).sort().join(","),
    ];
    for (let i = 0; i < items.length; i++) {
      const q = items[i];
      parts.push(`${q.id}|${q.text || ""}|${(q.images && q.images.length) || 0}`);
    }
    return parts.join("\n");
  }

  function renderQueueStrip(force = false) {
    const items = state.queuedMessages || [];
    const key = computeQueueRenderKey(items);
    if (!force && key === state.lastRenderedQueueKey) {
      return;
    }
    // Never destroy an active inline edit textarea on background polling/streaming updates.
    if (!force && state.editingQueueId && el.queueStrip.querySelector(".queue-edit-input")) {
      const stillPresent = items.some((x) => x && x.id === state.editingQueueId);
      if (stillPresent) {
        state.lastRenderedQueueKey = key;
        return;
      }
    }
    const prevEditingEl = el.queueStrip.querySelector(".queue-edit-input");
    const shouldFocusEdit = Boolean(state.editingQueueId) && (!prevEditingEl || prevEditingEl.dataset.queueId !== state.editingQueueId);
    state.lastRenderedQueueKey = key;

    el.queueStrip.textContent = "";
    el.queueStrip.classList.toggle("editing", Boolean(state.editingQueueId));
    if (items.length === 0) {
      el.queueStrip.hidden = true;
      return;
    }
    el.queueStrip.hidden = false;

    const header = document.createElement("div");
    header.className = "queue-strip-header";
    const title = document.createElement("span");
    title.textContent = state.streaming && !state.stops.has(state.activeId) && !state.activeSession?.queue_paused
      ? `Queued (${items.length}) — sends when current turn finishes`
      : `Queued (${items.length}) — paused`;
    header.appendChild(title);

    const canDrain = Boolean(!state.streaming && state.activeSession && !state.stops.has(state.activeId));
    if (canDrain) {
      const drainBtn = document.createElement("button");
      drainBtn.type = "button";
      drainBtn.className = "btn btn-primary btn-queue-drain";
      drainBtn.disabled = state.drainingQueue || Boolean(state.editingQueueId);
      drainBtn.textContent = state.drainingQueue ? "Sending…" : "Send now";
      keepComposerFocusOnTap(drainBtn);
      drainBtn.addEventListener("click", drainQueuedMessages);
      header.appendChild(drainBtn);
    }
    el.queueStrip.appendChild(header);

    const list = document.createElement("div");
    list.className = "queue-strip-items";
    let focusEditEl = null;
    for (let i = 0; i < items.length; i++) {
      const q = items[i];
      const row = document.createElement("div");
      row.className = "queue-item";
      row.dataset.queueId = q.id;

      if (state.editingQueueId === q.id) {
        row.classList.add("editing");
        const saving = state.savingQueueId === q.id;

        const editInput = document.createElement("textarea");
        editInput.className = "queue-edit-input";
        editInput.dataset.queueId = q.id;
        editInput.rows = 2;
        editInput.value = state.editingQueueDraft !== "" ? state.editingQueueDraft : (q.text || "");
        editInput.disabled = saving;
        editInput.setAttribute("aria-label", "Edit queued message");
        editInput.placeholder = "Edit queued message…";
        editInput.addEventListener("input", () => {
          state.editingQueueDraft = editInput.value;
        });

        const actions = document.createElement("div");
        actions.className = "queue-edit-actions";

        const cancelEditBtn = document.createElement("button");
        cancelEditBtn.type = "button";
        cancelEditBtn.className = "btn btn-ghost btn-sm queue-edit-cancel";
        cancelEditBtn.disabled = saving;
        cancelEditBtn.textContent = "Cancel";
        cancelEditBtn.addEventListener("click", () => {
          state.editingQueueId = null;
          state.editingQueueDraft = "";
          renderQueueStrip(true);
        });

        const saveEditBtn = document.createElement("button");
        saveEditBtn.type = "button";
        saveEditBtn.className = "btn btn-primary btn-sm queue-edit-save";
        saveEditBtn.disabled = saving;
        saveEditBtn.textContent = saving ? "Saving…" : "Save";
        const submitEdit = () => updateQueuedMessage(q.id, editInput.value, q);
        saveEditBtn.addEventListener("click", submitEdit);

        editInput.addEventListener("keydown", (e) => {
          if (e.key === "Escape") {
            e.preventDefault();
            e.stopPropagation();
            if (!saving) {
              state.editingQueueId = null;
              state.editingQueueDraft = "";
              renderQueueStrip(true);
            }
          } else if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
            e.preventDefault();
            submitEdit();
          }
        });

        actions.append(cancelEditBtn, saveEditBtn);
        row.append(editInput, actions);
        list.appendChild(row);
        if (shouldFocusEdit) focusEditEl = editInput;
        continue;
      }

      const removing = state.removingQueueIds.has(q.id);
      const left = document.createElement("div");
      left.className = "queue-item-left";

      const idx = document.createElement("span");
      idx.className = "queue-item-idx";
      idx.textContent = `#${i + 1}`;
      left.appendChild(idx);

      const textEl = document.createElement("span");
      textEl.className = "queue-item-text";
      textEl.textContent = q.text || "(image attachment)";
      textEl.title = q.text || "(image attachment)";
      left.appendChild(textEl);

      if (q.images && q.images.length > 0) {
        const imgBadge = document.createElement("span");
        imgBadge.className = "queue-item-badge";
        imgBadge.textContent = q.images.length === 1 ? "1 image" : `${q.images.length} images`;
        left.appendChild(imgBadge);
      }

      const actions = document.createElement("div");
      actions.className = "queue-item-actions";

      const editBtn = document.createElement("button");
      editBtn.type = "button";
      editBtn.className = "queue-item-edit";
      editBtn.disabled = removing;
      editBtn.setAttribute("aria-label", "Edit queued message");
      editBtn.title = "Edit queued message";
      editBtn.textContent = "Edit";
      keepComposerFocusOnTap(editBtn);
      editBtn.addEventListener("click", () => {
        state.editingQueueId = q.id;
        state.editingQueueDraft = q.text || "";
        renderQueueStrip(true);
      });

      const rm = document.createElement("button");
      rm.type = "button";
      rm.className = "queue-item-remove";
      rm.disabled = removing;
      rm.setAttribute("aria-label", "Cancel queued message");
      rm.title = "Cancel queued message";
      rm.textContent = removing ? "…" : "×";
      keepComposerFocusOnTap(rm);
      rm.addEventListener("click", () => removeQueuedMessage(q.id));

      actions.append(editBtn, rm);
      row.append(left, actions);
      list.appendChild(row);
    }
    el.queueStrip.appendChild(list);
    if (focusEditEl) {
      focusEditEl.focus();
      const len = focusEditEl.value.length;
      try { focusEditEl.setSelectionRange(len, len); } catch { /* ignore */ }
    }
  }

  function currentDraftKey() {
    return state.activeId || NEW_DRAFT_KEY;
  }

  function isUploadPendingForCurrent() {
    return (state.pendingUploads.get(currentDraftKey()) || 0) > 0;
  }

  function syncComposerAvailability() {
    if (el.btnSend) {
      el.btnSend.disabled = Boolean(
        state.loadingSession ||
        state.stops.get(state.activeId)?.sending ||
        isUploadPendingForCurrent()
      );
    }
  }

  function setStreaming(active) {
    state.streaming = active;
    // A correction submitted during Stop is the next turn, never a queue item.
    const stopping = state.stops.get(state.activeId);
    const queue = active && !stopping;
    if (el.composerRow) {
      el.composerRow.classList.toggle("streaming-mode", queue);
    }
    el.btnSend.hidden = false;
    el.btnSend.textContent = stopping?.sending ? "Waiting…" : queue ? "Queue" : "Send";
    el.btnSend.classList.toggle("queue-mode", queue);
    el.btnSend.setAttribute("aria-label", queue ? "Queue follow-up message" : "Send message");
    el.promptInput.placeholder = queue ? "Queue a follow-up message…" : "Message...";
    el.btnStop.hidden = !queue;
    syncComposerAvailability();
    renderQueueStrip();
    if (!active) {
      maybeApplyPendingReload();
    }
  }

  let promptResizeRaf = 0;

  function autoResizePrompt() {
    if (promptResizeRaf) {
      cancelAnimationFrame(promptResizeRaf);
      promptResizeRaf = 0;
    }
    const input = el.promptInput;
    const row = el.composerRow;
    const prevHeightStyle = input.style.height;

    if (!input.value) {
      if (!prevHeightStyle) return;
      withScrollPreserved(() => {
        input.style.height = "";
      });
      return;
    }

    const maxH = (window.innerWidth <= 820 && el.app.classList.contains("keyboard-open")) ? 104 : 180;
    const prevRowHeight = row ? row.offsetHeight : 0;
    // Hold .composer-row at its current height during the height="auto" probe so
    // measuring scrollHeight never collapses .composer-bar and clamps #messages-wrap.scrollTop.
    if (row && prevRowHeight > 0) {
      row.style.minHeight = prevRowHeight + "px";
    }
    try {
      input.style.height = "auto";
      const nextHeightStyle = Math.min(input.scrollHeight, maxH) + "px";
      if (row && prevRowHeight > 0 && nextHeightStyle === prevHeightStyle) {
        input.style.height = prevHeightStyle;
        return;
      }
      withScrollPreserved(() => {
        input.style.height = nextHeightStyle;
        if (row) row.style.minHeight = "";
      });
    } finally {
      if (row) row.style.minHeight = "";
    }
  }

  function scheduleAutoResizePrompt() {
    if (!el.promptInput.value) {
      autoResizePrompt();
      return;
    }
    if (promptResizeRaf) return;
    promptResizeRaf = requestAnimationFrame(() => {
      promptResizeRaf = 0;
      autoResizePrompt();
    });
  }

  let metaLoadedAt = 0;
  async function loadMeta(signal) {
    const controller = new AbortController();
    const onAbort = () => controller.abort();
    if (signal) {
      if (signal.aborted) {
        controller.abort();
      } else {
        signal.addEventListener("abort", onAbort, { once: true });
      }
    }
    const timer = setTimeout(() => controller.abort(), 12000);
    try {
      const metaRes = await apiFetch("/api/meta", { signal: controller.signal });
      if (metaRes.ok) {
        state.meta = await metaRes.json();
        metaLoadedAt = Date.now();
        if (state.meta.host) state.host = String(state.meta.host);
        if (state.meta.version) state.version = String(state.meta.version);
        state.devices = Array.isArray(state.meta.devices) ? state.meta.devices : [];
        renderDeviceControls();
        renderVersionInfo();
        const avail = (state.meta.harnesses || []).find((h) => h.available);
        if (avail && !getHarnessMeta(state.selectedHarness)?.available) state.selectedHarness = avail.id;
        if (state.activeSession) renderHeader();
        return true;
      }
      return false;
    } finally {
      clearTimeout(timer);
      if (signal) signal.removeEventListener("abort", onAbort);
    }
  }

  // --- Data loading ---
  const BOOTSTRAP_RETRY_DELAYS_MS = [1500, 3000, 5000];
  let bootstrapping = false;
  let bootstrapController = null;
  let bootstrapStartedAt = 0;
  let bootstrapRetryTimer = null;
  let bootstrapRetryCount = 0;

  function clearBootstrapRetry() {
    if (bootstrapRetryTimer) {
      clearTimeout(bootstrapRetryTimer);
      bootstrapRetryTimer = null;
    }
  }

  function scheduleBootstrapRetry() {
    clearBootstrapRetry();
    if (document.hidden || state.authInfo.authenticated) return;
    if (bootstrapRetryCount >= BOOTSTRAP_RETRY_DELAYS_MS.length) {
      setStatus("Could not reach mbx-web — tap Refresh or return to retry.", true);
      return;
    }
    const delay = BOOTSTRAP_RETRY_DELAYS_MS[bootstrapRetryCount++];
    bootstrapRetryTimer = setTimeout(() => {
      bootstrapRetryTimer = null;
      if (!document.hidden && !state.authInfo.authenticated) {
        bootstrap();
      }
    }, delay);
  }

  async function bootstrap(force = false) {
    clearBootstrapRetry();
    if (bootstrapping) {
      if (!force || !bootstrapController) return;
      bootstrapController.abort();
      bootstrapController = null;
      bootstrapping = false;
    }
    const controller = new AbortController();
    bootstrapController = controller;
    bootstrapStartedAt = Date.now();
    bootstrapping = true;
    try {
      const authRes = await fetchAuthInfo(controller.signal);
      if (bootstrapController !== controller) return;
      if (!authRes.ok) {
        if (!controller.signal.aborted) {
          setStatus(
            authRes.timedOut
              ? "Timed out connecting to mbx-web — retrying…"
              : "Could not reach mbx-web — retrying…",
            true
          );
          scheduleBootstrapRetry();
        }
        return;
      }
      bootstrapRetryCount = 0;
      if (!state.authInfo.authenticated) {
        await showAuth("", controller.signal);
        return;
      }
      // Start metadata and session list in parallel so opening a conversation never waits on CLI model discovery.
      const metaPromise = loadMeta(controller.signal).catch(() => false);
      // Clean transient auth query parameters once signed in.
      const q = currentAuthQuery();
      if (q.local || q.loggedOut || q.authError) {
        window.history.replaceState({}, "", window.location.pathname);
      }
      await loadSessions(force);
      if (bootstrapController !== controller) return;
      let reopenId = "";
      try {
        reopenId = String(sessionStorage.getItem(REOPEN_SESSION_KEY) || "").trim();
        if (reopenId) sessionStorage.removeItem(REOPEN_SESSION_KEY);
      } catch {
        reopenId = "";
      }
      if (reopenId && state.sessions.some((s) => s.id === reopenId)) {
        selectSession(reopenId);
      }
      await metaPromise;
    } catch (err) {
      if (bootstrapController === controller && err && err.message !== "Authentication required" && err.name !== "AbortError") {
        setStatus(formatFetchError(err, "Could not connect to mbx-web."), true);
        scheduleBootstrapRetry();
      }
    } finally {
      if (bootstrapController === controller) {
        bootstrapController = null;
        bootstrapping = false;
      }
    }
  }

  function stopSessionsRefresh() {
    if (state.sessionsRefreshTimer) {
      clearTimeout(state.sessionsRefreshTimer);
      state.sessionsRefreshTimer = null;
    }
  }

  function scheduleSessionsRefresh() {
    stopSessionsRefresh();
    if (document.hidden || !state.authInfo.authenticated) return;
    const anyRunning = (state.sessions || []).some(isSessionRunning) || state.streaming;
    const delayMs = anyRunning ? 5000 : 30000;
    state.sessionsRefreshTimer = setTimeout(() => {
      state.sessionsRefreshTimer = null;
      if (!document.hidden && state.authInfo.authenticated) {
        loadSessions();
      }
    }, delayMs);
  }

  async function loadSessions(force = false) {
    if (state.sessionsController) {
      if (!force) return;
      state.sessionsController.abort();
    }
    const controller = new AbortController();
    state.sessionsController = controller;
    let timedOut = false;
    const timeout = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, 15000);
    const seq = ++state.sessionsLoadSeq;
    try {
      const res = await apiFetch("/api/sessions", { signal: controller.signal });
      if (seq !== state.sessionsLoadSeq) return;
      if (!res.ok) {
        setStatus("Could not refresh conversations.", true);
        return;
      }
      const data = await res.json();
      if (seq !== state.sessionsLoadSeq) return;
      const nextSessions = data.sessions || [];
      recordSessionTransitions(state.sessions, nextSessions);
      state.sessions = nextSessions;
      renderSessions();
      refreshSelectedActivity(true);
    } catch (err) {
      if (seq !== state.sessionsLoadSeq) return;
      if (err && err.message !== "Authentication required") {
        if (timedOut) {
          setStatus("Timed out refreshing conversations — retrying…", true);
        } else if (err.name !== "AbortError") {
          setStatus(formatFetchError(err, "Could not refresh conversations."), true);
        }
      }
    } finally {
      clearTimeout(timeout);
      if (state.sessionsController === controller) {
        state.sessionsController = null;
        scheduleSessionsRefresh();
      }
    }
  }

  function stopPoll() {
    if (state.pollTimer) {
      clearTimeout(state.pollTimer);
      state.pollTimer = null;
    }
  }

  function detachStream() {
    state.streamStart = null;
    if (state.detachActiveStream) {
      const fn = state.detachActiveStream;
      state.detachActiveStream = null;
      state.streamAbort = null;
      state.streamSessionId = null;
      fn();
    } else if (state.streamAbort) {
      const ac = state.streamAbort;
      state.streamAbort = null;
      state.streamSessionId = null;
      ac.abort();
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

  function beginViewTransition(nextId, opts = {}) {
    cancelCreate();
    if (!opts.skipCacheSnapshot && state.activeId && state.activeId !== nextId) {
      snapshotCurrentSessionView(state.activeId);
    }
    if (state.activeId && el.messagesWrap && state.messages.length > 0) {
      state.scrollPositions.set(state.activeId, {
        atBottom: state.followBottom || isNearBottom(),
        scrollTop: el.messagesWrap.scrollTop,
      });
    }
    if (!opts.skipSaveDraft && state.activeId) {
      saveCurrentDraft(state.activeId, true);
    }
    if (voice.dictating) stopDictation();
    closeComposerPalette();
    clearTimeout(state.selectRetryTimer);
    state.selectRetryTimer = null;
    state.selectRetryCount = 0;
    state.selectLoadFailed = false;
    const myToken = ++state.viewToken;
    detachStream();
    stopPoll();
    cancelRecovery();
    if (state.selectAbort) {
      state.selectAbort.abort();
      state.selectAbort = null;
    }
    stopLiveRun();
    stopSubagentTimer();
    stopSubagentViewPoll();
    if (state.subagentViewAbort) {
      state.subagentViewAbort.abort();
      state.subagentViewAbort = null;
    }
    state.subagentViewSeq++;
    state.viewingSubagentId = null;
    state.subagentViewInfo = null;
    state.subagentViewMessages = [];
    state.subagentViewTotal = 0;
    state.subagentViewHasMore = false;
    state.subagentViewNextBefore = 0;
    state.subagentViewLoading = false;
    state.subagentViewError = "";
    state.subagentViewLastKey = "";
    state.motherScrollSnapshot = null;
    state.loadingEarlier = false;
    state.loadingSession = Boolean(opts.loading && nextId);
    state.turnId = "";
    state.activeId = nextId || null;
    const previewSession = opts.session !== undefined
      ? opts.session
      : (nextId ? (state.sessions.find((s) => s.id === nextId) || null) : null);
    state.activeSession = previewSession ? { ...previewSession } : null;
    state.messages = [];
    state.totalMessages = 0;
    state.hasMoreMessages = false;
    state.nextBefore = 0;
    state.lastRenderedKey = "";
    state.lastRenderedSubagentsKey = "";
    state.subagentsUserToggled = false;
    state.subagentsUserOpened = false;
    state.subagentsDismissed = false;
    state.subagentsSawRunningInView = false;
    state.subagentsExpanded = false;
    state.subagentsDoneExpanded = false;
    state.subagentSwitcherDoneExpanded = false;
    state.subagents = [];
    state.queuedMessages = [];
    state.editingQueueId = null;
    state.editingQueueDraft = "";
    state.savingQueueId = null;
    state.removingQueueIds.clear();
    state.lastRenderedQueueKey = "";
    syncModelSwitchBaseline(state.activeSession);
    setStreaming(false);
    setStatus("");
    if (!opts.skipRestoreDraft) {
      restoreDraft(nextId || null);
    }
    renderHeader();
    renderSubagents(true);
    renderSubagentSwitcher();
    renderQueueStrip();
    renderMessages();
    return myToken;
  }

  function buildMessagesWithActiveRun(data) {
    const serverMsgs = Array.isArray(data.messages) ? data.messages.slice() : [];
    if (data.active) {
      const ar = data.active_run || null;
      state.turnId = ar?.turn_id || "";
      serverMsgs.push({
        role: "assistant",
        text: (ar && ar.text) || "",
        thinking: (ar && ar.thinking) || "",
        tools: (ar && Array.isArray(ar.tools)) ? ar.tools : [],
        usage: (ar && ar.usage) || null,
        live: true,
      });
      const parsedStart = parseTimestampMs(ar && ar.started_at);
      const elapsedSec = ar && typeof ar.elapsed_sec === "number" ? Math.max(0, ar.elapsed_sec) : 0;
      const startedAtMs = parsedStart
        ? Math.min(Date.now(), parsedStart)
        : (ar
          ? (Date.now() - elapsedSec * 1000)
          : (state.liveRun ? state.liveRun.startedAtMs : Date.now()));
      startLiveRun({
        startedAtMs,
        phase: (ar && ar.phase) || "starting",
        currentTool: (ar && ar.current_tool) || "",
      });
    } else {
      stopLiveRun();
    }
    return serverMsgs;
  }

  function parseTimestampMs(iso) {
    if (!iso) return 0;
    const ms = Date.parse(iso);
    return Number.isFinite(ms) && ms > 0 ? ms : 0;
  }

  function reconcileCachedSessionView(cachedData, listSess) {
    if (!cachedData || !cachedData.session || !listSess) return cachedData;
    const act = listSess.activity || null;
    if (!listSess.active) {
      if (!cachedData.active) return cachedData;
      return {
        ...cachedData,
        session: { ...cachedData.session, active: false, activity: null },
        active: false,
        active_run: null,
      };
    }
    const baseAr = cachedData.active_run ? { ...cachedData.active_run } : {};
    const actStart = parseTimestampMs((act && act.started_at) || listSess.active_at);
    const cachedStart = parseTimestampMs(baseAr.started_at);
    if (actStart && (!cachedStart || actStart < cachedStart)) {
      baseAr.started_at = new Date(actStart).toISOString();
    } else if (!cachedStart && act && typeof act.elapsed_sec === "number") {
      baseAr.started_at = new Date(Date.now() - Math.max(0, act.elapsed_sec) * 1000).toISOString();
    }
    if (act) {
      if (typeof act.elapsed_sec === "number") {
        baseAr.elapsed_sec = Math.max(0, act.elapsed_sec);
      }
      if (act.phase && (!baseAr.phase || baseAr.phase === "starting" || act.phase !== "starting")) {
        baseAr.phase = act.phase;
        if (act.phase === "tool") {
          if (act.current_tool && (!baseAr.current_tool || !baseAr.current_tool.startsWith(act.current_tool))) {
            baseAr.current_tool = act.current_tool;
          }
        } else {
          baseAr.current_tool = "";
        }
      }
    }
    return {
      ...cachedData,
      session: { ...cachedData.session, active: true, activity: act || cachedData.session.activity || null },
      active: true,
      active_run: baseAr,
    };
  }

  function cacheSessionView(id, data) {
    if (!id || !data || !data.session) return;
    state.sessionViewCache.delete(id);
    state.sessionViewCache.set(id, data);
    if (data.session.id && data.session.id !== id) {
      state.sessionViewCache.delete(data.session.id);
      state.sessionViewCache.set(data.session.id, data);
    }
    while (state.sessionViewCache.size > 12) {
      const oldestKey = state.sessionViewCache.keys().next().value;
      if (oldestKey === undefined) break;
      state.sessionViewCache.delete(oldestKey);
    }
  }

  function snapshotCurrentSessionView(overrideId = "") {
    const id = overrideId || state.activeId;
    if (!id || !state.activeSession || state.loadingSession) return;
    const baseMsgs = [];
    let liveAssistant = null;
    for (const m of state.messages) {
      if (!m) continue;
      if (m.live) {
        liveAssistant = m;
        continue;
      }
      baseMsgs.push({ ...m });
    }
    const isActive = Boolean(state.streaming || state.activeSession.active);
    const snap = {
      session: { ...state.activeSession, id: state.activeSession.id || id, active: isActive },
      messages: baseMsgs,
      active: isActive,
      total_messages: Math.max(state.totalMessages || 0, baseMsgs.length),
      has_more: Boolean(state.hasMoreMessages),
      next_before: state.nextBefore || 0,
      queued_messages: Array.isArray(state.queuedMessages) ? state.queuedMessages.slice() : [],
      subagents: Array.isArray(state.subagents) ? state.subagents.slice() : [],
    };
    if (isActive && liveAssistant) {
      const startedAtMs = state.liveRun ? state.liveRun.startedAtMs : Date.now();
      snap.active_run = {
        turn_id: state.turnId || "",
        started_at: new Date(startedAtMs).toISOString(),
        phase: (state.liveRun && state.liveRun.phase) || "starting",
        current_tool: (state.liveRun && state.liveRun.currentTool) || "",
        elapsed_sec: Math.max(0, Math.floor((Date.now() - startedAtMs) / 1000)),
        text: liveAssistant.text || "",
        thinking: liveAssistant.thinking || "",
        tools: Array.isArray(liveAssistant.tools) ? liveAssistant.tools.slice() : [],
        usage: liveAssistant.usage || null,
      };
    }
    cacheSessionView(id, snap);
  }

  async function selectSession(id, keepScroll = false) {
    if (!id) return;
    let viewSeq;
    let paintedFromCache = false;
    const rawCachedData = !keepScroll ? state.sessionViewCache.get(id) : null;
    const listSess = !keepScroll ? (state.sessions.find((s) => s.id === id) || null) : null;
    const cachedData = rawCachedData ? reconcileCachedSessionView(rawCachedData, listSess) : null;
    if (keepScroll) {
      if (state.activeId && id !== state.activeId) return;
      stopPoll();
      if (state.selectAbort) {
        state.selectAbort.abort();
        state.selectAbort = null;
      }
      viewSeq = state.viewToken;
    } else {
      viewSeq = beginViewTransition(id, { loading: !cachedData });
      if (cachedData && cachedData.session) {
        paintedFromCache = true;
        state.activeSession = mergeSelection(cachedData.session, selectionRevision);
        state.activeSession.active = Boolean(cachedData.active);
        syncModelSwitchBaseline(state.activeSession);
        state.totalMessages = typeof cachedData.total_messages === "number" ? cachedData.total_messages : (cachedData.messages || []).length;
        state.hasMoreMessages = Boolean(cachedData.has_more);
        state.nextBefore = typeof cachedData.next_before === "number" ? cachedData.next_before : 0;
        setQueuedMessages(cachedData.queued_messages || []);
        state.messages = cachedData.active ? buildMessagesWithActiveRun(cachedData) : (cachedData.messages || []);
        setStreaming(Boolean(cachedData.active));
        const cachedSubs = Array.isArray(cachedData.subagents) ? cachedData.subagents : [];
        setSubagents(cachedSubs);
        syncComposerAvailability();
        renderHeader();
        const savedScroll = state.scrollPositions.get(id);
        state.followBottom = !savedScroll || savedScroll.atBottom;
        renderMessages(false);
        if (savedScroll && !savedScroll.atBottom) {
          setScrollTopSafely(savedScroll.scrollTop);
          updateLatestPill();
        } else {
          scrollToBottom(true);
        }
      }
      renderSessions();
    }

    const ac = new AbortController();
    state.selectAbort = ac;
    const revision = selectionRevision;
    let timedOut = false;
    const timeout = setTimeout(() => {
      timedOut = true;
      ac.abort();
    }, 15000);

    const scheduleSelectRetry = () => {
      if (!document.hidden && state.activeId === id && state.selectRetryCount < 5) {
        const delayMs = Math.min(15000, 2000 * (2 ** state.selectRetryCount));
        state.selectRetryCount++;
        clearTimeout(state.selectRetryTimer);
        const retrySeq = viewSeq;
        state.selectRetryTimer = setTimeout(() => {
          state.selectRetryTimer = null;
          if (!document.hidden && state.viewToken === retrySeq && state.activeId === id && !state.streamAbort) {
            selectSession(id, true);
          }
        }, delayMs);
      }
    };

    try {
      let fetchId = id;
      const pendingSend = state.inFlightSends.get(id);
      if (pendingSend) {
        const resolvedId = await Promise.race([
          pendingSend.catch(() => null),
          new Promise((resolve) => setTimeout(() => resolve(null), 5000)),
        ]);
        if (ac.signal.aborted || viewSeq !== state.viewToken) return;
        if (resolvedId) fetchId = resolvedId;
      }
      const res = await apiFetch(
        `/api/sessions/${encodeURIComponent(fetchId)}?limit=${MESSAGE_PAGE_SIZE}&min_prose=3`,
        { signal: ac.signal }
      );
      if (ac.signal.aborted || viewSeq !== state.viewToken) return;
      if (!res.ok) {
        const transient = res.status === 429 || res.status >= 500;
        if (transient) {
          state.selectLoadFailed = true;
          state.loadingSession = false;
          syncComposerAvailability();
          renderMessages();
          setStatus(`Could not load conversation (HTTP ${res.status}) — retrying…`, true);
          scheduleSelectRetry();
          return;
        }
        state.selectLoadFailed = false;
        state.sessionViewCache.delete(id);
        if (paintedFromCache) {
          state.messages = [];
          state.activeSession = null;
          setStreaming(false);
        }
        state.loadingSession = false;
        syncComposerAvailability();
        renderMessages();
        setStatus("Could not load conversation.", true);
        return;
      }
      const data = await res.json();
      if (ac.signal.aborted || viewSeq !== state.viewToken) return;
      if (keepScroll && state.activeId && state.activeId !== id && state.activeId !== data.session.id) {
        return;
      }
      cacheSessionView(id, data);

      const idChanged = Boolean(data.session && data.session.id && data.session.id !== id);
      if (idChanged) {
        migrateDraft(id, data.session.id);
      }
      state.selectLoadFailed = false;
      state.loadingSession = false;
      syncComposerAvailability();
      state.activeId = data.session.id;
      state.activeSession = mergeSelection(data.session, revision);
      state.activeSession.active = Boolean(data.active);
      if (!keepScroll) {
        syncModelSwitchBaseline(state.activeSession);
      }
      state.totalMessages = typeof data.total_messages === "number" ? data.total_messages : (data.messages || []).length;
      state.hasMoreMessages = Boolean(data.has_more);
      state.nextBefore = typeof data.next_before === "number" ? data.next_before : 0;

      setQueuedMessages(data.queued_messages || []);
      if (data.active) {
        state.messages = buildMessagesWithActiveRun(data);
        setStreaming(true);
      } else {
        stopLiveRun();
        state.messages = data.messages || [];
        setStatus("");
        setStreaming(false);
      }
      const subs = Array.isArray(data.subagents)
        ? data.subagents
        : (data.active_run && Array.isArray(data.active_run.subagents) ? data.active_run.subagents : []);
      setSubagents(subs);

      renderHeader();
      if (!keepScroll || idChanged) {
        renderSessions();
      }
      const savedScroll = (!keepScroll && !paintedFromCache) ? state.scrollPositions.get(state.activeId) : null;
      if (!keepScroll && !paintedFromCache) {
        state.followBottom = !savedScroll || savedScroll.atBottom;
      }
      renderMessages(keepScroll || paintedFromCache);
      if (!keepScroll && !paintedFromCache) {
        if (savedScroll && !savedScroll.atBottom) {
          setScrollTopSafely(savedScroll.scrollTop);
          updateLatestPill();
        } else {
          scrollToBottom(true);
        }
      }

      state.selectRetryCount = 0;
      clearTimeout(state.selectRetryTimer);
      state.selectRetryTimer = null;
      const activeSubs = hasActiveSubagents(state.subagents);
      stopPoll();
      if ((data.active || activeSubs) && !state.streamAbort && viewSeq === state.viewToken) {
        if (!document.hidden) {
          const pollId = state.activeId;
          const pollSeq = viewSeq;
          const intervalMs = data.active ? 1500 : 2000;
          state.pollTimer = setTimeout(() => {
            if (!document.hidden && state.viewToken === pollSeq && state.activeId === pollId && !state.streamAbort) {
              selectSession(pollId, true);
            }
          }, intervalMs);
        }
      } else if ((!data.active && keepScroll) || idChanged) {
        loadSessions();
      }
      return true;
    } catch (err) {
      if (state.selectAbort !== ac || viewSeq !== state.viewToken) return;
      state.selectLoadFailed = true;
      state.loadingSession = false;
      syncComposerAvailability();
      renderMessages();
      if (err && err.message !== "Authentication required") {
        const msg = timedOut
          ? "Timed out loading conversation — retrying…"
          : formatFetchError(err, "Could not load conversation.");
        setStatus(msg, true);
        scheduleSelectRetry();
      }
    } finally {
      clearTimeout(timeout);
      if (state.selectAbort === ac) {
        state.selectAbort = null;
      }
    }
  }

  let pendingCreate = null;

  function cancelCreate() {
    if (!pendingCreate) return;
    pendingCreate.controller.abort();
    pendingCreate.finish();
  }

  async function createChat(payload, btn, fromDialog) {
    if (pendingCreate) return;
    const controller = new AbortController();
    const label = btn.textContent;
    const timer = setTimeout(() => controller.abort(), 12000);
    const request = {
      controller,
      finish() {
        clearTimeout(timer);
        btn.disabled = false;
        btn.textContent = label;
        if (fromDialog) {
          el.newForm.querySelectorAll(".field").forEach(field => field.inert = false);
        }
        pendingCreate = null;
      },
    };
    pendingCreate = request;
    btn.disabled = true;
    const fromFolder = btn.classList.contains("folder-new");
    el.folderError.hidden = true;
    btn.textContent = fromFolder ? "…" : "Starting…";
    if (fromDialog) {
      el.newForm.querySelectorAll(".field").forEach(field => field.inert = true);
    }
    const showError = (message) => {
      if (fromDialog) {
        el.newError.textContent = message;
        el.newError.hidden = false;
        el.newError.scrollIntoView({ block: "center" });
      } else if (fromFolder && (el.sidebar.classList.contains("open") || !isMobileDrawerLayout())) {
        el.folderError.textContent = message;
        el.folderError.hidden = false;
      } else {
        setStatus(message, true);
      }
    };
    try {
      const res = await apiFetch("/api/sessions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
        signal: controller.signal,
      });
      const data = await res.json().catch(() => null);
      if (pendingCreate !== request) return;
      if (controller.signal.aborted) throw new Error("Timeout");
      if (!res.ok || !data || typeof data.id !== "string" || !data.id.trim()) {
        refreshRejectedSelection(data?.error);
        showError(data?.error || "Could not confirm session creation. Check the chat list before retrying.");
        return;
      }
      request.finish();
      if (fromDialog) {
        const activeInDialog = document.activeElement;
        if (activeInDialog && el.newDialog.contains(activeInDialog) && activeInDialog.matches("input, textarea, select")) {
          activeInDialog.blur();
        }
        el.newDialog.close();
      }
      openDrawer(false);
      state.filter = el.sessionSearch.value = el.sessionAgent.value = "";
      ensureFolderExpandedForSession(data);
      if (!state.activeId) {
        saveCurrentDraft(NEW_DRAFT_KEY, true);
        migrateDraft(NEW_DRAFT_KEY, data.id);
        beginViewTransition(data.id, { session: data, skipSaveDraft: true });
      } else {
        beginViewTransition(data.id, { session: data });
      }
      if (!state.sessions.some((s) => s.id === data.id)) {
        state.sessions = [data, ...state.sessions];
      }
      renderSessions(true);
      loadSessions(true);
      if (window.matchMedia && window.matchMedia("(pointer: fine)").matches) {
        el.promptInput.focus();
      }
    } catch (err) {
      if (pendingCreate !== request || err?.message === "Authentication required") return;
      showError(controller.signal.aborted
        ? "Server took too long. Check the chat list before retrying."
        : formatFetchError(err, "Could not create session."));
    } finally {
      if (pendingCreate === request) request.finish();
    }
  }

  function isGitWorkspacePath(path, index) {
    const p = normalizePath(path);
    if (!p) return false;
    const item = index ? index.get(p) : buildWorkspaceIndex(getWorkspaceGroups()).get(p);
    if (item && item.is_git) return true;
    return (state.sessions || []).some((s) => normalizePath(s.repo_root) === p);
  }

  function createNewChatInSameFolder(btn) {
    const cur = state.activeSession;
    const avoidConflict = btn === el.btnNewSameFolder;
    const cwd = (avoidConflict ? sessionProjectPath(cur) : cur?.cwd) || state.meta.roots?.[0];
    if (!cwd) return openNewDialog();
    const harness = cur?.harness || state.selectedHarness;
    const payload = {
      harness, cwd, ...turnSelection(cur), title: "",
    };
    if (avoidConflict && isGitWorkspacePath(cwd)) {
      payload.worktree = true;
    }
    createChat(payload, btn, false);
  }

  // --- New session dialog ---
  function renderHarnessControls() {
    el.harnessOptions.textContent = "";
    for (const h of state.meta.harnesses || []) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "seg-btn" + (state.selectedHarness === h.id ? " selected" : "");
      btn.dataset.harness = h.id;
      btn.setAttribute("role", "radio");
      btn.setAttribute("aria-checked", state.selectedHarness === h.id ? "true" : "false");
      btn.disabled = !h.available;
      btn.textContent = h.available ? h.label : `${h.label} (missing)`;
      btn.addEventListener("click", () => {
        if (state.selectedHarness === h.id) return;
        state.selectedHarness = h.id;
        state.selectedEffort = "";
        state.newModelEdited = false;
        renderHarnessControls();
        renderModelOptions();
        renderEffortControls();
      });
      el.harnessOptions.appendChild(btn);
    }
  }

  function renderNewOptionsSummary() {
    if (!el.newOptionsSummary) return;
    const h = getHarnessMeta(state.selectedHarness);
    const selectedOpt = el.newModelSelect?.selectedOptions?.[0];
    const modelLabel = String(selectedOpt?.textContent || "").trim() || harnessDefaultLabel(state.selectedHarness);
    const parts = [modelLabel];
    if (harnessSupportsEffort(state.selectedHarness) && state.selectedEffort) {
      const { efforts } = effortChoices(h, el.newModelSelect?.value || "", state.selectedEffort);
      const effortLabel = efforts.find(e => e.id === state.selectedEffort)?.label || state.selectedEffort;
      if (effortLabel) parts.push(effortLabel);
    }
    el.newOptionsSummary.textContent = parts.length ? `Model · ${parts.join(" · ")}` : "Model and reasoning";
  }

  function renderModelOptions(preferred = "") {
    const h = getHarnessMeta(state.selectedHarness);
    fillModels(el.newModelSelect, el.newModelWarning, h, preferred);
    if (!el.newModelWarning.hidden) document.getElementById("new-options").open = true;
    renderNewOptionsSummary();
  }

  function renderEffortControls() {
    const h = getHarnessMeta(state.selectedHarness);
    const choices = effortChoices(h, el.newModelSelect.value, state.selectedEffort);
    state.selectedEffort = choices.selected;
    el.newEffortField.hidden = !choices.efforts.length;
    renderEffortButtons(el.effortOptions, choices, "seg-btn", effort => {
      state.selectedEffort = effort;
      state.newModelEdited = true;
      renderEffortControls();
    });
    renderNewOptionsSummary();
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
            is_git: Boolean(it.is_git),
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
      const p = normalizePath(sessionProjectPath(s));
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
    el.newCwdSelectedName.textContent = item?.name || basename(p);
    el.newCwdSelectedPath.textContent = p;
    el.newCwdSelectedPath.title = p;
    el.newCwdSelected.hidden = false;
    el.newCwdSelectedPath.scrollLeft = el.newCwdSelectedPath.scrollWidth;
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

  function updateWorktreeControls(index) {
    if (!el.newWorktreeField || !el.newWorktreeToggle) return;
    const p = normalizePath(state.selectedCwd);
    const isGit = isGitWorkspacePath(p, index);
    if (!p || !isGit) {
      el.newWorktreeField.hidden = true;
      el.newWorktreeToggle.checked = false;
      if (el.newWorktreeBranchWrap) el.newWorktreeBranchWrap.hidden = true;
      return;
    }
    const activeInRepo = (state.sessions || []).filter(
      (s) => isSessionRunning(s) && normalizePath(sessionProjectPath(s)) === p
    ).length;
    el.newWorktreeField.hidden = false;
    if (!state.newWorktreeEdited) {
      el.newWorktreeToggle.checked = activeInRepo > 0;
    }
    if (el.newWorktreeRow) {
      el.newWorktreeRow.classList.toggle("is-recommended", activeInRepo > 0);
    }
    if (el.newWorktreeDesc) {
      if (activeInRepo > 0) {
        const label = basename(p) || p;
        el.newWorktreeDesc.textContent = `${activeInRepo === 1 ? "1 active session" : `${activeInRepo} active sessions`} in ${label} — isolated worktree selected to avoid conflicts.`;
      } else {
        el.newWorktreeDesc.textContent = "Run on a separate git branch and folder so parallel chats do not collide.";
      }
    }
    if (el.newWorktreeBranchWrap) {
      el.newWorktreeBranchWrap.hidden = !el.newWorktreeToggle.checked;
    }
  }

  function selectCwd(path, index) {
    const nextPath = normalizePath(path);
    if (nextPath !== state.selectedCwd) {
      state.newWorktreeEdited = false;
    }
    state.selectedCwd = nextPath;
    el.newError.hidden = true;
    renderSelectedCwd(index);
    updateWorktreeControls(index);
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
    updateWorktreeControls(index);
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

  function refreshNewChoices() {
    const models = getHarnessMeta(state.selectedHarness)?.models || [];
    const selected = state.newModelEdited && models.find(m => m.id === el.newModelSelect.value);
    if (!selected) state.selectedEffort = "";
    renderHarnessControls();
    renderModelOptions(selected?.id);
    renderEffortControls();
  }

  function refreshRejectedSelection(message) {
    if (!/^(unsupported|invalid) (codex|grok) (model|reasoning effort)/i.test(message || "")) return;
    // Keep unsent text in the composer. Never retry a turn on a different model automatically.
    loadMeta().then(ok => {
      if (ok && el.newDialog.open && !pendingCreate) refreshNewChoices();
    }).catch(() => {});
  }

  function openNewDialog(opts) {
    if (voice.dictating) stopDictation();
    cancelCreate();
    const lockedCwd = opts && typeof opts.cwd === "string" ? normalizePath(opts.cwd) : "";
    const preferredHarness = opts && typeof opts.harness === "string" ? opts.harness : "";
    const preferredModel = opts && typeof opts.model === "string" ? opts.model : "";
    const preferredEffort = opts && typeof opts.effort === "string" ? opts.effort : "";

    el.newError.hidden = true;
    el.newTitleInput.value = "";
    state.newWorktreeEdited = false;
    if (el.newWorktreeToggle) el.newWorktreeToggle.checked = false;
    if (el.newWorktreeBranch) el.newWorktreeBranch.value = "";
    if (el.newWorktreeBranchWrap) el.newWorktreeBranchWrap.hidden = true;
    document.getElementById("new-options").open = false;
    el.newForm.scrollTop = 0;
    state.cwdFilter = "";
    el.newCwdSearch.value = "";
    state.selectedEffort = "";
    state.newModelEdited = false;

    if (el.newTitle) {
      el.newTitle.textContent = lockedCwd
        ? `New chat in ${basename(lockedCwd) || lockedCwd}`
        : "New conversation";
    }
    if (el.newCwdField) {
      el.newCwdField.hidden = Boolean(lockedCwd);
    }

    const populate = () => {
      if (preferredHarness && getHarnessMeta(preferredHarness)?.available) {
        state.selectedHarness = preferredHarness;
      }
      const matchPreferred = Boolean(preferredHarness && state.selectedHarness === preferredHarness);
      if (matchPreferred && preferredEffort) {
        state.selectedEffort = preferredEffort;
      }
      renderHarnessControls();
      renderModelOptions(matchPreferred ? preferredModel : "");
      renderEffortControls();
      if (matchPreferred && (preferredModel || preferredEffort)) {
        state.newModelEdited = true;
      }

      const groups = getWorkspaceGroups();
      const index = buildWorkspaceIndex(groups);
      if (lockedCwd) {
        state.selectedCwd = lockedCwd;
      } else {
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
      }
      renderCwdPicker(true);
    };

    populate();
    if (!el.newDialog.open) el.newDialog.showModal();
    // Refresh a long-lived tab without blocking New or replacing a chosen folder.
    const empty = !state.meta.harnesses?.length;
    const hasWarning = (state.meta.harnesses || []).some(h => Boolean(h?.model_warning));
    if (empty || hasWarning || Date.now() - metaLoadedAt >= 60000) {
      loadMeta().then(ok => {
        if (!ok || !el.newDialog.open || pendingCreate) return;
        if (empty) return populate();
        refreshNewChoices();
      }).catch(() => {});
    }
    if (!lockedCwd && window.matchMedia && window.matchMedia("(pointer: fine)").matches) {
      setTimeout(() => el.newCwdSearch.focus(), 0);
    }
  }

  // --- Uploads ---
  function adjustPendingUploads(draftKey, delta) {
    const next = Math.max(0, (state.pendingUploads.get(draftKey) || 0) + delta);
    if (next === 0) state.pendingUploads.delete(draftKey);
    else state.pendingUploads.set(draftKey, next);
    syncComposerAvailability();
    return next;
  }

  const UPLOAD_CONCURRENCY = 3;

  function prepareUploadFile(file) {
    if (globalThis.AIView && typeof globalThis.AIView.prepareUploadFile === "function") {
      return globalThis.AIView.prepareUploadFile(file);
    }
    return Promise.resolve({ blob: file, name: (file && file.name) || "upload" });
  }

  async function uploadImages(files) {
    // Upload in parallel (bounded concurrency) while keeping the entire batch
    // attached to its originating conversation even if the user switches chats.
    const list = Array.from(files || []);
    if (list.length === 0) return;
    const token = state.viewToken;
    const draftKey = currentDraftKey();
    let idx = 0;
    const workers = Math.min(UPLOAD_CONCURRENCY, list.length);
    await Promise.all(Array.from({ length: workers }, async () => {
      while (idx < list.length) {
        const file = list[idx++];
        if (token !== state.viewToken) return;
        await uploadImageFile(file, token, draftKey);
      }
    }));
  }

  async function uploadImageFile(file, token, draftKey = currentDraftKey()) {
    if (!isAllowedUploadFile(file)) {
      setStatus("Supported files: PNG, JPEG, WebP, GIF, PDF, CSV, TSV, TXT, MD, JSON, XML, LOG.", true);
      return;
    }
    const count = adjustPendingUploads(draftKey, 1);
    setStatus(count > 1 ? `Uploading ${file.name || "file"} (${count} pending)…` : `Uploading ${file.name || "file"}…`);
    try {
      const prepared = await prepareUploadFile(file);
      const form = new FormData();
      form.append("file", prepared.blob, prepared.name);
      const res = await apiFetch("/api/upload", { method: "POST", body: form });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        if (token === state.viewToken) {
          setStatus(data.error || "Upload failed. Remove or retry attachment.", true);
        }
        return;
      }
      if (token !== state.viewToken) {
        // Keep uploaded attachment inside the draft that initiated it.
        const existing = state.drafts.get(draftKey) || { text: "", images: [] };
        state.drafts.set(draftKey, {
          text: existing.text || "",
          images: [...(existing.images || []), data],
        });
        persistStoredDrafts(state.drafts, true);
        return;
      }
      state.pendingImages.push(data);
      saveCurrentDraft(draftKey);
      renderAttachments();
      if (adjustPendingUploads(draftKey, 0) === 0) setStatus("");
    } catch {
      if (token === state.viewToken) {
        setStatus("Upload failed. Retry before sending.", true);
      }
    } finally {
      const remaining = adjustPendingUploads(draftKey, -1);
      if (token === state.viewToken && remaining === 0 && !el.statusLine.classList.contains("error")) {
        setStatus("");
      }
    }
  }

  // --- SSE reconnect recovery ---
  async function recoverActiveTurn(sessionId, preSendTotal, expectedToken = state.viewToken, onNotReceived = null) {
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
    let deadline = Date.now() + 180000;
    state.recoveryTriggerNow = () => {
      deadline = Date.now() + 180000;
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
    let consecutiveFailures = 0;

    try {
      while (!cancelled && Date.now() < deadline) {
        if (expectedToken !== state.viewToken) return "switched";
        if (document.hidden) {
          await waitMs(5000);
          // Do not consume the recovery deadline while the phone/tab is asleep.
          deadline = Date.now() + 180000;
          continue;
        }
        try {
          const revision = selectionRevision;
          const res = await apiFetch(`/api/sessions/${encodeURIComponent(sessionId)}?limit=${MESSAGE_PAGE_SIZE}&min_prose=3`);
          if (expectedToken !== state.viewToken) return "switched";
          if (!res.ok) {
            updateLiveRun({ reconnecting: true });
            consecutiveFailures++;
            if (consecutiveFailures > 10) {
              stopLiveRun();
              setStatus("Connection lost — tap Refresh to sync.", true);
              if (typeof onNotReceived === "function") onNotReceived();
              return "error";
            }
          } else {
            consecutiveFailures = 0;
            const data = await res.json();
            if (cancelled) return "cancelled";
            if (expectedToken !== state.viewToken || !state.activeId || (state.activeId !== sessionId && state.activeId !== data.session.id)) {
              return "switched";
            }
            if (data.session && data.session.id && data.session.id !== sessionId) {
              migrateDraft(sessionId, data.session.id);
            }
            state.activeId = data.session.id;
            state.activeSession = mergeSelection(data.session, revision);
            state.activeSession.active = Boolean(data.active);
            renderHeader();

            setQueuedMessages(data.queued_messages || []);
            const subs = Array.isArray(data.subagents)
              ? data.subagents
              : (data.active_run && Array.isArray(data.active_run.subagents) ? data.active_run.subagents : []);
            setSubagents(subs);

            const serverMsgs = Array.isArray(data.messages) ? data.messages : [];
            const serverTotal = typeof data.total_messages === "number" ? data.total_messages : serverMsgs.length;
            state.totalMessages = serverTotal;
            state.hasMoreMessages = Boolean(data.has_more);
            state.nextBefore = typeof data.next_before === "number" ? data.next_before : 0;

            if (!data.active) {
              stopLiveRun();
              state.messages = serverMsgs;
              const lastMsg = serverMsgs.length > 0 ? serverMsgs[serverMsgs.length - 1] : null;
              if (serverTotal > preSendTotal + 1 || (serverTotal > preSendTotal && lastMsg && (lastMsg.role === "assistant" || lastMsg.role === "error"))) {
                setStatus("");
              } else if (serverTotal > preSendTotal) {
                setStatus("Turn interrupted on server before reply completed — resend or tap Refresh.", true);
              } else {
                setStatus("Connection interrupted before server received message.", true);
                if (typeof onNotReceived === "function") {
                  onNotReceived();
                }
              }
              setStreaming(false);
              renderMessages();
              scrollToBottom(false);
              loadSessions();
              return "done";
            }

            state.messages = buildMessagesWithActiveRun(data);
            setStreaming(true);
            renderMessages(true);
            scrollToBottom(false);
          }
        } catch (err) {
          if (expectedToken !== state.viewToken) return "switched";
          if (err && err.message === "Authentication required") {
            stopLiveRun();
            return "error";
          }
          updateLiveRun({ reconnecting: true });
          consecutiveFailures++;
          if (consecutiveFailures > 10) {
            stopLiveRun();
            setStatus("Connection lost — tap Refresh to sync.", true);
            if (typeof onNotReceived === "function") onNotReceived();
            return "error";
          }
        }
        await waitMs(1500);
      }

      if (!cancelled && expectedToken === state.viewToken && state.activeId) {
        updateLiveRun({ reconnecting: false });
        stopPoll();
        const pollId = state.activeId;
        state.pollTimer = setTimeout(() => {
          if (state.viewToken === expectedToken && state.activeId === pollId && !state.streamAbort) {
            selectSession(pollId, true);
          }
        }, 1500);
        return "still_active";
      }
      return "cancelled";
    } finally {
      state.recovering = false;
      state.recoveryCancel = null;
      state.recoveryTriggerNow = null;
    }
  }

  // --- Follow-up queueing ---
  async function enqueueMessage(overrideText = null) {
    if (state.loadingSession) return;
    if (isUploadPendingForCurrent()) {
      setStatus("Wait for image upload to finish before sending.");
      return;
    }
    if (voice.dictating) stopDictation();
    const useOverride = typeof overrideText === "string";
    const rawText = useOverride ? overrideText : el.promptInput.value;
    const text = rawText.trim();
    const images = useOverride ? [] : [...state.pendingImages];
    if (!text && images.length === 0) return;

    if (!state.activeSession) {
      saveCurrentDraft(NEW_DRAFT_KEY, true);
      openNewDialog();
      return;
    }

    const targetId = state.activeSession.id;
    const myToken = state.viewToken;
    const prevText = useOverride ? null : el.promptInput.value;
    const prevImages = useOverride ? null : [...state.pendingImages];

    let submittedDraft;
    if (!useOverride) {
      // Keep draft persisted in localStorage until the server confirms the queue request.
      saveCurrentDraft(targetId, true);
      submittedDraft = state.drafts.get(targetId);
      el.promptInput.value = "";
      autoResizePrompt();
      state.pendingImages = [];
      renderAttachments();
    }

    const restoreQueuedDraft = () => {
      if (useOverride || (state.drafts.has(targetId) && state.drafts.get(targetId) !== submittedDraft)) return;
      if (prevText || (prevImages && prevImages.length > 0)) {
        state.drafts.set(targetId, { text: prevText || "", images: prevImages || [] });
        persistStoredDrafts(state.drafts, true);
      }
      if (myToken === state.viewToken && state.activeId === targetId && !el.promptInput.value && !state.pendingImages.length) {
        el.promptInput.value = prevText || "";
        state.pendingImages = prevImages || [];
        autoResizePrompt();
        renderAttachments();
      }
    };

    const payload = {
      text,
      image_ids: images.map((i) => i.id),
    };
    Object.assign(payload, turnSelection(state.activeSession));

    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(targetId)}/queue`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        restoreQueuedDraft();
        refreshRejectedSelection(data.error);
        if (myToken === state.viewToken) {
          setStatus(data.error || `Could not queue message (${res.status})`, true);
        }
        return;
      }
      if (!useOverride && state.drafts.get(targetId) === submittedDraft) {
        clearDraft(targetId);
      }
      if (myToken !== state.viewToken) {
        loadSessions();
        return;
      }
      if (data.session_id && data.session_id !== targetId) {
        migrateDraft(targetId, data.session_id);
        state.activeId = data.session_id;
        if (state.activeSession) {
          state.activeSession.id = data.session_id;
          state.activeSession.source = "managed";
        }
      }
      setQueuedMessages(data.queued_messages || []);
      loadSessions();
      if (data.started && !state.streamAbort) {
        selectSession(data.session_id || targetId, true);
      }
    } catch (err) {
      restoreQueuedDraft();
      if (myToken === state.viewToken && err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, "Could not queue message."), true);
      }
    }
  }

  async function updateQueuedMessage(qid, nextText, item) {
    if (!state.activeSession || !qid || state.savingQueueId === qid) return;
    const trimmed = String(nextText || "").trim();
    const hasImages = Boolean(item && Array.isArray(item.images) && item.images.length > 0);
    if (!trimmed && !hasImages) {
      setStatus("Message text cannot be empty. Tap × to cancel it.", true);
      return;
    }
    const id = state.activeSession.id;
    const viewSeq = state.viewToken;
    state.savingQueueId = qid;
    renderQueueStrip(true);
    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(id)}/queue/${encodeURIComponent(qid)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ text: trimmed }),
      });
      const data = await res.json().catch(() => ({}));
      if (viewSeq !== state.viewToken) return;
      state.savingQueueId = null;
      if (!res.ok) {
        if (Array.isArray(data.queued_messages)) {
          setQueuedMessages(data.queued_messages);
        }
        if (res.status === 404) {
          state.editingQueueId = null;
          renderQueueStrip(true);
          setStatus("Queued message already started.", true);
        } else {
          renderQueueStrip(true);
          setStatus(data.error || "Could not update queued message.", true);
        }
        return;
      }
      state.editingQueueId = null;
      state.editingQueueDraft = "";
      if (Array.isArray(data.queued_messages)) {
        setQueuedMessages(data.queued_messages);
      } else {
        setQueuedMessages(state.queuedMessages.map((x) => (x.id === qid ? { ...x, text: trimmed } : x)));
      }
      setStatus("");
      loadSessions();
    } catch (err) {
      if (viewSeq === state.viewToken) {
        state.savingQueueId = null;
        renderQueueStrip(true);
        if (err && err.message !== "Authentication required") {
          setStatus(formatFetchError(err, "Could not update queued message."), true);
        }
      }
    }
  }

  async function removeQueuedMessage(qid) {
    if (!state.activeSession || !qid || state.removingQueueIds.has(qid)) return;
    const id = state.activeSession.id;
    const viewSeq = state.viewToken;
    state.removingQueueIds.add(qid);
    if (state.editingQueueId === qid) state.editingQueueId = null;
    renderQueueStrip(true);
    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(id)}/queue/${encodeURIComponent(qid)}`, {
        method: "DELETE",
      });
      const data = await res.json().catch(() => ({}));
      if (viewSeq !== state.viewToken) return;
      state.removingQueueIds.delete(qid);
      if (Array.isArray(data.queued_messages)) {
        setQueuedMessages(data.queued_messages);
      } else if (res.ok) {
        setQueuedMessages(state.queuedMessages.filter((x) => x.id !== qid));
      } else {
        renderQueueStrip(true);
        setStatus(data.error || "Could not cancel queued message.", true);
        return;
      }
      loadSessions();
    } catch (err) {
      if (viewSeq === state.viewToken) {
        state.removingQueueIds.delete(qid);
        renderQueueStrip(true);
        if (err && err.message !== "Authentication required") {
          setStatus(formatFetchError(err, "Could not cancel queued message."), true);
        }
      }
    }
  }

  async function drainQueuedMessages() {
    if (!state.activeSession || state.loadingSession || state.streaming || state.drainingQueue) return;
    const id = state.activeSession.id;
    const myToken = state.viewToken;
    state.drainingQueue = true;
    renderQueueStrip();
    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(id)}/queue/drain`, {
        method: "POST",
      });
      const data = await res.json().catch(() => ({}));
      if (myToken !== state.viewToken) return;
      if (!res.ok) {
        setStatus(data.error || "Could not send queued message.", true);
        return;
      }
      if (Array.isArray(data.queued_messages)) {
        setQueuedMessages(data.queued_messages);
      }
      if (data.started) {
        selectSession(data.session_id || id, true);
      }
    } catch (err) {
      if (myToken === state.viewToken && err && err.message !== "Authentication required") {
        setStatus(formatFetchError(err, "Could not send queued message."), true);
      }
    } finally {
      state.drainingQueue = false;
      if (myToken === state.viewToken) {
        renderQueueStrip();
      }
    }
  }

  // --- Sending & SSE streaming ---
  async function sendMessage(overrideText = null) {
    const preText = typeof overrideText === "string" ? overrideText : el.promptInput.value;
    const localCmd = matchLocalCommand(preText);
    if (localCmd && (typeof overrideText === "string" || state.pendingImages.length === 0)) {
      if (typeof overrideText !== "string") {
        el.promptInput.value = "";
        autoResizePrompt();
        saveCurrentDraft(state.activeId || NEW_DRAFT_KEY, true);
      }
      closeComposerPalette();
      runLocalCommand(localCmd);
      return;
    }
    if (state.loadingSession) {
      setStatus("Still loading conversation…", false);
      return;
    }
    if (state.viewingSubagentId) {
      closeSubagentView({ skipScrollRestore: true });
    }
    const stop = state.stops.get(state.activeId);
    if (stop) {
      if (stop.sending) return;
      const token = state.viewToken;
      const draft = el.promptInput.value;
      const images = state.pendingImages.slice();
      if (!(overrideText ?? draft).trim() && !images.length) return;
      if (overrideText === null) saveCurrentDraft(state.activeId, true);
      stop.sending = true;
      setStreaming(state.streaming);
      setStatus("Stopping… Your message will send next.");
      if (!await stop.finished || token !== state.viewToken) return;
      // Do not submit a later edit or an attachment that arrived while waiting.
      if (overrideText === null && (el.promptInput.value !== draft ||
          images.length !== state.pendingImages.length || images.some((img, i) => img !== state.pendingImages[i]))) {
        setStatus("Draft changed. Press Send when ready.");
        return;
      }
    }
    if (isUploadPendingForCurrent()) {
      setStatus("Wait for image upload to finish before sending.");
      return;
    }
    if (state.streaming) {
      await enqueueMessage(overrideText);
      return;
    }
    if (voice.dictating) stopDictation();
    const useOverride = typeof overrideText === "string";
    const rawText = useOverride ? overrideText : el.promptInput.value;
    const text = rawText.trim();
    const images = useOverride ? [] : [...state.pendingImages];
    if (!text && images.length === 0) return;

    if (!state.activeSession) {
      saveCurrentDraft(NEW_DRAFT_KEY, true);
      openNewDialog();
      return;
    }

    stopPoll();
    cancelRecovery();
    if (state.selectAbort) {
      state.selectAbort.abort();
      state.selectAbort = null;
    }

    const myToken = state.viewToken;
    const activeSess = state.activeSession;
    const targetId = activeSess.id;
    const confirmedLocalCount = state.messages.reduce((n, m) => n + (m && !m.localOnly && !m.live ? 1 : 0), 0);
    const preSendTotal = Math.max(state.totalMessages, confirmedLocalCount);
    const prevDraftText = useOverride ? null : el.promptInput.value;
    const prevDraftImages = useOverride ? null : [...state.pendingImages];
    let serverConfirmed = false;

    let submittedDraft;
    let pendingSubmission = null;
    if (!useOverride) {
      // Keep the draft safely persisted in localStorage until the server confirms receipt
      // (prevents message loss on 401 OIDC redirect or transient mobile disconnect).
      saveCurrentDraft(targetId, true);
      submittedDraft = state.drafts.get(targetId);
      pendingSubmission = {
        text: prevDraftText || "",
        images: prevDraftImages || [],
        draftRef: submittedDraft,
        userEdited: false,
      };
      state.pendingSubmissions.set(targetId, pendingSubmission);
      el.promptInput.value = "";
      autoResizePrompt();
      state.pendingImages = [];
      renderAttachments();
    }
    setStatus("");

    const userMsg = {
      id: `local-${Date.now()}`,
      role: "user",
      text,
      images,
      localOnly: true,
      created_at: new Date().toISOString(),
    };
    state.messages.push(userMsg);
    const assistantMsg = {
      role: "assistant",
      text: "",
      thinking: "",
      tools: [],
      usage: null,
      live: true,
      localOnly: true,
      created_at: new Date().toISOString(),
    };
    state.openDisclosures.delete(`${targetId}:actfold:live`);
    state.messages.push(assistantMsg);
    if (!hasActiveSubagents(state.subagents)) {
      state.subagentsSawRunningInView = false;
      state.subagentsUserOpened = false;
      renderSubagents(true);
    }
    state.followBottom = true;
    const ac = new AbortController();
    let streamDetached = false;
    let start = null;
    state.turnId = "";
    const detachThisStream = () => {
      streamDetached = true;
      // Wait for POST /send to reach the server before closing the SSE stream so
      // switching chats right after pressing Send never aborts delivery.
      if (start) start.then(() => ac.abort(), () => ac.abort());
      else ac.abort();
    };
    state.streamAbort = ac;
    state.streamSessionId = targetId;
    state.detachActiveStream = detachThisStream;
    state.lastStreamActivityAt = Date.now();
    setStreaming(true);
    const optimisticStartIso = new Date().toISOString();
    patchSessionInList(targetId, { active: true, active_at: optimisticStartIso, activity: null, updated_at: optimisticStartIso });
    startLiveRun({ startedAtMs: Date.now(), phase: "starting", currentTool: "", reconnecting: false });
    snapshotCurrentSessionView(targetId);
    renderMessages();
    scrollToBottom(true);

    let recoveryTargetId = targetId;
    const isStillCurrent = () =>
      !streamDetached &&
      myToken === state.viewToken &&
      (state.activeId === targetId || state.activeId === recoveryTargetId);

    let rafQueued = false;
    let renderTimer = null;
    let lastStreamRenderAt = 0;
    const STREAM_RENDER_INTERVAL_MS = 75;

    const flushStreamRender = () => {
      if (renderTimer) {
        clearTimeout(renderTimer);
        renderTimer = null;
      }
      if (!isStillCurrent() || state.streamAbort !== ac) return;
      lastStreamRenderAt = performance.now();
      if (state.viewingSubagentId) {
        state.lastRenderedKey = "";
        return;
      }
      const nodes = el.messages.children;
      const last = nodes[nodes.length - 1];
      if (last && last.classList && last.classList.contains("msg-assistant") && last.dataset.liveFor) {
        const updated = buildMessageEl(assistantMsg, state.streaming, null, "live", Boolean(state.prefs.groupActivity));
        updated.dataset.liveFor = last.dataset.liveFor;
        withScrollPreserved(() => {
          el.messages.replaceChild(updated, last);
        });
        state.lastRenderedKey = "";
      } else {
        renderMessages();
      }
    };

    const scheduleRender = (immediate = false) => {
      if (!isStillCurrent() || document.hidden) return;
      if (immediate) {
        if (rafQueued) return;
        rafQueued = true;
        requestAnimationFrame(() => {
          rafQueued = false;
          flushStreamRender();
        });
        return;
      }
      if (rafQueued || renderTimer) return;
      const elapsed = performance.now() - lastStreamRenderAt;
      if (elapsed >= STREAM_RENDER_INTERVAL_MS) {
        rafQueued = true;
        requestAnimationFrame(() => {
          rafQueued = false;
          flushStreamRender();
        });
      } else {
        renderTimer = setTimeout(() => {
          renderTimer = null;
          if (!isStillCurrent() || document.hidden) return;
          rafQueued = true;
          requestAnimationFrame(() => {
            rafQueued = false;
            flushStreamRender();
          });
        }, STREAM_RENDER_INTERVAL_MS - elapsed);
      }
    };

    let sawDone = false;
    let sawError = false;
    let sawCancelled = false;
    let sawHasQueued = false;
    let needsRecovery = false;
    let httpFailed = false;
    let wasDetached = false;

    const clearPendingSubmission = () => {
      if (pendingSubmission && state.pendingSubmissions.get(targetId) === pendingSubmission) {
        state.pendingSubmissions.delete(targetId);
      }
    };

    const restoreUnsentDraft = () => {
      clearPendingSubmission();
      if (serverConfirmed || useOverride || (state.drafts.has(targetId) && state.drafts.get(targetId) !== submittedDraft)) return;
      if (prevDraftText || (prevDraftImages && prevDraftImages.length > 0)) {
        state.drafts.set(targetId, { text: prevDraftText || "", images: prevDraftImages || [] });
        persistStoredDrafts(state.drafts, true);
      }
      if (isStillCurrent() && !el.promptInput.value && !state.pendingImages.length) {
        el.promptInput.value = prevDraftText || "";
        state.pendingImages = prevDraftImages || [];
        autoResizePrompt();
        renderAttachments();
      }
    };

    const confirmServerReceipt = () => {
      if (serverConfirmed) return;
      serverConfirmed = true;
      userMsg.localOnly = false;
      assistantMsg.localOnly = false;
      state.totalMessages = Math.max(state.totalMessages, preSendTotal + 1);
      clearPendingSubmission();
      if (state.activeSession && (state.activeSession.id === targetId || state.activeSession.id === recoveryTargetId)) {
        state.activeSession.empty = false;
      }
      if (!useOverride && state.drafts.get(targetId) === submittedDraft) {
        clearDraft(targetId);
      }
    };

    let resolveSendGate = null;
    const sendGate = new Promise((resolve) => {
      resolveSendGate = resolve;
    });
    const finishSendGate = (resolvedId = null) => {
      if (resolveSendGate) {
        const fn = resolveSendGate;
        resolveSendGate = null;
        fn(resolvedId);
      }
      if (state.inFlightSends.get(targetId) === sendGate) {
        state.inFlightSends.delete(targetId);
      }
    };
    state.inFlightSends.set(targetId, sendGate);

    try {
      const sendPayload = {
        text,
        image_ids: images.map((i) => i.id),
      };
      Object.assign(sendPayload, turnSelection(activeSess));
      start = apiFetch(`/api/sessions/${encodeURIComponent(targetId)}/send`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(sendPayload),
        signal: ac.signal,
      });

      state.streamStart = start;
      const res = await start;
      const serverSessId = res.ok ? (res.headers.get("X-Mbx-Session-Id") || targetId) : null;
      if (res.ok) {
        if (isStillCurrent()) state.turnId = res.headers.get("X-Mbx-Turn-Id") || "";
        // Clear draft as soon as the server confirms 200 OK even if the user switched away
        // mid-flight (prevents ghost duplicate draft when switching back).
        confirmServerReceipt();
        if (serverSessId && serverSessId !== targetId) {
          migrateDraft(targetId, serverSessId);
          const cachedSnap = state.sessionViewCache.get(targetId);
          if (cachedSnap && cachedSnap.session) {
            cacheSessionView(targetId, {
              ...cachedSnap,
              session: { ...cachedSnap.session, id: serverSessId, source: "managed" },
            });
          }
        } else if (isStillCurrent()) {
          snapshotCurrentSessionView(serverSessId || targetId);
        }
        loadSessions(true);
      } else {
        state.sessionViewCache.delete(targetId);
      }
      finishSendGate(serverSessId);

      if (!isStillCurrent()) {
        wasDetached = true;
        return;
      }

      if (!res.ok) {
        httpFailed = true;
        clearPendingSubmission();
        const errData = await res.json().catch(() => ({}));
        refreshRejectedSelection(errData.error);
        if (isStillCurrent()) {
          state.messages.pop(); // drop optimistic assistant placeholder
          if (res.status === 409) {
            // Turn became active on server right before send; restore draft and sync live state.
            state.messages.pop(); // drop optimistic user message
            restoreUnsentDraft();
            stopLiveRun();
            setStreaming(false);
            setStatus("Previous turn is still running — message kept in composer.", true);
            selectSession(targetId, true);
            return;
          }
          state.messages.push({ role: "error", text: errData.error || `Request failed (${res.status})`, localOnly: true });
          restoreUnsentDraft();
          stopLiveRun();
          setStreaming(false);
          renderMessages();
          scrollToBottom(false);
        }
        return;
      }

      if (!res.body) {
        confirmServerReceipt();
        needsRecovery = true;
        return;
      }

      confirmServerReceipt();
      state.lastStreamActivityAt = Date.now();
      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buf = "";
      let needParaBreak = false;

      const handleEvent = (evType, rawData) => {
        if (!isStillCurrent()) {
          wasDetached = true;
          return;
        }
        let ev;
        try {
          ev = JSON.parse(rawData);
        } catch {
          return;
        }
        switch (evType || ev.type) {
          case "meta":
            confirmServerReceipt();
            if (ev.session_id) {
              if (ev.session_id !== targetId) {
                migrateDraft(targetId, ev.session_id);
              }
              recoveryTargetId = ev.session_id;
              const stop = state.stops.get(targetId);
              if (stop) state.stops.set(recoveryTargetId, stop);
              if (state.streamAbort === ac) {
                state.streamSessionId = ev.session_id;
              }
              if (ev.session_id !== state.activeId) {
                state.activeId = ev.session_id;
                if (state.activeSession) {
                  state.activeSession.id = ev.session_id;
                  state.activeSession.source = "managed";
                }
              }
            }
            if (state.activeSession) {
              state.activeSession.empty = false;
              if (ev.external_id) state.activeSession.external_id = ev.external_id;
              if (ev.title) state.activeSession.title = ev.title;
              if (ev.model && !modelWrites.has(state.activeId)) {
                state.activeSession.model = ev.model;
                state.activeSession.model_label = ev.model_label || formatModelLabel(state.activeSession.harness, ev.model);
              }
              if (ev.effort && !modelWrites.has(state.activeId)) state.activeSession.effort = ev.effort;
              syncModelSwitchBaseline(state.activeSession);
              patchSessionInList(targetId, {
                ...state.activeSession,
                id: ev.session_id || state.activeSession.id,
                active: true,
                updated_at: new Date().toISOString(),
              });
            }
            renderHeader();
            break;
          case "delta":
            if (ev.text) {
              if (needParaBreak && assistantMsg.text) {
                if (!assistantMsg.text.endsWith("\n\n")) {
                  assistantMsg.text += assistantMsg.text.endsWith("\n") ? "\n" : "\n\n";
                }
                needParaBreak = false;
              }
              assistantMsg.text += ev.text;
              updateLiveRun({ phase: "streaming", currentTool: "" });
            }
            scheduleRender();
            break;
          case "thinking":
            if (ev.text) {
              if (assistantMsg.text) needParaBreak = true;
              assistantMsg.thinking += ev.text;
              updateLiveRun({ phase: "thinking", currentTool: "" });
            }
            scheduleRender();
            break;
          case "tool":
            if (ev.tool) {
              if (assistantMsg.text) needParaBreak = true;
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
              scheduleRender(true);
            }
            break;
          case "subagents":
            if (Array.isArray(ev.subagents)) {
              setSubagents(ev.subagents);
            }
            break;
          case "queue":
            setQueuedMessages(Array.isArray(ev.queued_messages) ? ev.queued_messages : []);
            break;
          case "usage":
            if (ev.usage) {
              assistantMsg.usage = ev.usage;
              scheduleRender(true);
            }
            break;
          case "error":
            sawError = true;
            if (ev.error) {
              state.messages.push({ role: "error", text: ev.error });
              renderMessages();
              scrollToBottom(false);
            }
            break;
          case "done":
            sawDone = true;
            assistantMsg.created_at = new Date().toISOString();
            if (ev.cancelled) {
              sawCancelled = true;
            }
            if (ev.has_queued) {
              sawHasQueued = true;
            }
            break;
        }
      };

      const dispatchSSEFrames = (flushFinal = false) => {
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
        if (flushFinal && buf.trim()) {
          let evType = "";
          const dataLines = [];
          for (const line of buf.split("\n")) {
            if (line.startsWith(":")) continue;
            if (line.startsWith("event:")) evType = line.slice(6).trim();
            else if (line.startsWith("data:")) dataLines.push(line.slice(5).trim());
          }
          buf = "";
          if (dataLines.length > 0) {
            handleEvent(evType, dataLines.join("\n"));
          }
        }
      };

      while (true) {
        const { done, value } = await reader.read();
        if (done) {
          buf += decoder.decode().replace(/\r\n/g, "\n");
          dispatchSSEFrames(true);
          break;
        }
        state.lastStreamActivityAt = Date.now();
        if (!isStillCurrent()) {
          wasDetached = true;
          break;
        }
        buf += decoder.decode(value, { stream: true }).replace(/\r\n/g, "\n");
        dispatchSSEFrames(false);
      }

      if (!sawDone && !sawError && !ac.signal.aborted && isStillCurrent()) {
        needsRecovery = true;
      }
    } catch (err) {
      if (streamDetached || myToken !== state.viewToken) {
        wasDetached = true;
        clearPendingSubmission();
      } else if (err && err.message === "Authentication required") {
        httpFailed = true;
        if (isStillCurrent()) {
          state.messages.pop(); // drop optimistic assistant placeholder
          state.messages.pop(); // drop optimistic user message
          restoreUnsentDraft();
          stopLiveRun();
          setStreaming(false);
          renderMessages();
        }
      } else if (err && err.name !== "AbortError") {
        needsRecovery = true;
      }
    } finally {
      finishSendGate(null);
      if (renderTimer) {
        clearTimeout(renderTimer);
        renderTimer = null;
      }
      if (state.streamAbort === ac) {
        state.streamStart = null;
        state.streamAbort = null;
        state.streamSessionId = null;
      }
      if (state.detachActiveStream === detachThisStream) {
        state.detachActiveStream = null;
      }
    }

    if (wasDetached || !isStillCurrent()) {
      loadSessions();
      return;
    }

    if (needsRecovery && !httpFailed) {
      const outcome = await recoverActiveTurn(recoveryTargetId, preSendTotal, myToken, restoreUnsentDraft);
      clearPendingSubmission();
      if (outcome !== "cancelled" && outcome !== "still_active" && outcome !== "switched" && myToken === state.viewToken) {
        stopLiveRun();
        setStreaming(false);
        renderMessages();
        loadSessions();
      }
      return;
    }

    finalizeToolStatuses(assistantMsg.tools, sawCancelled || ac.signal.aborted);
    assistantMsg.live = false;
    stopLiveRun();
    setStreaming(false);
    if (sawCancelled || ac.signal.aborted) {
      assistantMsg.stop_reason = "cancelled";
      setStatus("Stopped.");
    }
    // Drop empty placeholder assistant turn if only an error came back.
    if (!assistantMsg.stop_reason && !assistantMsg.text && !assistantMsg.thinking && assistantMsg.tools.length === 0) {
      const idx = state.messages.indexOf(assistantMsg);
      if (idx >= 0) state.messages.splice(idx, 1);
    } else {
      state.totalMessages = Math.max(state.totalMessages, preSendTotal + 2);
    }
    renderMessages();
    loadSessions();

    if (sawHasQueued || (!sawCancelled && state.queuedMessages.length > 0)) {
      selectSession(recoveryTargetId, true);
    } else if (state.activeSession && state.activeSession.harness === "agy") {
      // Refresh once to pull final subagent state if any ran during the turn.
      if (state.subagents.length > 0 || hasActiveSubagents(state.subagents)) {
        selectSession(recoveryTargetId, true);
      }
    }
  }

  function stopTurn() {
    const id = state.activeId;
    if (!id || !state.streaming || state.loadingSession || state.stops.has(id)) return;
    const stop = { sending: false };
    state.stops.set(id, stop);
    setStreaming(true);
    setStatus("Stopping…");
    stop.finished = finishStop(id, state.streamStart, state.streamAbort, state.turnId, stop);
  }

  async function finishStop(id, start, stream, turnId, stop) {
    const current = () => state.stops.get(state.activeId) === stop;
    let timer;
    try {
      if (start) {
        // Stop can be tapped before /send reaches the server. Wait for headers
        // instead of cancelling an idle session or a different browser's turn.
        const accepted = await Promise.race([start, new Promise((_, reject) => {
          timer = setTimeout(() => reject(new Error("Send not confirmed")), 12000);
        })]);
        clearTimeout(timer);
        if (!accepted.ok) return false;
        id = accepted.headers.get("X-Mbx-Session-Id") || id;
        turnId = accepted.headers.get("X-Mbx-Turn-Id") || turnId;
        state.stops.set(id, stop);
      }
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(id)}/cancel`, {
        method: "POST",
        headers: turnId ? { "X-Mbx-Turn-Id": turnId } : {},
        signal: AbortSignal.timeout?.(10000),
      });
      if (!res.ok) throw new Error("Stop failed");
      const data = await res.json();
      if (typeof data.cancelled !== "boolean") throw new Error("Stop not confirmed");
      if (!current()) return false;
      // The server either released this turn or no longer owns it. A late
      // response must never detach another turn, even in the same chat.
      if (stream && state.streamAbort === stream) detachStream();
      stopPoll();
      cancelRecovery();
      if (!turnId || state.turnId === turnId) {
        stopLiveRun();
        const last = state.messages.at(-1);
        if (last?.live) {
          last.live = false;
          if (data.cancelled) last.stop_reason = "cancelled";
          finalizeToolStatuses(last.tools, data.cancelled);
        }
        setStreaming(false);
        renderMessages();
      }
      // Retry the read only. Repeating Stop could affect a later turn.
      let synced = await selectSession(state.activeId, true);
      if (!synced && current()) {
        await new Promise(resolve => setTimeout(resolve, 300));
        if (current()) synced = await selectSession(state.activeId, true);
      }
      if (!current()) return false;
      if (!synced || state.streaming) {
        setStatus(synced ? "Another turn is running. Your draft is saved."
          : "Could not refresh the chat. Reload before sending. Your draft is saved.", true);
        return false;
      }
      if (data.cancelled) setStatus("Stopped.");
      return true;
    } catch {
      if (current()) setStatus("Could not confirm Stop. Check the turn and try again. Your draft is saved.", true);
      return false;
    } finally {
      clearTimeout(timer);
      const visible = current();
      for (const [key, pending] of state.stops) {
        if (pending === stop) state.stops.delete(key);
      }
      if (visible) setStreaming(state.streaming);
      loadSessions(true);
    }
  }

  // --- Viewport & mobile keyboard handling ---
  function setupViewportHandling() {
    let promptFocused = false;
    let dismissedKeyboard = false;
    let wasKeyboardOpen = false;
    let rafId = 0;
    let scrollResetPending = false;
    const vv0 = window.visualViewport;
    let lastVpW = vv0 ? Math.round(vv0.width) : window.innerWidth;
    let lastVpH = vv0 ? Math.round(vv0.height) : window.innerHeight;
    let idleViewportWidth = Math.round(window.innerWidth);
    let idleViewportHeight = Math.max(window.innerHeight, document.documentElement.clientHeight || 0);

    const applyViewport = () => {
      rafId = 0;
      const vv = window.visualViewport;
      const hasCoarsePointer = Boolean(window.matchMedia && window.matchMedia("(pointer: coarse)").matches);
      const isTouchMobile = window.innerWidth <= 820 && hasCoarsePointer;
      const isPinchZoomed = Boolean(vv && typeof vv.scale === "number" && vv.scale > 1.05);
      const curWidth = Math.round(window.innerWidth);
      if (Math.abs(curWidth - idleViewportWidth) > 40) {
        idleViewportWidth = curWidth;
        idleViewportHeight = Math.max(window.innerHeight, document.documentElement.clientHeight || 0);
      }
      if (
        isTouchMobile &&
        !promptFocused &&
        !isPinchZoomed &&
        vv &&
        vv.height > 0 &&
        Math.abs(window.innerHeight - vv.height) <= 80
      ) {
        idleViewportHeight = Math.max(
          idleViewportHeight,
          window.innerHeight,
          document.documentElement.clientHeight || 0,
          Math.round(vv.height)
        );
      }
      const layoutHeight = isTouchMobile
        ? Math.max(window.innerHeight, document.documentElement.clientHeight || 0, idleViewportHeight)
        : window.innerHeight;
      const heightDiff = vv && vv.height > 0 ? layoutHeight - vv.height : 0;
      if (dismissedKeyboard && vv && vv.height > 0 && heightDiff <= 40) {
        dismissedKeyboard = false;
      }
      let kbOpen = false;
      const vvShrunk = Boolean(!dismissedKeyboard && vv && vv.height > 0 && !isPinchZoomed && heightDiff > 110);
      let scrolledBack = false;
      if (vv && vv.height > 0) {
        kbOpen = vvShrunk || (isTouchMobile && promptFocused);
        // Safari and WKWebView can scroll the layout viewport when focusing or typing
        // in a bottom textarea; reset document scroll when not pinch-zoomed.
        if (!isPinchZoomed && (window.scrollY !== 0 || window.scrollX !== 0)) {
          window.scrollTo(0, 0);
          scrolledBack = true;
        } else {
          scrollResetPending = false;
        }
        // Only pin explicit visualViewport height while a virtual keyboard shrinks
        // the viewport. When idle (especially in iOS standalone PWAs with
        // viewport-fit=cover), visualViewport.height can under-report the full
        // screen height by the status-bar inset and leave dead empty space below
        // the composer; letting CSS `inset: 0` size `.app-shell` avoids that gap.
        if (vvShrunk) {
          const top = Math.max(0, Math.round(vv.offsetTop));
          const height = Math.max(80, Math.round(vv.height));
          document.documentElement.style.setProperty("--app-top", `${top}px`);
          document.documentElement.style.setProperty("--app-height", `${height}px`);
          el.app.classList.add("viewport-sized");
        } else {
          el.app.classList.remove("viewport-sized");
          document.documentElement.style.removeProperty("--app-top");
          document.documentElement.style.removeProperty("--app-height");
        }
      } else {
        if (window.scrollY !== 0 || window.scrollX !== 0) {
          window.scrollTo(0, 0);
          scrolledBack = true;
        } else {
          scrollResetPending = false;
        }
        el.app.classList.remove("viewport-sized");
        document.documentElement.style.removeProperty("--app-top");
        document.documentElement.style.removeProperty("--app-height");
        kbOpen = isTouchMobile && promptFocused;
      }
      el.app.classList.toggle("keyboard-open", kbOpen);
      syncSidebarLayout();
      const kbToggled = kbOpen !== wasKeyboardOpen;
      if (kbToggled) {
        autoResizePrompt();
      }
      const vpW = vv ? Math.round(vv.width) : window.innerWidth;
      const vpH = vv ? Math.round(vv.height) : window.innerHeight;
      const vpResized = vpW !== lastVpW || vpH !== lastVpH;
      // Pin after keyboard open/close and after a real viewport resize.
      // setScrollTopSafely suppresses scroll tracking so the clamp is not a scroll-up.
      if ((kbToggled || vpResized) && state.followBottom) {
        setScrollTopSafely(el.messagesWrap.scrollHeight);
      }
      wasKeyboardOpen = kbOpen;
      lastVpW = vpW;
      lastVpH = vpH;
      // window.scrollTo(0, 0) updates visualViewport.offsetTop asynchronously on iOS;
      // re-read once on the next frame so --app-top never sticks at the pre-scroll offset.
      if (scrolledBack && !scrollResetPending) {
        scrollResetPending = true;
        syncViewport();
      }
    };

    const syncViewport = () => {
      if (rafId) cancelAnimationFrame(rafId);
      rafId = requestAnimationFrame(applyViewport);
    };

    let vpTimers = [];
    const clearVpTimers = () => {
      for (const t of vpTimers) clearTimeout(t);
      vpTimers = [];
    };
    const scheduleVpSync = (ms) => {
      vpTimers.push(setTimeout(syncViewport, ms));
    };

    // A restored iOS tab may skip resize or report the old keyboard geometry
    // until the foreground transition finishes.
    const restoreViewport = () => {
      if (document.visibilityState !== "visible") return;
      clearVpTimers();
      promptFocused = document.activeElement === el.promptInput;
      syncViewport();
      scheduleVpSync(100);
      scheduleVpSync(400);
    };
    window.addEventListener("pageshow", restoreViewport);
    window.addEventListener("focus", restoreViewport);
    // iOS may dismiss the keyboard while backgrounded without changing
    // visualViewport.height. Ignore that stale height until an editor refocuses.
    const dismissKeyboard = () => {
      if (!window.matchMedia("(pointer: coarse)").matches) return;
      dismissedKeyboard = true;
      const editor = document.activeElement;
      if (editor?.matches("input, textarea, [contenteditable]")) editor.blur();
      promptFocused = false;
      clearVpTimers();
    };
    document.addEventListener("focusin", event => {
      if (event.target.matches("input, textarea, [contenteditable]")) {
        dismissedKeyboard = false;
        syncViewport();
        scheduleVpSync(150);
        scheduleVpSync(400);
      }
    });
    window.addEventListener("pagehide", dismissKeyboard);
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "hidden") dismissKeyboard();
      else restoreViewport();
    });
    if (window.visualViewport) {
      window.visualViewport.addEventListener("resize", syncViewport);
      window.visualViewport.addEventListener("scroll", syncViewport);
    }
    window.addEventListener("resize", syncViewport);
    window.addEventListener("scroll", syncViewport, { passive: true });
    el.promptInput.addEventListener("focusin", () => {
      clearVpTimers();
      dismissedKeyboard = false;
      promptFocused = true;
      applyViewport();
      scheduleVpSync(60);
      scheduleVpSync(180);
      scheduleVpSync(350);
      scheduleVpSync(600);
      scheduleVpSync(900);
    });
    const resyncIfPromptFocused = () => {
      if (document.activeElement === el.promptInput) {
        dismissedKeyboard = false;
        promptFocused = true;
        syncViewport();
      }
    };
    el.promptInput.addEventListener("input", resyncIfPromptFocused);
    el.promptInput.addEventListener("click", resyncIfPromptFocused);
    el.promptInput.addEventListener("focusout", () => {
      clearVpTimers();
      // Delay clearing promptFocused slightly so tapping Send/Stop/Mic on iOS Safari
      // never shifts the composer out from under the finger before the click event fires.
      vpTimers.push(setTimeout(() => {
        if (document.activeElement !== el.promptInput) {
          promptFocused = false;
          syncViewport();
        }
      }, 180));
      scheduleVpSync(320);
      scheduleVpSync(600);
    });
    for (const dlg of [el.newDialog, el.settingsDialog, el.authDialog]) {
      if (!dlg) continue;
      dlg.addEventListener("close", () => {
        dismissedKeyboard = false;
        promptFocused = document.activeElement === el.promptInput;
        syncViewport();
        scheduleVpSync(120);
        scheduleVpSync(350);
      });
    }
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
        rec.abort();
      } catch {
        try { rec.stop(); } catch { /* ignore */ }
      }
    }
  }

  // --- Composer Mic Dictation ---
  function renderMicButton() {
    el.btnMic.classList.toggle("listening", voice.dictating);
    el.btnMic.setAttribute("aria-pressed", voice.dictating ? "true" : "false");
    const label = voice.dictating ? "Stop dictation" : "Dictate message";
    el.btnMic.title = label;
    el.btnMic.setAttribute("aria-label", label);
  }

  function clearDictationTimer() {
    if (voice.dictationTimer) {
      clearTimeout(voice.dictationTimer);
      voice.dictationTimer = null;
    }
  }

  function showDictationStatus() {
    voice.dictationOwnsStatus = true;
    state.statusErrorUntil = 0;
    el.statusLine.classList.remove("error", "running");
    delete el.statusLine.dataset.phase;
    el.statusLine.classList.add("dictating");
    el.statusLine.textContent = "";

    const dot = document.createElement("span");
    dot.className = "status-dot";
    dot.setAttribute("aria-hidden", "true");

    const txt = document.createElement("span");
    txt.className = "status-text";
    txt.textContent = "Listening…";

    const stopBtn = document.createElement("button");
    stopBtn.type = "button";
    stopBtn.className = "status-cancel-btn";
    stopBtn.textContent = "Stop";
    stopBtn.setAttribute("aria-label", "Stop voice dictation");
    stopBtn.addEventListener("pointerdown", (e) => {
      if (document.activeElement === el.promptInput) e.preventDefault();
    });
    stopBtn.addEventListener("click", () => stopDictation());

    el.statusLine.append(dot, txt, stopBtn);
    el.statusLine.hidden = false;
  }

  function stopDictation({ preserveStatus = false } = {}) {
    const wasDictating = voice.dictating || Boolean(voice.dictationRec) || voice.dictationOwnsStatus;
    voice.dictating = false;
    clearDictationTimer();
    if (voice.dictationRec) {
      const rec = voice.dictationRec;
      voice.dictationRec = null;
      rec.onstart = null;
      rec.onaudiostart = null;
      rec.onresult = null;
      rec.onerror = null;
      rec.onend = null;
      try {
        rec.abort();
      } catch {
        try { rec.stop(); } catch { /* ignore */ }
      }
    }
    renderMicButton();
    const ownsStatus = voice.dictationOwnsStatus || el.statusLine.classList.contains("dictating");
    voice.dictationOwnsStatus = false;
    el.statusLine.classList.remove("dictating");
    if (!preserveStatus && ownsStatus && !state.stops.has(state.activeId)) {
      setStatus("");
      if (state.liveRun) renderLiveTick();
    }
    if (wasDictating) {
      maybeApplyPendingReload();
    }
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
    showDictationStatus();

    const armIdleWatchdog = () => {
      clearDictationTimer();
      voice.dictationTimer = setTimeout(() => {
        if (voice.dictationRec !== rec) return;
        stopDictation();
      }, DICTATION_IDLE_TIMEOUT_MS);
    };

    // Guard against mobile Safari/PWA SpeechRecognition hanging before start.
    clearDictationTimer();
    voice.dictationTimer = setTimeout(() => {
      if (voice.dictationRec !== rec) return;
      stopDictation({ preserveStatus: true });
      setStatus("Voice input timed out. Tap mic to retry.", true);
    }, DICTATION_START_TIMEOUT_MS);

    rec.onstart = () => {
      if (voice.dictationRec !== rec) return;
      armIdleWatchdog();
    };
    rec.onaudiostart = () => {
      if (voice.dictationRec !== rec) return;
      armIdleWatchdog();
    };

    let finalText = "";
    rec.onresult = (event) => {
      if (voice.dictationRec !== rec) return;
      armIdleWatchdog();
      let interim = "";
      for (let i = event.resultIndex; i < event.results.length; i++) {
        const res = event.results[i];
        const seg = res[0] ? res[0].transcript : "";
        if (res.isFinal) finalText += seg;
        else interim += seg;
      }
      el.promptInput.value = voice.dictationPrefix + (finalText + interim).trimStart();
      autoResizePrompt();
      saveCurrentDraft();
    };

    rec.onerror = (event) => {
      if (voice.dictationRec !== rec) return;
      const err = event && event.error;
      if (err === "not-allowed" || err === "service-not-allowed") {
        setStatus("Microphone permission denied. Allow mic access in browser settings.", true);
        stopDictation({ preserveStatus: true });
      } else if (err && err !== "aborted" && err !== "no-speech") {
        setStatus(`Voice input error: ${err}`, true);
        stopDictation({ preserveStatus: true });
      } else {
        stopDictation();
      }
    };

    rec.onend = () => {
      if (voice.dictationRec !== rec) return;
      stopDictation();
    };

    try {
      rec.start();
    } catch {
      setStatus("Could not start microphone.", true);
      stopDictation({ preserveStatus: true });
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
          await sendMessage(spoken);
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
  document.getElementById("btn-menu").addEventListener("click", () => {
    if (isMobileDrawerLayout()) openDrawer(true);
    else setSidebarOpen(!isSidebarOpen());
  });
  el.drawerScrim.addEventListener("click", () => openDrawer(false));
  document.getElementById("btn-new-session").addEventListener("click", () => { openDrawer(false); openNewDialog(); });
  document.getElementById("btn-refresh").addEventListener("click", () => loadSessions(true));
  if (el.sidebarDeviceSelect) {
    el.sidebarDeviceSelect.addEventListener("change", () => handleDeviceSwitch(el.sidebarDeviceSelect));
  }
  if (el.headerDeviceSelect) {
    el.headerDeviceSelect.addEventListener("change", () => handleDeviceSwitch(el.headerDeviceSelect));
  }
  const signOutBtn = document.getElementById("btn-sign-out");
  signOutBtn.addEventListener("click", async () => {
    if (signOutBtn.disabled) return;
    signOutBtn.disabled = true;
    try {
      const res = await fetch("/api/auth/logout", { method: "POST", credentials: "same-origin" });
      if (!res.ok) {
        setStatus("Could not sign out. Check connection and try again.", true);
        return;
      }
      beginViewTransition(null, { skipSaveDraft: true, skipRestoreDraft: true, skipCacheSnapshot: true });
      setStreaming(false);
      clearAllDrafts();
      endCallMode();
      if (state.authInfo.oidc) {
        window.history.replaceState({}, "", "/?logged_out=1");
      }
      state.sessions = [];
      state.sessionViewCache.clear();
      state.justFinished = { finished: {}, dismissed: {} };
      try { localStorage.removeItem(JUST_FINISHED_STORAGE_KEY); } catch {}
      state.activeSession = null;
      state.activeId = null;
      state.messages = [];
      state.totalMessages = 0;
      state.hasMoreMessages = false;
      state.nextBefore = 0;
      state.dismissedTerminalNotices.clear();
      state.dismissedContextNotices.clear();
      state.openedOlderGroups.clear();
      state.folderLimits.clear();
      renderSessions();
      renderHeader();
      renderMessages();
      await showAuth();
    } catch {
      setStatus("Could not sign out. Check connection and try again.", true);
    } finally {
      signOutBtn.disabled = false;
    }
  });

  if (el.btnSubagentsToggle) {
    el.btnSubagentsToggle.addEventListener("click", () => {
      state.subagentsUserToggled = true;
      state.subagentsExpanded = !state.subagentsExpanded;
      renderSubagents(true);
    });
  }
  if (el.btnSubagentsDismiss) {
    el.btnSubagentsDismiss.addEventListener("click", () => {
      state.subagentsDismissed = true;
      state.subagentsUserOpened = false;
      state.subagentsSawRunningInView = false;
      state.subagentsExpanded = false;
      renderSubagents(true);
    });
  }
  if (el.btnSubtitleSubagents) {
    el.btnSubtitleSubagents.addEventListener("click", () => {
      const opening = el.subagentsPanel.hidden;
      state.subagentsUserOpened = opening;
      state.subagentsDismissed = !opening;
      state.subagentsExpanded = opening;
      state.subagentsUserToggled = true;
      renderSubagents(true);
    });
  }

  el.btnNewSameFolder.addEventListener("click", () => createNewChatInSameFolder(el.btnNewSameFolder));
  el.btnDismissTerminalNotice.addEventListener("click", () => {
    if (state.activeSession) {
      state.dismissedTerminalNotices.add(state.activeSession.id);
    }
    renderTerminalNotice();
  });
  if (el.btnContextNew) {
    el.btnContextNew.addEventListener("click", () => createNewChatInSameFolder(el.btnContextNew));
  }
  if (el.btnDismissContextNotice) {
    el.btnDismissContextNotice.addEventListener("click", () => {
      if (state.activeSession && activeContextDismissKey) {
        state.dismissedContextNotices.set(state.activeSession.id, activeContextDismissKey);
      }
      renderContextNotice();
    });
  }
  if (el.btnDismissModelHint) {
    el.btnDismissModelHint.addEventListener("click", () => {
      state.modelSwitchHintDismissed = true;
      renderModelSwitchHint();
    });
  }
  el.newModelSelect.addEventListener("change", () => {
    state.newModelEdited = true;
    renderEffortControls();
  });
  el.codexModelGroup.addEventListener("change", () => {
    const s = state.activeSession;
    if (!harnessSupportsEffort(s?.harness)) return;
    const model = el.codexModelGroup.value;
    const choices = effortChoices(getHarnessMeta(s.harness), model, s.effort);
    handleModelOrEffortChange(model, choices.selected);
  });
  if (el.chatModelSelect) {
    el.chatModelSelect.addEventListener("change", () => {
      if (!state.activeSession || harnessSupportsEffort(state.activeSession.harness)) return;
      handleModelOrEffortChange(el.chatModelSelect.value || "");
    });
  }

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

  function pauseBackgroundTimers() {
    persistStoredDraftsNow(state.drafts);
    clearBootstrapRetry();
    stopPoll();
    stopSessionsRefresh();
    if (state.liveTimer) {
      clearInterval(state.liveTimer);
      state.liveTimer = null;
    }
    stopSubagentTimer();
    stopSubagentViewPoll();
    stopContextTimer();
  }

  function handlePageResume() {
    const now = Date.now();
    if (now - state.lastResumeAt < 250) return;
    state.lastResumeAt = now;

    syncSidebarLayout();
    if (!state.authInfo.authenticated && (!el.authDialog || !el.authDialog.open)) {
      const staleBootstrap = bootstrapping && bootstrapStartedAt > 0 && now - bootstrapStartedAt > 4000;
      if (!bootstrapping || staleBootstrap) {
        bootstrapRetryCount = 0;
        bootstrap(staleBootstrap);
      }
      return;
    }
    maybeApplyPendingReload();
    if (state.authInfo.authenticated) {
      if (metaLoadedAt === 0) {
        loadMeta().catch(() => false);
      }
      loadSessions(true);
    } else {
      scheduleSessionsRefresh();
    }
    startContextTimer();
    renderContextNotice();
    if (state.liveRun && !state.liveTimer) {
      state.liveTimer = setInterval(renderLiveTick, 1000);
      renderLiveTick();
    }
    if (hasActiveSubagents(state.subagents) && !state.subagentTimer) {
      state.subagentTimer = setInterval(tickSubagentElapsed, 1000);
      tickSubagentElapsed();
    }
    if (state.viewingSubagentId) {
      fetchSubagentTranscript(state.viewingSubagentId, { poll: true, keepScroll: true });
    }
    if (state.stops.has(state.activeId)) return;
    if (state.recoveryTriggerNow) {
      state.recoveryTriggerNow();
    } else if (state.activeId && !state.streamAbort) {
      selectSession(state.activeId, true);
    } else if (state.activeId && state.streamAbort) {
      renderMessages(true);
      const id = state.activeId;
      const myToken = state.viewToken;
      // If the tab/phone slept longer than 20s without SSE activity, the TCP
      // socket is dead/half-open on iOS — detach immediately and sync state.
      if (state.lastStreamActivityAt > 0 && Date.now() - state.lastStreamActivityAt > 20000 && state.streamSessionId === id) {
        detachStream();
        selectSession(id, true);
      } else {
        const originalStream = state.streamAbort;
        const probeStreamOnResume = (attempt = 0) => {
          if (myToken !== state.viewToken || state.activeId !== id || state.streamAbort !== originalStream || document.visibilityState !== "visible") {
            return;
          }
          apiFetch(`/api/sessions/${encodeURIComponent(id)}?limit=1&lite=1`)
            .then((r) => (r.ok ? r.json() : Promise.reject(new Error(`HTTP ${r.status}`))))
            .then((data) => {
              if (state.streamAbort !== originalStream || !data || myToken !== state.viewToken || state.activeId !== id) return;
              if (!data.active && state.streamAbort && state.streamSessionId === id) {
                // Stream stalled while backgrounded and turn already completed on server.
                detachStream();
                selectSession(id, true);
              } else if (data.active && data.active_run) {
                // Detect half-open iOS TCP SSE socket (server pings every 10s; >15s silence means dead stream).
                if (state.lastStreamActivityAt > 0 && Date.now() - state.lastStreamActivityAt > 15000 && state.streamSessionId === id) {
                  detachStream();
                  selectSession(id, true);
                  return;
                }
                const ar = data.active_run;
                updateLiveRun({
                  startedAtMs: Date.now() - Math.max(0, Number(ar.elapsed_sec || 0)) * 1000,
                  phase: ar.phase || "starting",
                  currentTool: ar.current_tool || "",
                });
                if (Array.isArray(data.subagents)) setSubagents(data.subagents);
                if (Array.isArray(data.queued_messages)) setQueuedMessages(data.queued_messages);
              }
            })
            .catch(() => {
              if (state.streamAbort !== originalStream) return;
              // iOS Wi-Fi / Tailscale often needs 1-3s after wake before sockets come up.
              if (attempt < 3 && myToken === state.viewToken && state.activeId === id && state.streamAbort && document.visibilityState === "visible") {
                setTimeout(() => probeStreamOnResume(attempt + 1), 1500);
              } else if (myToken === state.viewToken && state.activeId === id && state.streamAbort && state.streamSessionId === id) {
                detachStream();
                selectSession(id, true);
              }
            });
        };
        probeStreamOnResume(0);
      }
    }
    if (voice.callActive) {
      acquireWakeLock();
    }
  }

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState !== "visible") {
      if (voice.dictating) stopDictation();
      persistStoredDraftsNow(state.drafts);
      pauseBackgroundTimers();
      return;
    }
    handlePageResume();
  });
  window.addEventListener("pagehide", () => {
    if (voice.dictating) stopDictation();
    try {
      if (state.activeId) sessionStorage.setItem(REOPEN_SESSION_KEY, state.activeId);
      else sessionStorage.removeItem(REOPEN_SESSION_KEY);
    } catch {
      // Storage may be disabled.
    }
    persistStoredDraftsNow(state.drafts);
  });
  window.addEventListener("pageshow", (e) => {
    if (document.visibilityState === "visible") {
      if (e && e.persisted) state.lastResumeAt = 0;
      handlePageResume();
    }
  });

  if (el.btnArchiveSession) {
    el.btnArchiveSession.addEventListener("click", () => {
      if (!state.activeSession) return;
      archiveSession(state.activeSession, !state.activeSession.archived);
    });
  }

  el.btnDeleteSession.addEventListener("click", async () => {
    if (!state.activeSession || state.activeSession.source !== "managed") return;
    await deleteSession(state.activeSession);
  });

  try {
    const savedSort = localStorage.getItem("mbx-session-sort") || "recent";
    el.sessionSort.value = VALID_SESSION_SORTS.has(savedSort) ? savedSort : "recent";
    if (el.sessionSort.value === "done" && state.statusFilter === "active") {
      state.statusFilter = "all";
      saveStatusFilter("all");
    }
  } catch { /* Storage is optional. */ }
  el.sessionSort.addEventListener("change", () => {
    if (el.sessionSort.value === "done" && state.statusFilter === "active") {
      state.statusFilter = "all";
      saveStatusFilter(state.statusFilter);
    }
    try { localStorage.setItem("mbx-session-sort", el.sessionSort.value); } catch { /* optional */ }
    renderSessions(true);
  });
  el.sessionAgent.addEventListener("change", () => renderSessions(true));
  let sessionSearchTimer = null;
  el.sessionSearch.addEventListener("input", () => {
    state.filter = el.sessionSearch.value;
    if (sessionSearchTimer) clearTimeout(sessionSearchTimer);
    sessionSearchTimer = setTimeout(() => {
      sessionSearchTimer = null;
      renderSessions();
    }, 70);
  });

  window.addEventListener("online", () => {
    if (document.hidden) return;
    if (!state.authInfo.authenticated) {
      if (!el.authDialog || !el.authDialog.open) {
        bootstrapRetryCount = 0;
        bootstrap(true);
      }
      return;
    }
    if (metaLoadedAt === 0) {
      loadMeta().catch(() => false);
    }
    loadSessions(true);
    if (state.activeId && !state.streamAbort && !state.stops.has(state.activeId)) {
      selectSession(state.activeId, true);
    }
  });

  if (el.sessionStatusFilter) {
    el.sessionStatusFilter.addEventListener("click", (e) => {
      const btn = e.target.closest(".status-filter-btn");
      if (!btn || !VALID_STATUS_FILTERS.has(btn.dataset.status)) return;
      state.statusFilter = btn.dataset.status;
      saveStatusFilter(state.statusFilter);
      renderSessions(true);
    });
    el.sessionStatusFilter.addEventListener("keydown", (e) => {
      const tabs = Array.from(el.sessionStatusFilter.querySelectorAll(".status-filter-btn"));
      const idx = tabs.indexOf(document.activeElement);
      if (idx < 0 || !tabs.length) return;
      let nextIdx = -1;
      if (e.key === "ArrowRight") nextIdx = (idx + 1) % tabs.length;
      else if (e.key === "ArrowLeft") nextIdx = (idx - 1 + tabs.length) % tabs.length;
      else if (e.key === "Home") nextIdx = 0;
      else if (e.key === "End") nextIdx = tabs.length - 1;
      if (nextIdx < 0) return;
      e.preventDefault();
      const target = tabs[nextIdx];
      if (VALID_STATUS_FILTERS.has(target.dataset.status)) {
        state.statusFilter = target.dataset.status;
        saveStatusFilter(state.statusFilter);
        renderSessions(true);
        target.focus();
      }
    });
  }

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

  document.getElementById("btn-close-new").addEventListener("click", () => { cancelCreate(); el.newDialog.close(); });
  document.getElementById("btn-cancel-new").addEventListener("click", () => { cancelCreate(); el.newDialog.close(); });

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

  if (el.newWorktreeToggle) {
    el.newWorktreeToggle.addEventListener("change", () => {
      state.newWorktreeEdited = true;
      if (el.newWorktreeBranchWrap) {
        el.newWorktreeBranchWrap.hidden = !el.newWorktreeToggle.checked;
      }
    });
  }

  el.newDialog.addEventListener("cancel", cancelCreate);
  el.newForm.addEventListener("submit", (e) => {
    e.preventDefault();
    if (pendingCreate) return;
    el.newError.hidden = true;
    const cwd = el.newCwdInput.value.trim();
    if (!cwd || (state.cwdFilter.trim() && !state.cwdVisibleItems.some(item => item.path === cwd))) {
      el.newError.textContent = "Choose a workspace folder.";
      el.newError.hidden = false;
      el.newCwdSearch.focus();
      return;
    }
    const useWorktree = Boolean(el.newWorktreeField && !el.newWorktreeField.hidden && el.newWorktreeToggle && el.newWorktreeToggle.checked);
    const payload = {
      harness: state.selectedHarness,
      cwd,
      model: el.newModelSelect.value || "",
      effort: state.selectedEffort,
      title: el.newTitleInput.value.trim(),
    };
    if (useWorktree) {
      payload.worktree = true;
      const customBranch = el.newWorktreeBranch ? el.newWorktreeBranch.value.trim() : "";
      if (customBranch) payload.worktree_branch = customBranch;
    }
    createChat(payload, el.newForm.querySelector('button[type="submit"]'), true);
  });

  // Prevent iOS Safari / touch blur of #prompt-input when tapping composer controls,
  // which otherwise shifts the viewport and cancels the click event mid-tap.
  function keepComposerFocusOnTap(btn) {
    if (!btn) return;
    btn.addEventListener("pointerdown", (e) => {
      if (document.activeElement === el.promptInput) {
        e.preventDefault();
      }
    });
    btn.addEventListener("mousedown", (e) => {
      if (document.activeElement === el.promptInput) {
        e.preventDefault();
      }
    });
  }
  keepComposerFocusOnTap(el.btnSend);
  keepComposerFocusOnTap(el.btnStop);
  keepComposerFocusOnTap(el.btnMic);
  keepComposerFocusOnTap(el.btnAttach);

  el.btnSend.addEventListener("click", () => sendMessage());
  el.btnStop.addEventListener("click", stopTurn);

  el.promptInput.addEventListener("input", () => {
    if (voice.dictating) stopDictation();
    scheduleAutoResizePrompt();
    saveCurrentDraft();
    updateComposerPalette();
    if (!el.promptInput.value.trim()) {
      maybeApplyPendingReload();
    }
  });
  el.promptInput.addEventListener("click", () => updateComposerPalette());
  el.promptInput.addEventListener("keyup", (e) => {
    if (e.key === "ArrowLeft" || e.key === "ArrowRight" || e.key === "Home" || e.key === "End") {
      updateComposerPalette();
    }
  });
  el.promptInput.addEventListener("blur", () => {
    setTimeout(() => {
      if (document.activeElement !== el.promptInput && (!el.composerPalette || !el.composerPalette.contains(document.activeElement))) {
        closeComposerPalette();
      }
    }, 120);
  });
  const lightboxState = {
    gallery: [],
    index: 0,
    swipe: null,
  };

  function renderLightboxCurrent() {
    const item = lightboxState.gallery[lightboxState.index];
    if (!item) return;
    if (el.lightboxError) el.lightboxError.hidden = true;
    el.lightboxImg.hidden = false;
    el.lightboxImg.src = item.url;
    el.lightboxImg.alt = item.alt || "Attached preview";
    if (el.lightboxCaption) {
      el.lightboxCaption.textContent = item.alt || "";
      el.lightboxCaption.title = item.path || item.alt || "";
    }
    const total = lightboxState.gallery.length;
    if (el.lightboxCounter) {
      el.lightboxCounter.hidden = total <= 1;
      el.lightboxCounter.textContent = total > 1 ? `${lightboxState.index + 1} / ${total}` : "";
    }
    if (el.lightboxPrev) el.lightboxPrev.hidden = total <= 1;
    if (el.lightboxNext) el.lightboxNext.hidden = total <= 1;
    if (el.lightboxDownload) {
      if (item.downloadUrl) {
        el.lightboxDownload.href = item.downloadUrl;
        el.lightboxDownload.download = fileBaseName(item.path || item.alt || "image");
        el.lightboxDownload.dataset.fetchUrl = item.url || item.downloadUrl;
        el.lightboxDownload.hidden = false;
      } else {
        el.lightboxDownload.hidden = true;
      }
    }
    if (el.lightboxFolder) {
      el.lightboxFolder.hidden = !item.dir;
    }
  }

  function stepLightbox(delta) {
    const total = lightboxState.gallery.length;
    if (total <= 1) return;
    lightboxState.index = (lightboxState.index + delta + total) % total;
    renderLightboxCurrent();
  }

  function openLightbox(url, alt, triggerEl, opts = null) {
    state.lightboxReturnFocus = triggerEl || document.activeElement;
    if (opts && Array.isArray(opts.gallery) && opts.gallery.length > 0) {
      lightboxState.gallery = opts.gallery.slice();
      lightboxState.index = Math.max(0, Math.min(opts.index || 0, lightboxState.gallery.length - 1));
    } else {
      lightboxState.gallery = [{
        url,
        alt: alt || "Attached preview",
        path: opts?.path || "",
        dir: opts?.dir || "",
        downloadUrl: opts?.downloadUrl || "",
      }];
      lightboxState.index = 0;
    }
    renderLightboxCurrent();
    if (!el.lightbox.open) el.lightbox.showModal();
    if (el.lightboxClose) el.lightboxClose.focus();
  }

  function closeLightbox() {
    if (el.lightbox.open) el.lightbox.close();
    el.lightboxImg.src = "";
    lightboxState.gallery = [];
    lightboxState.index = 0;
    lightboxState.swipe?.reset();
    const target = state.lightboxReturnFocus;
    state.lightboxReturnFocus = null;
    if (target && typeof target.focus === "function") target.focus();
  }

  function isIOSLikeDevice() {
    const ua = navigator.userAgent || "";
    return /iPad|iPhone|iPod/.test(ua) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
  }

  // Keep standalone iOS PWAs from navigating the top-level WebView into an
  // inescapable QuickLook download screen: fetch the file (hitting HTTP cache
  // when already previewed) and present the native Share Sheet ("Save Image" /
  // "Save to Files") on iOS, or trigger a blob download on desktop browsers.
  async function downloadFileSafely(href, fetchUrl, filename, triggerEl) {
    if (!href || href === "#") return;
    if (triggerEl && triggerEl.getAttribute("aria-busy") === "true") return;
    const safeName = fileBaseName(filename || "download");
    if (triggerEl) triggerEl.setAttribute("aria-busy", "true");
    try {
      const targetUrl = fetchUrl || href;
      const res = await fetch(targetUrl, { credentials: "same-origin", cache: "force-cache" });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const blob = await res.blob();
      const mime = blob.type || "application/octet-stream";

      if (isIOSLikeDevice() && typeof navigator.share === "function" && typeof File === "function") {
        const file = new File([blob], safeName, { type: mime });
        if (typeof navigator.canShare !== "function" || navigator.canShare({ files: [file] })) {
          try {
            await navigator.share({ files: [file], title: safeName });
            return;
          } catch (err) {
            if (err && err.name === "AbortError") return;
          }
        }
      }

      if (isIOSLikeDevice()) {
        // Fallback on iOS when Web Share is unavailable: open in a separate
        // SFSafariViewController sheet (with a native Done button) instead of
        // replacing the standalone PWA WebView.
        window.open(href, "_blank", "noopener,noreferrer");
        return;
      }

      const blobUrl = URL.createObjectURL(blob);
      const tmp = document.createElement("a");
      tmp.href = blobUrl;
      tmp.download = safeName;
      tmp.rel = "noopener noreferrer";
      tmp.style.display = "none";
      document.body.appendChild(tmp);
      tmp.click();
      tmp.remove();
      setTimeout(() => URL.revokeObjectURL(blobUrl), 60000);
    } catch {
      window.open(href, "_blank", "noopener,noreferrer");
    } finally {
      if (triggerEl) triggerEl.removeAttribute("aria-busy");
    }
  }

  document.addEventListener("click", (e) => {
    const link = e.target && typeof e.target.closest === "function"
      ? e.target.closest('a[data-safe-download="1"]')
      : null;
    if (!link) return;
    const href = link.getAttribute("href");
    if (!href || href === "#") return;
    e.preventDefault();
    downloadFileSafely(href, link.dataset.fetchUrl || "", link.getAttribute("download") || "", link);
  });

  // --- Same-tab file, Markdown, HTML sandbox, video, and folder viewer ---
  const fileViewerState = {
    history: [],
    forward: [],
    current: null,
    returnFocus: null,
    reqGen: 0,
    iframeEl: null,
    iframeHomeUrl: "",
    iframePrefix: "",
    iframeCanBack: false,
    iframeCanForward: false,
  };

  function syncFileViewerNav() {
    if (el.fileViewerBack) el.fileViewerBack.hidden = fileViewerState.history.length === 0;
    if (el.fileViewerForward) el.fileViewerForward.hidden = fileViewerState.forward.length === 0;
    const isHtml = Boolean(fileViewerState.iframeEl && fileViewerState.iframeHomeUrl);
    if (el.fileViewerNav) el.fileViewerNav.hidden = !isHtml;
    if (el.fileViewerFrameBack) {
      el.fileViewerFrameBack.disabled = !fileViewerState.iframeCanBack && fileViewerState.history.length === 0;
    }
    if (el.fileViewerFrameForward) {
      el.fileViewerFrameForward.disabled = !fileViewerState.iframeCanForward && fileViewerState.forward.length === 0;
    }
  }

  function closeFileViewer() {
    if (!el.fileViewer) return;
    fileViewerState.reqGen++;
    if (el.fileViewerBody) el.fileViewerBody.replaceChildren();
    if (el.fileViewer.open) el.fileViewer.close();
    fileViewerState.history = [];
    fileViewerState.forward = [];
    fileViewerState.current = null;
    fileViewerState.iframeEl = null;
    fileViewerState.iframeHomeUrl = "";
    fileViewerState.iframePrefix = "";
    fileViewerState.iframeCanBack = false;
    fileViewerState.iframeCanForward = false;
    syncFileViewerNav();
    const target = fileViewerState.returnFocus;
    fileViewerState.returnFocus = null;
    if (target && typeof target.focus === "function") target.focus();
  }

  function renderViewerError(msg) {
    if (!el.fileViewerBody) return;
    const box = document.createElement("div");
    box.className = "file-viewer-empty";
    box.textContent = msg || "Could not load file preview.";
    el.fileViewerBody.replaceChildren(box);
  }

  function renderViewerDirectory(data) {
    const wrap = document.createElement("div");
    wrap.className = "fv-dir";

    if (data.parent) {
      const upBtn = document.createElement("button");
      upBtn.type = "button";
      upBtn.className = "btn btn-ghost btn-sm fv-up-btn";
      upBtn.textContent = "↑ Up one folder";
      upBtn.addEventListener("click", () => {
        openFileViewer({ path: data.parent, name: fileBaseName(data.parent), kind: "dir" }, upBtn, { pushHistory: true });
      });
      wrap.appendChild(upBtn);
    }

    const entries = Array.isArray(data.entries) ? data.entries : [];
    if (entries.length === 0) {
      const empty = document.createElement("p");
      empty.className = "file-viewer-empty";
      empty.textContent = "This folder has no viewable files.";
      wrap.appendChild(empty);
      return wrap;
    }

    const dirs = entries.filter((e) => e.kind === "dir");
    const images = entries.filter((e) => e.kind === "image");
    const others = entries.filter((e) => e.kind !== "dir" && e.kind !== "image");

    if (dirs.length > 0) {
      const dirGrid = document.createElement("div");
      dirGrid.className = "fv-dir-grid";
      for (const d of dirs) {
        const b = document.createElement("button");
        b.type = "button";
        b.className = "fv-dir-card";
        const badge = document.createElement("span");
        badge.className = "file-link-badge";
        badge.textContent = "DIR";
        const name = document.createElement("span");
        name.className = "fv-dir-name";
        name.textContent = d.name;
        b.append(badge, name);
        b.addEventListener("click", () => {
          openFileViewer({ path: d.path, name: d.name, kind: "dir" }, b, { pushHistory: true });
        });
        dirGrid.appendChild(b);
      }
      wrap.appendChild(dirGrid);
    }

    if (images.length > 0) {
      const gallery = images.map((im) => ({
        url: im.raw_url,
        alt: im.name,
        path: im.path,
        dir: data.path,
        downloadUrl: im.download_url,
      }));
      const imgGrid = document.createElement("div");
      imgGrid.className = "fv-img-grid";
      images.forEach((im, idx) => {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "fv-thumb";
        const elImg = document.createElement("img");
        elImg.src = im.raw_url;
        elImg.alt = im.name;
        elImg.loading = "lazy";
        const cap = document.createElement("span");
        cap.className = "fv-thumb-name";
        cap.textContent = im.name;
        btn.append(elImg, cap);
        btn.addEventListener("click", () => {
          openLightbox(im.raw_url, im.name, btn, { gallery, index: idx });
        });
        imgGrid.appendChild(btn);
      });
      wrap.appendChild(imgGrid);
    }

    if (others.length > 0) {
      const list = document.createElement("div");
      list.className = "fv-file-list";
      for (const f of others) {
        const row = document.createElement("div");
        row.className = "fv-file-row";
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "fv-file-btn";
        const badge = document.createElement("span");
        badge.className = "file-link-badge";
        badge.textContent = fileKindGlyph(f.kind);
        const name = document.createElement("span");
        name.className = "fv-file-name";
        name.textContent = f.name;
        const size = document.createElement("span");
        size.className = "fv-file-size";
        size.textContent = formatByteSize(f.size);
        btn.append(badge, name, size);
        btn.addEventListener("click", () => {
          openFileViewer({ path: f.path, name: f.name, kind: f.kind }, btn, { pushHistory: true });
        });
        row.appendChild(btn);
        if (f.download_url) {
          const dl = document.createElement("a");
          dl.className = "media-card-dl";
          dl.href = f.download_url;
          dl.download = f.name;
          dl.target = "_blank";
          dl.rel = "noopener noreferrer";
          dl.dataset.safeDownload = "1";
          dl.dataset.fetchUrl = f.raw_url || f.download_url;
          dl.title = `Download ${f.name}`;
          dl.textContent = "↓";
          row.appendChild(dl);
        }
        list.appendChild(row);
      }
      wrap.appendChild(list);
    }

    if (data.truncated) {
      const note = document.createElement("p");
      note.className = "fv-note";
      note.textContent = "Showing the first 500 entries in this folder.";
      wrap.appendChild(note);
    }
    return wrap;
  }

  function renderViewerText(text, lineStart, lineEnd, truncated) {
    const wrap = document.createElement("div");
    wrap.className = "fv-text-wrap";

    const bar = document.createElement("div");
    bar.className = "fv-text-bar";
    const info = document.createElement("span");
    info.className = "fv-note";
    info.textContent = lineStart ? `Lines ${lineStart}${lineEnd > lineStart ? `–${lineEnd}` : ""}` : `${text.split("\n").length} lines`;
    const copyBtn = document.createElement("button");
    copyBtn.type = "button";
    copyBtn.className = "copy-btn";
    copyBtn.textContent = "Copy";
    copyBtn.addEventListener("click", async () => {
      try {
        await copyPlainText(text);
        copyBtn.textContent = "Copied";
        setTimeout(() => { copyBtn.textContent = "Copy"; }, 1400);
      } catch {
        copyBtn.textContent = "Failed";
      }
    });
    bar.append(info, copyBtn);
    wrap.appendChild(bar);

    const pre = document.createElement("pre");
    pre.className = "fv-code";
    const lines = text.replace(/\r\n/g, "\n").split("\n");
    let scrollTarget = null;
    for (let idx = 0; idx < lines.length; idx++) {
      const ln = idx + 1;
      const row = document.createElement("div");
      row.className = "fv-code-line";
      if (lineStart && ln >= lineStart && ln <= (lineEnd || lineStart)) {
        row.classList.add("highlighted");
        if (!scrollTarget) scrollTarget = row;
      }
      const num = document.createElement("span");
      num.className = "fv-code-num";
      num.textContent = String(ln);
      const code = document.createElement("span");
      code.className = "fv-code-src";
      code.textContent = lines[idx] || " ";
      row.append(num, code);
      pre.appendChild(row);
    }
    wrap.appendChild(pre);

    if (truncated) {
      const note = document.createElement("p");
      note.className = "fv-note";
      note.textContent = "Preview capped at 512 KB. Use Download for the full file.";
      wrap.appendChild(note);
    }
    if (scrollTarget) {
      requestAnimationFrame(() => scrollTarget.scrollIntoView({ block: "center" }));
    }
    return wrap;
  }

  async function openFileViewer(target, triggerEl, opts = {}) {
    if (!el.fileViewer || !target || !target.path) return;
    if (!el.fileViewer.open) {
      fileViewerState.returnFocus = triggerEl || document.activeElement;
      fileViewerState.history = [];
      fileViewerState.forward = [];
      el.fileViewer.showModal();
    } else if (opts.pushHistory && fileViewerState.current) {
      fileViewerState.history.push(fileViewerState.current);
      fileViewerState.forward = [];
    }
    fileViewerState.current = target;
    fileViewerState.iframeEl = null;
    fileViewerState.iframeHomeUrl = "";
    fileViewerState.iframePrefix = "";
    fileViewerState.iframeCanBack = false;
    fileViewerState.iframeCanForward = false;
    syncFileViewerNav();
    el.fileViewer.classList.remove("is-html-preview");
    if (el.fileViewerTitle) el.fileViewerTitle.textContent = target.name || fileBaseName(target.path);
    if (el.fileViewerMeta) el.fileViewerMeta.textContent = target.path;
    if (el.fileViewerFolder) el.fileViewerFolder.hidden = true;
    if (el.fileViewerCopy) {
      el.fileViewerCopy.hidden = true;
      el.fileViewerCopy.dataset.copyUrl = "";
      el.fileViewerCopy.textContent = "Copy link";
    }
    if (el.fileViewerOpen) el.fileViewerOpen.hidden = true;
    if (el.fileViewerDownload) el.fileViewerDownload.hidden = true;

    const loading = document.createElement("p");
    loading.className = "file-viewer-empty";
    loading.textContent = "Loading preview…";
    el.fileViewerBody.replaceChildren(loading);

    const gen = ++fileViewerState.reqGen;
    try {
      const res = await apiFetch(buildFileAPIURL("preview", target));
      if (gen !== fileViewerState.reqGen) return;
      if (!res.ok) {
        let msg = `Preview unavailable (${res.status})`;
        try {
          const errData = await res.json();
          if (errData && errData.error) msg = errData.error;
        } catch {}
        renderViewerError(msg);
        return;
      }
      const data = await res.json();
      if (gen !== fileViewerState.reqGen) return;

      if (el.fileViewerTitle) el.fileViewerTitle.textContent = data.name || target.name;
      if (el.fileViewerMeta) {
        const metaBits = [];
        if (data.kind !== "dir") metaBits.push(formatByteSize(data.size));
        metaBits.push(data.path || target.path);
        el.fileViewerMeta.textContent = metaBits.join(" · ");
      }
      if (el.fileViewerFolder) {
        const folderPath = data.kind === "dir" ? "" : (data.parent || "");
        el.fileViewerFolder.hidden = !folderPath;
        el.fileViewerFolder.dataset.folderPath = folderPath;
      }
      if (el.fileViewerDownload) {
        if (data.download_url) {
          el.fileViewerDownload.href = data.download_url;
          el.fileViewerDownload.download = data.name || "download";
          el.fileViewerDownload.dataset.fetchUrl = data.raw_url || data.download_url;
          el.fileViewerDownload.hidden = false;
        } else {
          el.fileViewerDownload.hidden = true;
        }
      }
      const htmlPreviewUrl = data.kind === "html" ? (data.preview_url || data.sandbox_url || "") : "";
      el.fileViewer.classList.toggle("is-html-preview", data.kind === "html");
      if (el.fileViewerCopy) {
        if (data.kind === "html" && htmlPreviewUrl) {
          el.fileViewerCopy.dataset.copyUrl = new URL(htmlPreviewUrl, window.location.href).toString();
          el.fileViewerCopy.textContent = "Copy link";
          el.fileViewerCopy.hidden = false;
        } else {
          el.fileViewerCopy.dataset.copyUrl = "";
          el.fileViewerCopy.hidden = true;
        }
      }
      if (el.fileViewerOpen) {
        if (data.kind === "pdf" && data.raw_url) {
          el.fileViewerOpen.href = data.raw_url;
          el.fileViewerOpen.textContent = "Open";
          el.fileViewerOpen.hidden = false;
        } else if (data.kind === "html" && htmlPreviewUrl) {
          el.fileViewerOpen.href = htmlPreviewUrl;
          el.fileViewerOpen.textContent = "Open in browser";
          el.fileViewerOpen.hidden = false;
        } else {
          el.fileViewerOpen.hidden = true;
        }
      }

      const body = el.fileViewerBody;
      body.replaceChildren();

      if (data.kind === "dir") {
        body.appendChild(renderViewerDirectory(data));
      } else if (data.kind === "markdown") {
        const article = document.createElement("article");
        article.className = "fv-markdown md";
        const ctx = createMarkdownContext({ baseDir: data.dir, inViewer: true });
        article.appendChild(renderMarkdown(data.text || "", ctx));
        const shelf = buildMediaShelf(ctx);
        if (shelf) article.appendChild(shelf);
        if (data.truncated) {
          const note = document.createElement("p");
          note.className = "fv-note";
          note.textContent = "Preview capped at 512 KB. Use Download for the full file.";
          article.appendChild(note);
        }
        body.appendChild(article);
      } else if (data.kind === "text") {
        body.appendChild(renderViewerText(data.text || "", target.lineStart, target.lineEnd, Boolean(data.truncated)));
      } else if (data.kind === "html" && htmlPreviewUrl) {
        const note = document.createElement("p");
        note.className = "fv-note fv-sandbox-note";
        note.textContent = data.preview_url
          ? "Sandboxed preview (isolated origin · local project assets enabled). Use Open in browser for full screen."
          : "Sandboxed static preview (isolated origin — external/relative script fetches are blocked).";
        const frame = document.createElement("iframe");
        frame.className = "file-viewer-frame";
        frame.setAttribute("sandbox", data.preview_url ? "allow-scripts allow-forms allow-popups" : "allow-scripts");
        frame.setAttribute("referrerpolicy", "no-referrer");
        frame.title = data.name || "HTML preview";
        frame.src = htmlPreviewUrl;
        body.append(note, frame);

        const prefixMatch = htmlPreviewUrl.match(/^(\/p\/[^/]+\/)/);
        fileViewerState.iframeEl = frame;
        fileViewerState.iframeHomeUrl = htmlPreviewUrl;
        fileViewerState.iframePrefix = prefixMatch ? prefixMatch[1] : "";
        fileViewerState.iframeCanBack = false;
        fileViewerState.iframeCanForward = false;
        if (el.fileViewerFrameOpen) el.fileViewerFrameOpen.href = htmlPreviewUrl;
        let loadCount = 0;
        frame.addEventListener("load", () => {
          if (fileViewerState.iframeEl !== frame) return;
          loadCount++;
          if (loadCount > 1) {
            fileViewerState.iframeCanBack = true;
            syncFileViewerNav();
          }
        });
        syncFileViewerNav();
      } else if (data.kind === "video" && data.raw_url) {
        const vid = document.createElement("video");
        vid.className = "file-viewer-video";
        vid.controls = true;
        vid.playsInline = true;
        vid.setAttribute("playsinline", "");
        vid.preload = "metadata";
        vid.src = data.raw_url;
        body.appendChild(vid);
      } else if (data.kind === "audio" && data.raw_url) {
        const aud = document.createElement("audio");
        aud.className = "file-viewer-audio";
        aud.controls = true;
        aud.preload = "metadata";
        aud.src = data.raw_url;
        body.appendChild(aud);
      } else if (data.kind === "image" && data.raw_url) {
        const img = document.createElement("img");
        img.className = "file-viewer-img";
        img.src = data.raw_url;
        img.alt = data.name || "Image preview";
        img.addEventListener("click", () => {
          openLightbox(data.raw_url, data.name, img, {
            path: data.path,
            dir: data.parent || data.dir,
            downloadUrl: data.download_url,
          });
        });
        body.appendChild(img);
      } else if (data.kind === "pdf" && data.raw_url) {
        const card = document.createElement("div");
        card.className = "file-viewer-empty";
        const p = document.createElement("p");
        p.textContent = "PDF ready to view in your browser's native PDF reader.";
        const openBtn = document.createElement("a");
        openBtn.className = "btn btn-primary btn-sm";
        openBtn.href = data.raw_url;
        openBtn.target = "_blank";
        openBtn.rel = "noopener noreferrer";
        openBtn.textContent = "Open PDF";
        card.append(p, openBtn);
        body.appendChild(card);
      } else {
        renderViewerError("Binary file — use Download above to open it on your device.");
      }
    } catch (err) {
      if (gen !== fileViewerState.reqGen) return;
      renderViewerError(err && err.message ? err.message : "Failed to load file preview.");
    }
  }

  function isComposerModalOpen() {
    return Boolean(
      el.newDialog?.open ||
      el.settingsDialog?.open ||
      el.usageDialog?.open ||
      el.commandsDialog?.open ||
      el.authDialog?.open ||
      el.fileViewer?.open ||
      el.lightbox?.open
    );
  }

  function isUnrelatedEditable(target) {
    if (!(target instanceof Element)) return false;
    if (target === el.promptInput || el.promptInput?.contains(target)) return false;
    return target.matches("input, textarea, [contenteditable='true'], [contenteditable='']");
  }

  document.addEventListener("keydown", (e) => {
    if (el.lightbox?.open) {
      if (e.key === "Escape") {
        e.preventDefault();
        closeLightbox();
        return;
      }
      if (e.key === "ArrowLeft") {
        e.preventDefault();
        stepLightbox(-1);
        return;
      }
      if (e.key === "ArrowRight") {
        e.preventDefault();
        stepLightbox(1);
        return;
      }
    }
    if (e.key === "Escape") {
      if (el.fileViewer?.open) {
        e.preventDefault();
        closeFileViewer();
      } else if (isMobileDrawerLayout() && el.sidebar.classList.contains("open") && !isComposerModalOpen()) {
        e.preventDefault();
        openDrawer(false);
      } else if (voice.dictating) {
        e.preventDefault();
        stopDictation();
      } else if (state.viewingSubagentId && !state.editingQueueId && !el.newDialog?.open && !el.settingsDialog?.open && !el.authDialog?.open) {
        e.preventDefault();
        closeSubagentView();
      }
    }
  });
  el.promptInput.addEventListener("keydown", (e) => {
    if (paletteState.open && paletteState.items.length > 0 && !e.isComposing) {
      if (e.key === "ArrowDown") {
        e.preventDefault();
        stepComposerPalette(1);
        return;
      }
      if (e.key === "ArrowUp") {
        e.preventDefault();
        stepComposerPalette(-1);
        return;
      }
      if (e.key === "Tab" || (e.key === "Enter" && !e.shiftKey)) {
        e.preventDefault();
        const picked = paletteState.items[paletteState.activeIdx] || paletteState.items[0];
        if (picked) applyPaletteItem(picked);
        return;
      }
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        dismissComposerPaletteForCurrentInput();
        return;
      }
    }
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      sendMessage();
    }
  });

  el.btnAttach.addEventListener("click", () => el.fileInput.click());
  el.fileInput.addEventListener("change", () => {
    const files = Array.from(el.fileInput.files || []);
    el.fileInput.value = "";
    uploadImages(files);
  });

  document.addEventListener("paste", (e) => {
    if (isComposerModalOpen() || isUnrelatedEditable(document.activeElement)) return;
    const items = e.clipboardData && e.clipboardData.items;
    if (!items) return;
    const files = [];
    for (const item of items) {
      if (item.kind === "file") {
        const file = item.getAsFile();
        if (file && isAllowedUploadFile(file)) {
          e.preventDefault();
          files.push(file);
        }
      }
    }
    if (files.length) uploadImages(files);
  });

  // Drag and drop image support
  let dragDepth = 0;
  document.addEventListener("dragenter", (e) => {
    if (isComposerModalOpen()) return;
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
    if (isComposerModalOpen()) return;
    if (e.dataTransfer && Array.from(e.dataTransfer.types).includes("Files")) {
      e.preventDefault();
    }
  });
  document.addEventListener("drop", (e) => {
    dragDepth = 0;
    el.dropHint.hidden = true;
    if (isComposerModalOpen()) return;
    const files = e.dataTransfer && e.dataTransfer.files;
    if (!files || files.length === 0) return;
    e.preventDefault();
    uploadImages(Array.from(files));
  });

  el.lightbox.addEventListener("click", (e) => {
    if (e.target === el.lightbox || e.target === el.lightboxClose || e.target.classList.contains("lightbox-stage")) {
      closeLightbox();
    }
  });
  el.lightbox.addEventListener("cancel", (e) => {
    e.preventDefault();
    closeLightbox();
  });
  if (el.lightboxClose) {
    el.lightboxClose.addEventListener("click", closeLightbox);
  }
  if (el.lightboxPrev) {
    el.lightboxPrev.addEventListener("click", (e) => {
      e.stopPropagation();
      stepLightbox(-1);
    });
  }
  if (el.lightboxNext) {
    el.lightboxNext.addEventListener("click", (e) => {
      e.stopPropagation();
      stepLightbox(1);
    });
  }
  if (el.lightboxFolder) {
    el.lightboxFolder.addEventListener("click", (e) => {
      e.stopPropagation();
      const item = lightboxState.gallery[lightboxState.index];
      const dir = item && item.dir;
      if (!dir) return;
      closeLightbox();
      openFileViewer({ path: dir, name: fileBaseName(dir), kind: "dir" }, el.lightboxFolder, { pushHistory: false });
    });
  }
  if (el.lightboxImg) {
    el.lightboxImg.addEventListener("error", () => {
      if (!el.lightbox.open || !el.lightboxImg.getAttribute("src")) return;
      el.lightboxImg.hidden = true;
      if (el.lightboxError) el.lightboxError.hidden = false;
    });
  }
  if (aiView().attachSwipeNav) {
    lightboxState.swipe = aiView().attachSwipeNav(el.lightbox, {
      stageSelector: ".lightbox-stage",
      canSwipe: () => Boolean(el.lightbox.open && lightboxState.gallery.length > 1),
      onStep: (delta) => stepLightbox(delta),
    });
  }

  if (el.fileViewerClose) {
    el.fileViewerClose.addEventListener("click", closeFileViewer);
  }
  if (el.fileViewerBack) {
    el.fileViewerBack.addEventListener("click", () => {
      const prev = fileViewerState.history.pop();
      if (!prev) return;
      if (fileViewerState.current) fileViewerState.forward.push(fileViewerState.current);
      openFileViewer(prev, el.fileViewerBack, { pushHistory: false });
    });
  }
  if (el.fileViewerForward) {
    el.fileViewerForward.addEventListener("click", () => {
      const next = fileViewerState.forward.pop();
      if (!next) return;
      if (fileViewerState.current) fileViewerState.history.push(fileViewerState.current);
      openFileViewer(next, el.fileViewerForward, { pushHistory: false });
    });
  }
  if (el.fileViewerFrameBack) {
    el.fileViewerFrameBack.addEventListener("click", () => {
      if (fileViewerState.iframeCanBack && fileViewerState.iframeEl?.contentWindow) {
        fileViewerState.iframeEl.contentWindow.postMessage({ type: "mbx-preview-nav", action: "back" }, "*");
        return;
      }
      const prev = fileViewerState.history.pop();
      if (prev) {
        if (fileViewerState.current) fileViewerState.forward.push(fileViewerState.current);
        openFileViewer(prev, el.fileViewerFrameBack, { pushHistory: false });
      }
    });
  }
  if (el.fileViewerFrameForward) {
    el.fileViewerFrameForward.addEventListener("click", () => {
      if (fileViewerState.iframeCanForward && fileViewerState.iframeEl?.contentWindow) {
        fileViewerState.iframeEl.contentWindow.postMessage({ type: "mbx-preview-nav", action: "forward" }, "*");
        return;
      }
      const next = fileViewerState.forward.pop();
      if (next) {
        if (fileViewerState.current) fileViewerState.history.push(fileViewerState.current);
        openFileViewer(next, el.fileViewerFrameForward, { pushHistory: false });
      }
    });
  }
  if (el.fileViewerFrameHome) {
    el.fileViewerFrameHome.addEventListener("click", () => {
      if (!fileViewerState.iframeEl || !fileViewerState.iframeHomeUrl) return;
      fileViewerState.iframeEl.src = fileViewerState.iframeHomeUrl;
      fileViewerState.iframeCanBack = false;
      fileViewerState.iframeCanForward = false;
      if (el.fileViewerOpen) el.fileViewerOpen.href = fileViewerState.iframeHomeUrl;
      if (el.fileViewerFrameOpen) el.fileViewerFrameOpen.href = fileViewerState.iframeHomeUrl;
      syncFileViewerNav();
    });
  }
  window.addEventListener("message", (e) => {
    if (!fileViewerState.iframeEl || e.source !== fileViewerState.iframeEl.contentWindow) return;
    const msg = e.data;
    if (!msg || typeof msg !== "object" || msg.type !== "mbx-preview-state") return;
    if (typeof msg.title === "string" && msg.title.trim() && el.fileViewerTitle) {
      el.fileViewerTitle.textContent = msg.title.trim().slice(0, 120);
    }
    if (typeof msg.canBack === "boolean") fileViewerState.iframeCanBack = msg.canBack;
    if (typeof msg.canForward === "boolean") fileViewerState.iframeCanForward = msg.canForward;
    if (typeof msg.path === "string" && fileViewerState.iframePrefix && msg.path.startsWith(fileViewerState.iframePrefix)) {
      if (el.fileViewerOpen) el.fileViewerOpen.href = msg.path;
      if (el.fileViewerFrameOpen) el.fileViewerFrameOpen.href = msg.path;
      if (el.fileViewerCopy) el.fileViewerCopy.dataset.copyUrl = new URL(msg.path, window.location.href).toString();
    }
    syncFileViewerNav();
  });
  if (el.fileViewerFolder) {
    el.fileViewerFolder.addEventListener("click", () => {
      const folderPath = el.fileViewerFolder.dataset.folderPath || "";
      if (!folderPath) return;
      openFileViewer({ path: folderPath, name: fileBaseName(folderPath), kind: "dir" }, el.fileViewerFolder, { pushHistory: true });
    });
  }
  if (el.fileViewerCopy) {
    el.fileViewerCopy.addEventListener("click", async () => {
      const url = el.fileViewerCopy.dataset.copyUrl || "";
      if (!url) return;
      try {
        await navigator.clipboard.writeText(url);
        el.fileViewerCopy.textContent = "Copied";
        setTimeout(() => {
          if (el.fileViewerCopy && el.fileViewerCopy.dataset.copyUrl === url) {
            el.fileViewerCopy.textContent = "Copy link";
          }
        }, 1600);
      } catch {
        window.prompt("Copy preview link:", url);
      }
    });
  }
  if (el.fileViewer) {
    el.fileViewer.addEventListener("click", (e) => {
      if (e.target === el.fileViewer) closeFileViewer();
    });
    el.fileViewer.addEventListener("cancel", (e) => {
      e.preventDefault();
      closeFileViewer();
    });
  }

  function renderVersionInfo() {
    const shortShell = CLIENT_SHELL_VERSION.replace(/^mbx-web-shell-/, "");
    const ver = String(state.version || shortShell).trim();
    if (el.appVersionTag) {
      el.appVersionTag.textContent = ver;
    }
    if (el.settingsShellVersion) {
      el.settingsShellVersion.textContent = `mbx-web ${ver}`;
    }
  }

  if (el.btnUpdateApp) {
    el.btnUpdateApp.addEventListener("click", () => {
      reloadIntoUpdatedShell(true);
    });
  }
  if (el.btnReloadApp) {
    el.btnReloadApp.addEventListener("click", () => {
      if (el.settingsDialog && el.settingsDialog.open) el.settingsDialog.close();
      reloadIntoUpdatedShell(true);
    });
  }
  if (el.appVersionTag && el.settingsDialog) {
    el.appVersionTag.addEventListener("click", () => {
      applyDisplayPrefs();
      renderVersionInfo();
      if (!el.settingsDialog.open) el.settingsDialog.showModal();
    });
  }
  renderVersionInfo();

  if (el.btnSettings && el.settingsDialog) {
    el.btnSettings.addEventListener("click", () => {
      openDrawer(false);
      applyDisplayPrefs();
      if (!el.settingsDialog.open) el.settingsDialog.showModal();
    });
  }
  if (el.btnCloseSettings && el.settingsDialog) {
    el.btnCloseSettings.addEventListener("click", () => el.settingsDialog.close());
  }
  if (el.btnDoneSettings && el.settingsDialog) {
    el.btnDoneSettings.addEventListener("click", () => el.settingsDialog.close());
  }

  // --- Slash commands (/), $skill picker, and non-interrupting Usage popup ---
  const LOCAL_SLASH_COMMANDS = Object.freeze([
    {
      id: "usage",
      name: "usage",
      aliases: ["quota"],
      kind: "local",
      badge: "Popup",
      desc: "Show live account quota limits and this session's token usage without interrupting active turns.",
    },
    {
      id: "context",
      name: "context",
      aliases: [],
      kind: "local",
      badge: "Popup",
      desc: "Inspect this session's context window size and token breakdown.",
    },
    {
      id: "skills",
      name: "skills",
      aliases: [],
      kind: "local",
      badge: "Popup",
      desc: "Browse installed skills for the active agent and insert one into the message box.",
    },
    {
      id: "model",
      name: "model",
      aliases: [],
      kind: "local",
      badge: "UI",
      desc: "Open the model and reasoning effort picker for this chat.",
    },
    {
      id: "new",
      name: "new",
      aliases: ["clear"],
      kind: "local",
      badge: "UI",
      desc: "Start a new conversation.",
    },
    {
      id: "settings",
      name: "settings",
      aliases: ["config"],
      kind: "local",
      badge: "UI",
      desc: "Open display settings.",
    },
    {
      id: "help",
      name: "help",
      aliases: ["commands"],
      kind: "local",
      badge: "Popup",
      desc: "Show all slash commands, skills, and syntax for the active agent.",
    },
  ]);

  const AGENT_SLASH_COMMANDS = Object.freeze({
    agy: Object.freeze([
      { name: "plan", kind: "agent", badge: "Agent", desc: "Explore the codebase and draft a reviewable implementation plan." },
      { name: "goal", kind: "agent", badge: "Agent", desc: "Run autonomously until the goal is verified complete." },
      { name: "compact", kind: "agent", badge: "Agent", desc: "Summarize the conversation into a compaction checkpoint to free context." },
      { name: "grill-me", kind: "agent", badge: "Agent", desc: "Interview you one question at a time to resolve design decisions before coding." },
      { name: "boost", kind: "agent", badge: "Agent", desc: "Run deep multi-agent reasoning, planning, and verification." },
      { name: "swarm", kind: "agent", badge: "Agent", desc: "Launch a swarm of named workers coordinating on a shared board." },
      { name: "teamwork", kind: "agent", badge: "Agent", desc: "Launch collaborative multi-agent teams for larger projects." },
      { name: "browser", kind: "agent", badge: "Agent", desc: "Delegate web browsing or in-browser UI verification to the browser subagent." },
      { name: "learn", kind: "agent", badge: "Agent", desc: "Capture session corrections as persistent rules or skills." },
      { name: "schedule", kind: "agent", badge: "Agent", desc: "Set a one-shot timer or recurring cron schedule." },
      { name: "btw", kind: "agent", badge: "Agent", desc: "Ask a side question without derailing the main task." },
    ]),
    codex: Object.freeze([]),
    grok: Object.freeze([]),
  });

  function skillPrefixForHarness(harness) {
    return harness === "codex" ? "$" : "/";
  }

  function activeComposerHarness() {
    if (state.activeSession && state.activeSession.harness) {
      return state.activeSession.harness;
    }
    return state.selectedHarness || "agy";
  }

  function activeComposerCwd() {
    if (state.activeSession && state.activeSession.cwd) {
      return state.activeSession.cwd;
    }
    return "";
  }

  function matchLocalCommand(text) {
    const trimmed = String(text || "").trim();
    if (!trimmed.startsWith("/")) return null;
    if (/\s/.test(trimmed)) return null;
    const token = trimmed.slice(1).toLowerCase();
    if (!token) return null;
    for (const cmd of LOCAL_SLASH_COMMANDS) {
      if (cmd.name === token || (cmd.aliases && cmd.aliases.includes(token))) {
        return cmd.id;
      }
    }
    return null;
  }

  function detectComposerTrigger(text, cursorPos) {
    const str = String(text || "");
    const pos = typeof cursorPos === "number" ? Math.max(0, Math.min(cursorPos, str.length)) : str.length;
    const before = str.slice(0, pos);
    const after = str.slice(pos);
    // Avoid triggering while editing in the middle of a path/word like /home/user.
    if (after.length > 0 && !/^\s/.test(after)) {
      return null;
    }
    const slashMatch = /^\/([a-zA-Z0-9_-]*)$/.exec(before);
    if (slashMatch) {
      return { mode: "slash", query: slashMatch[1], start: 0, end: pos };
    }
    const skillMatch = /(^|\s)\$([a-zA-Z0-9_-]*)$/.exec(before);
    if (skillMatch) {
      const dollarIdx = pos - skillMatch[2].length - 1;
      return { mode: "skill", query: skillMatch[2], start: dollarIdx, end: pos };
    }
    return null;
  }

  const skillsCache = new Map();
  const skillsInFlight = new Map();
  const SKILLS_CACHE_TTL_MS = 5 * 60 * 1000;
  const MAX_SKILLS_CACHE_ENTRIES = 24;

  function skillsCacheKey(harness, cwd) {
    return `${harness || "agy"}|${cwd || ""}`;
  }

  function getCachedSkills(harness, cwd) {
    const entry = skillsCache.get(skillsCacheKey(harness, cwd));
    if (!entry) return null;
    if ((Date.now() - entry.loadedAt) >= SKILLS_CACHE_TTL_MS) return null;
    return entry;
  }

  function setCachedSkills(key, entry) {
    skillsCache.delete(key);
    skillsCache.set(key, entry);
    while (skillsCache.size > MAX_SKILLS_CACHE_ENTRIES) {
      const oldest = skillsCache.keys().next().value;
      if (oldest === undefined) break;
      skillsCache.delete(oldest);
    }
  }

  async function ensureSkillsLoaded(harness, cwd, force = false) {
    const h = harness || "agy";
    const key = skillsCacheKey(h, cwd);
    const existing = skillsCache.get(key);
    if (!force && existing && (Date.now() - existing.loadedAt) < SKILLS_CACHE_TTL_MS) {
      return existing;
    }
    if (skillsInFlight.has(key)) {
      return skillsInFlight.get(key);
    }
    const params = new URLSearchParams({ harness: h });
    if (cwd) params.set("cwd", cwd);
    const p = (async () => {
      try {
        const res = await apiFetch(`/api/skills?${params.toString()}`);
        if (!res.ok) return existing || { skills: [], skillPrefix: skillPrefixForHarness(h), loadedAt: Date.now() };
        const data = await res.json();
        const entry = {
          skills: Array.isArray(data.skills) ? data.skills : [],
          skillPrefix: data.skill_prefix || skillPrefixForHarness(h),
          loadedAt: Date.now(),
        };
        setCachedSkills(key, entry);
        return entry;
      } catch {
        return existing || { skills: [], skillPrefix: skillPrefixForHarness(h), loadedAt: Date.now() };
      } finally {
        skillsInFlight.delete(key);
      }
    })();
    skillsInFlight.set(key, p);
    return p;
  }

  const paletteState = {
    open: false,
    mode: "",
    query: "",
    start: 0,
    end: 0,
    items: [],
    activeIdx: 0,
    dismissedValue: "",
  };

  function closeComposerPalette() {
    paletteState.open = false;
    paletteState.items = [];
    paletteState.activeIdx = 0;
    if (el.composerPalette) {
      el.composerPalette.hidden = true;
    }
  }

  function dismissComposerPaletteForCurrentInput() {
    paletteState.dismissedValue = el.promptInput ? el.promptInput.value : "";
    closeComposerPalette();
  }

  function scoreMatch(query, name, aliases, desc) {
    const q = String(query || "").trim().toLowerCase();
    if (!q) return 10;
    const n = String(name || "").toLowerCase();
    if (n === q) return 100;
    if (n.startsWith(q)) return 80;
    if (Array.isArray(aliases) && aliases.some((a) => a.toLowerCase().startsWith(q))) return 70;
    if (n.includes(q)) return 50;
    if (String(desc || "").toLowerCase().includes(q)) return 25;
    return 0;
  }

  function buildPaletteItems(mode, query, harness, skillList) {
    const q = String(query || "").trim().toLowerCase();
    const nativePrefix = skillPrefixForHarness(harness);
    const out = [];

    if (mode === "slash") {
      for (const cmd of LOCAL_SLASH_COMMANDS) {
        const sc = scoreMatch(q, cmd.name, cmd.aliases, cmd.desc);
        if (sc > 0) {
          out.push({
            id: cmd.id,
            name: cmd.name,
            display: "/" + cmd.name,
            kind: "local",
            badge: cmd.badge,
            desc: cmd.desc,
            score: sc + 1000,
          });
        }
      }
      const agentCmds = AGENT_SLASH_COMMANDS[harness] || [];
      for (const cmd of agentCmds) {
        const sc = scoreMatch(q, cmd.name, null, cmd.desc);
        if (sc > 0) {
          out.push({
            name: cmd.name,
            display: "/" + cmd.name,
            kind: "agent",
            badge: cmd.badge,
            desc: cmd.desc,
            score: sc + 500,
          });
        }
      }
      // Show installed skills under / for harnesses that invoke skills with /skill-name.
      if (nativePrefix === "/") {
        for (const sk of skillList) {
          if (sk.slash_disabled) continue;
          const sc = scoreMatch(q, sk.name, null, sk.description);
          if (sc > 0) {
            out.push({
              name: sk.name,
              display: "/" + sk.name,
              insertToken: "/" + sk.name,
              kind: "skill",
              badge: sk.scope === "workspace" ? "Workspace skill" : "Skill",
              desc: sk.description || "Installed skill",
              score: sc + (sk.scope === "workspace" ? 220 : 200),
            });
          }
        }
      }
    } else if (mode === "skill") {
      for (const sk of skillList) {
        const sc = scoreMatch(q, sk.name, null, sk.description);
        if (sc > 0) {
          const tok = nativePrefix + sk.name;
          out.push({
            name: sk.name,
            display: "$" + sk.name,
            insertToken: tok,
            kind: "skill",
            badge: nativePrefix === "/" ? `→ ${tok}` : (sk.scope === "workspace" ? "Workspace" : "Skill"),
            desc: sk.description || "Installed skill",
            score: sc + (sk.scope === "workspace" ? 220 : 200),
          });
        }
      }
    }

    out.sort((a, b) => (b.score - a.score) || a.name.localeCompare(b.name));
    return out.slice(0, 18);
  }

  function renderComposerPalette() {
    if (!el.composerPalette || !el.composerPaletteList) return;
    if (!paletteState.open) {
      el.composerPalette.hidden = true;
      return;
    }
    const harness = activeComposerHarness();
    const nativePrefix = skillPrefixForHarness(harness);
    if (el.composerPaletteTitle) {
      el.composerPaletteTitle.textContent = paletteState.mode === "skill" ? "Skills" : "Commands";
    }
    if (el.composerPaletteHint) {
      el.composerPaletteHint.textContent = paletteState.mode === "skill"
        ? (nativePrefix === "/" ? `${harness} uses /skill · Enter/Tab` : `${harness} uses $skill · Enter/Tab`)
        : "Popup cmds never interrupt · ↑↓ Enter";
    }
    el.composerPaletteList.replaceChildren();
    if (paletteState.items.length === 0) {
      const empty = document.createElement("div");
      empty.className = "palette-empty";
      empty.textContent = paletteState.mode === "skill"
        ? "No matching skills found for this agent."
        : "No matching commands.";
      el.composerPaletteList.appendChild(empty);
      el.composerPalette.hidden = false;
      return;
    }

    paletteState.activeIdx = Math.max(0, Math.min(paletteState.activeIdx, paletteState.items.length - 1));
    paletteState.items.forEach((item, idx) => {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "palette-item" + (idx === paletteState.activeIdx ? " active" : "");
      btn.setAttribute("role", "option");
      btn.setAttribute("aria-selected", String(idx === paletteState.activeIdx));

      const main = document.createElement("span");
      main.className = "palette-item-main";
      const top = document.createElement("span");
      top.className = "palette-item-top";
      const name = document.createElement("span");
      name.className = "palette-item-name";
      name.textContent = item.display;
      top.appendChild(name);
      main.appendChild(top);
      if (item.desc) {
        const desc = document.createElement("span");
        desc.className = "palette-item-desc";
        desc.textContent = item.desc;
        main.appendChild(desc);
      }

      const right = document.createElement("span");
      right.className = "palette-item-right";
      const kind = document.createElement("span");
      kind.className = `palette-kind ${item.kind}`;
      kind.textContent = item.badge;
      const enter = document.createElement("span");
      enter.className = "palette-enter";
      enter.setAttribute("aria-hidden", "true");
      enter.textContent = "↵";
      right.append(kind, enter);

      btn.append(main, right);
      btn.addEventListener("pointerdown", (e) => {
        e.preventDefault();
      });
      btn.addEventListener("mousedown", (e) => {
        e.preventDefault();
      });
      btn.addEventListener("click", () => applyPaletteItem(item));
      el.composerPaletteList.appendChild(btn);
    });
    el.composerPalette.hidden = false;
    const activeEl = el.composerPaletteList.children[paletteState.activeIdx];
    if (activeEl && typeof activeEl.scrollIntoView === "function") {
      activeEl.scrollIntoView({ block: "nearest" });
    }
  }

  function stepComposerPalette(delta) {
    if (!paletteState.open || paletteState.items.length === 0) return;
    const n = paletteState.items.length;
    paletteState.activeIdx = (paletteState.activeIdx + delta + n) % n;
    renderComposerPalette();
  }

  function updateComposerPalette() {
    if (!el.promptInput) return;
    const val = el.promptInput.value;
    if (paletteState.dismissedValue && val === paletteState.dismissedValue) {
      closeComposerPalette();
      return;
    }
    paletteState.dismissedValue = "";
    const pos = typeof el.promptInput.selectionStart === "number" ? el.promptInput.selectionStart : val.length;
    const trig = detectComposerTrigger(val, pos);
    if (!trig) {
      closeComposerPalette();
      return;
    }
    const harness = activeComposerHarness();
    const cwd = activeComposerCwd();
    const cached = getCachedSkills(harness, cwd);
    const skillList = cached ? cached.skills : [];

    paletteState.open = true;
    paletteState.mode = trig.mode;
    paletteState.query = trig.query;
    paletteState.start = trig.start;
    paletteState.end = trig.end;
    paletteState.items = buildPaletteItems(trig.mode, trig.query, harness, skillList);
    paletteState.activeIdx = 0;
    renderComposerPalette();

    if (!cached && state.authInfo.authenticated) {
      ensureSkillsLoaded(harness, cwd).then((entry) => {
        if (!paletteState.open) return;
        const curPos = typeof el.promptInput.selectionStart === "number" ? el.promptInput.selectionStart : el.promptInput.value.length;
        const curTrig = detectComposerTrigger(el.promptInput.value, curPos);
        if (!curTrig || curTrig.mode !== trig.mode) return;
        paletteState.query = curTrig.query;
        paletteState.start = curTrig.start;
        paletteState.end = curTrig.end;
        paletteState.items = buildPaletteItems(curTrig.mode, curTrig.query, activeComposerHarness(), entry.skills || []);
        paletteState.activeIdx = 0;
        renderComposerPalette();
      });
    }
  }

  function insertTextIntoComposer(token, replaceStart, replaceEnd) {
    const val = el.promptInput.value;
    const start = typeof replaceStart === "number" ? replaceStart : (typeof el.promptInput.selectionStart === "number" ? el.promptInput.selectionStart : val.length);
    const end = typeof replaceEnd === "number" ? replaceEnd : (typeof el.promptInput.selectionEnd === "number" ? el.promptInput.selectionEnd : start);
    const before = val.slice(0, start);
    const after = val.slice(end);
    const needsLeadingSpace = before.length > 0 && !/\s$/.test(before);
    const needsTrailingSpace = after.length === 0 || !/^\s/.test(after);
    const insert = (needsLeadingSpace ? " " : "") + token + (needsTrailingSpace ? " " : "");
    el.promptInput.value = before + insert + after;
    const caret = before.length + insert.length;
    el.promptInput.focus();
    try {
      el.promptInput.setSelectionRange(caret, caret);
    } catch {
      // ignore on unsupported inputs
    }
    autoResizePrompt();
    saveCurrentDraft();
  }

  function applyPaletteItem(item) {
    if (!item) return;
    const start = paletteState.start;
    const end = paletteState.end;
    closeComposerPalette();
    if (item.kind === "local") {
      const val = el.promptInput.value;
      const next = (val.slice(0, start) + val.slice(end)).trim();
      el.promptInput.value = next;
      autoResizePrompt();
      saveCurrentDraft(state.activeId || NEW_DRAFT_KEY, true);
      runLocalCommand(item.id);
      return;
    }
    const token = item.insertToken || ("/" + item.name);
    insertTextIntoComposer(token, start, end);
  }

  function runLocalCommand(id) {
    switch (id) {
      case "usage":
        openUsageDialog({ refresh: false, focusSession: false });
        return;
      case "context":
        openUsageDialog({ refresh: false, focusSession: true });
        return;
      case "skills":
        openCommandsDialog("skills");
        return;
      case "help":
        openCommandsDialog("commands");
        return;
      case "new":
        openNewDialog();
        return;
      case "settings":
        openDrawer(false);
        applyDisplayPrefs();
        renderVersionInfo();
        if (el.settingsDialog && !el.settingsDialog.open) el.settingsDialog.showModal();
        return;
      case "model":
        if (!state.activeSession) {
          setStatus("Open a conversation to choose its model.");
          return;
        }
        if (harnessSupportsEffort(state.activeSession.harness)) {
          showModelSettings(true);
          if (el.codexModelGroup) el.codexModelGroup.focus();
        } else if (el.chatModelSelect && !el.chatModelSelect.hidden) {
          el.chatModelSelect.focus();
          if (typeof el.chatModelSelect.showPicker === "function") {
            try { el.chatModelSelect.showPicker(); } catch { /* ignore */ }
          }
        }
        return;
    }
  }

  // --- Usage & limits popup ---
  function formatTokenCount(n) {
    const num = Number(n) || 0;
    if (num >= 1000000) return `${(num / 1000000).toFixed(2).replace(/\.00$/, "")}M`;
    if (num >= 1000) return `${(num / 1000).toFixed(num >= 100000 ? 0 : 1).replace(/\.0$/, "")}k`;
    return String(num);
  }

  function formatResetTime(isoStr, nowMs = Date.now()) {
    if (!isoStr) return "";
    const ts = Date.parse(isoStr);
    if (!Number.isFinite(ts)) return "";
    const diffMs = ts - nowMs;
    const d = new Date(ts);
    const timePart = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
    if (diffMs <= 0) return `Resetting soon (${timePart})`;
    const totalMins = Math.max(1, Math.round(diffMs / 60000));
    const days = Math.floor(totalMins / (24 * 60));
    const hours = Math.floor((totalMins % (24 * 60)) / 60);
    const mins = totalMins % 60;
    let rel = "";
    if (days > 0) {
      rel = hours > 0 ? `${days}d ${hours}h` : `${days}d`;
      const datePart = d.toLocaleDateString([], { month: "short", day: "numeric" });
      return `Resets in ${rel} (${datePart}, ${timePart})`;
    }
    if (hours > 0) {
      rel = mins > 0 ? `${hours}h ${mins}m` : `${hours}h`;
    } else {
      rel = `${mins}m`;
    }
    return `Resets in ${rel} (${timePart})`;
  }

  function localSessionUsageFallback() {
    if (!state.activeSession) return null;
    const s = state.activeSession;
    let input = 0;
    let output = 0;
    let cached = 0;
    let thinking = 0;
    let total = 0;
    let turns = 0;
    for (const m of state.messages || []) {
      if (!m || m.role !== "assistant") continue;
      turns++;
      if (!m.usage) continue;
      input += m.usage.input_tokens || 0;
      output += m.usage.output_tokens || 0;
      cached += m.usage.cache_read_tokens || 0;
      thinking += m.usage.thinking_tokens || 0;
      total += m.usage.total_tokens || ((m.usage.input_tokens || 0) + (m.usage.output_tokens || 0));
    }
    const ctx = latestContextTokens(state.messages || [], s.harness);
    return {
      id: s.id,
      title: s.title,
      harness: s.harness,
      model: s.model_label || s.model || "",
      active: Boolean(state.streaming || s.active),
      turns,
      context_tokens: ctx,
      input_tokens: input,
      output_tokens: output,
      cache_read_tokens: cached,
      thinking_tokens: thinking,
      total_tokens: total,
    };
  }

  const usageState = {
    reqGen: 0,
    lastData: null,
    loading: false,
    error: "",
    cooldownUntil: 0,
    cooldownTimer: null,
  };

  function clearUsageCooldownTimer() {
    if (usageState.cooldownTimer) {
      clearTimeout(usageState.cooldownTimer);
      usageState.cooldownTimer = null;
    }
  }

  function syncUsageRefreshButton() {
    if (!el.btnRefreshUsage) return;
    const remMs = usageState.cooldownUntil - Date.now();
    if (usageState.loading) {
      el.btnRefreshUsage.disabled = true;
      el.btnRefreshUsage.textContent = "Refreshing…";
      return;
    }
    if (remMs > 500) {
      const secs = Math.ceil(remMs / 1000);
      el.btnRefreshUsage.disabled = true;
      el.btnRefreshUsage.textContent = `Refresh (${secs}s)`;
      clearUsageCooldownTimer();
      if (el.usageDialog && el.usageDialog.open) {
        usageState.cooldownTimer = setTimeout(syncUsageRefreshButton, 1000);
      }
      return;
    }
    clearUsageCooldownTimer();
    el.btnRefreshUsage.disabled = false;
    el.btnRefreshUsage.textContent = "Refresh";
  }

  function renderUsageDialog() {
    if (!el.usageBody) return;
    const body = el.usageBody;
    body.replaceChildren();

    const data = usageState.lastData;
    const sess = (data && data.session) || localSessionUsageFallback();
    const activeHarness = state.activeSession ? state.activeSession.harness : "";

    if (sess) {
      const sec = document.createElement("section");
      sec.className = "usage-section current-harness";
      const head = document.createElement("div");
      head.className = "usage-section-head";
      const titleWrap = document.createElement("div");
      titleWrap.className = "usage-section-title-wrap";
      const h3 = document.createElement("h3");
      h3.className = "usage-section-title";
      h3.textContent = "This session";
      const hPill = document.createElement("span");
      hPill.className = "usage-pill";
      hPill.textContent = sess.harness;
      titleWrap.append(h3, hPill);
      if (sess.model) {
        const mPill = document.createElement("span");
        mPill.className = "usage-pill";
        mPill.textContent = sess.model;
        titleWrap.appendChild(mPill);
      }
      const statusPill = document.createElement("span");
      statusPill.className = "usage-pill " + (sess.active ? "running" : "ok");
      statusPill.textContent = sess.active ? "● Running" : "Idle";
      head.append(titleWrap, statusPill);
      sec.appendChild(head);

      const grid = document.createElement("div");
      grid.className = "usage-stat-grid";
      const stats = [];
      if (sess.context_tokens > 0) {
        const warnMark = sess.context_tokens >= 200000 ? " !" : sess.context_tokens >= 160000 ? " ⚠" : "";
        stats.push({ label: "Context", value: formatTokenCount(sess.context_tokens) + warnMark });
      }
      if (sess.input_tokens > 0 || sess.output_tokens > 0) {
        stats.push({ label: "Input", value: formatTokenCount(sess.input_tokens) });
        stats.push({ label: "Output", value: formatTokenCount(sess.output_tokens) });
      }
      if (sess.cache_read_tokens > 0) {
        stats.push({ label: "Cache read", value: formatTokenCount(sess.cache_read_tokens) });
      }
      if (sess.thinking_tokens > 0) {
        stats.push({ label: "Thinking", value: formatTokenCount(sess.thinking_tokens) });
      }
      if (sess.turns > 0) {
        stats.push({ label: "Replies", value: String(sess.turns) });
      }
      if (stats.length > 0) {
        for (const st of stats) {
          const box = document.createElement("div");
          box.className = "usage-stat";
          const lbl = document.createElement("span");
          lbl.className = "usage-stat-label";
          lbl.textContent = st.label;
          const val = document.createElement("span");
          val.className = "usage-stat-value";
          val.textContent = st.value;
          box.append(lbl, val);
          grid.appendChild(box);
        }
        sec.appendChild(grid);
      } else {
        const note = document.createElement("p");
        note.className = "usage-subcopy";
        note.textContent = "No token usage recorded for this conversation yet.";
        sec.appendChild(note);
      }
      body.appendChild(sec);
    }

    if (usageState.loading && !data) {
      const loadingSec = document.createElement("section");
      loadingSec.className = "usage-section";
      const p = document.createElement("p");
      p.className = "usage-subcopy";
      p.textContent = "Checking live account limits…";
      loadingSec.appendChild(p);
      body.appendChild(loadingSec);
    } else if (usageState.error && !data) {
      const errSec = document.createElement("section");
      errSec.className = "usage-section";
      const p = document.createElement("p");
      p.className = "form-error";
      p.textContent = usageState.error;
      errSec.appendChild(p);
      body.appendChild(errSec);
    } else if (data && Array.isArray(data.harnesses)) {
      const ordered = data.harnesses
        .filter((h) => h && (h.available || (Array.isArray(h.groups) && h.groups.length > 0)))
        .slice()
        .sort((a, b) => {
          if (a.id === activeHarness && b.id !== activeHarness) return -1;
          if (b.id === activeHarness && a.id !== activeHarness) return 1;
          return 0;
        });

      if (ordered.length === 0) {
        const empty = document.createElement("section");
        empty.className = "usage-section";
        const p = document.createElement("p");
        p.className = "usage-subcopy";
        p.textContent = "No local agent CLIs with quota info were found on this device.";
        empty.appendChild(p);
        body.appendChild(empty);
      }

      for (const h of ordered) {
        const sec = document.createElement("section");
        sec.className = "usage-section" + (h.id === activeHarness ? " current-harness" : "");

        const head = document.createElement("div");
        head.className = "usage-section-head";
        const titleWrap = document.createElement("div");
        titleWrap.className = "usage-section-title-wrap";
        const h3 = document.createElement("h3");
        h3.className = "usage-section-title";
        h3.textContent = h.label || h.id;
        titleWrap.appendChild(h3);
        if (h.plan) {
          const plan = document.createElement("span");
          plan.className = "usage-pill";
          plan.textContent = h.plan;
          titleWrap.appendChild(plan);
        }
        const badge = document.createElement("span");
        if (h.state === "ok" && h.stale) {
          badge.className = "usage-pill warn";
          badge.textContent = "⚠ Stale";
        } else if (h.state === "ok") {
          badge.className = "usage-pill ok";
          badge.textContent = "✓ Live";
        } else if (h.state === "tui_only") {
          badge.className = "usage-pill warn";
          badge.textContent = "TUI only";
        } else {
          badge.className = "usage-pill warn";
          badge.textContent = "! Unavailable";
        }
        head.append(titleWrap, badge);
        sec.appendChild(head);

        if (Array.isArray(h.groups) && h.groups.length > 0) {
          for (const g of h.groups) {
            const grp = document.createElement("div");
            grp.className = "usage-group";
            if (g.name && g.name !== h.label) {
              const gn = document.createElement("div");
              gn.className = "usage-group-name";
              gn.textContent = g.name;
              grp.appendChild(gn);
            }
            if (g.description) {
              const gd = document.createElement("div");
              gd.className = "usage-group-desc";
              gd.textContent = g.description;
              grp.appendChild(gd);
            }
            for (const b of g.buckets || []) {
              const row = document.createElement("div");
              row.className = "usage-bucket";
              const used = Math.max(0, Math.min(100, Number(b.used_percent) || 0));
              const rem = Math.max(0, Math.min(100, Number(b.remaining_percent ?? (100 - used))));
              const topRow = document.createElement("div");
              topRow.className = "usage-bucket-row";
              const lbl = document.createElement("span");
              lbl.className = "usage-bucket-label";
              lbl.textContent = b.label || "Limit";
              const pct = document.createElement("span");
              pct.className = "usage-bucket-pct";
              const severityMark = used >= 95 ? "! " : used >= 80 ? "⚠ " : "";
              pct.textContent = `${severityMark}${Math.round(rem)}% left · ${Math.round(used)}% used`;
              topRow.append(lbl, pct);

              const track = document.createElement("div");
              track.className = "usage-bar-track";
              track.setAttribute("role", "progressbar");
              track.setAttribute("aria-valuemin", "0");
              track.setAttribute("aria-valuemax", "100");
              track.setAttribute("aria-valuenow", String(Math.round(used)));
              track.setAttribute("aria-label", `${g.name || h.label} ${b.label || "limit"} used`);
              const fill = document.createElement("div");
              fill.className = "usage-bar-fill" + (used === 0 ? " zero" : used >= 95 ? " crit" : used >= 80 ? " warn" : "");
              fill.style.width = `${used}%`;
              track.appendChild(fill);

              row.append(topRow, track);
              const resetText = formatResetTime(b.resets_at);
              if (resetText) {
                const meta = document.createElement("div");
                meta.className = "usage-bucket-meta";
                meta.textContent = resetText;
                row.appendChild(meta);
              }
              grp.appendChild(row);
            }
            sec.appendChild(grp);
          }
        } else if (h.detail) {
          const note = document.createElement("p");
          note.className = "usage-subcopy";
          note.textContent = h.detail;
          sec.appendChild(note);
        }
        body.appendChild(sec);
      }
    }

    if (el.usageUpdated) {
      if (usageState.loading) {
        el.usageUpdated.textContent = "Refreshing…";
      } else if (data && data.fetched_at) {
        const dt = new Date(data.fetched_at);
        const t = Number.isNaN(dt.getTime()) ? "" : dt.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
        el.usageUpdated.textContent = t ? `Updated ${t}${data.cached ? " (cached)" : ""}` : "";
      } else {
        el.usageUpdated.textContent = "";
      }
    }
    syncUsageRefreshButton();
  }

  async function openUsageDialog({ refresh = false } = {}) {
    if (!el.usageDialog) return;
    if (refresh && usageState.cooldownUntil > Date.now()) {
      syncUsageRefreshButton();
      return;
    }
    const gen = ++usageState.reqGen;
    usageState.loading = true;
    usageState.error = "";
    renderUsageDialog();
    if (!el.usageDialog.open) {
      el.usageDialog.showModal();
    }
    const params = new URLSearchParams();
    if (state.activeId) params.set("session", state.activeId);
    if (refresh) params.set("refresh", "1");
    const qs = params.toString();
    try {
      const res = await apiFetch("/api/usage" + (qs ? `?${qs}` : ""));
      if (gen !== usageState.reqGen) return;
      if (!res.ok) {
        const errData = await res.json().catch(() => ({}));
        usageState.error = errData.error || "Could not load usage right now.";
      } else {
        usageState.lastData = await res.json();
        const cd = Number(usageState.lastData?.cooldown_sec) || 0;
        usageState.cooldownUntil = cd > 0 ? Date.now() + cd * 1000 : 0;
      }
    } catch (err) {
      if (gen !== usageState.reqGen) return;
      usageState.error = formatFetchError(err, "Could not load usage right now.");
    } finally {
      if (gen === usageState.reqGen) {
        usageState.loading = false;
        renderUsageDialog();
      }
    }
  }

  // --- Commands & skills browser dialog ---
  const commandsDialogState = {
    tab: "skills",
    skills: [],
  };

  function renderCommandsDialog() {
    if (!el.commandsList) return;
    const harness = activeComposerHarness();
    const nativePrefix = skillPrefixForHarness(harness);
    const query = (el.commandsSearch ? el.commandsSearch.value : "").trim().toLowerCase();

    if (el.commandsTabs) {
      for (const btn of el.commandsTabs.querySelectorAll("[data-tab]")) {
        const active = btn.dataset.tab === commandsDialogState.tab;
        btn.setAttribute("aria-selected", String(active));
        btn.classList.toggle("selected", active);
      }
    }
    if (el.commandsHint) {
      if (commandsDialogState.tab === "skills") {
        el.commandsHint.textContent = nativePrefix === "/"
          ? `Active agent: ${harness}. Type $ or / in the message box — selecting a skill inserts /skill-name.`
          : `Active agent: ${harness}. Type $ in the message box — selecting a skill inserts $skill-name.`;
      } else {
        el.commandsHint.textContent = `Popup commands run immediately even while a turn is active. Agent commands send directly to ${harness}.`;
      }
    }

    el.commandsList.replaceChildren();
    let items = [];
    if (commandsDialogState.tab === "skills") {
      items = commandsDialogState.skills
        .filter((sk) => !query || sk.name.toLowerCase().includes(query) || (sk.description || "").toLowerCase().includes(query))
        .map((sk) => ({
          name: sk.name,
          display: nativePrefix + sk.name,
          insertToken: nativePrefix + sk.name,
          kind: "skill",
          badge: sk.scope === "workspace" ? "Workspace" : sk.scope === "bundled" ? "Bundled" : "Global",
          desc: sk.description || "Installed skill",
        }));
    } else {
      for (const cmd of LOCAL_SLASH_COMMANDS) {
        if (!query || scoreMatch(query, cmd.name, cmd.aliases, cmd.desc) > 0) {
          items.push({
            id: cmd.id,
            name: cmd.name,
            display: "/" + cmd.name,
            kind: "local",
            badge: cmd.badge,
            desc: cmd.desc,
          });
        }
      }
      for (const cmd of AGENT_SLASH_COMMANDS[harness] || []) {
        if (!query || scoreMatch(query, cmd.name, null, cmd.desc) > 0) {
          items.push({
            name: cmd.name,
            display: "/" + cmd.name,
            kind: "agent",
            badge: cmd.badge,
            desc: cmd.desc,
          });
        }
      }
    }

    if (items.length === 0) {
      const empty = document.createElement("div");
      empty.className = "palette-empty";
      empty.textContent = commandsDialogState.tab === "skills"
        ? "No matching skills found for this agent."
        : "No matching commands.";
      el.commandsList.appendChild(empty);
      return;
    }

    for (const item of items) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "commands-item";
      const main = document.createElement("span");
      main.className = "palette-item-main";
      const name = document.createElement("span");
      name.className = "palette-item-name";
      name.textContent = item.display;
      main.appendChild(name);
      if (item.desc) {
        const desc = document.createElement("span");
        desc.className = "palette-item-desc";
        desc.textContent = item.desc;
        main.appendChild(desc);
      }
      const badge = document.createElement("span");
      badge.className = `palette-kind ${item.kind}`;
      badge.textContent = item.badge;
      btn.append(main, badge);
      btn.addEventListener("click", () => {
        if (el.commandsDialog && el.commandsDialog.open) el.commandsDialog.close();
        if (item.kind === "local") {
          runLocalCommand(item.id);
        } else {
          insertTextIntoComposer(item.insertToken || ("/" + item.name));
        }
      });
      el.commandsList.appendChild(btn);
    }
  }

  async function openCommandsDialog(tab = "skills") {
    if (!el.commandsDialog) return;
    commandsDialogState.tab = tab === "commands" ? "commands" : "skills";
    if (el.commandsSearch) el.commandsSearch.value = "";
    const harness = activeComposerHarness();
    const cwd = activeComposerCwd();
    const cached = getCachedSkills(harness, cwd);
    commandsDialogState.skills = cached ? cached.skills : [];
    renderCommandsDialog();
    if (!el.commandsDialog.open) el.commandsDialog.showModal();
    if (el.commandsSearch) el.commandsSearch.focus();
    const entry = await ensureSkillsLoaded(harness, cwd);
    commandsDialogState.skills = entry.skills || [];
    if (el.commandsDialog.open) renderCommandsDialog();
  }

  if (el.btnUsage) {
    el.btnUsage.addEventListener("click", () => openUsageDialog({ refresh: false }));
  }
  if (el.btnRefreshUsage) {
    el.btnRefreshUsage.addEventListener("click", () => openUsageDialog({ refresh: true }));
  }
  if (el.btnCloseUsage && el.usageDialog) {
    el.btnCloseUsage.addEventListener("click", () => el.usageDialog.close());
  }
  if (el.btnDoneUsage && el.usageDialog) {
    el.btnDoneUsage.addEventListener("click", () => el.usageDialog.close());
  }
  if (el.usageDialog) {
    el.usageDialog.addEventListener("close", clearUsageCooldownTimer);
    el.usageDialog.addEventListener("click", (e) => {
      if (e.target === el.usageDialog) el.usageDialog.close();
    });
  }
  if (el.btnCloseCommands && el.commandsDialog) {
    el.btnCloseCommands.addEventListener("click", () => el.commandsDialog.close());
  }
  if (el.commandsDialog) {
    el.commandsDialog.addEventListener("click", (e) => {
      if (e.target === el.commandsDialog) el.commandsDialog.close();
    });
  }
  if (el.commandsTabs) {
    el.commandsTabs.addEventListener("click", (e) => {
      const btn = e.target.closest("[data-tab]");
      if (!btn) return;
      commandsDialogState.tab = btn.dataset.tab === "commands" ? "commands" : "skills";
      renderCommandsDialog();
    });
  }
  if (el.commandsSearch) {
    el.commandsSearch.addEventListener("input", () => renderCommandsDialog());
  }
  const bindPrefToggle = (inputEl, key, onChange) => {
    if (!inputEl) return;
    inputEl.addEventListener("change", () => {
      state.prefs[key] = Boolean(inputEl.checked);
      savePrefs(state.prefs);
      applyDisplayPrefs();
      if (typeof onChange === "function") onChange();
    });
  };
  bindPrefToggle(el.prefGroupActivity, "groupActivity", () => {
    if (state.viewingSubagentId) {
      state.subagentViewLastKey = "";
      renderSubagentMessages(false);
    } else {
      renderMessages(false);
    }
  });
  bindPrefToggle(el.prefPinActive, "pinActive", () => renderSessions(true));
  bindPrefToggle(el.prefShowStatusFilter, "showStatusFilter", () => renderSessions(true));
  bindPrefToggle(el.prefShowStepTimes, "showStepTimes");

  applyDisplayPrefs();
  syncSidebarLayout();
  cleanupLegacySW();
  setupViewportHandling();
  setupDrawerSwipeGestures();
  updateVoiceAvailability();
  renderCallLangButtons();
  startContextTimer();
  renderHeader();
  renderMessages();

  window.__mbxWeb = Object.freeze({
    speakableText,
    splitSpeechChunks,
    updateVoiceAvailability,
    extractToolTargetHint,
    formatLiveRunLabel,
    groupDisplayItems,
    computeContextTokens,
    buildContextNotice,
    formatModelLabel,
    latestContextTokens,
    detectComposerTrigger,
    matchLocalCommand,
    formatResetTime,
    skillPrefixForHarness,
  });
  if (typeof window.__mbxBootDisarm === "function") {
    window.__mbxBootDisarm();
  }
  bootstrap();
  } catch (err) {
    window.__mbxWebInitialized = false;
    window.__mbxBootError = String((err && err.message) || err || "Startup error");
    throw err;
  }
})();
