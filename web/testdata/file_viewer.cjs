const assert = require("node:assert/strict");
const { chromium } = require("playwright-core");
const [url, sessionId] = process.argv.slice(2);
const token = require("node:fs").readFileSync(0, "utf8").trim();

async function test(browser) {
  const context = await browser.newContext({
    viewport: { width: 390, height: 844 },
    serviceWorkers: "block",
    extraHTTPHeaders: { Authorization: "Bearer " + token },
  });
  const page = await context.newPage();
  page.setDefaultTimeout(6000);
  const errors = [];
  page.on("pageerror", err => errors.push(err.message));

  await page.goto(url);
  await page.waitForSelector(".session-item", { state: "attached" });
  if (!(await page.locator(".msg-media-shelf").count())) {
    await page.click("#btn-menu");
    await page.locator(".session-item", { hasText: "Visual test" }).first().click();
  }

  // 1. Verify inline clickable file links and visual media shelf render on mobile.
  await page.waitForSelector(".msg-media-shelf");
  await page.waitForSelector(".media-card--image img");
  await page.waitForSelector(".media-card--video video");
  await page.waitForSelector(".media-card--html .media-card-html-btn");
  await page.waitForSelector(".media-card--html .media-card-open");
  const cardOpenHref = await page.getAttribute(".media-card--html .media-card-open", "href");
  assert.ok(cardOpenHref && cardOpenHref.startsWith("/api/files/open?"), "HTML card should link directly to /api/files/open");

  const shelfStats = await page.evaluate(() => {
    const imgs = Array.from(document.querySelectorAll(".media-card--image img"));
    const vid = document.querySelector(".media-card--video video");
    return {
      imgCount: imgs.length,
      imgsLoaded: imgs.every((im) => im.complete && im.naturalWidth > 0),
      vidPlaysInline: Boolean(vid && vid.hasAttribute("playsinline")),
      vidPreload: vid ? vid.getAttribute("preload") : "",
      noOverflow: document.documentElement.scrollWidth <= window.innerWidth + 1,
    };
  });
  assert.equal(shelfStats.imgCount, 2, "expected 2 image cards in media shelf");
  assert.equal(shelfStats.imgsLoaded, true, "expected image thumbnails to load cleanly");
  assert.equal(shelfStats.vidPlaysInline, true, "video must set playsinline for iPhone");
  assert.equal(shelfStats.vidPreload, "metadata", "video must use preload=metadata");
  assert.equal(shelfStats.noOverflow, true, "mobile layout must not overflow horizontally");

  // 2. Open image lightbox, verify 2-finger pinch & zoomed pan NEVER switch images,
  //    then verify clean 1-finger swipe and Next button work, then jump to parent folder.
  await page.click(".media-card--image .media-card-img-btn");
  await page.waitForSelector("#lightbox[open]");
  assert.equal(await page.textContent("#lightbox-counter"), "1 / 2");

  // 2a. Simulate iOS 2-finger pinch-to-zoom (finger 1 lands first, then finger 2 spreads,
  //     then fingers lift one by one with >100px horizontal delta): must stay on 1 / 2!
  await page.evaluate(() => {
    const img = document.getElementById("lightbox-img");
    const mk = (id, x, y) => ({ identifier: id, clientX: x, clientY: y, target: img });
    const fire = (type, touches, changed) => {
      const ev = new Event(type, { bubbles: true, cancelable: true });
      Object.defineProperty(ev, "touches", { value: touches });
      Object.defineProperty(ev, "changedTouches", { value: changed });
      img.dispatchEvent(ev);
    };
    fire("touchstart", [mk(1, 180, 400)], [mk(1, 180, 400)]);
    fire("touchstart", [mk(1, 180, 400), mk(2, 210, 400)], [mk(2, 210, 400)]);
    fire("touchmove", [mk(1, 60, 400), mk(2, 330, 400)], [mk(1, 60, 400), mk(2, 330, 400)]);
    fire("touchend", [mk(1, 60, 400)], [mk(2, 330, 400)]);
    fire("touchend", [], [mk(1, 60, 400)]);
  });
  assert.equal(await page.textContent("#lightbox-counter"), "1 / 2", "2-finger pinch must not switch lightbox images");

  // Wait past post-pinch cooldown, then verify zoomed-in 1-finger pan does NOT switch images.
  await page.waitForTimeout(450);
  await page.evaluate(() => {
    const img = document.getElementById("lightbox-img");
    const origVV = window.visualViewport;
    Object.defineProperty(window, "visualViewport", { value: { scale: 2.0 }, configurable: true });
    const mk = (id, x, y) => ({ identifier: id, clientX: x, clientY: y, target: img });
    const fire = (type, touches, changed) => {
      const ev = new Event(type, { bubbles: true, cancelable: true });
      Object.defineProperty(ev, "touches", { value: touches });
      Object.defineProperty(ev, "changedTouches", { value: changed });
      img.dispatchEvent(ev);
    };
    fire("touchstart", [mk(3, 300, 400)], [mk(3, 300, 400)]);
    fire("touchend", [], [mk(3, 120, 400)]);
    Object.defineProperty(window, "visualViewport", { value: origVV, configurable: true });
  });
  assert.equal(await page.textContent("#lightbox-counter"), "1 / 2", "panning while zoomed must not switch lightbox images");

  // 2b. Deliberate 1-finger horizontal swipe at 1x zoom DOES switch 1 / 2 -> 2 / 2.
  await page.evaluate(() => {
    const img = document.getElementById("lightbox-img");
    const mk = (id, x, y) => ({ identifier: id, clientX: x, clientY: y, target: img });
    const fire = (type, touches, changed) => {
      const ev = new Event(type, { bubbles: true, cancelable: true });
      Object.defineProperty(ev, "touches", { value: touches });
      Object.defineProperty(ev, "changedTouches", { value: changed });
      img.dispatchEvent(ev);
    };
    fire("touchstart", [mk(4, 300, 400)], [mk(4, 300, 400)]);
    fire("touchend", [], [mk(4, 180, 402)]);
  });
  assert.equal(await page.textContent("#lightbox-counter"), "2 / 2", "clean 1-finger swipe at 1x zoom should advance");

  // 2c. Clicking Download must NOT navigate the top-level page away (iOS PWA trap fix).
  const urlBeforeDl = page.url();
  const [dlEvent] = await Promise.all([
    page.waitForEvent("download"),
    page.click("#lightbox-download"),
  ]);
  assert.ok(dlEvent.suggestedFilename(), "expected blob download filename");
  assert.equal(page.url(), urlBeforeDl, "download must never navigate the top-level webview");
  assert.equal(await page.evaluate(() => document.getElementById("lightbox").open), true, "lightbox must stay open after download");

  await page.click("#lightbox-folder");

  // 3. Folder viewer opens and clicking a thumbnail opens lightbox ABOVE the dialog.
  await page.waitForSelector("#file-viewer[open] .fv-thumb");
  await page.click("#file-viewer .fv-thumb");
  await page.waitForSelector("#lightbox[open]");
  await page.click("#lightbox-close");
  await page.waitForFunction(() => !document.getElementById("lightbox").open);
  assert.equal(await page.evaluate(() => document.getElementById("file-viewer").open), true);
  await page.click("#file-viewer-close");
  await page.waitForFunction(() => !document.getElementById("file-viewer").open);

  // 4. Open Markdown report, follow relative link to standalone HTML sandbox.
  await page.click('.file-link-btn[data-file-kind="markdown"]');
  await page.waitForSelector("#file-viewer[open] .fv-markdown h1");
  assert.equal((await page.textContent("#file-viewer .fv-markdown h1")).trim(), "Audit");
  await page.click('#file-viewer .fv-markdown .file-link-btn[data-file-kind="html"]');
  await page.waitForSelector("#file-viewer iframe.file-viewer-frame");
  const openHref = await page.getAttribute("#file-viewer-open", "href");
  const openHidden = await page.locator("#file-viewer-open").evaluate((el) => el.hidden);
  const copyHidden = await page.locator("#file-viewer-copy").evaluate((el) => el.hidden);
  assert.equal(openHidden, false, "HTML viewer should expose Open in browser button");
  assert.equal(copyHidden, false, "HTML viewer should expose Copy link button");
  assert.ok(openHref && openHref.startsWith("/p/") && openHref.endsWith("/proto.html"), `expected scoped /p/ href, got ${openHref}`);

  const frameHandle = await page.$("#file-viewer iframe.file-viewer-frame");
  const frame = await frameHandle.contentFrame();
  await frame.waitForSelector("#fetched");
  await frame.waitForFunction(() => document.getElementById("fetched")?.textContent === "live-ok");
  const sandboxCheck = await frame.evaluate(() => {
    let parentBlocked = false;
    try {
      void window.parent.document.title;
    } catch {
      parentBlocked = true;
    }
    const img = document.getElementById("pic");
    return {
      heading: document.querySelector("h1")?.textContent || "",
      origin: window.origin,
      parentBlocked,
      scriptRan: window.__demoRan === true,
      imgLoaded: Boolean(img && img.complete && img.naturalWidth > 0),
      fetched: window.__fetched || "",
    };
  });
  assert.equal(sandboxCheck.heading, "Demo");
  assert.equal(sandboxCheck.origin, "null", "sandboxed HTML must have opaque null origin");
  assert.equal(sandboxCheck.parentBlocked, true, "sandboxed HTML must not access parent DOM");
  assert.equal(sandboxCheck.scriptRan, true, "standalone inline script should run inside opaque sandbox");
  assert.equal(sandboxCheck.imgLoaded, true, "relative image should load inside scoped preview iframe");
  assert.equal(sandboxCheck.fetched, "live-ok", "relative JSON fetch should work inside scoped preview iframe");

  // 4b. Clicking Open in browser opens a full tab at /p/... still sandboxed with working assets.
  const [popup] = await Promise.all([
    context.waitForEvent("page"),
    page.click("#file-viewer-open"),
  ]);
  await popup.waitForFunction(() => document.getElementById("fetched")?.textContent === "live-ok");
  const tabCheck = await popup.evaluate(() => {
    const img = document.getElementById("pic");
    return {
      origin: window.origin,
      imgLoaded: Boolean(img && img.complete && img.naturalWidth > 0),
      fetched: window.__fetched || "",
    };
  });
  assert.equal(tabCheck.origin, "null", "direct browser preview tab must stay in opaque null origin");
  assert.equal(tabCheck.imgLoaded, true, "relative image should load in direct browser tab");
  assert.equal(tabCheck.fetched, "live-ok", "relative fetch should work in direct browser tab");
  await popup.close();

  // Back button returns to Markdown report.
  await page.click("#file-viewer-back");
  await page.waitForSelector("#file-viewer .fv-markdown h1");
  await page.click("#file-viewer-close");

  // 5. Restricted secret path shows error and never leaks secret contents.
  await page.click('.file-link-btn[title$=".env"]');
  await page.waitForSelector("#file-viewer[open] .file-viewer-empty");
  const errBody = await page.textContent("#file-viewer-body");
  assert.ok(!errBody.includes("SECRET=123"), "secret contents must never appear");
  await page.click("#file-viewer-close");

  assert.deepEqual(errors, [], "expected zero page errors");
  await context.close();
}

(async () => {
  const browser = await chromium.launch();
  try {
    await test(browser);
  } finally {
    await browser.close();
  }
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
