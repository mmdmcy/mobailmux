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
  assert.deepEqual(errors, []);
}

(async () => {
  const browser = await chromium.launch();
  try { await test(browser); } finally { await browser.close(); }
})().catch(err => { console.error(err); process.exitCode = 1; });
