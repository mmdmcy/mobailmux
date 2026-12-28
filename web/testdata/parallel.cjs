const assert = require("node:assert/strict");
const { chromium } = require("playwright-core");
const url = process.argv[2];

async function test(browser) {
  const page = await browser.newPage({
    serviceWorkers: "block",
    extraHTTPHeaders: { Authorization: "Bearer " + require("node:fs").readFileSync(0, "utf8") },
  });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on("pageerror", err => errors.push(err.message));
  await page.goto(url);
  const start = page.locator('#new-form [type="submit"]');
  async function choose(folder) {
    await page.click("#btn-new-session");
    await page.locator(`[data-path$="/${folder}"]`).first().click();
    await page.fill("#new-title-input", folder);
  }
  async function send(folder) {
    await start.click();
    await page.waitForSelector("#new-dialog", { state: "hidden" });
    await page.fill("#prompt-input", "work in " + folder);
    await page.click("#btn-send");
    await page.waitForSelector("#btn-stop");
  }
  await choose("first");
  await send("first");
  await page.waitForFunction(async () => (await (await fetch("/api/health")).json()).active_turns === 1);

  // Simulate a stalled response while the first turn runs.
  await page.route(url + "/api/sessions", route =>
    route.request().method() === "POST" ? undefined : route.continue());
  await choose("second");
  await start.click();
  await page.click("#btn-cancel-new");
  await choose("second");
  assert.ok(await start.isEnabled());
  await start.click();
  await page.waitForSelector("#new-error", { timeout: 16000 });
  assert.match(await page.innerText("#new-error"), /too long/);
  assert.ok(await start.isEnabled());
  await page.unroute(url + "/api/sessions");
  await send("second");
  await page.waitForFunction(async () => (await (await fetch("/api/health")).json()).active_turns === 2);
  if (process.env.MBX_SCOPE_TEST === "1") {
    await page.waitForFunction(() =>
      document.querySelector(".status-activity")?.textContent.includes("CPU"), null, { timeout: 15000 });
  }
  const sessions = await page.evaluate(async () => (await (await fetch("/api/sessions")).json()).sessions);
  assert.deepEqual(sessions.map(s => s.cwd.split("/").pop()).sort(), ["first", "second"]);
  assert.ok(sessions.every(s => s.active && s.activity));
  if (process.env.MBX_SCOPE_TEST === "1") {
    for (const { activity } of sessions) {
      assert.ok(activity.resources.isolated);
      assert.ok(Number.isFinite(activity.resources.cpu_percent));
      assert.ok(activity.resources.memory_bytes > 0);
    }
  }
  // A Codex turn can reconnect and stop independently of both running agents.
  await choose("third");
  await page.locator("#harness-options button").filter({ hasText: /codex/i }).click();
  await page.click("#new-options summary");
  assert.equal(await page.inputValue("#new-model-select"), "gpt-6-luna");
  await page.selectOption("#new-model-select", "qa-model");
  await page.click('#effort-options [data-effort="persistent"]');
  await page.selectOption("#new-model-select", "qa-no-effort");
  assert.ok(await page.isHidden("#new-effort-field"));
  await page.selectOption("#new-model-select", "qa-model");
  await page.click('#effort-options [data-effort="ultra"]');
  await send("third");
  const turns = n => page.waitForFunction(async count =>
    (await (await fetch("/api/health")).json()).active_turns === count, n);
  await turns(3);
  await page.reload();
  await page.waitForSelector("#btn-stop");
  await page.getByText("work in third", { exact: true }).first().waitFor();

  assert.ok(await page.isHidden("#codex-controls"));
  await page.click("#chat-model-label");
  assert.equal(await page.inputValue("#codex-model-group"), "qa-model");
  assert.equal(await page.getAttribute('#codex-effort-group [data-effort="ultra"]', "aria-checked"), "true");
  const changed = page.waitForResponse(r => r.request().method() === "PATCH");
  await page.selectOption("#codex-model-group", "gpt-6-luna");
  const savedChoice = await (await changed).json();
  assert.equal(savedChoice.effort, "medium");
  assert.equal(await page.locator('#codex-effort-group [data-effort="ultra"]').count(), 0);
  let writes = 0;
  let completed = 0;
  await page.route("**/api/sessions/*", async route => {
    if (route.request().method() !== "PATCH") return route.continue();
    if (++writes === 1) await new Promise(resolve => setTimeout(resolve, 600));
    const response = await route.fetch();
    await route.fulfill({ response });
    completed++;
  });
  await page.click('[data-effort="high"]');
  await page.click('[data-effort="medium"]');
  for (let i = 0; i < 50 && completed < 2; i++) await page.waitForTimeout(100);
  assert.equal(completed, 2);
  await page.click("#btn-stop");
  await turns(2);
  const remaining = await page.evaluate(async () => (await (await fetch("/api/sessions")).json()).sessions);
  assert.deepEqual(remaining.filter(s => s.active).map(s => s.harness), ["agy", "agy"]);
  assert.equal(remaining.find(s => s.harness === "codex").effort, "medium");
  // Hold a refresh until after the next selection has been saved.
  await page.reload();
  await page.getByText("work in third", { exact: true }).first().waitFor();
  await page.waitForTimeout(300); // resume debounce
  await page.click("#chat-model-label");
  const codex = remaining.find(s => s.harness === "codex");
  let releaseRefresh;
  const gate = new Promise(resolve => { releaseRefresh = resolve; });
  let captured = false;
  await page.route("**/api/sessions/" + codex.id + "?limit=*", async route => {
    const data = await (await route.fetch()).json();
    captured = true;
    await gate;
    data.session.title = "refresh applied";
    await route.fulfill({ json: data });
  }, { times: 1 });
  await page.evaluate(() => window.dispatchEvent(new Event("pageshow")));
  for (let i = 0; i < 50 && !captured; i++) await page.waitForTimeout(100);
  assert.ok(captured);
  const saved = page.waitForResponse(r => r.request().method() === "PATCH");
  await page.click('[data-effort="high"]');
  await (await saved).finished();
  releaseRefresh();
  await page.locator("#chat-title").filter({ hasText: "refresh applied" }).waitFor();
  assert.equal(await page.getAttribute('[data-effort="high"]', "aria-checked"), "true");
  await page.click('[data-effort="medium"]');
  for (let i = 0; i < 50 && completed < 4; i++) await page.waitForTimeout(100);
  assert.equal(completed, 4);
  // An old tab may have stale choices. Refresh the picker without resending text.
  await page.route("**/api/sessions/" + codex.id + "/send", route =>
    route.fulfill({ status: 400, json: { error: "unsupported codex reasoning effort for this model" } }));
  const refreshed = page.waitForResponse(r => r.url().endsWith("/api/meta"));
  await page.fill("#prompt-input", "preserve this draft");
  await page.click("#btn-send");
  await refreshed;
  await page.waitForFunction(() => document.querySelector("#prompt-input").value === "preserve this draft");
  await turns(2);
  assert.deepEqual(errors, []);
}

(async () => {
  const browser = await chromium.launch();
  try { await test(browser); } finally { await browser.close(); }
})().catch(err => { console.error(err); process.exitCode = 1; });
