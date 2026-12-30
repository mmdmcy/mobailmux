const assert = require("node:assert/strict");
const { chromium } = require("playwright-core");
const [url] = process.argv.slice(2);

async function test(browser) {
  const context = await browser.newContext({
    viewport: { width: 602, height: 753 },
    serviceWorkers: "block",
    extraHTTPHeaders: { Authorization: "Bearer " + require("node:fs").readFileSync(0, "utf8") },
  });
  const page = await context.newPage();
  page.setDefaultTimeout(4000);
  const errors = [];
  page.on("pageerror", err => errors.push(err.message));

  await page.goto(url);
  await page.waitForSelector("#btn-menu");

  // 1. Mobile layout initial load: sidebar is closed and inert, scrim is hidden.
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), true);
  assert.equal(await page.evaluate(() => document.getElementById("drawer-scrim").hidden), true);

  // 2. Open drawer at 602px (tiled half-screen), close it by clicking scrim, then widen to 1204px (full screen).
  await page.click("#btn-menu");
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), true);
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), false);
  assert.equal(await page.evaluate(() => document.getElementById("drawer-scrim").hidden), false);

  await page.click("#drawer-scrim", { position: { x: 520, y: 300 } });
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), false);
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), true);

  // Resize wider (> 820px): desktop sidebar becomes visible and MUST NOT remain inert!
  await page.setViewportSize({ width: 1204, height: 753 });
  await page.waitForFunction(() => !document.getElementById("sidebar").inert);
  assert.equal(await page.evaluate(() => document.getElementById("drawer-scrim").hidden), true);
  // Real click on New chat button in sidebar must open the modal.
  await page.click("#btn-new-session");
  await page.waitForSelector("#new-dialog[open]");
  await page.click("#btn-close-new");
  await page.waitForSelector("#new-dialog", { state: "hidden" });

  // 3. Narrow to 602px, open drawer, then widen to 1204px while drawer is open:
  //    drawer-scrim MUST hide and main-pane controls MUST remain clickable.
  await page.setViewportSize({ width: 602, height: 753 });
  await page.waitForFunction(() => document.getElementById("sidebar").inert === true);
  await page.click("#btn-menu");
  assert.equal(await page.evaluate(() => document.getElementById("drawer-scrim").hidden), false);

  await page.setViewportSize({ width: 1204, height: 753 });
  await page.waitForFunction(() => document.getElementById("drawer-scrim").hidden === true);
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), false);
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), false);
  assert.equal(await page.evaluate(() => getComputedStyle(document.getElementById("drawer-scrim")).display), "none");

  // 4. Desktop collapse sidebar via two-finger swipe -> narrow -> open drawer -> widen:
  //    sidebar must open cleanly with no stale sidebar-collapsed or visible scrim.
  await page.evaluate(() => {
    const target = document.getElementById("messages-wrap") || document.getElementById("app");
    for (let i = 0; i < 3; i++) {
      target.dispatchEvent(new WheelEvent("wheel", {
        deltaX: 24, deltaY: 0, deltaMode: 0, bubbles: true, cancelable: true,
      }));
    }
  });
  await page.waitForFunction(() => document.getElementById("app").classList.contains("sidebar-collapsed"));
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), true);
  assert.equal(await page.isVisible("#btn-menu"), true);

  await page.setViewportSize({ width: 602, height: 753 });
  await page.waitForTimeout(50);
  await page.click("#btn-menu");
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), true);

  await page.setViewportSize({ width: 1204, height: 753 });
  await page.waitForFunction(() => !document.getElementById("app").classList.contains("sidebar-collapsed"));
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), false);
  assert.equal(await page.evaluate(() => document.getElementById("drawer-scrim").hidden), true);

  // 5. Desktop collapse sidebar -> click #btn-menu -> sidebar reopens and is clickable.
  await page.waitForTimeout(220);
  await page.evaluate(() => {
    const target = document.getElementById("messages-wrap") || document.getElementById("app");
    for (let i = 0; i < 3; i++) {
      target.dispatchEvent(new WheelEvent("wheel", {
        deltaX: 24, deltaY: 0, deltaMode: 0, bubbles: true, cancelable: true,
      }));
    }
  });
  await page.waitForFunction(() => document.getElementById("app").classList.contains("sidebar-collapsed"));
  await page.click("#btn-menu");
  await page.waitForFunction(() => !document.getElementById("app").classList.contains("sidebar-collapsed"));
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), false);

  // 6. Desktop collapse -> narrow (drawer stays closed) -> widen:
  //    stays collapsed cleanly with scrim hidden and #btn-menu still opens it.
  await page.waitForTimeout(220);
  await page.evaluate(() => {
    const target = document.getElementById("messages-wrap") || document.getElementById("app");
    for (let i = 0; i < 3; i++) {
      target.dispatchEvent(new WheelEvent("wheel", {
        deltaX: 24, deltaY: 0, deltaMode: 0, bubbles: true, cancelable: true,
      }));
    }
  });
  await page.waitForFunction(() => document.getElementById("app").classList.contains("sidebar-collapsed"));
  await page.setViewportSize({ width: 602, height: 753 });
  await page.waitForTimeout(50);
  await page.setViewportSize({ width: 1204, height: 753 });
  await page.waitForTimeout(50);
  assert.equal(await page.evaluate(() => document.getElementById("app").classList.contains("sidebar-collapsed")), true);
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), true);
  assert.equal(await page.evaluate(() => document.getElementById("drawer-scrim").hidden), true);
  await page.click("#btn-menu");
  await page.waitForFunction(() => !document.getElementById("app").classList.contains("sidebar-collapsed"));
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").inert), false);

  // 7. Touch swipe drag interrupted by window blur must not leave an invisible scrim behind.
  await page.setViewportSize({ width: 602, height: 753 });
  await page.waitForFunction(() => document.getElementById("sidebar").inert === true);
  await page.evaluate(() => {
    const app = document.getElementById("app");
    const mkTouch = (x, y) => ({ clientX: x, clientY: y, identifier: 1, target: app });
    const fire = (type, x, y) => {
      const ev = new Event(type, { bubbles: true, cancelable: true });
      ev.touches = [mkTouch(x, y)];
      app.dispatchEvent(ev);
    };
    fire("touchstart", 10, 200);
    fire("touchmove", 40, 200);
    // Mid-drag scrim is unhidden with partial opacity; simulate focus loss before touchend.
    window.dispatchEvent(new Event("blur"));
  });
  assert.equal(await page.evaluate(() => document.getElementById("drawer-scrim").hidden), true);
  assert.equal(await page.evaluate(() => document.getElementById("drawer-scrim").style.opacity), "");
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("dragging")), false);
  await page.click("#btn-menu");
  assert.equal(await page.evaluate(() => document.getElementById("sidebar").classList.contains("open")), true);

  assert.deepEqual(errors, []);
  await context.close();
}

(async () => {
  const browser = await chromium.launch();
  try { await test(browser); } finally { await browser.close(); }
})();
