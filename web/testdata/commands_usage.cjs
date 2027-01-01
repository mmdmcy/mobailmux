const fs = require("fs");
const path = require("path");
const { chromium } = require("playwright-core");

function assert(cond, msg) {
  if (!cond) throw new Error(msg);
}

async function run() {
  const baseURL = process.argv[2];
  const cwd = process.argv[3];
  const screenshotDir = process.env.MBX_SCREENSHOT_DIR || "";
  const token = fs.readFileSync(0, "utf8").trim();

  const browser = await chromium.launch({ headless: true });
  try {
    const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
    const page = await context.newPage();

    // Sign in and verify the kaomoji icon SVG is served.
    const iconResp = await page.request.get(`${baseURL}/icon.svg`);
    assert(iconResp.ok(), "icon.svg should return 200");
    const iconSvg = await iconResp.text();
    assert(iconSvg.includes("M14 23l9 7-9 7") && iconSvg.includes("M50 23l-9 7 9 7"), "icon.svg should contain >_< kaomoji eyes");

    await page.goto(baseURL, { waitUntil: "domcontentloaded" });
    await page.fill("#auth-token", token);
    await page.click('#auth-form button[type="submit"]');
    await page.waitForSelector("#auth-dialog", { state: "hidden", timeout: 10000 });

    // Create an agy session via API and open it.
    const agySess = await page.evaluate(async (dir) => {
      const r = await fetch("/api/sessions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ harness: "agy", cwd: dir, title: "Agy active test" }),
      });
      return r.json();
    }, cwd);
    const codexSess = await page.evaluate(async (dir) => {
      const r = await fetch("/api/sessions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ harness: "codex", cwd: dir, title: "Codex skills test" }),
      });
      return r.json();
    }, cwd);

    await page.click("#btn-refresh");
    const agyItem = page.locator(".session-item", { hasText: "Agy active test" }).first();
    await agyItem.waitFor({ state: "visible", timeout: 10000 });
    await agyItem.click();
    await page.waitForFunction(() => (document.getElementById("chat-title")?.textContent || "").includes("Agy active test"), { timeout: 10000 });

    // Start an active streaming turn so we can verify /usage opens WITHOUT interrupting or queuing!
    await page.fill("#prompt-input", "run long task");
    await page.keyboard.press("Enter");
    await page.waitForSelector("#btn-stop:not([hidden])", { timeout: 10000 });
    await page.waitForFunction(() => (document.getElementById("messages")?.textContent || "").includes("Working on your task"), { timeout: 10000 });

    // Type /us while streaming -> palette opens -> press Enter -> Usage popup opens immediately!
    await page.fill("#prompt-input", "/us");
    await page.waitForSelector("#composer-palette:not([hidden])", { timeout: 5000 });
    const paletteText = await page.textContent("#composer-palette-list");
    assert(paletteText.includes("/usage") && paletteText.includes("Popup"), `expected /usage popup command in palette, got: ${paletteText}`);

    await page.keyboard.press("Enter");
    await page.waitForSelector("#usage-dialog[open]", { timeout: 5000 });
    await page.waitForFunction(() => (document.getElementById("usage-body")?.textContent || "").includes("96% left"), { timeout: 10000 });

    const usageText = await page.textContent("#usage-body");
    assert(usageText.includes("This session") && usageText.includes("Running"), `expected active session box in usage dialog, got: ${usageText}`);
    assert(usageText.includes("Gemini Models") && usageText.includes("96% left"), `expected agy quota in usage dialog, got: ${usageText}`);
    assert(usageText.includes("Codex") && usageText.includes("93% left"), `expected codex quota in usage dialog, got: ${usageText}`);

    if (screenshotDir) {
      await page.screenshot({ path: path.join(screenshotDir, "usage-desktop.png") });
    }

    // Confirm NOTHING was queued and active turn is STILL running!
    const queueHidden = await page.evaluate(() => document.getElementById("queue-strip").hidden);
    assert(queueHidden, "opening /usage while streaming must not queue a follow-up message");
    const stillRunning = await page.evaluate(() => !document.getElementById("btn-stop").hidden);
    assert(stillRunning, "opening /usage must not interrupt the active turn");

    // Close popup with Escape and verify turn completes cleanly.
    await page.keyboard.press("Escape");
    await page.waitForSelector("#usage-dialog", { state: "hidden", timeout: 5000 });

    // Test $skill autocomplete on agy -> inserts /lean-engineering
    await page.fill("#prompt-input", "refactor with $lean");
    await page.waitForSelector("#composer-palette:not([hidden])", { timeout: 5000 });
    await page.waitForFunction(() => (document.getElementById("composer-palette-list")?.textContent || "").includes("lean-engineering"), { timeout: 5000 });
    if (screenshotDir) {
      await page.screenshot({ path: path.join(screenshotDir, "palette-skill-agy.png") });
    }
    await page.keyboard.press("Tab");
    const agyPrompt = await page.inputValue("#prompt-input");
    assert(agyPrompt === "refactor with /lean-engineering ", `expected agy $skill to insert /lean-engineering, got: ${JSON.stringify(agyPrompt)}`);

    // Wait for active turn to finish cleanly (proving zero interruption!).
    await page.waitForFunction(() => (document.getElementById("messages")?.textContent || "").includes("All done!"), { timeout: 15000 });

    // Switch to Codex chat and test $skill autocomplete -> inserts $lean-engineering!
    const codexItem = page.locator(".session-item", { hasText: "Codex skills test" }).first();
    await codexItem.click();
    await page.waitForFunction(() => (document.getElementById("chat-title")?.textContent || "").includes("Codex skills test"), { timeout: 10000 });
    await page.fill("#prompt-input", "audit with $lean");
    await page.waitForSelector("#composer-palette:not([hidden])", { timeout: 5000 });
    await page.waitForFunction(() => (document.getElementById("composer-palette-list")?.textContent || "").includes("lean-engineering"), { timeout: 5000 });
    await page.keyboard.press("Enter");
    const codexPrompt = await page.inputValue("#prompt-input");
    assert(codexPrompt === "audit with $lean-engineering ", `expected codex $skill to insert $lean-engineering, got: ${JSON.stringify(codexPrompt)}`);

    // Test /skills popup on mobile viewport (390x844) + check zero horizontal overflow!
    await page.setViewportSize({ width: 390, height: 844 });
    await page.fill("#prompt-input", "/skills");
    await page.keyboard.press("Enter");
    await page.waitForSelector("#commands-dialog[open]", { timeout: 5000 });
    await page.waitForFunction(() => (document.getElementById("commands-list")?.textContent || "").includes("$lean-engineering"), { timeout: 5000 });
    if (screenshotDir) {
      await page.screenshot({ path: path.join(screenshotDir, "skills-mobile.png") });
    }
    await page.keyboard.press("Escape");
    await page.waitForSelector("#commands-dialog", { state: "hidden", timeout: 5000 });

    // Tap header Usage button on mobile and check overflow.
    await page.click("#btn-usage");
    await page.waitForSelector("#usage-dialog[open]", { timeout: 5000 });
    if (screenshotDir) {
      await page.screenshot({ path: path.join(screenshotDir, "usage-mobile.png") });
    }
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    assert(overflow <= 0, `mobile horizontal overflow detected: ${overflow}px`);

    console.log("commands_usage browser test passed");
  } finally {
    await browser.close();
  }
}

run().catch((err) => {
  console.error(err);
  process.exit(1);
});
