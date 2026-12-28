const assert = require("node:assert/strict");
const { chromium } = require("playwright-core");
const [url, harness, scenario] = process.argv.slice(2);

async function test(browser) {
  const page = await browser.newPage({
    ...(scenario === "mobile" ? { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true } : {}),
    serviceWorkers: "block",
    extraHTTPHeaders: { Authorization: "Bearer " + require("node:fs").readFileSync(0, "utf8") },
  });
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
    await page.click("#chat-model-label");
    await page.waitForSelector("#codex-controls");
    await page.click("#chat-model-label");
    await page.click("#btn-menu");
    await page.fill("#session-search", "missing");
    await page.waitForSelector(".session-empty");
    await page.fill("#session-search", "codex");
    await page.selectOption("#session-sort", "title");
    await page.selectOption("#session-agent", "agy");
    await page.waitForSelector(".session-empty");
    await page.selectOption("#session-agent", "codex");
    await page.route("**/api/sessions", route => {
      if (route.request().method() === "POST") {
        return route.fulfill({ status: 400, json: { error: "Unavailable" } });
      }
      return route.continue();
    });
    await page.click(".folder-new");
    await page.waitForSelector("#folder-error");
    assert.equal(await page.innerText("#folder-error"), "Unavailable");
    await page.unroute("**/api/sessions");
    const created = page.waitForResponse(r => r.url().endsWith("/api/sessions") && r.request().method() === "POST");
    await page.click(".folder-new");
    const chat = await (await created).json();
    assert.ok(chat.cwd.endsWith("/codex"));
    assert.equal(chat.harness, "codex");
    await page.waitForFunction(() => document.querySelector("#prompt-input").value === "");
    await page.click("#btn-menu");
    const titles = page.locator(".session-group .session-item-title");
    await titles.nth(1).waitFor();
    await page.selectOption("#session-sort", "oldest");
    assert.equal(await titles.first().innerText(), "codex");
    await page.selectOption("#session-sort", "recent");
    assert.equal(await titles.last().innerText(), "codex");
    await page.selectOption("#session-sort", "title");
    assert.equal(await titles.first().innerText(), "codex");
    await page.click("#btn-new-session");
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
