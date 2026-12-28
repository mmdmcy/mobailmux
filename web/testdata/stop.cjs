const assert = require("node:assert/strict");
const { chromium } = require("playwright-core");
const [url, harness, scenario] = process.argv.slice(2);

async function test(browser) {
  const page = await browser.newPage({
    serviceWorkers: "block",
    extraHTTPHeaders: { Authorization: "Bearer " + require("node:fs").readFileSync(0, "utf8") },
  });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on("pageerror", err => errors.push(err.message));
  await page.goto(url);
  await page.click("#btn-new-session");
  await page.locator(`[data-path$="/${harness}"]`).first().click();
  await page.locator("#harness-options button").filter({ hasText: new RegExp(harness, "i") }).click();
  await page.fill("#new-title-input", harness);
  await page.click('#new-form [type="submit"]');
  await page.waitForSelector("#new-dialog", { state: "hidden" });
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
