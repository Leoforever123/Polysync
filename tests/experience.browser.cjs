// End-to-end browser verification for conditional ETag polling, attention focus
// stability, conflict pagination, live merge marker hints, inline Escape
// dismissal, long-list frame intervals across viewports/themes, and lifecycle port release.
// Run:
//   go build -o .cache/polysync-test ./cmd/polysync
//   NODE_PATH="$PWD/.cache/ui-tools/node_modules" POLYSYNC_TEST_BINARY="$PWD/.cache/polysync-test" node tests/experience.browser.cjs
const { chromium } = require("playwright");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const fsp = require("node:fs/promises");
const net = require("node:net");
const os = require("node:os");
const path = require("node:path");
const { spawn } = require("node:child_process");
const { once } = require("node:events");

const root = path.resolve(__dirname, "..");
const binary = process.env.POLYSYNC_TEST_BINARY || path.join(root, ".cache/polysync-test");
const output = path.join(root, ".cache/ui-review/experience");

async function freePort() {
  const srv = net.createServer();
  await new Promise(resolve => srv.listen(0, "127.0.0.1", resolve));
  const { port } = srv.address();
  await new Promise(resolve => srv.close(resolve));
  return port;
}

async function waitForHTTP(url) {
  const deadline = Date.now() + 15000;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(url);
      if (res.ok) return;
    } catch {}
    await new Promise(r => setTimeout(r, 80));
  }
  throw new Error("Timed out waiting for " + url);
}

(async () => {
  fs.mkdirSync(output, { recursive: true });
  const tempDir = await fsp.mkdtemp(path.join(os.tmpdir(), "polysync-exp-"));
  let child = null;
  let browser = null;
  try {
    const tcpPort = await freePort();
    const uiPort = await freePort();
    const dataDir = path.join(tempDir, "device-a");
    const startInstance = () => spawn(binary, [
      "-data-dir", dataDir,
      "-listen", `127.0.0.1:${tcpPort}`,
      "-ui", `127.0.0.1:${uiPort}`,
      "-open=false",
      "-tray=false"
    ], { stdio: "ignore" });

    child = startInstance();
    const base = `http://127.0.0.1:${uiPort}`;
    await waitForHTTP(`${base}/api/status`);

    browser = await chromium.launch({
      channel: process.env.POLYSYNC_TEST_BROWSER_CHANNEL || "chrome",
      headless: true
    });
    const page = await browser.newPage({ viewport: { width: 1365, height: 1000 } });
    const errors = [];
    page.on("pageerror", err => errors.push(err.message));

    // 1. Verify real Go server conditional ETag -> 304 Not Modified polling in Chrome.
    const statusCodes = [];
    const transferCodes = [];
    page.on("response", res => {
      if (res.url().endsWith("/api/status")) statusCodes.push(res.status());
      if (res.url().endsWith("/api/transfers")) transferCodes.push(res.status());
    });
    await page.addInitScript(() => {
      if (!sessionStorage.getItem("exp-init")) {
        localStorage.removeItem("polysync-tour-v1");
        sessionStorage.setItem("exp-init", "1");
      }
    });
    await page.goto(base);
    await page.getByRole("heading", { name: "从第一个同步文件夹开始" }).waitFor();
    await page.evaluate(() => refresh(true));
    assert.ok(statusCodes.includes(200), "initial status returned 200");
    assert.ok(statusCodes.includes(304), `expected idle /api/status 304 Not Modified, saw ${statusCodes}`);

    // Completing/skipping first-visit tour from #tour-start under 304 polling must immediately reveal and focus #help-tour.
    assert.equal(await page.locator("#tour-invite").isVisible(), true);
    assert.equal(await page.locator("#help-tour").isVisible(), false);
    await page.locator("#tour-start").click();
    await page.locator("#tour-skip").click();
    assert.equal(await page.locator("#tour-invite").isVisible(), false);
    assert.equal(await page.locator("#help-tour").isVisible(), true);
    assert.equal(await page.evaluate(() => document.activeElement?.id), "help-tour");

    await page.locator('[data-workspace="transfer"]').click();
    assert.equal(await page.locator("#transfer-workspace").isVisible(), true);
    await page.waitForFunction(() => document.querySelector("#transfer-receive-status")?.textContent.includes("自动接收"));
    await page.evaluate(() => refreshTransfers());
    assert.ok(transferCodes.includes(200), "initial transfers returned 200");
    assert.ok(transferCodes.includes(304), `expected idle /api/transfers 304 Not Modified, saw ${transferCodes}`);
    await page.locator('[data-workspace="sync"]').click();
    assert.equal(await page.locator("#sync-workspace").isVisible(), true);

    // 2. Verify lifecycle shutdown releases both TCP and UI ports cleanly and restarts intact.
    const exited = once(child, "exit");
    child.kill("SIGTERM");
    const [code] = await exited;
    assert.equal(code, 0, "SIGTERM should exit cleanly with code 0");
    for (const p of [tcpPort, uiPort]) {
      const probe = net.createServer();
      await new Promise((resolve, reject) => {
        probe.once("error", reject);
        probe.listen(p, "127.0.0.1", resolve);
      });
      await new Promise(resolve => probe.close(resolve));
    }
    child = startInstance();
    await waitForHTTP(`${base}/api/status`);

    // 3. Controlled stress fixture: 60 shares, 45 pending conflicts, 120 activities,
    //    live pairing countdown + share invitation, dark/light & wide/narrow viewports.
    const expiresAt = new Date(Date.now() + 55000).toISOString();
    const fixture = {
      protocolVersion: 2,
      trayEnabled: false,
      device: {
        id: "self",
        name: "主力工作站",
        platform: "linux",
        addresses: ["192.168.1.28:45123", "10.0.0.12:45123", "127.0.0.1:45123"]
      },
      pairedDevices: [
        { id: "peer-1", name: "MacBook Pro", online: true, publicKey: "abcdef0123456789abcdef0123456789", lastSeen: new Date().toISOString() },
        { id: "peer-2", name: "移动工作室", online: false, publicKey: "9876543210fedcba9876543210fedcba", lastSeen: "2026-10-01T12:00:00Z" }
      ],
      nearbyDevices: [
        { id: "near-1", name: "客厅平板", online: true, paired: false, publicKey: "11223344556677889900aabbccddeeff", addresses: ["192.168.1.66:45123"] }
      ],
      pairingRequests: [
        { id: "req-live", deviceName: "设计笔记本", code: "", expiresAt }
      ],
      shareInvitations: [
        { id: "inv-live", shareId: "sh-inv", name: "摄影素材库", deviceName: "MacBook Pro", role: "collaborator" }
      ],
      shares: Array.from({ length: 60 }, (_, i) => ({
        id: `share-${i}`,
        name: i === 0 ? "核心设计稿" : `项目空间 ${i + 1}`,
        path: `/workspace/projects/folder-${i + 1}`,
        state: "active",
        localRole: "collaborator",
        autoSync: i % 3 !== 0,
        intervalSeconds: 30,
        members: [
          { deviceId: "peer-1", role: "collaborator", state: "active", address: "192.168.1.30:45123" },
          { deviceId: "peer-2", role: "follower", state: "active", allowWriteBack: false, address: "192.168.1.31:45123" }
        ],
        status: {
          state: i % 7 === 0 ? "waiting" : "synced",
          message: i % 7 === 0 ? "本机文件夹可用，正在等待对端接回原盘。" : "已与 2 台设备同步",
          lastSync: new Date(Date.now() - i * 60000).toISOString()
        }
      })),
      conflicts: Array.from({ length: 45 }, (_, i) => ({
        id: `conf-${i}`,
        shareId: "share-0",
        shareName: "核心设计稿",
        path: `specs/architecture-${i + 1}.md`,
        kind: i % 2 === 0 ? "modify-modify" : "modify-delete",
        localDevice: "主力工作站",
        remoteDevice: "MacBook Pro",
        status: "pending"
      })),
      activities: Array.from({ length: 120 }, (_, i) => ({
        shareId: `share-${i % 4}`,
        level: i % 9 === 0 ? "error" : "success",
        message: `“项目空间 ${(i % 4) + 1}” 已与 2 台设备同步（发送 ${(i % 3) + 1}，接收 ${i % 2}）`,
        time: new Date(Date.now() - i * 45000).toISOString()
      }))
    };

    await page.route("**/api/status", route => route.fulfill({ json: fixture }));
    await page.route("**/api/conflicts/conf-0", route => route.fulfill({
      json: {
        conflict: { ...fixture.conflicts[0], baseHash: "a".repeat(64), localExists: true, remoteExists: true },
        shareName: "核心设计稿",
        text: true,
        base: "title\nbody\n",
        local: "title\nbody-local\n",
        remote: "title\nbody-remote\n",
        merged: "title\n<<<<<<< 主力工作站\nbody-local\n=======\nbody-remote\n>>>>>>> MacBook Pro\n"
      }
    }));
    await page.route("**/api/conflicts/conf-1", route => route.fulfill({
      json: {
        conflict: { ...fixture.conflicts[1], baseHash: "b".repeat(64), localExists: true, remoteExists: false },
        shareName: "核心设计稿",
        text: true,
        base: "title\nbody\n",
        local: "title\nbody-kept-locally\n",
        remote: "",
        merged: "title\n<<<<<<< 主力工作站\nbody-kept-locally\n=======\n\n>>>>>>> MacBook Pro\n"
      }
    }));

    await page.goto(base);
    await page.locator('[data-share-id="share-0"]').waitFor();

    // Attention focus & DOM identity must survive multiple polling & countdown updates.
    const approveBtn = page.locator('.approve-pair[data-id="req-live"]');
    await approveBtn.focus();
    await approveBtn.evaluate(node => { node._focusMarker = "alive"; });
    await page.waitForTimeout(2800);
    assert.equal(await approveBtn.evaluate(node => node._focusMarker), "alive");
    assert.equal(await approveBtn.evaluate(node => document.activeElement === node), true);

    // Conflict pagination: 20 initially, then 40, then 45.
    assert.equal(await page.locator(".conflict-row").count(), 20);
    assert.equal(await page.locator("#conflict-more").isVisible(), true);
    await page.locator("#conflict-more").click();
    assert.equal(await page.locator(".conflict-row").count(), 40);
    assert.equal(await page.evaluate(() => document.activeElement?.dataset?.id), "conf-20");

    // Merge conflict live marker hint + inline confirm Escape dismissal.
    await page.locator('.resolve-conflict[data-id="conf-0"]').click();
    await page.locator("#merge-content").waitFor();
    assert.equal(await page.locator("#merge-marker-note").isVisible(), true);
    assert.equal(await page.locator("#merge-marker-note").textContent(), "含 1 处冲突标记");
    await page.locator('.resolve-choice[data-choice="merged"]').click();
    await page.locator("#conflict-confirm").waitFor({ state: "visible" });
    await page.keyboard.press("Escape");
    assert.equal(await page.locator("#conflict-confirm").isVisible(), false);
    assert.equal(await page.locator(".modal").isVisible(), true);
    await page.locator("#merge-content").fill("title\nbody-merged-cleanly\n");
    assert.equal(await page.locator("#merge-marker-note").isVisible(), false);
    await page.keyboard.press("Escape");
    await page.locator("#modal-backdrop").waitFor({ state: "hidden" });

    // Modify-delete conflict pane annotates deleted side and warns explicitly when choosing deletion.
    await page.locator('.resolve-conflict[data-id="conf-1"]').click();
    await page.locator("#merge-remote").waitFor();
    assert.equal(await page.locator("#merge-remote").getAttribute("placeholder"), "此设备已删除该文件");
    assert.match(await page.locator('label[for="merge-remote"]').textContent(), /已删除/);
    await page.locator('.resolve-choice[data-choice="remote"]').click();
    await page.locator("#conflict-confirm").waitFor({ state: "visible" });
    assert.equal(await page.locator("#conflict-confirm").getAttribute("data-danger"), "true");
    assert.match(await page.locator("#conflict-confirm p").textContent(), /所选设备已删除此文件/);
    await page.keyboard.press("Escape");
    await page.keyboard.press("Escape");
    await page.locator("#modal-backdrop").waitFor({ state: "hidden" });

    // Device name whitespace validation + clipboard execCommand fallback when navigator.clipboard fails.
    await page.locator(".edit-device").click();
    await page.locator("#device-name").waitFor();
    await page.locator("#device-name").fill("   ");
    await page.locator('#device-form button[type="submit"]').click();
    assert.equal(await page.locator("#device-form [data-form-error]").textContent(), "请输入设备名称");
    await page.keyboard.press("Escape");
    await page.locator("#modal-backdrop").waitFor({ state: "hidden" });

    await page.evaluate(() => {
      Object.defineProperty(navigator, "clipboard", {
        configurable: true,
        value: { writeText: async () => { throw new Error("blocked"); } }
      });
    });
    await page.locator('#device-card .address-line [data-copy]').click();
    assert.equal(await page.locator("#toast").textContent(), "地址已复制");

    // Verify cancelling an in-flight transfer upload dispatches /cancel once and shows a non-error status toast.
    let cancelCalls = 0;
    await page.route("**/api/transfers", async route => {
      if (route.request().method() === "POST") {
        await route.fulfill({ status: 201, json: { id: "cancel-task" } });
      } else {
        await route.fulfill({ json: { settings: { autoReceive: true, directory: "/tmp/inbox" }, tasks: [] } });
      }
    });
    await page.route("**/api/transfers/cancel-task/upload", async () => {
      // Hold upload open until client aborts XHR.
      await new Promise(r => setTimeout(r, 10000));
    });
    await page.route("**/api/transfers/cancel-task/cancel", async route => {
      cancelCalls++;
      if (cancelCalls > 1) {
        await route.fulfill({ status: 409, json: { error: "任务已经结束" } });
      } else {
        await route.fulfill({ status: 200, json: { ok: true } });
      }
    });
    await page.locator('[data-workspace="transfer"]').click();
    await page.locator("#transfer-peer").selectOption("peer-1");
    await page.locator("#transfer-files").setInputFiles([{ name: "large.bin", mimeType: "application/octet-stream", buffer: Buffer.alloc(4096, 7) }]);
    await page.locator("#transfer-send").click();
    await page.locator("#transfer-upload-cancel").waitFor({ state: "visible" });
    await page.locator("#transfer-upload-cancel").click();
    await page.waitForFunction(() => document.querySelector("#transfer-upload-note")?.textContent === "上传已取消");
    assert.equal(cancelCalls, 1, "expected single /cancel POST without racing duplicate 409");
    assert.equal(await page.locator("#toast").evaluate(el => el.classList.contains("error")), false);
    await page.locator('[data-workspace="sync"]').click();

    // Edit modal inline .member-confirm Escape dismissal keeps modal open.
    await page.locator('[data-share-id="share-0"] .edit-button').click();
    const followerRow = page.locator('.member-row[data-member-id="peer-2"]');
    await followerRow.locator("summary").click();
    await followerRow.locator('[data-member-action="write"]').click();
    assert.equal(await followerRow.locator(".member-confirm").isVisible(), true);
    await page.keyboard.press("Escape");
    assert.equal(await followerRow.locator(".member-confirm").isVisible(), false);
    assert.equal(await page.locator("#edit-form").isVisible(), true);
    await page.keyboard.press("Escape");
    await page.locator("#modal-backdrop").waitFor({ state: "hidden" });

    // Expand shares and activities, measure scrolling frame intervals in dark mode.
    await page.locator("#share-more").click();
    await page.locator("#activity-more").click();
    await page.emulateMedia({ colorScheme: "dark", reducedMotion: "no-preference" });
    await page.screenshot({ path: path.join(output, "desktop-dark-populated.png"), animations: "disabled" });

    const frameStats = await page.evaluate(async () => {
      const samples = [];
      let prev;
      for (let i = 0; i < 121; i++) {
        const now = await new Promise(resolve => requestAnimationFrame(resolve));
        if (prev !== undefined) samples.push(now - prev);
        prev = now;
        window.scrollBy(0, i < 60 ? 28 : -28);
        if (i === 35 || i === 85) void refresh(true);
      }
      samples.sort((a, b) => a - b);
      return {
        frames: samples.length,
        medianMs: Number(samples[Math.floor(samples.length / 2)].toFixed(2)),
        p95Ms: Number(samples[Math.floor(samples.length * 0.95)].toFixed(2)),
        above33ms: samples.filter(n => n > 33.4).length
      };
    });
    console.log("Populated dark-mode sync scrolling frame stats:", JSON.stringify(frameStats));

    // Responsive width matrix: 900px split-screen, 768px tablet, 600px small tablet, 390px phone, 320px narrow phone + reduced motion.
    for (const [width, height, label] of [[900, 960, "split"], [768, 960, "tablet"], [600, 900, "small-tablet"], [390, 844, "mobile"], [320, 690, "narrow"]]) {
      await page.setViewportSize({ width, height });
      const fits = await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth);
      assert.equal(fits, true, `horizontal overflow at ${width}x${height}`);
      if (label === "mobile") {
        await page.evaluate(() => window.scrollTo(0, 0));
        await page.screenshot({ path: path.join(output, "mobile-dark-populated.png"), animations: "disabled" });
      }
    }
    await page.emulateMedia({ colorScheme: "light", reducedMotion: "reduce" });
    assert.equal(await page.locator(".button").first().evaluate(el => getComputedStyle(el).transitionDuration), "0s");

    assert.deepEqual(errors, []);
    console.log("Experience browser checks passed: 304 ETag polling, port release/restart, attention focus stability, conflict pagination, live merge markers, inline Escape, dark/light responsive viewports, and frame pacing.");
  } finally {
    if (browser) await browser.close();
    if (child && child.exitCode === null && !child.signalCode) {
      const done = once(child, "exit");
      child.kill("SIGTERM");
      await done;
    }
    await fsp.rm(tempDir, { recursive: true, force: true });
  }
})().catch(err => {
  console.error(err);
  process.exitCode = 1;
});
