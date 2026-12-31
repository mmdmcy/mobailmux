const assert = require("node:assert/strict");
const { chromium } = require("playwright-core");
const [url, harness, scenario] = process.argv.slice(2);

const tokenValue = require("node:fs").readFileSync(0, "utf8");

async function test(browser) {
  const context = await browser.newContext({
    ...(scenario === "mobile" ? { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true } : {}),
    serviceWorkers: "block",
    extraHTTPHeaders: { Authorization: "Bearer " + tokenValue },
  });
  const page = await context.newPage();
  if (scenario === "mobile") {
    await page.addInitScript(() => {
      const instances = [];
      window.__speechRecs = instances;
      class FakeSpeechRecognition {
        constructor() {
          this.started = false;
          this.aborted = false;
          this.stopped = false;
          instances.push(this);
        }
        start() { this.started = true; }
        abort() { this.aborted = true; }
        stop() { this.stopped = true; }
      }
      window.SpeechRecognition = FakeSpeechRecognition;
      window.webkitSpeechRecognition = FakeSpeechRecognition;
    });
  }
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on("pageerror", err => errors.push(err.message));
  await page.goto(url);
  if (scenario === "mobile") await page.click("#btn-menu");
  await page.click("#btn-new-session");
  await page.locator(`[data-path$="/${harness}"]`).first().click();
  await page.locator("#harness-options button").filter({ hasText: new RegExp(harness, "i") }).click();
  await page.fill("#new-title-input", harness);
  await page.click('#new-form [type="submit"]');
  await page.waitForSelector("#new-dialog", { state: "hidden" });
  if (scenario === "draft-tabs") {
    const other = await page.context().newPage();
    other.setDefaultTimeout(5000);
    other.on("pageerror", err => errors.push(err.message));
    await other.goto(url);
    const hide = tab => tab.evaluate(() => window.dispatchEvent(new PageTransitionEvent("pagehide")));
    const drafts = () => page.evaluate(() => Object.values(JSON.parse(localStorage.getItem("mbx-web-drafts") || "{}")).sort());
    await page.fill("#prompt-input", "alpha draft");
    await hide(page);
    assert.deepEqual(await drafts(), ["alpha draft"]);
    await hide(other);
    assert.deepEqual(await drafts(), ["alpha draft"], "idle tab lost another draft");
    await other.click("#btn-new-session");
    await other.locator(`[data-path$="/${harness}"]`).first().click();
    await other.locator("#harness-options button").filter({ hasText: /codex/i }).click();
    await other.fill("#new-title-input", "beta");
    await other.click('#new-form [type="submit"]');
    await other.waitForSelector("#new-dialog", { state: "hidden" });
    await other.fill("#prompt-input", "beta draft");
    await hide(other);
    assert.deepEqual(await drafts(), ["alpha draft", "beta draft"]);
    await page.fill("#prompt-input", "");
    await hide(page);
    await hide(other);
    assert.deepEqual(await drafts(), ["beta draft"], "deleted draft returned or peer draft lost");
    await other.reload();
    await other.waitForFunction(() => document.querySelector("#prompt-input").value === "beta draft");
    await page.click("#btn-sign-out");
    await page.waitForSelector("#auth-dialog[open]");
    await hide(other);
    assert.deepEqual(await drafts(), [], "sign-out must clear drafts across tabs");
    assert.deepEqual(errors, []);
    return;
  }
  if (scenario === "mobile") {
    await page.fill("#prompt-input", "draft");
    // Simulate restoring an iOS tab with no visualViewport resize event.
    await page.waitForTimeout(500);
    await page.evaluate(() => {
      Object.defineProperty(visualViewport, "height", { value: 430, configurable: true });
      window.dispatchEvent(new Event("pageshow"));
    });
    await page.waitForTimeout(500);
    const input = await page.locator("#prompt-input").boundingBox();
    assert.ok(input.y + input.height <= 430, "message field behind keyboard at " + input.y);
    assert.ok(await page.isHidden("#codex-controls"));
    await page.evaluate(() => {
      Object.defineProperty(document, "visibilityState", { value: "hidden", configurable: true });
      document.dispatchEvent(new Event("visibilitychange"));
      delete document.visibilityState;
      // WebKit can keep reporting the old keyboard height after unlock.
      visualViewport.dispatchEvent(new Event("resize"));
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await page.waitForFunction(() => document.querySelector(".app-shell").clientHeight > 800);
    assert.equal(await page.inputValue("#prompt-input"), "draft");
    await page.focus("#prompt-input");
    await page.waitForFunction(() => document.querySelector(".app-shell").clientHeight === 430);
    await page.evaluate(() => {
      delete visualViewport.height;
      document.activeElement.blur();
      visualViewport.dispatchEvent(new Event("resize"));
    });
    await page.waitForFunction(() => document.querySelector(".app-shell").clientHeight > 800);

    // Late iOS keyboard shrink (>300ms after focusin, with no visualViewport resize event):
    // composer must still move above the keyboard rather than stay hidden underneath.
    await page.focus("#prompt-input");
    await page.waitForTimeout(300);
    await page.evaluate(() => {
      Object.defineProperty(visualViewport, "height", { value: 440, configurable: true });
    });
    await page.waitForFunction(() => document.querySelector(".app-shell").clientHeight === 440, { timeout: 1500 });
    const lateBox = await page.locator("#prompt-input").boundingBox();
    assert.ok(lateBox.y + lateBox.height <= 440, "late keyboard hid message field at " + lateBox.y);
    await page.evaluate(() => {
      delete visualViewport.height;
      document.activeElement.blur();
      visualViewport.dispatchEvent(new Event("resize"));
    });
    await page.waitForFunction(() => document.querySelector(".app-shell").clientHeight > 800);

    // Boot recovery: if initial app.js fails on iOS wake, inline boot watchdog retries
    // without fetching /boot.js and hydrates the app under strict CSP.
    const recoveryPage = await context.newPage();
    recoveryPage.setDefaultTimeout(6000);
    recoveryPage.on("pageerror", err => errors.push(err.message));
    recoveryPage.on("console", msg => {
      if (msg.type() === "error" && msg.text().includes("Content Security Policy")) {
        errors.push(msg.text());
      }
    });
    let requestedExternalBoot = false;
    await recoveryPage.route("**/boot.js*", route => {
      requestedExternalBoot = true;
      return route.abort("failed");
    });
    let allowApp = false;
    let appAttempts = 0;
    await recoveryPage.route("**/app.js*", route => {
      appAttempts += 1;
      if (!allowApp) {
        return route.abort("failed");
      }
      return route.continue();
    });
    let authInfoFailures = 0;
    await recoveryPage.route("**/api/auth/info", route => {
      if (authInfoFailures < 1) {
        authInfoFailures += 1;
        return route.abort("failed");
      }
      return route.continue();
    });
    await recoveryPage.goto(url, { waitUntil: "domcontentloaded" });
    assert.equal(requestedExternalBoot, false, "index.html should inline boot watchdog instead of fetching /boot.js");
    await recoveryPage.waitForSelector("#mbx-boot-recovery", { timeout: 2500 });
    allowApp = true;
    await recoveryPage.waitForFunction(() => Boolean(window.__mbxWeb), { timeout: 6000 });
    // Transient /api/auth/info failure must NOT pop up the token auth modal; it retries and loads sessions.
    await recoveryPage.waitForFunction(() => {
      const dlg = document.getElementById("auth-dialog");
      return Boolean(dlg) && !dlg.open;
    }, { timeout: 4000 });
    await recoveryPage.waitForFunction(() => {
      return document.querySelectorAll(".session-item").length > 0;
    }, { timeout: 6000 });
    assert.ok(appAttempts >= 2, "expected initial app.js to fail and retry to succeed, got " + appAttempts);
    assert.equal(authInfoFailures, 1, "expected transient /api/auth/info failure to recover automatically");
    // Returning from iOS bfcache (pageshow persisted=true) immediately refreshes /api/sessions.
    let resumeSessionsHits = 0;
    await recoveryPage.route("**/api/sessions", route => {
      resumeSessionsHits += 1;
      return route.continue();
    });
    await recoveryPage.evaluate(() => {
      const ev = new Event("pageshow");
      Object.defineProperty(ev, "persisted", { value: true });
      window.dispatchEvent(ev);
    });
    await recoveryPage.waitForFunction(() => true);
    await new Promise((r) => setTimeout(r, 250));
    assert.ok(resumeSessionsHits >= 1, "expected pageshow persisted=true to refresh /api/sessions immediately");
    await recoveryPage.close();

    // Legacy SW cleanup: with serviceWorkers allowed, registering /sw.js self-unregisters
    // and leaves zero mbx-web-shell-* caches.
    const swContext = await browser.newContext({
      serviceWorkers: "allow",
      extraHTTPHeaders: { Authorization: "Bearer " + tokenValue },
    });
    const swPage = await swContext.newPage();
    swPage.on("pageerror", err => errors.push(err.message));
    await swPage.goto(url);
    await swPage.waitForFunction(() => Boolean(window.__mbxWeb), { timeout: 5000 });
    const swState = await swPage.evaluate(async () => {
      if ("caches" in window) {
        const c = await caches.open("mbx-web-shell-legacy-test");
        await c.put("/app.js?v=legacy", new Response("// stale"));
      }
      if ("serviceWorker" in navigator) {
        try { await navigator.serviceWorker.register("/sw.js"); } catch {}
      }
      for (let i = 0; i < 30; i++) {
        const regs = "serviceWorker" in navigator ? await navigator.serviceWorker.getRegistrations() : [];
        const keys = "caches" in window ? (await caches.keys()).filter(k => k.startsWith("mbx-web-shell-")) : [];
        if (regs.length === 0 && keys.length === 0) return { regs: 0, keys: 0 };
        await new Promise(r => setTimeout(r, 100));
      }
      const regs = "serviceWorker" in navigator ? await navigator.serviceWorker.getRegistrations() : [];
      const keys = "caches" in window ? (await caches.keys()).filter(k => k.startsWith("mbx-web-shell-")) : [];
      return { regs: regs.length, keys: keys.length };
    });
    assert.deepEqual(swState, { regs: 0, keys: 0 }, "expected /sw.js to clean up caches and self-unregister");
    await swContext.close();

    await page.click("#chat-model-label");
    await page.waitForSelector("#codex-controls");
    await page.click("#chat-model-label");

    // Voice dictation: never stuck on Listening... across every exit path.
    await page.waitForSelector("#btn-mic");
    const assertMicIdle = async () => {
      assert.equal(await page.getAttribute("#btn-mic", "aria-pressed"), "false");
      assert.ok(!(await page.locator("#btn-mic").evaluate(el => el.classList.contains("listening"))));
      assert.ok(await page.isHidden("#status-line"));
    };
    const startMic = async () => {
      await page.click("#btn-mic");
      assert.equal(await page.getAttribute("#btn-mic", "aria-pressed"), "true");
      assert.ok(await page.locator("#btn-mic").evaluate(el => el.classList.contains("listening")));
      await page.waitForSelector("#status-line.dictating .status-cancel-btn");
      assert.ok((await page.innerText("#status-line")).includes("Listening…"));
    };
    // 1. Toggle off by tapping mic again -> calls abort() and clears Listening…
    await startMic();
    await page.click("#btn-mic");
    await assertMicIdle();
    assert.equal(await page.evaluate(() => window.__speechRecs.at(-1).aborted), true);
    // 2. Tap inline Stop button next to Listening…
    await startMic();
    await page.click("#status-line .status-cancel-btn");
    await assertMicIdle();
    assert.equal(await page.evaluate(() => window.__speechRecs.at(-1).aborted), true);
    // 3. no-speech error clears Listening… instead of sticking
    await startMic();
    await page.evaluate(() => window.__speechRecs.at(-1).onerror?.({ error: "no-speech" }));
    await assertMicIdle();
    // 4. Backgrounding the mobile app aborts and clears Listening…
    await startMic();
    await page.evaluate(() => {
      Object.defineProperty(document, "visibilityState", { value: "hidden", configurable: true });
      document.dispatchEvent(new Event("visibilitychange"));
      delete document.visibilityState;
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await assertMicIdle();
    assert.equal(await page.evaluate(() => window.__speechRecs.at(-1).aborted), true);
    // 5. Escape stops dictation cleanly
    await startMic();
    await page.keyboard.press("Escape");
    await assertMicIdle();
    // 6. Typing in the prompt input stops dictation cleanly and preserves text
    await startMic();
    await page.fill("#prompt-input", "typed instead");
    await assertMicIdle();
    assert.equal(await page.inputValue("#prompt-input"), "typed instead");
    // 7. Dictation result + natural end preserves text and clears Listening…
    await page.fill("#prompt-input", "");
    await startMic();
    await page.evaluate(() => {
      const rec = window.__speechRecs.at(-1);
      rec.onstart?.();
      rec.onresult?.({
        resultIndex: 0,
        results: [Object.assign([{ transcript: "hello from voice" }], { isFinal: true })],
      });
      rec.onend?.();
    });
    await assertMicIdle();
    assert.equal(await page.inputValue("#prompt-input"), "hello from voice");
    await page.fill("#prompt-input", "draft");

    await page.click("#btn-menu");
    await page.fill("#session-search", "missing");
    await page.waitForSelector(".session-empty");
    await page.fill("#session-search", "codex");
    await page.selectOption("#session-sort", "title");
    await page.selectOption("#session-agent", "agy");
    await page.waitForSelector(".session-empty");
    await page.selectOption("#session-agent", "codex");
    // Folder + opens New chat dialog locked to that folder so user can pick agy or codex.
    await page.route("**/api/sessions", route => {
      if (route.request().method() === "POST") {
        return route.fulfill({ status: 400, json: { error: "Unavailable" } });
      }
      return route.continue();
    });
    await page.click(".folder-new");
    await page.waitForSelector("#new-dialog[open]");
    assert.ok((await page.innerText("#new-title")).includes("codex"));
    assert.ok(await page.isHidden("#new-cwd-field"));
    // Both agy and codex are selectable inside the folder dialog.
    assert.equal(await page.locator('#harness-options button[data-harness="agy"]').isVisible(), true);
    assert.equal(await page.locator('#harness-options button[data-harness="codex"]').isVisible(), true);
    await page.click('#new-form [type="submit"]');
    await page.waitForSelector("#new-error");
    assert.equal(await page.innerText("#new-error"), "Unavailable");
    await page.unroute("**/api/sessions");
    // Switch from codex to agy inside the existing codex folder, then start!
    await page.click('#harness-options button[data-harness="agy"]');
    const createdAgy = page.waitForResponse(r => r.url().endsWith("/api/sessions") && r.request().method() === "POST");
    await page.click('#new-form [type="submit"]');
    const agyChat = await (await createdAgy).json();
    assert.ok(agyChat.cwd.endsWith("/codex"));
    assert.equal(agyChat.harness, "agy");
    await page.waitForSelector("#new-dialog", { state: "hidden" });
    await page.waitForFunction(() => document.querySelector("#prompt-input").value === "");

    // Now open folder + again and start a codex chat for the streaming recovery test below.
    await page.click("#btn-menu");
    await page.click(".folder-new");
    await page.waitForSelector("#new-dialog[open]");
    await page.click('#harness-options button[data-harness="codex"]');
    const created = page.waitForResponse(r => r.url().endsWith("/api/sessions") && r.request().method() === "POST");
    await page.click('#new-form [type="submit"]');
    const chat = await (await created).json();
    assert.ok(chat.cwd.endsWith("/codex"));
    assert.equal(chat.harness, "codex");
    await page.waitForSelector("#new-dialog", { state: "hidden" });
    await page.waitForFunction(() => document.querySelector("#prompt-input").value === "");
    await page.click("#btn-menu");
    const titles = page.locator(".session-group .session-item-title");
    await titles.nth(2).waitFor();
    await page.selectOption("#session-sort", "oldest");
    assert.equal(await titles.first().innerText(), "codex");
    await page.selectOption("#session-sort", "recent");
    assert.equal(await titles.last().innerText(), "codex");
    await page.selectOption("#session-sort", "title");
    assert.equal(await titles.first().innerText(), "codex");
    await page.selectOption("#session-sort", "recent");

    // Per-folder cap: show 3 most recent by default with Show more / Show fewer.
    await page.evaluate(async (cwd) => {
      for (const title of ["older-four", "older-five"]) {
        const res = await fetch("/api/sessions", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ harness: "codex", cwd, title }),
        });
        if (!res.ok) throw new Error("seed session failed: " + res.status);
      }
    }, chat.cwd);
    await page.click("#btn-refresh");
    const moreBtn = page.locator(".session-group .folder-more-btn").first();
    await moreBtn.waitFor();
    assert.equal(await moreBtn.innerText(), "Show more (2)");
    assert.equal(await page.locator(".session-group .session-item").count(), 3);
    // Search bypasses the 3-item cap so older matches are never hidden.
    await page.fill("#session-search", "codex");
    await page.waitForFunction(() => document.querySelectorAll(".session-group .session-item").length === 5);
    assert.equal(await page.locator(".session-group .folder-more-btn").count(), 0);
    await page.fill("#session-search", "");
    await moreBtn.waitFor();
    assert.equal(await page.locator(".session-group .session-item").count(), 3);
    // Expand with Show more, then collapse back with Show fewer.
    await moreBtn.click();
    assert.equal(await page.locator(".session-group .session-item").count(), 5);
    const lessBtn = page.locator(".session-group .folder-less-btn");
    assert.equal(await lessBtn.innerText(), "Show fewer");
    await lessBtn.click();
    assert.equal(await page.locator(".session-group .session-item").count(), 3);
    assert.equal(await moreBtn.innerText(), "Show more (2)");

    // Recently done sort shows finished sessions flat newest-first across folders with folder chips.
    await page.click('#session-status-filter button[data-status="active"]');
    await page.selectOption("#session-sort", "done");
    await page.waitForSelector(".recent-done-section .session-item");
    assert.equal(await page.locator(".recent-done-section .session-item").count(), 5);
    assert.equal(await page.locator(".recent-done-section .session-item-title").first().innerText(), "older-five");
    assert.equal(await page.locator(".recent-done-section .session-folder-chip").first().innerText(), "codex");
    assert.equal(await page.getAttribute('#session-status-filter button[data-status="all"]', "aria-selected"), "true");
    await page.selectOption("#session-sort", "recent");

    // Grouped reasoning & tool calls: works on live streaming turns AND completed turns,
    // keeps assistant replies visible, and expands/collapses cleanly via header or bottom button.
    await page.route("**/api/sessions/" + chat.id + "?limit=*", async route => {
      const res = await route.fetch();
      const body = await res.json();
      body.active = true;
      body.messages = [
        { id: "m-user-1", role: "user", text: "Fix the grouping bug", created_at: new Date().toISOString() },
        {
          id: "m-asst-done",
          role: "assistant",
          thinking: "Checked buildMessageEl",
          tools: [
            { id: "t1", name: "read_file", status: "done", input: '{"Path":"web/static/app.js"}', output: "ok" },
            { id: "t2", name: "edit_file", status: "done", input: '{"Path":"web/static/app.js"}', output: "applied" },
          ],
          text: "Assistant message stays visible.",
          created_at: new Date().toISOString(),
        },
        { id: "m-user-2", role: "user", text: "Run checks", created_at: new Date().toISOString() },
      ];
      body.active_run = {
        elapsed_sec: 5,
        phase: "tool",
        current_tool: "run_command",
        thinking: "Running test suite",
        tools: [
          { id: "lt1", name: "read_file", status: "done", input: '{"Path":"web/static/style.css"}', output: "ok" },
          { id: "lt2", name: "run_command", status: "active", input: '{"CommandLine":"go test ./..."}', output: "" },
        ],
        text: "Streaming reply stays visible.",
      };
      return route.fulfill({ status: 200, json: body });
    });
    await page.locator(".session-group .session-item").first().click();
    // Re-open the target chat from its route by selecting it cleanly via refresh/click.
    await page.click("#btn-menu");
    await page.locator(".session-group .session-item", { hasText: "New conversation" }).first().click();
    await page.waitForSelector(".activity-fold.is-live");
    // Both completed and live streaming turns collapse their tools into .activity-fold by default.
    assert.equal(await page.locator(".activity-fold").count(), 2);
    assert.equal(await page.locator(".activity-fold[open]").count(), 0);
    // Assistant replies remain visible outside the fold in both completed and live messages.
    assert.equal(await page.getByText("Assistant message stays visible.").isVisible(), true);
    assert.equal(await page.getByText("Streaming reply stays visible.").isVisible(), true);
    // Live fold summary highlights active tool and never overflows the 390px mobile viewport.
    assert.ok((await page.locator(".activity-fold.is-live > summary").innerText()).includes("run_command"));
    const foldBox = await page.locator(".activity-fold.is-live").boundingBox();
    const pillBox = await page.locator(".activity-fold.is-live .activity-toggle-pill").boundingBox();
    assert.ok(foldBox.x + foldBox.width <= 390, "activity fold overflowed mobile width: " + JSON.stringify(foldBox));
    assert.ok(pillBox.x + pillBox.width <= 390, "Show/Hide pill overflowed mobile width: " + JSON.stringify(pillBox));
    // Click summary to expand grouped commands, inspect one command, then click bottom Group button to re-collapse.
    await page.locator(".activity-fold.is-live > summary").click();
    assert.equal(await page.locator(".activity-fold.is-live[open]").count(), 1);
    assert.equal(await page.locator(".activity-fold.is-live .disclosure").count(), 3);
    await page.locator(".activity-fold.is-live .disclosure > summary").nth(1).click();
    assert.equal(await page.locator(".activity-fold.is-live .disclosure[open]").count(), 1);
    await page.locator(".activity-fold.is-live .activity-collapse-btn").click();
    assert.equal(await page.locator(".activity-fold.is-live[open]").count(), 0);
    // Toggling the Display setting OFF flattens tools; toggling back ON re-groups them.
    await page.click("#btn-menu");
    await page.click("#btn-settings");
    await page.uncheck("#pref-group-activity");
    await page.click("#btn-done-settings");
    assert.equal(await page.locator(".activity-fold").count(), 0);
    assert.ok((await page.locator(".disclosure-group .disclosure").count()) >= 5);
    await page.click("#btn-menu");
    await page.click("#btn-settings");
    await page.check("#pref-group-activity");
    await page.click("#btn-done-settings");
    assert.equal(await page.locator(".activity-fold").count(), 2);
    await page.unroute("**/api/sessions/" + chat.id + "?limit=*");
    await page.click("#btn-menu");
    await page.locator(".session-group .session-item", { hasText: "New conversation" }).first().click();
    await page.click("#btn-menu");

    // Full New chat button restores workspace folder picker.
    await page.click("#btn-new-session");
    assert.equal(await page.isVisible("#new-cwd-field"), true);
    assert.equal(await page.innerText("#new-title"), "New conversation");
    await page.fill("#new-cwd-search", "codex");
    await page.evaluate(() => {
      Object.defineProperty(visualViewport, "height", { value: 430, configurable: true });
      visualViewport.dispatchEvent(new Event("resize"));
    });
    await page.waitForFunction(() => document.querySelector(".app-shell").clientHeight === 430);
    const start = await page.locator('#new-form [type="submit"]').boundingBox();
    assert.ok(start.y >= 0 && start.y + start.height <= 430);
    await page.click("#btn-cancel-new");
    await page.evaluate(() => { delete visualViewport.height; visualViewport.dispatchEvent(new Event("resize")); });
    // Drop the reply stream after the real server accepts the turn.
    await page.evaluate(() => {
      const fetch = window.fetch.bind(window);
      window.fetch = async (...args) => {
        const response = await fetch(...args);
        return response.url.endsWith("/send") ? new Response("") : response;
      };
    });
    let release;
    const gate = new Promise(resolve => { release = resolve; });
    await page.route("**/api/sessions/" + chat.id + "?limit=*", async route => {
      await gate;
      await route.continue();
    });
    await page.fill("#prompt-input", "Keep working");
    await page.click("#btn-send");
    const status = page.locator("#status-line.running");
    await status.filter({ hasText: "Reconnecting" }).waitFor();
    release();
    await status.filter({ hasNotText: "Reconnecting" }).waitFor();
    assert.ok(await page.isVisible("#btn-stop"));
    assert.equal(await page.locator(".live-run-indicator").count(), 0);

    // Queued follow-up messages: enqueue two while active, edit #1 inline, cancel #2.
    await page.fill("#prompt-input", "First queued prompt");
    await page.click("#btn-send");
    await page.waitForSelector(".queue-item");
    await page.fill("#prompt-input", "Second queued prompt");
    await page.click("#btn-send");
    await page.waitForFunction(() => document.querySelectorAll(".queue-item").length === 2);
    // Edit #1 inline and save.
    await page.locator(".queue-item .queue-item-edit").first().click();
    await page.waitForSelector(".queue-edit-input");
    await page.fill(".queue-edit-input", "Edited first prompt");
    await page.click(".queue-edit-save");
    await page.waitForFunction(() => document.querySelector(".queue-item-text")?.textContent === "Edited first prompt");
    // Cancel #2 while composer input is focused (mobile keyboard open scenario).
    await page.focus("#prompt-input");
    await page.locator(".queue-item .queue-item-remove").nth(1).click();
    await page.waitForFunction(() => document.querySelectorAll(".queue-item").length === 1);
    assert.equal(await page.locator(".queue-item-text").first().innerText(), "Edited first prompt");
    // Cancel remaining #1 -> queue strip hides cleanly.
    await page.locator(".queue-item .queue-item-remove").first().click();
    await page.waitForSelector("#queue-strip", { state: "hidden" });

    // Archive, restore, and clean up empty unstarted chats.
    await page.click("#btn-menu");
    await page.waitForSelector(".clean-empty-btn");
    const emptyBarText = await page.locator(".clean-empty-bar").innerText();
    assert.ok(emptyBarText.includes("empty unstarted"));
    // Delete one empty chat directly from the sidebar row.
    const beforeCount = await page.locator(".session-group .session-item").count();
    await page.locator(".session-item-row .session-item-action.danger").first().click();
    await page.waitForFunction((prev) => {
      const btn = document.querySelector(".clean-empty-bar");
      return !btn || btn.textContent !== prev;
    }, emptyBarText);
    // Clean up all remaining empty unstarted chats in one click.
    await page.click(".clean-empty-btn");
    await page.waitForSelector(".clean-empty-bar", { state: "hidden" });
    assert.ok(beforeCount >= 1);
    // Archive a non-empty chat (via API patch on a seeded session) and restore it from Archived tab.
    const seededId = await page.evaluate(async (cwd) => {
      const res = await fetch("/api/sessions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ harness: "codex", cwd, title: "Archive target chat" }),
      });
      const s = await res.json();
      await fetch(`/api/sessions/${encodeURIComponent(s.id)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ archived: true }),
      });
      return s.id;
    }, chat.cwd);
    assert.ok(seededId);
    await page.click("#btn-refresh");
    await page.click('#session-status-filter button[data-status="archived"]');
    await page.waitForSelector(".recent-done-section .session-item");
    assert.equal(await page.locator(".recent-done-section .session-item-title").first().innerText(), "Archive target chat");
    await page.locator(".recent-done-section .session-item-action.restore").first().click();
    await page.waitForSelector(".session-empty");
    await page.click('#session-status-filter button[data-status="all"]');
    await page.locator(".session-group .session-item-title", { hasText: "Archive target chat" }).waitFor();

    // 24h recency cutoff & top-to-bottom folder recency ordering:
    // - Folder with 1 recent (<24h) chat + 3 old (3d) chats shows ONLY the 1 recent chat + "Show 3 older"
    // - Folder with only old (4d) chats starts collapsed below recent folders, sorted by recency.
    const nowIso = new Date().toISOString();
    const recentIso = new Date(Date.now() - 2 * 3600 * 1000).toISOString();
    const old3dIso = new Date(Date.now() - 3 * 24 * 3600 * 1000).toISOString();
    const old4dIso = new Date(Date.now() - 4 * 24 * 3600 * 1000).toISOString();
    await page.route("**/api/sessions", route => {
      if (route.request().method() === "GET") {
        return route.fulfill({
          status: 200,
          json: {
            sessions: [
              { id: "old-f-1", harness: "codex", cwd: "/tmp/oldproj", title: "Four days old", source: "managed", created_at: old4dIso, updated_at: old4dIso },
              { id: "mid-r-1", harness: "agy", cwd: "/tmp/midproj", title: "Two hours ago", source: "managed", created_at: recentIso, updated_at: recentIso },
              { id: "mid-o-1", harness: "codex", cwd: "/tmp/midproj", title: "Old mid 1", source: "managed", created_at: old3dIso, updated_at: old3dIso },
              { id: "mid-o-2", harness: "codex", cwd: "/tmp/midproj", title: "Old mid 2", source: "managed", created_at: old3dIso, updated_at: old3dIso },
              { id: "mid-o-3", harness: "codex", cwd: "/tmp/midproj", title: "Old mid 3", source: "managed", created_at: old3dIso, updated_at: old3dIso },
              { id: "top-r-1", harness: "agy", cwd: "/tmp/topproj", title: "Just now", source: "managed", created_at: nowIso, updated_at: nowIso },
            ],
          },
        });
      }
      return route.continue();
    });
    await page.click("#btn-refresh");
    await page.waitForSelector('.session-group.is-stale');
    // Folders ordered strictly by recency from top to bottom: topproj -> midproj -> oldproj.
    const groupNames = await page.locator(".session-group .session-group-name").allInnerTexts();
    assert.deepEqual(groupNames, ["topproj", "midproj", "oldproj"]);
    // midproj shows ONLY its 1 recent (<24h) chat + "Show 3 older" (NOT padded to 3 with old chats!).
    const midGroup = page.locator(".session-group").nth(1);
    assert.equal(await midGroup.locator(".session-item").count(), 1);
    assert.equal(await midGroup.locator(".folder-more-btn").innerText(), "Show 3 older");
    await midGroup.locator(".folder-more-btn").click();
    assert.equal(await midGroup.locator(".session-item").count(), 4);
    assert.equal(await midGroup.locator(".folder-less-btn").innerText(), "Show fewer");
    // oldproj (all >24h) starts collapsed; clicking header opens it to show its chat.
    const oldGroup = page.locator(".session-group.is-stale");
    assert.equal(await oldGroup.evaluate(el => el.open), false);
    await oldGroup.locator("summary").click();
    assert.equal(await oldGroup.evaluate(el => el.open), true);
    assert.equal(await oldGroup.locator(".session-item").count(), 1);
    await page.unroute("**/api/sessions");

    // In-session subagent switcher: inspect subagent transcripts and switch cleanly back to Main chat.
    await page.click("#btn-refresh");
    await page.route("**/api/sessions/" + agyChat.id + "?limit=*", route => route.fulfill({
      status: 200,
      json: {
        session: agyChat,
        active: false,
        total_messages: 2,
        has_more: false,
        next_before: 0,
        messages: [
          { id: "m-u1", role: "user", text: "Run two audits", created_at: nowIso },
          {
            id: "m-a1",
            role: "assistant",
            text: [
              "Mother conversation reply stays intact.",
              "",
              "1. Run this command:",
              "",
              "   ```bash",
              "   mkdir -p ~/example && echo ok",
              "   ```",
              "",
              "````markdown",
              "```txt",
              "nested fence",
              "```",
              "````",
              "",
              "  ~~~sh",
              "  echo tilde",
              "  ~~~",
            ].join("\n"),
            created_at: nowIso,
          },
        ],
        subagents: [
          { id: "sub-audit-1", role: "QA Auditor", type_name: "research", model: "Gemini Helium (High)", status: "done", step_count: 3, current_activity: "Audit complete" },
          { id: "sub-audit-2", role: "Transcript Checker", type_name: "research", model: "Gemini Helium (High)", status: "done", step_count: 2, current_activity: "Verified" },
        ],
      },
    }));
    await page.route("**/api/sessions/" + agyChat.id + "/subagents/sub-audit-1?*", route => route.fulfill({
      status: 200,
      json: {
        subagent: { id: "sub-audit-1", role: "QA Auditor", model: "Gemini Helium (High)", status: "done", step_count: 3 },
        messages: [
          { id: "sa-u1", role: "user", text: "Check edge cases", created_at: nowIso },
          { id: "sa-a1", role: "assistant", tools: [{ id: "st1", name: "read_file", status: "done", input: '{"Path":"web/main.go"}' }], text: "QA Auditor found 0 blockers.", created_at: nowIso },
        ],
        total_messages: 2,
        has_more: false,
        next_before: 0,
      },
    }));
    await page.route("**/api/sessions/" + agyChat.id + "/subagents/sub-audit-2?*", route => route.fulfill({
      status: 200,
      json: {
        subagent: { id: "sub-audit-2", role: "Transcript Checker", model: "Gemini Helium (High)", status: "done", step_count: 2 },
        messages: [
          { id: "sb-a1", role: "assistant", text: "Transcript Checker verified caching.", created_at: nowIso },
        ],
        total_messages: 1,
        has_more: false,
        next_before: 0,
      },
    }));
    // Open the agy chat from sidebar (it's in the codex folder, created earlier).
    await page.fill("#session-search", "");
    await page.locator(".session-group .session-item", { hasText: "Archive target chat" }).waitFor();
    // Directly select agyChat via a seeded sidebar entry or click its row after expanding if needed.
    await page.route("**/api/sessions", route => {
      if (route.request().method() === "GET") {
        return route.fulfill({ status: 200, json: { sessions: [{ ...agyChat, empty: false, updated_at: nowIso }] } });
      }
      return route.continue();
    });
    await page.click("#btn-refresh");
    // Recently finished non-empty chat should appear in the pinned "Just finished" section above folders, and Clear dismisses it without removing it from its folder.
    await page.waitForSelector(".pinned-finished-section");
    assert.equal(await page.locator(".pinned-finished-section .session-item").count(), 1);
    await page.click(".pinned-finished-section .pinned-clear-btn");
    assert.equal(await page.locator(".pinned-finished-section").count(), 0);
    await page.locator(".session-group .session-item").first().click();
    await page.waitForSelector("#subagent-switcher .thread-tab");
    assert.equal(await page.locator("#subagent-switcher .thread-tab").count(), 3);
    assert.equal(await page.getByText("Mother conversation reply stays intact.").isVisible(), true);
    // Indented, 4-backtick, and tilde fenced code blocks must all render as .code-block (never raw ``` text).
    assert.equal(await page.locator(".msg-assistant .code-block").count(), 3);
    const codeTexts = await page.locator(".msg-assistant .code-block pre code").allTextContents();
    assert.equal(codeTexts[0], "mkdir -p ~/example && echo ok");
    assert.ok(codeTexts[1].includes("nested fence"));
    assert.equal(codeTexts[2], "echo tilde");
    const rawParas = await page.locator(".msg-assistant .msg-body p").allTextContents();
    assert.ok(!rawParas.some(p => p.includes("```") || p.includes("~~~")), "raw fence leaked into paragraph: " + JSON.stringify(rawParas));
    // Switch to subagent 1.
    await page.locator('#subagent-switcher .thread-tab[data-thread="sub-audit-1"]').click();
    await page.waitForSelector(".subagent-view-banner");
    assert.equal(await page.getByText("QA Auditor found 0 blockers.").isVisible(), true);
    // Switch to sibling subagent 2.
    await page.locator('#subagent-switcher .thread-tab[data-thread="sub-audit-2"]').click();
    await page.getByText("Transcript Checker verified caching.").waitFor();
    // Switch back to mother conversation via Back button.
    await page.click(".subagent-back-btn");
    await page.getByText("Mother conversation reply stays intact.").waitFor();
    assert.equal(await page.locator(".subagent-view-banner").count(), 0);

    // Grouping check: 2 active + 3 done subagents collapse the 3 done ones into a single "Done (3)" pill.
    await page.unroute("**/api/sessions/" + agyChat.id + "?limit=*");
    await page.route("**/api/sessions/" + agyChat.id + "?limit=*", route => route.fulfill({
      status: 200,
      json: {
        session: { ...agyChat, active: false, running_subagents: 2 },
        active: false,
        total_messages: 1,
        has_more: false,
        next_before: 0,
        messages: [{ id: "m-a1", role: "assistant", text: "Mother conversation reply stays intact.", created_at: nowIso }],
        subagents: [
          { id: "sub-live-1", role: "Live One", status: "running", step_count: 1, current_activity: "Running" },
          { id: "sub-live-2", role: "Live Two", status: "running", step_count: 2, current_activity: "Running" },
          { id: "sub-done-1", role: "Done One", status: "done", step_count: 3 },
          { id: "sub-done-2", role: "Done Two", status: "done", step_count: 3 },
          { id: "sub-done-3", role: "Done Three", status: "done", step_count: 3 },
        ],
      },
    }));
    await page.click("#btn-menu");
    await page.locator(".session-group .session-item").first().click();
    await page.waitForSelector('#subagent-switcher .thread-tab-group[data-thread-group="done"]');
    // Main chat + 2 active + 1 "3 done" pill = 4 pills total.
    assert.equal(await page.locator("#subagent-switcher .thread-tab").count(), 4);
    assert.ok((await page.locator('#subagent-switcher .thread-tab-group').innerText()).includes("3 done"));
    // Clicking "Done (3)" expands the 3 done pills inline (4 + 3 = 7); clicking again collapses back to 4.
    await page.click('#subagent-switcher .thread-tab-group[data-thread-group="done"]');
    assert.equal(await page.locator("#subagent-switcher .thread-tab").count(), 7);
    await page.click('#subagent-switcher .thread-tab-group[data-thread-group="done"]');
    assert.equal(await page.locator("#subagent-switcher .thread-tab").count(), 4);
    // Bottom dock also groups the 3 done cards into a collapsible .subagents-done-group while showing active cards on top.
    assert.equal(await page.locator(".subagents-done-group").count(), 1);
    await page.unroute("**/api/sessions");
    await page.unroute("**/api/sessions/" + agyChat.id + "?limit=*");

    // Two-finger trackpad horizontal swipe (wheel deltaX) toggles sidebar on both mobile and desktop viewports.
    const swipeWheel = async (deltaX, deltaY = 0, steps = 3) => {
      await page.evaluate(([dx, dy, n]) => {
        const target = document.querySelector("#messages-wrap") || document.getElementById("app");
        for (let i = 0; i < n; i++) {
          target.dispatchEvent(new WheelEvent("wheel", {
            deltaX: dx, deltaY: dy, deltaMode: 0, bubbles: true, cancelable: true,
          }));
        }
      }, [deltaX, deltaY, steps]);
    };
    // Narrow/mobile (390px): swipe left->right (deltaX < 0) opens drawer, right->left (deltaX > 0) closes it.
    assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), false);
    // Vertical scroll with minor horizontal wobble must NOT open drawer.
    await swipeWheel(-12, 80, 5);
    assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), false);
    await swipeWheel(-24, 2, 3);
    assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), true);
    // Wait for momentum cooldown, then swipe right->left to close.
    await page.waitForTimeout(220);
    await swipeWheel(24, 2, 3);
    assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), false);

    // Desktop (1280px): swipe right->left collapses sidebar, swipe left->right reopens it.
    await page.setViewportSize({ width: 1280, height: 800 });
    await page.waitForTimeout(220);
    assert.equal(await page.evaluate(() => document.getElementById("app").classList.contains("sidebar-collapsed")), false);
    await swipeWheel(24, 1, 3);
    assert.equal(await page.evaluate(() => document.getElementById("app").classList.contains("sidebar-collapsed")), true);
    assert.equal(await page.isVisible("#btn-menu"), true);
    await page.waitForTimeout(220);
    await swipeWheel(-24, 1, 3);
    assert.equal(await page.evaluate(() => document.getElementById("app").classList.contains("sidebar-collapsed")), false);
    // Restore 390px viewport for any subsequent assertions.
    await page.setViewportSize({ width: 390, height: 844 });
    await page.unroute("**/api/sessions/" + agyChat.id + "/subagents/sub-audit-1?*");
    await page.unroute("**/api/sessions/" + agyChat.id + "/subagents/sub-audit-2?*");

    assert.deepEqual(errors, []);
    return;
  }
  // Simulate either Stop overtaking the first send or a correction overtaking Stop.
  let release;
  const pending = new Promise(resolve => { release = resolve; });
  const requests = [];
  page.on("request", r => {
    if (r.method() === "POST" && r.url().includes("/api/sessions/")) requests.push(r.url().split("/").pop());
  });
  let refreshFailed = false;
  const delayed = scenario === "slow-send" ? "send" : "cancel";
  await page.route("**/" + delayed, async route => {
    await pending;
    if (scenario === "failed-cancel") return route.fulfill({ status: 503 });
    if (scenario === "failed-refresh") {
      const session = route.request().url().split("/cancel")[0];
      await page.route(session + "?limit=*", r => {
        refreshFailed = true;
        return r.fulfill({ status: 503 });
      }, { times: 1 });
    }
    await route.continue();
  }, { times: 1 });
  const first = "Use the red folder";
  const correction = "Use the blue folder";
  await page.fill("#prompt-input", first);
  await page.click("#btn-send");
  await page.click("#btn-stop");
  // Type immediately, while the first turn may still be running.
  await page.fill("#prompt-input", correction);
  await page.click("#btn-send");
  // Enter can still reach the composer after a button click.
  await page.press("#prompt-input", "Enter");
  release();

  if (scenario === "failed-cancel") {
    await page.getByText(/Could not confirm Stop/).waitFor();
    assert.deepEqual(requests, ["send", "cancel"]);
    await page.reload();
    await page.waitForSelector("#btn-stop");
    assert.equal(await page.inputValue("#prompt-input"), correction);
    await page.click("#btn-stop");
    await page.click("#btn-send");
  }

  async function check() {
    try {
      await page.locator(".msg-assistant .msg-body").getByText("Opened blue folder", { exact: true }).waitFor();
      await page.waitForSelector("#btn-stop", { state: "hidden" });
    } catch (e) {
      console.error("Queue:", await page.textContent("#queue-strip"));
      throw e;
    }
    assert.deepEqual(await page.locator(".msg-user .msg-bubble").allTextContents(), [first, correction]);
    assert.ok(await page.isHidden("#queue-strip"));
    assert.equal(await page.inputValue("#prompt-input"), "");
    assert.deepEqual(errors, []);
  }
  await check();
  if (scenario === "failed-refresh") assert.ok(refreshFailed);
  await page.reload();
  await check();
  assert.deepEqual(requests, scenario === "failed-cancel" ? ["send", "cancel", "cancel", "send"] : ["send", "cancel", "send"]);
  assert.equal(await page.locator(".msg-empty-done").filter({ hasText: "Stopped" }).count(), 1);
}

(async () => {
  const browser = await chromium.launch();
  try { await test(browser); } finally { await browser.close(); }
})().catch(err => { console.error(err); process.exitCode = 1; });
