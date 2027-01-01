// Shared Trusted-Types-safe media/file viewer helpers (zero innerHTML, zero deps).
// Works as an ES module (import { ... } from '/kit/viewer.js') and also exposes
// globalThis.AIView for classic deferred scripts.

export const FILE_IMAGE_EXTS = new Set([".png", ".jpg", ".jpeg", ".webp", ".gif", ".avif"]);
export const FILE_VIDEO_EXTS = new Set([".mp4", ".m4v", ".webm", ".mov"]);
export const FILE_AUDIO_EXTS = new Set([".mp3", ".wav", ".m4a", ".ogg"]);
export const FILE_HTML_EXTS = new Set([".html", ".htm"]);
export const FILE_MD_EXTS = new Set([".md", ".markdown"]);
export const FILE_TEXT_EXTS = new Set([
  ".txt", ".log", ".json", ".jsonl", ".yaml", ".yml", ".toml", ".csv", ".tsv", ".xml", ".ini", ".conf",
  ".go", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".css", ".scss", ".py", ".rb", ".rs", ".c", ".h",
  ".cpp", ".hpp", ".java", ".kt", ".swift", ".sh", ".bash", ".zsh", ".fish", ".sql", ".diff", ".patch",
]);

export function fileExtLower(p) {
  const base = String(p || "").split("/").pop() || "";
  const idx = base.lastIndexOf(".");
  return idx > 0 ? base.slice(idx).toLowerCase() : "";
}

export function fileDirName(p) {
  const clean = String(p || "").replace(/\/+$/, "");
  const idx = clean.lastIndexOf("/");
  return idx > 0 ? clean.slice(0, idx) : "";
}

export function fileBaseName(p) {
  const clean = String(p || "").replace(/\/+$/, "");
  const idx = clean.lastIndexOf("/");
  return idx >= 0 ? clean.slice(idx + 1) : clean;
}

export function classifyLocalPathKind(p) {
  if (!p) return "file";
  if (p.endsWith("/")) return "dir";
  const ext = fileExtLower(p);
  if (FILE_IMAGE_EXTS.has(ext)) return "image";
  if (FILE_VIDEO_EXTS.has(ext)) return "video";
  if (FILE_AUDIO_EXTS.has(ext)) return "audio";
  if (FILE_HTML_EXTS.has(ext)) return "html";
  if (FILE_MD_EXTS.has(ext)) return "markdown";
  if (ext === ".pdf") return "pdf";
  if (FILE_TEXT_EXTS.has(ext)) return "text";
  return "file";
}

export function parseLineFragment(frag) {
  if (!frag) return { lineStart: 0, lineEnd: 0 };
  const m = String(frag).match(/^L(\d+)(?:-L?(\d+))?$/i);
  if (!m) return { lineStart: 0, lineEnd: 0 };
  const s = parseInt(m[1], 10) || 0;
  const e = m[2] ? (parseInt(m[2], 10) || s) : s;
  return { lineStart: s, lineEnd: Math.max(s, e) };
}

export function parseLocalFileTarget(rawUrl, baseDir = "") {
  if (!rawUrl) return null;
  const trimmed = String(rawUrl).trim();
  if (!trimmed || trimmed.startsWith("#")) return null;

  let pathPart = "";
  let base = "";
  let frag = "";
  if (/^file:\/\//i.test(trimmed)) {
    const rest = trimmed.replace(/^file:\/\//i, "");
    const hashIdx = rest.indexOf("#");
    const rawPath = hashIdx >= 0 ? rest.slice(0, hashIdx) : rest;
    frag = hashIdx >= 0 ? rest.slice(hashIdx + 1) : "";
    try {
      pathPart = decodeURIComponent(rawPath);
    } catch {
      pathPart = rawPath;
    }
    if (!pathPart.startsWith("/")) return null;
  } else if (baseDir && !/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(trimmed) && !trimmed.startsWith("//")) {
    const hashIdx = trimmed.indexOf("#");
    const rawPath = hashIdx >= 0 ? trimmed.slice(0, hashIdx) : trimmed;
    frag = hashIdx >= 0 ? trimmed.slice(hashIdx + 1) : "";
    try {
      pathPart = decodeURIComponent(rawPath);
    } catch {
      pathPart = rawPath;
    }
    if (!pathPart) return null;
    if (!pathPart.startsWith("/")) {
      base = baseDir;
    }
  } else {
    return null;
  }

  const { lineStart, lineEnd } = parseLineFragment(frag);
  const kind = classifyLocalPathKind(pathPart);
  const key = base ? `${base}\0${pathPart}` : pathPart;
  return {
    key,
    path: pathPart,
    base,
    dir: base || fileDirName(pathPart),
    name: fileBaseName(pathPart) || pathPart,
    kind,
    lineStart,
    lineEnd,
  };
}

export function formatByteSize(bytes) {
  const n = Number(bytes) || 0;
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

export function fileKindGlyph(kind) {
  switch (kind) {
    case "image": return "IMG";
    case "video": return "▶";
    case "audio": return "♪";
    case "html": return "</>";
    case "markdown": return "MD";
    case "pdf": return "PDF";
    case "dir": return "DIR";
    case "text": return "TXT";
    default: return "FILE";
  }
}

export function isViewportZoomed() {
  return Boolean(window.visualViewport && Number(window.visualViewport.scale) > 1.02);
}

// attachSwipeNav attaches an iOS pinch-zoom-safe horizontal swipe listener to a
// lightbox or gallery dialog. Multi-touch gestures, zoomed-in pans, mid-pinch
// finger lifts, touchcancel, and a 400 ms post-pinch cooldown never trigger steps.
export function attachSwipeNav(el, opts = {}) {
  if (!el) return { reset() {} };
  const stageSelector = opts.stageSelector || "";
  const canSwipe = typeof opts.canSwipe === "function" ? opts.canSwipe : () => true;
  const onStep = typeof opts.onStep === "function" ? opts.onStep : () => {};
  const minDx = opts.minDx || 64;
  const maxDurationMs = opts.maxDurationMs || 650;
  const cooldownMs = opts.cooldownMs || 400;

  let active = false;
  let invalid = false;
  let touchId = null;
  let startX = 0;
  let startY = 0;
  let startAt = 0;
  let lastMultiTouchAt = 0;

  const reset = (invalidate = false) => {
    active = false;
    touchId = null;
    if (invalidate) invalid = true;
  };

  el.addEventListener("touchstart", (e) => {
    const touches = e.touches;
    if (!touches || touches.length === 0) return;
    if (touches.length > 1) {
      lastMultiTouchAt = Date.now();
      reset(true);
      return;
    }
    if (!canSwipe() || isViewportZoomed() || Date.now() - lastMultiTouchAt < cooldownMs) {
      reset(true);
      return;
    }
    const target = e.target instanceof Element ? e.target : null;
    if (!target || target.closest("button, a, video, audio, input, textarea, select")) {
      reset(false);
      return;
    }
    if (stageSelector && !target.closest(stageSelector)) {
      reset(false);
      return;
    }
    const t = touches[0];
    active = true;
    invalid = false;
    touchId = t.identifier;
    startX = t.clientX;
    startY = t.clientY;
    startAt = Date.now();
  }, { passive: true });

  el.addEventListener("touchmove", (e) => {
    if (e.touches && e.touches.length > 1) {
      lastMultiTouchAt = Date.now();
      reset(true);
    } else if (isViewportZoomed()) {
      reset(true);
    }
  }, { passive: true });

  el.addEventListener("touchcancel", () => reset(true), { passive: true });

  el.addEventListener("touchend", (e) => {
    const remaining = e.touches ? e.touches.length : 0;
    if (remaining > 0) {
      lastMultiTouchAt = Date.now();
      reset(true);
      return;
    }
    const wasActive = active;
    const wasInvalid = invalid;
    const trackedId = touchId;
    const sx = startX;
    const sy = startY;
    const sat = startAt;
    active = false;
    invalid = false;
    touchId = null;

    if (!wasActive || wasInvalid || !canSwipe() || isViewportZoomed()) return;
    if (Date.now() - lastMultiTouchAt < cooldownMs) return;
    if (Date.now() - sat > maxDurationMs) return;
    const changed = e.changedTouches ? Array.from(e.changedTouches) : [];
    const match = changed.find((t) => t.identifier === trackedId);
    if (!match) return;
    const dx = match.clientX - sx;
    const dy = match.clientY - sy;
    if (Math.abs(dx) >= minDx && Math.abs(dx) > Math.abs(dy) * 1.5) {
      onStep(dx < 0 ? 1 : -1);
    }
  }, { passive: true });

  return {
    reset() {
      active = false;
      invalid = false;
      touchId = null;
    },
  };
}

// bindPreviewModal wires a server-rendered preview <dialog> (such as #img-box)
// for images (with pinch-safe gallery swipe), videos (<video playsinline>), and
// same-tab embedded documents/sandboxes via iframe (?embed=1 or ?sandbox=1).
export function bindPreviewModal(lb, opts = {}) {
  if (!lb) return;
  const linkSelector = opts.linkSelector || 'a.md-img-link,a.files-thumb,a[data-file-preview],a[href^="/files/"]';
  const ignoreSelector = opts.ignoreSelector || '#img-box,.files-crumbs,.files-bar-actions,.files-dirs';
  const imgEl = lb.querySelector("[data-lb-i]");
  const vidEl = lb.querySelector("[data-lb-v]");
  const frameEl = lb.querySelector("[data-lb-f]");
  const capEl = lb.querySelector("[data-lb-c]");
  const openEl = lb.querySelector("[data-lb-o]");
  const dlEl = lb.querySelector("[data-lb-d]");

  let gallery = [];
  let index = 0;

  const hideMedia = () => {
    if (imgEl) { imgEl.hidden = true; imgEl.removeAttribute("src"); }
    if (vidEl) { vidEl.pause?.(); vidEl.hidden = true; vidEl.removeAttribute("src"); vidEl.load?.(); }
    if (frameEl) { frameEl.hidden = true; frameEl.src = "about:blank"; }
  };

  const showImageItem = (item) => {
    hideMedia();
    lb.classList.remove("doc-mode");
    if (capEl) capEl.textContent = item.caption;
    if (openEl) openEl.href = item.href;
    if (dlEl) dlEl.href = item.href + "?download=1";
    if (imgEl) {
      imgEl.hidden = false;
      imgEl.src = item.rawSrc;
      imgEl.alt = item.caption;
    }
  };

  const step = (delta) => {
    if (gallery.length <= 1) return;
    index = (index + delta + gallery.length) % gallery.length;
    showImageItem(gallery[index]);
  };

  const swipe = attachSwipeNav(lb, {
    canSwipe: () => lb.open && gallery.length > 1 && imgEl && !imgEl.hidden,
    onStep: step,
  });

  const shut = () => {
    if (lb.open) lb.close();
    hideMedia();
    gallery = [];
    index = 0;
    swipe.reset();
  };

  document.addEventListener("click", (e) => {
    const a = e.target.closest(linkSelector);
    if (!a || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || a.closest(ignoreSelector)) return;
    const h = a.getAttribute("href") || "";
    const m = a.querySelector("img");
    const baseHref = h.split("?")[0];
    const ext = fileExtLower(baseHref);
    const isImg = Boolean(m) || FILE_IMAGE_EXTS.has(ext);
    const isVid = FILE_VIDEO_EXTS.has(ext);
    const isHtml = FILE_HTML_EXTS.has(ext);
    const isDoc = a.hasAttribute("data-file-preview") || /\.[a-z0-9]{1,8}$/i.test(baseHref);
    if (!isImg && !isVid && !isDoc) return;

    e.preventDefault();
    const caption = (m && m.alt) || a.textContent.trim() || decodeURIComponent(baseHref.split("/").pop() || "");
    if (capEl) capEl.textContent = caption;
    if (openEl) openEl.href = baseHref;
    if (dlEl) dlEl.href = baseHref + "?download=1";

    if (isImg) {
      const scope = a.closest(".chat-msg, .files-gallery, main") || document;
      const seen = new Set();
      gallery = [];
      for (const cand of scope.querySelectorAll(linkSelector)) {
        if (cand.closest(ignoreSelector)) continue;
        const ch = (cand.getAttribute("href") || "").split("?")[0];
        const cm = cand.querySelector("img");
        if (!cm && !FILE_IMAGE_EXTS.has(fileExtLower(ch))) continue;
        if (seen.has(ch)) continue;
        seen.add(ch);
        gallery.push({
          href: ch,
          rawSrc: cm ? cm.src : ch + "?raw=1",
          caption: (cm && cm.alt) || cand.textContent.trim() || decodeURIComponent(ch.split("/").pop() || ""),
        });
      }
      index = Math.max(0, gallery.findIndex((it) => it.href === baseHref));
      showImageItem(gallery[index] || { href: baseHref, rawSrc: m ? m.src : baseHref + "?raw=1", caption });
    } else if (isVid && vidEl) {
      gallery = [];
      hideMedia();
      lb.classList.remove("doc-mode");
      vidEl.hidden = false;
      vidEl.src = baseHref + "?raw=1";
    } else if (frameEl) {
      gallery = [];
      hideMedia();
      lb.classList.add("doc-mode");
      frameEl.hidden = false;
      frameEl.src = isHtml ? baseHref + "?sandbox=1" : baseHref + "?embed=1";
    }
    if (!lb.open) lb.showModal();
  });

  lb.addEventListener("click", (e) => {
    if (e.target === lb || e.target.closest("[data-lb-x]")) shut();
  });
  lb.addEventListener("cancel", (e) => {
    e.preventDefault();
    shut();
  });
  document.addEventListener("keydown", (e) => {
    if (!lb.open || gallery.length <= 1 || !imgEl || imgEl.hidden) return;
    if (e.key === "ArrowLeft") { e.preventDefault(); step(-1); }
    else if (e.key === "ArrowRight") { e.preventDefault(); step(1); }
  });
}

const DEFAULT_UPLOAD_MAX_EDGE = 1920;
const DEFAULT_UPLOAD_MIN_BYTES = 450 * 1024;
const DEFAULT_UPLOAD_QUALITY = 0.82;

function decodeImageForUpload(file) {
  if (typeof createImageBitmap === "function") {
    return createImageBitmap(file).then((bmp) => ({
      source: bmp,
      width: bmp.width,
      height: bmp.height,
      cleanup: () => { try { bmp.close(); } catch {} },
    }));
  }
  return new Promise((resolve, reject) => {
    const url = URL.createObjectURL(file);
    const img = new Image();
    img.onload = () => resolve({
      source: img,
      width: img.naturalWidth || img.width,
      height: img.naturalHeight || img.height,
      cleanup: () => URL.revokeObjectURL(url),
    });
    img.onerror = () => {
      URL.revokeObjectURL(url);
      reject(new Error("image decode failed"));
    };
    img.src = url;
  });
}

// prepareUploadFile shrinks large JPEG/PNG/WebP camera photos client-side
// (auto-applying EXIF orientation via createImageBitmap + canvas) while leaving
// smaller images, GIFs, PDFs, and text documents untouched.
export async function prepareUploadFile(file, opts = {}) {
  const name = (file && file.name) || "upload";
  const mime = String((file && file.type) || "").toLowerCase();
  const maxEdge = Number(opts.maxEdge) || DEFAULT_UPLOAD_MAX_EDGE;
  const minBytes = opts.minBytes == null ? DEFAULT_UPLOAD_MIN_BYTES : Number(opts.minBytes);
  const quality = Number(opts.quality) || DEFAULT_UPLOAD_QUALITY;
  const compressible = mime === "image/jpeg" || mime === "image/png" || mime === "image/webp";
  if (!file || !compressible || file.size < minBytes) {
    return { blob: file, name };
  }
  let decoded = null;
  try {
    decoded = await decodeImageForUpload(file);
    const { width, height } = decoded;
    if (!width || !height) return { blob: file, name };
    const longest = Math.max(width, height);
    const scale = longest > maxEdge ? maxEdge / longest : 1;
    const targetW = Math.max(1, Math.round(width * scale));
    const targetH = Math.max(1, Math.round(height * scale));
    const canvas = document.createElement("canvas");
    canvas.width = targetW;
    canvas.height = targetH;
    const ctx = canvas.getContext("2d");
    if (!ctx) return { blob: file, name };
    ctx.drawImage(decoded.source, 0, 0, targetW, targetH);
    const outMime = mime === "image/png" && scale === 1 && file.size < 1500 * 1024 ? "image/png" : "image/jpeg";
    const outBlob = await new Promise((resolve) => canvas.toBlob(resolve, outMime, outMime === "image/jpeg" ? quality : undefined));
    if (!outBlob || outBlob.size >= file.size) {
      return { blob: file, name };
    }
    const baseName = (file.name || "image").replace(/\.[^.]+$/, "");
    const outExt = outMime === "image/png" ? ".png" : ".jpg";
    return { blob: outBlob, name: baseName + outExt };
  } catch {
    return { blob: file, name };
  } finally {
    if (decoded && decoded.cleanup) decoded.cleanup();
  }
}

globalThis.AIView = Object.freeze({
  FILE_IMAGE_EXTS,
  FILE_VIDEO_EXTS,
  FILE_AUDIO_EXTS,
  FILE_HTML_EXTS,
  FILE_MD_EXTS,
  FILE_TEXT_EXTS,
  fileExtLower,
  fileDirName,
  fileBaseName,
  classifyLocalPathKind,
  parseLineFragment,
  parseLocalFileTarget,
  formatByteSize,
  fileKindGlyph,
  isViewportZoomed,
  attachSwipeNav,
  bindPreviewModal,
  prepareUploadFile,
});
