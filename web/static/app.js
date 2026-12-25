(() => {
  "use strict";

  const state = {
    meta: { harnesses: [], roots: [], dirs: [] },
    sessions: [],
    activeId: null,
    activeSession: null,
    messages: [],
    streaming: false,
    streamAbort: null,
    pendingImages: [], // {id, url, name, mime}
    followBottom: true,
    pollTimer: null,
    selectedHarness: "agy",
    filter: "",
  };

  const el = {
    sidebar: document.getElementById("sidebar"),
    drawerScrim: document.getElementById("drawer-scrim"),
    sessionList: document.getElementById("session-list"),
    sessionSearch: document.getElementById("session-search"),
    chatTitle: document.getElementById("chat-title"),
    chatSubtitle: document.getElementById("chat-subtitle"),
    chatBadge: document.getElementById("chat-badge"),
    btnDeleteSession: document.getElementById("btn-delete-session"),
    messagesWrap: document.getElementById("messages-wrap"),
    messages: document.getElementById("messages"),
    btnLatest: document.getElementById("btn-latest"),
    attachmentStrip: document.getElementById("attachment-strip"),
    dropHint: document.getElementById("drop-hint"),
    fileInput: document.getElementById("file-input"),
    btnAttach: document.getElementById("btn-attach"),
    promptInput: document.getElementById("prompt-input"),
    btnSend: document.getElementById("btn-send"),
    btnStop: document.getElementById("btn-stop"),
    statusLine: document.getElementById("status-line"),
    authDialog: document.getElementById("auth-dialog"),
    authForm: document.getElementById("auth-form"),
    authToken: document.getElementById("auth-token"),
    authError: document.getElementById("auth-error"),
    newDialog: document.getElementById("new-dialog"),
    newForm: document.getElementById("new-form"),
    harnessOptions: document.getElementById("harness-options"),
    newCwdSelect: document.getElementById("new-cwd-select"),
    newModelSelect: document.getElementById("new-model-select"),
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

  function setStatus(text, isError = false) {
    if (!text) {
      el.statusLine.hidden = true;
      el.statusLine.textContent = "";
      el.statusLine.classList.remove("error");
      return;
    }
    el.statusLine.textContent = text;
    el.statusLine.classList.toggle("error", isError);
    el.statusLine.hidden = false;
  }

  function openDrawer(open) {
    el.sidebar.classList.toggle("open", open);
    el.drawerScrim.hidden = !open;
  }

  async function apiFetch(path, opts = {}) {
    const res = await fetch(path, {
      credentials: "same-origin",
      ...opts,
    });
    if (res.status === 401 && path !== "/api/auth/login") {
      showAuth();
      throw new Error("Authentication required");
    }
    return res;
  }

  function showAuth(msg = "") {
    el.authError.textContent = msg;
    el.authError.hidden = !msg;
    if (!el.authDialog.open) {
      el.authDialog.showModal();
      setTimeout(() => el.authToken.focus(), 40);
    }
  }

  function formatRelative(iso) {
    if (!iso) return "";
    const t = new Date(iso).getTime();
    if (!Number.isFinite(t) || t <= 0) return "";
    const diff = Math.max(0, Math.floor((Date.now() - t) / 1000));
    if (diff < 60) return "now";
    if (diff < 3600) return `${Math.floor(diff / 60)}m`;
    if (diff < 86400) return `${Math.floor(diff / 3600)}h`;
    return `${Math.floor(diff / 86400)}d`;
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
    const idx = clean.lastIndexOf("/");
    return idx >= 0 ? clean.slice(idx + 1) : clean;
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

    for (const s of list) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "session-item" + (s.id === state.activeId ? " active" : "");
      btn.addEventListener("click", () => {
        openDrawer(false);
        selectSession(s.id);
      });

      const title = document.createElement("span");
      title.className = "session-item-title";
      title.textContent = s.title || "Conversation";
      if (s.active) {
        const dot = document.createElement("span");
        dot.className = "active-dot";
        title.appendChild(dot);
      }

      const meta = document.createElement("span");
      meta.className = "session-item-meta";

      const badge = document.createElement("span");
      badge.className = "harness-pill " + s.harness;
      badge.textContent = s.harness;

      const right = document.createElement("span");
      right.textContent = formatRelative(s.updated_at);

      meta.append(badge, right);
      btn.append(title, meta);
      el.sessionList.appendChild(btn);
    }
  }

  function renderHeader() {
    const s = state.activeSession;
    if (!s) {
      el.chatTitle.textContent = "mbx-web";
      el.chatSubtitle.textContent = "";
      el.chatBadge.hidden = true;
      el.btnDeleteSession.hidden = true;
      return;
    }
    el.chatTitle.textContent = s.title || "Conversation";
    const subParts = [];
    if (s.cwd) subParts.push(basename(s.cwd));
    if (s.model) subParts.push(s.model);
    if (s.source === "agy-db") subParts.push("imported");
    el.chatSubtitle.textContent = subParts.join("  ");
    el.chatBadge.textContent = s.harness;
    el.chatBadge.className = "harness-pill " + s.harness;
    el.chatBadge.hidden = false;
    el.btnDeleteSession.hidden = s.source !== "managed";
  }

  function buildDisclosure(summaryText, statusText, sections) {
    const det = document.createElement("details");
    det.className = "disclosure";
    const sum = document.createElement("summary");
    const left = document.createElement("span");
    left.className = "disclosure-summary-left";
    left.textContent = summaryText;
    sum.appendChild(left);
    if (statusText) {
      const st = document.createElement("span");
      st.className = "disclosure-status";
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

  function buildMessageEl(msg, isStreamingLast = false) {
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
            ]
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
      const cur = document.createElement("span");
      cur.className = "stream-cursor";
      cur.setAttribute("aria-hidden", "true");
      const target = body.lastElementChild && body.lastElementChild.tagName === "P" ? body.lastElementChild : body;
      target.appendChild(cur);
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

    for (let i = 0; i < state.messages.length; i++) {
      const isLast = i === state.messages.length - 1;
      const streamingCursor = isLast && state.streaming && state.messages[i].role === "assistant";
      el.messages.appendChild(buildMessageEl(state.messages[i], streamingCursor));
    }
    scrollToBottom(false);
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
    el.promptInput.style.height = Math.min(el.promptInput.scrollHeight, 180) + "px";
  }

  // --- Data loading ---
  async function bootstrap() {
    try {
      const metaRes = await apiFetch("/api/meta");
      if (metaRes.ok) {
        state.meta = await metaRes.json();
        const avail = state.meta.harnesses.find((h) => h.available);
        if (avail) state.selectedHarness = avail.id;
      }
      await loadSessions();
    } catch {
      // auth dialog already shown on 401
    }
  }

  async function loadSessions() {
    const res = await apiFetch("/api/sessions");
    if (!res.ok) return;
    const data = await res.json();
    state.sessions = data.sessions || [];
    renderSessions();
  }

  function stopPoll() {
    if (state.pollTimer) {
      clearTimeout(state.pollTimer);
      state.pollTimer = null;
    }
  }

  async function selectSession(id, keepScroll = false) {
    stopPoll();
    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(id)}`);
      if (!res.ok) {
        setStatus("Could not load conversation.", true);
        return;
      }
      const data = await res.json();
      state.activeId = data.session.id;
      state.activeSession = data.session;
      state.messages = data.messages || [];
      setStatus(data.active ? "Turn running on server…" : "");
      setStreaming(Boolean(data.active) && !state.streamAbort);
      renderHeader();
      renderSessions();
      if (!keepScroll) state.followBottom = true;
      renderMessages();
      if (!keepScroll) scrollToBottom(true);

      if (data.active && !state.streamAbort) {
        state.pollTimer = setTimeout(() => selectSession(state.activeId, true), 1800);
      }
    } catch {
      // handled by apiFetch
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
      });
      el.harnessOptions.appendChild(btn);
    }
  }

  function renderModelOptions() {
    el.newModelSelect.textContent = "";
    const h = (state.meta.harnesses || []).find((x) => x.id === state.selectedHarness);
    const models = (h && h.models) || [{ id: "", label: "Default" }];
    for (const m of models) {
      const opt = document.createElement("option");
      opt.value = m.id;
      opt.textContent = m.label || m.id || "Default";
      el.newModelSelect.appendChild(opt);
    }
  }

  function openNewDialog() {
    el.newError.hidden = true;
    el.newTitleInput.value = "";
    renderHarnessControls();
    renderModelOptions();
    el.newCwdSelect.textContent = "";
    for (const d of state.meta.dirs || []) {
      const opt = document.createElement("option");
      opt.value = d;
      opt.textContent = d;
      el.newCwdSelect.appendChild(opt);
    }
    if (!el.newDialog.open) el.newDialog.showModal();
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

  // --- Sending & SSE streaming ---
  async function sendMessage() {
    if (state.streaming) return;
    const text = el.promptInput.value.trim();
    const images = [...state.pendingImages];
    if (!text && images.length === 0) return;

    if (!state.activeSession) {
      openNewDialog();
      return;
    }

    const targetId = state.activeSession.id;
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

    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(targetId)}/send`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          text,
          image_ids: images.map((i) => i.id),
        }),
        signal: ac.signal,
      });

      if (!res.ok || !res.body) {
        const errData = await res.json().catch(() => ({}));
        state.messages.pop();
        state.messages.push({ role: "error", text: errData.error || `Request failed (${res.status})` });
        setStreaming(false);
        state.streamAbort = null;
        renderMessages();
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
            if (ev.session_id && ev.session_id !== state.activeId) {
              state.activeId = ev.session_id;
              state.activeSession.id = ev.session_id;
              state.activeSession.source = "managed";
            }
            if (ev.external_id) state.activeSession.external_id = ev.external_id;
            if (ev.title) state.activeSession.title = ev.title;
            renderHeader();
            break;
          case "delta":
            if (ev.text) assistantMsg.text += ev.text;
            scheduleRender();
            break;
          case "thinking":
            if (ev.text) assistantMsg.thinking += ev.text;
            scheduleRender();
            break;
          case "tool":
            if (ev.tool) {
              const idx = ev.tool.id ? assistantMsg.tools.findIndex((t) => t.id === ev.tool.id) : -1;
              if (idx >= 0) {
                assistantMsg.tools[idx] = { ...assistantMsg.tools[idx], ...ev.tool };
              } else {
                assistantMsg.tools.push(ev.tool);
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
            if (ev.cancelled) setStatus("Stopped.");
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
    } catch (err) {
      if (err && err.name !== "AbortError") {
        state.messages.push({ role: "error", text: err.message || "Stream interrupted." });
      }
    } finally {
      state.streamAbort = null;
      setStreaming(false);
      // Drop empty placeholder assistant turn if only an error came back.
      if (!assistantMsg.text && !assistantMsg.thinking && assistantMsg.tools.length === 0) {
        const idx = state.messages.indexOf(assistantMsg);
        if (idx >= 0) state.messages.splice(idx, 1);
      }
      renderMessages();
      loadSessions();
    }
  }

  async function stopTurn() {
    if (!state.activeSession) return;
    setStatus("Stopping…");
    try {
      await apiFetch(`/api/sessions/${encodeURIComponent(state.activeSession.id)}/cancel`, { method: "POST" });
    } catch {
      // ignore
    }
    if (state.streamAbort) {
      state.streamAbort.abort();
    }
  }

  // --- Wire events ---
  document.getElementById("btn-menu").addEventListener("click", () => openDrawer(true));
  el.drawerScrim.addEventListener("click", () => openDrawer(false));
  document.getElementById("btn-new-session").addEventListener("click", () => { openDrawer(false); openNewDialog(); });
  document.getElementById("btn-refresh").addEventListener("click", loadSessions);
  document.getElementById("btn-sign-out").addEventListener("click", async () => {
    await fetch("/api/auth/logout", { method: "POST", credentials: "same-origin" });
    state.sessions = [];
    state.activeSession = null;
    state.activeId = null;
    state.messages = [];
    renderSessions();
    renderHeader();
    renderMessages();
    showAuth();
  });

  el.btnDeleteSession.addEventListener("click", async () => {
    if (!state.activeSession || state.activeSession.source !== "managed") return;
    const id = state.activeSession.id;
    const res = await apiFetch(`/api/sessions/${encodeURIComponent(id)}`, { method: "DELETE" });
    if (res.ok) {
      state.activeId = null;
      state.activeSession = null;
      state.messages = [];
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
  });

  document.getElementById("btn-close-new").addEventListener("click", () => el.newDialog.close());
  document.getElementById("btn-cancel-new").addEventListener("click", () => el.newDialog.close());

  el.newForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    el.newError.hidden = true;
    const cwd = el.newCwdSelect.value;
    if (!cwd) {
      el.newError.textContent = "Choose a workspace folder.";
      el.newError.hidden = false;
      return;
    }
    const res = await apiFetch("/api/sessions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        harness: state.selectedHarness,
        cwd,
        model: el.newModelSelect.value || "",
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
    state.activeId = data.id;
    state.activeSession = data;
    state.messages = [];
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

  registerSW();
  renderHeader();
  renderMessages();
  bootstrap();
})();
