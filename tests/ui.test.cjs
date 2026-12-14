const { test } = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");
const path = require("node:path");
const script = fs.readFileSync(path.join(__dirname, "../internal/webui/static/app.js"), "utf8");

function app() {
  const nodes = new Map();
  const listeners = {};
  function node(selector) {
    if (!nodes.has(selector)) nodes.set(selector, {
      writes: 0, isConnected: true, style: {}, classList: { add() {}, remove() {}, toggle() {} },
      addEventListener() {}, contains() { return false; }, matches() { return false; },
      querySelector() { return null; }, querySelectorAll() { return []; },
      focus() { document.activeElement = this; },
      set innerHTML(value) { this.html = value; this.writes++; }, get innerHTML() { return this.html; }
    });
    return nodes.get(selector);
  }
  const document = { querySelector: node, activeElement: null, body: { style: {} },
    addEventListener(name, fn) { listeners[name] = fn; } };
  const context = vm.createContext({ document, console, setTimeout, clearTimeout, setInterval() {},
    requestAnimationFrame(fn) { fn(); }, fetch() { return new Promise(() => {}); } });
  vm.runInContext(script, context);
  return { context, document, node, listeners, run: code => vm.runInContext(code, context) };
}
test("unchanged polling keeps the same DOM and keyboard target", () => {
  const a = app();
  a.run('setContent("#share-list", "<button>同步</button>")');
  const list = a.node("#share-list");
  a.run('setContent("#share-list", "<button>同步</button>")');
  assert.equal(list.writes, 1);
  a.run('setContent("#share-list", "<button>同步完成</button>")');
  assert.equal(list.writes, 2);
});
test("polling does not overwrite an active input", () => {
  const a = app();
  const list = a.node("#share-list");
  a.document.activeElement = { matches() { return true; } };
  list.contains = () => true;
  a.run('setContent("#share-list", "new server data")');
  assert.equal(list.writes, 0);
});
test("folder names and paths are escaped and pending/syncing actions disabled", () => {
  const a = app();
  a.context.folder = { id: '"><script>', name: "<img src=x onerror=alert(1)>", path: "<path>", state: "pending", status: {} };
  const html = a.run("shareCard(folder)");
  assert.ok(!html.includes("<img"));
  assert.ok(html.includes("&lt;img"));
  assert.match(html, /sync-button" disabled/);
  a.context.folder.state = "active";
  a.context.folder.status.state = "syncing";
  assert.match(a.run("shareCard(folder)"), /sync-button" disabled/);
});

test("folder timestamps use the local day and handle absent or invalid data", () => {
  const a = app();
  assert.match(a.run("formatTime(new Date().toISOString())"), /^今天 /);
  assert.doesNotMatch(a.run("formatTime('2020-06-21T10:05:00Z')"), /^今天 /);
  assert.equal(a.run("formatTime('0001-01-01T00:00:00Z')"), "从未");
  assert.equal(a.run("formatTime('invalid timestamp')"), "未知时间");
});

test("a paused folder shows the current reason ahead of the last successful sync", () => {
  const a = app();
  const share = { id: "photos", name: "照片", state: "active", autoSync: true,
    status: { state: "paused", lastSync: "2026-11-23T10:00:00Z", message: "请接回原磁盘 <Photos>" } };
  a.context.folder = share;
  assert.equal(a.run("statusText(folder)"), "请接回原磁盘 <Photos>");
  let html = a.run("shareCard(folder)");
  assert.match(html, /sync-button" aria-disabled="true" aria-describedby="[^"]+">已暂停/);
  assert.match(html, /aria-describedby="share-status-photos"/);
  assert.match(html, /role="status" aria-live="polite" aria-atomic="true"/);
  assert.match(html, /请接回原磁盘 &lt;Photos&gt;/);
  assert.match(html, /class="last-success">上次同步成功 · /);
  assert.match(html, /auto-toggle" type="checkbox" checked/);
  share.status.message = "";
  assert.equal(a.run("statusText(folder)"), "文件夹同步已暂停");
  share.status.state = "synced";
  html = a.run("shareCard(folder)");
  assert.doesNotMatch(html, /aria-disabled="true"|已暂停/);
  assert.match(html, /立即同步/);
});

test("a waiting peer keeps manual sync available and explains the last success", () => {
  const a = app();
  const share = { id: "remote", name: "远端资料", path: "/work", state: "active",
    status: { state: "waiting", lastSync: "2026-11-23T10:00:00Z", message: "对端的文件夹已暂停，正在等待对端接回原盘。" } };
  const html = a.run("shareCard(" + JSON.stringify(share) + ")");
  assert.doesNotMatch(html, /sync-button" disabled/);
  assert.match(html, /对端的文件夹已暂停/);
  assert.match(html, /class="last-success">上次同步成功 · /);
  assert.equal(a.run("statusText(" + JSON.stringify(share) + ")"), share.status.message);
  share.status = { state: "idle", lastSync: share.status.lastSync, message: "原盘已接回" };
  assert.match(a.run("statusText(" + JSON.stringify(share) + ")"), /^原盘已接回 · /);
});

test("unpair confirmation escapes names, explains scope and preserves focused device controls", () => {
  const a = app();
  a.context.device = { id: 'peer', name: '<img src=x onerror=bad>', online: false };
  a.run('state.data = { pairedDevices: [device], nearbyDevices: [], shares: [{peerDeviceId: "peer", state: "active"}] }');
  const html = a.run('peerCard(device, true)');
  assert.match(html, /unpair-device/);
  assert.ok(!html.includes('<img'));
  a.run('renderDevices()');
  const writes = a.node('#device-list').writes;
  a.document.activeElement = { matches: selector => selector === '.unpair-device', dataset: {id: 'peer'} };
  a.node('#device-list').contains = node => node === a.document.activeElement;
  a.run('device.online = true; renderDevices()');
  assert.equal(a.node('#device-list').writes, writes);
  a.run('openUnpair("peer")');
  const modal = a.node('#modal-content').innerHTML;
  assert.ok(!modal.includes('<img'));
  assert.match(modal, /1 个同步文件夹将停用/);
  assert.match(modal, /对方需单独取消配对/);
  assert.match(modal, /本地文件、工作区和历史记录会保留/);
  a.context.share = {id:'s', name:'local', path:'local', state:'unpaired', status:{state:'synced'}};
  assert.match(a.run('shareCard(share)'), /sync-button" disabled/);
  assert.match(a.run('statusText(share)'), /已取消配对/);
});

test("the global device dialog lists offline pairs and keeps manual pairing available", () => {
  const a = app();
  a.run('state.data = {pairedDevices: [], nearbyDevices: []}; renderDevices(); openNearby()');
  assert.equal(a.node('#add-device').textContent, '添加设备');
  assert.doesNotMatch(a.node('#dialog-device-list').innerHTML, /unpair-device/);
  a.run('state.data.pairedDevices = [{id:"saved", name:"离线电脑", online:false}]; state.data.nearbyDevices = [{id:"new", name:"新电脑"}]; renderDevices()');
  assert.equal(a.node('#add-device').textContent, '管理设备');
  assert.equal(a.node('#modal-title').textContent, '管理设备');
  assert.match(a.node('#dialog-device-list').innerHTML, /unpair-device" data-id="saved"/);
  assert.match(a.node('#dialog-device-list').innerHTML, /pair-device" data-id="new"/);
  assert.match(a.node('#modal-content').innerHTML, /id="manual-pair-form"/);
});

test("unpair submits DELETE only on confirmation and keeps server errors visible for retry", async () => {
  const a = app();
  const calls = [];
  a.context.fetch = async (url, options) => {
    calls.push({url, method:options?.method});
    return {ok:false, json:async()=>({error:'仍有文件任务正在进行'})};
  };
  a.run('state.data = {pairedDevices:[{id:"peer/encoded",name:"Phone"}],shares:[]}; openUnpair("peer/encoded")');
  assert.equal(calls.length, 0);
  const submit = {disabled:false};
  await a.listeners.submit({target:{id:'unpair-form',querySelector:()=>submit},preventDefault(){}});
  assert.deepEqual(calls, [{url:'/api/paired-devices/peer%2Fencoded',method:'DELETE'}]);
  assert.equal(a.node('#unpair-error').textContent, '仍有文件任务正在进行');
  assert.equal(submit.disabled, false);
  assert.equal(a.run('state.modal'), 'unpair');
});
test("modal Escape restores focus and unlocks body scrolling", () => {
  const a = app();
  const trigger = a.node("#add-device");
  a.document.activeElement = trigger;
  a.run('openModal("<h2>添加设备</h2>", "nearby")');
  assert.equal(a.document.body.style.overflow, "hidden");
  assert.equal(a.node(".shell").inert, true);
  a.listeners.keydown({ key: "Escape", preventDefault() {} });
  assert.equal(a.document.body.style.overflow, "");
  assert.equal(a.node(".shell").inert, false);
  assert.equal(a.document.activeElement, trigger);
  assert.equal(a.run("state.modal"), null);
});
test("reduced motion disables decorative animation and transitions", () => {
  const css = fs.readFileSync(path.join(__dirname, "../internal/webui/static/app.css"), "utf8");
  assert.match(css, /@media \(prefers-reduced-motion: reduce\)/);
  assert.match(css, /animation: none !important; transition: none !important/);
});

const transfer = require("../internal/webui/static/transfer.js");
test("transfer selection limits include empty files and reject oversized batches", () => {
 assert.equal(transfer.transferSelectionError([{name:"empty",size:0}]), "");
 assert.match(transfer.transferSelectionError([]), /选择/);
 assert.match(transfer.transferSelectionError(Array.from({length:129},()=>({size:0}))), /128/);
 assert.match(transfer.transferSelectionError([{size:16*1024**3},{size:1}]), /16 GiB/);
 assert.equal(transfer.transferBytes(0), "0 B");
 assert.equal(transfer.transferBytes(1024), "1.0 KiB");
 assert.equal(transfer.transferIsActive("receiving"), true);
 assert.equal(transfer.transferIsActive("complete"), false);
});
test("unrelated forms are not intercepted by synchronization handlers", () => {
 const a = app();
 let prevented = false;
 a.listeners.submit({target:{id:"transfer-settings-form"},preventDefault(){prevented=true;}});
 assert.equal(prevented, false);
});
test("transfer filenames, peer names and paths are escaped", () => {
 const a = app();
 a.run('const module = {exports:{}};');
 // Load declarations, omitting browser initialization for this VM.
 a.run(fs.readFileSync(path.join(__dirname,"../internal/webui/static/transfer.js"),"utf8").split('if (typeof document !== "undefined")')[0]);
 a.context.task = {id:'test',peerName:'<script>bad</script>',direction:'receive',state:'complete',created:'2026-09-08T00:00:00Z',total:0,done:0,storageDir:'<path>',files:[{name:'<img onerror=bad>',size:0,state:'complete'}]};
 const html = a.run("transferCard(task)");
 assert.ok(!html.includes("<script>")); assert.ok(!html.includes("<img")); assert.ok(html.includes("&lt;path&gt;"));
});

const { updateButtonState } = require("../internal/webui/static/update.js");
test("update controls require verified download and supported platform", () => {
 assert.equal(updateButtonState({phase:"available",available:true,supported:true}).install,false);
 assert.equal(updateButtonState({phase:"ready",available:true,supported:true}).install,true);
 assert.equal(updateButtonState({phase:"downloading",available:true,supported:true}).check,false);
 assert.equal(updateButtonState({phase:"available",available:true,supported:false}).download,false);
});

test("folder invitations only preselect a unique online candidate and exclude existing members", () => {
  const a = app();
  a.run('state.data = {device:{id:"local"}, pairedDevices:[{id:"old",name:"已有",online:true},{id:"one",name:"唯一在线",online:true},{id:"two",name:"离线",online:false}]}');
  a.run('openShareInvite({id:"share",path:"/work",name:"文件夹",members:[{deviceId:"old",state:"active"}]})');
  const html = a.node("#modal-content").innerHTML;
  assert.doesNotMatch(html, /value="old"|id="share-path"/);
  assert.match(html, /value="one" selected/);
  assert.match(html, /id="write-back-row" hidden/);
  a.run('openShareInvite()');
  assert.match(a.node("#modal-content").innerHTML, /<option value="">选择一台设备/);
  assert.match(a.run('shareCard({id:"s",name:"x",path:"/x",localRole:"follower",state:"active",members:[{deviceId:"old",role:"collaborator",state:"active"}]})'), /仅接收更新/);
  assert.doesNotMatch(a.run('shareCard({id:"s",localRole:"follower",state:"active"})'), /invite-member/);
});

test("a missing peer takes the user straight into pairing and cancel clears the pending share intent", () => {
  const a = app();
  a.run('state.data = {pairedDevices:[],nearbyDevices:[]}; openShareInvite({id:"existing",members:[]})');
  assert.equal(a.run("state.modal"), "nearby");
  assert.equal(a.run("state.resumeInvite.shareID"), "existing");
  a.run("dismissModal()");
  assert.equal(a.run("state.resumeInvite"), null);
});

test("text comparison distinguishes an unknown ancestor from an empty ancestor", async () => {
  for (const baseHash of ["", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"]) {
    const a = app();
    a.context.fetch = async () => ({ok:true, json:async () => ({
      conflict: {id:"c", path:"draft.txt", localDevice:"A", remoteDevice:"B", baseHash},
      text:true, base:"", local:"one", remote:"two", merged:"one"
    })});
    await a.run('openConflict("c")');
    const markup = a.node("#modal-content").innerHTML;
    assert.equal(markup.includes('id="merge-base"'), Boolean(baseHash));
    assert.equal(markup.includes("没有可核对的共同版本"), !baseHash);
    assert.ok(markup.includes('id="merge-local"') && markup.includes('id="merge-remote"'));
  }
});

test("share invitations include reject action and edit form errors target form-level slot", async () => {
  const a = app();
  a.run(`state.data = {
    device: { id: "local", name: "本机", platform: "linux", addresses: ["192.168.1.10:45123", "172.17.0.1:45123"] },
    pairedDevices: [{ id: "peer", name: "设备B", online: false }],
    nearbyDevices: [],
    pairingRequests: [{ id: "req1", deviceName: "设备C", code: "123456", expiresAt: new Date(Date.now() + 45000).toISOString() }],
    shareInvitations: [{ id: "inv1", shareId: "s1", name: "项目文档", deviceName: "设备B" }],
    shares: [{
      id: "s1", name: "项目文档", path: "/tmp/docs", state: "active", localRole: "collaborator", autoSync: true, intervalSeconds: 30,
      members: [{ deviceId: "peer", role: "collaborator", state: "active", address: "127.0.0.1:45123" }], status: { state: "synced" }
    }],
    conflicts: [{ id: "c1", shareId: "s1", shareName: "项目文档", path: "notes.txt", kind: "modify-modify", localDevice: "本机", remoteDevice: "设备B", status: "pending" }],
    activities: []
  }`);
  a.run("renderAttention()");
  const attention = a.node("#attention-list").innerHTML;
  assert.match(attention, /reject-invite" data-id="inv1"/);
  assert.match(attention, /pair-countdown/);
  assert.match(attention, /剩余 \d+ 秒/);

  a.run("renderConflicts()");
  assert.match(a.node("#conflict-list").innerHTML, /项目文档 \/ notes\.txt/);

  a.run('openEdit("s1")');
  const editHtml = a.node("#modal-content").innerHTML;
  assert.match(editHtml, /class="readonly-path"/);
  assert.match(editHtml, /member-address-input/);
  assert.match(editHtml, /data-form-error/);
  assert.doesNotMatch(editHtml, /browse-button/);

  const memberErr = { textContent: "" };
  const formErr = { textContent: "" };
  const fakeForm = {
    querySelector(sel) {
      if (sel === "[data-form-error]") return formErr;
      if (sel === ".form-error") return memberErr;
      return null;
    }
  };
  a.context.fakeForm = fakeForm;
  a.run('showFormError(fakeForm, "更换同步目录请新建文件夹邀请")');
  assert.equal(formErr.textContent, "更换同步目录请新建文件夹邀请");
  assert.equal(memberErr.textContent, "");
});

test("follower pending writeback label, conflict markers, and transfer retry eligibility", () => {
  const a = app();
  a.run('state.data = { device: { id: "local" }, pairedDevices: [{ id: "up", name: "上游", online: false }], shares: [] }');
  const card = a.run('shareCard({ id: "g1", name: "资料", path: "/tmp/g1", state: "active", localRole: "follower", members: [{ deviceId: "up", role: "collaborator", state: "active", allowWriteBack: false, writeBackPending: true }], status: { state: "synced" } })');
  assert.match(card, /仅接收更新（待确认回传）/);
  assert.match(card, /review-writeback/);
  assert.match(card, /open-share/);

  assert.equal(a.run('hasConflictMarkers("clean merged text\\n")'), false);
  assert.equal(a.run('hasConflictMarkers("<<<<<<< A\\nfoo\\n=======\\nbar\\n>>>>>>> B\\n")'), true);

  assert.equal(transfer.canRetryTransfer({ direction: "send", state: "cancelled", files: [{ name: "a.txt", state: "pending" }] }), false);
  assert.equal(transfer.canRetryTransfer({ direction: "send", state: "failed", files: [{ name: "a.txt", state: "ready" }] }), true);
  assert.equal(transfer.canRetryTransfer({ direction: "send", state: "complete", files: [{ name: "a.txt", state: "complete" }] }), true);
  assert.equal(transfer.canRetryTransfer({ direction: "receive", state: "complete", files: [{ name: "a.txt", state: "complete" }] }), false);

  a.run('const module = {exports:{}};');
  a.run(fs.readFileSync(path.join(__dirname, "../internal/webui/static/transfer.js"), "utf8").split('if (typeof document !== "undefined")')[0]);
  a.run('renderTransferDevices()');
  const peerSelectHtml = a.node("#transfer-peer").innerHTML;
  assert.match(peerSelectHtml, /上游 · 可能离线/);
  assert.doesNotMatch(peerSelectHtml, /disabled/);

  a.context.multiTask = { id: "rx2", peerName: "上游", direction: "receive", state: "complete", created: "2026-12-08T10:00:00Z", total: 20, done: 20, storageDir: "/tmp/rx2", files: [{ name: "a.txt", size: 10, state: "complete" }, { name: "b.txt", size: 10, state: "complete" }] };
  const rxHtml = a.run("transferCard(multiTask)");
  assert.match(rxHtml, /data-transfer-action="save-all"/);
  assert.match(rxHtml, /data-transfer-action="open-dir"/);
});

test("unpair confirmation distinguishes disabled vs remaining active group shares", () => {
  const a = app();
  a.run(`state.data = {
    device: { id: "local" },
    pairedDevices: [{ id: "peerC", name: "设备C", online: true }, { id: "peerB", name: "桌面B", online: true }],
    shares: [{
      id: "s1", name: "项目文档", state: "active", localRole: "collaborator",
      members: [
        { deviceId: "peerB", role: "collaborator", state: "active" },
        { deviceId: "peerC", role: "follower", state: "active" }
      ]
    }]
  }`);
  a.run('openUnpair("peerC")');
  const html = a.node("#modal-content").innerHTML;
  assert.doesNotMatch(html, /个同步文件夹将停用/);
  assert.match(html, /其余 1 个多设备文件夹将继续与其他设备同步/);
});

test("streamlined dialogs omit filler intros, pair code sanitizes paste, and transfer batch bar summarizes", () => {
  const a = app();
  a.run(`state.data = {
    device: { id: "local", name: "MacBook", platform: "darwin", addresses: ["192.168.1.18:45123"] },
    pairedDevices: [{ id: "desk", name: "台式机", online: true }],
    nearbyDevices: [],
    pairingRequests: [{ id: "r1", deviceName: "台式机", code: "381462", expiresAt: new Date(Date.now() + 50000).toISOString() }],
    shareInvitations: [],
    shares: [{ id: "s1", name: "工作区", path: "/Users/demo/work", state: "active", localRole: "collaborator", autoSync: true, intervalSeconds: 30, members: [{ deviceId: "desk", role: "collaborator", state: "active" }], status: { state: "synced" } }],
    conflicts: [],
    activities: []
  }`);
  a.run("renderAttention()");
  assert.match(a.node("#attention-list").innerHTML, /pair-code-copy" data-copy="381462"/);

  a.run("openDeviceSettings()");
  assert.doesNotMatch(a.node("#modal-content").innerHTML, /modal-intro/);

  a.run('openEdit("s1")');
  assert.doesNotMatch(a.node("#modal-content").innerHTML, /modal-intro/);

  a.run("openShareInvite()");
  assert.doesNotMatch(a.node("#modal-content").innerHTML, /modal-intro/);
  assert.match(a.node("#modal-content").innerHTML, /id="role-note" data-collaborator-note="" hidden/);

  const codeField = { id: "pair-code-input", value: "381 4-629" };
  a.listeners.input({ target: codeField });
  assert.equal(codeField.value, "381462");

  a.run('const module = {exports:{}};');
  a.run(fs.readFileSync(path.join(__dirname, "../internal/webui/static/transfer.js"), "utf8").split('if (typeof document !== "undefined")')[0]);
  a.node("#transfer-peer").value = "desk";
  a.run('transferUI.files = [{ name: "a.pdf", size: 1024 }, { name: "b.zip", size: 2048 }]; updateTransferSelection()');
  assert.equal(a.node("#transfer-selection-bar").hidden, false);
  assert.match(a.node("#transfer-selection-summary").textContent, /已选 2 个文件 · 3\.0 KiB/);
  assert.equal(a.node("#transfer-peer-note").hidden, true);
});

test("conditional ETag polling skips DOM render on 304 and recovers on 200", async () => {
  const a = app();
  let mode = "200-v1";
  const sentHeaders = [];
  a.context.fetch = async (url, options) => {
    sentHeaders.push(options?.headers || {});
    if (mode === "304") {
      return { ok: false, status: 304, headers: { get: () => '"v1"' }, json: async () => ({}) };
    }
    const tag = mode === "200-v1" ? '"v1"' : '"v2"';
    const name = mode === "200-v1" ? "主机A" : "主机A-更新";
    return {
      ok: true, status: 200,
      headers: { get: key => key === "ETag" ? tag : null },
      json: async () => ({
        device: { id: "self", name, platform: "linux", addresses: ["127.0.0.1:45123"] },
        shares: [], pairedDevices: [], nearbyDevices: [], pairingRequests: [], shareInvitations: [], conflicts: [], activities: []
      })
    };
  };
  await a.run("refresh(true)");
  const initialWrites = a.node("#device-card").writes;
  assert.equal(initialWrites, 1);

  mode = "304";
  await a.run("refresh(true)");
  assert.equal(sentHeaders.at(-1)["If-None-Match"], '"v1"');
  assert.equal(a.node("#device-card").writes, initialWrites);

  mode = "200-v2";
  await a.run("refresh(true)");
  assert.equal(a.node("#device-card").writes, initialWrites + 1);
  assert.match(a.node("#device-card").innerHTML, /主机A-更新/);
});

test("conflict pagination, merge marker live hint, and Escape on inline member confirm", async () => {
  const a = app();
  const pendingConflicts = Array.from({ length: 25 }, (_, i) => ({
    id: `c-${i}`, shareId: "s1", shareName: "资料", path: `doc-${i}.md`,
    kind: "modify-modify", localDevice: "A", remoteDevice: "B", status: "pending"
  }));
  a.run(`state.data = { shares: [{ id: "s1", name: "资料" }], conflicts: ${JSON.stringify(pendingConflicts)} }`);
  a.run("renderConflicts()");
  assert.equal(a.node("#conflict-count").textContent, "25 个待解决");
  assert.equal(a.node("#conflict-more").hidden, false);
  assert.equal((a.node("#conflict-list").innerHTML.match(/resolve-conflict/g) || []).length, 20);

  await a.listeners.click({ target: { closest: sel => sel === "#conflict-more" ? {} : null, classList: { contains: () => false }, matches: () => false } });
  assert.equal(a.node("#conflict-more").hidden, true);
  assert.equal((a.node("#conflict-list").innerHTML.match(/resolve-conflict/g) || []).length, 25);

  // Live merge marker hint updates as conflict markers are edited away.
  const editor = a.node("#merge-content");
  const hint = a.node("#merge-marker-note");
  editor.value = "<<<<<<< A\nfoo\n=======\nbar\n>>>>>>> B\n";
  a.run("updateMergeMarkerHint()");
  assert.equal(hint.hidden, false);
  assert.equal(hint.textContent, "含 1 处冲突标记");
  editor.value = "merged cleanly\n";
  a.listeners.input({ target: { id: "merge-content" } });
  assert.equal(hint.hidden, true);

  // Escape cancels open inline .member-confirm before dismissing the modal.
  a.run('openModal("<h2>同步设置</h2>", "edit")');
  let cancelledMemberConfirm = false;
  a.node("#modal-content").querySelector = sel => sel.includes(".member-confirm") ? { click() { cancelledMemberConfirm = true; } } : null;
  a.listeners.keydown({ key: "Escape", preventDefault() {} });
  assert.equal(cancelledMemberConfirm, true);
  assert.equal(a.run("state.modal"), "edit");

  a.node("#modal-content").querySelector = () => null;
  a.listeners.keydown({ key: "Escape", preventDefault() {} });
  assert.equal(a.run("state.modal"), null);
});

test("transfer progress formatting reports clear percentage and byte counts across edge cases", () => {
  const { formatTransferProgress } = require("../internal/webui/static/transfer.js");
  assert.deepEqual(formatTransferProgress(0, 0), { amount: 0, label: "0%" });
  assert.deepEqual(formatTransferProgress(0, 4096), { amount: 0, label: "0%" });
  assert.deepEqual(formatTransferProgress(1024, 4096), { amount: 25, label: "25%（1.0 KiB / 4.0 KiB）" });
  assert.deepEqual(formatTransferProgress(5000, 4096), { amount: 100, label: "100%（4.0 KiB / 4.0 KiB）" });
});

test("conflictKind reflects local vs remote deletion perspective and pairing actions URL-encode IDs", async () => {
  const a = app();
  assert.equal(a.run('conflictKind({ kind: "modify-delete", localExists: false, remoteExists: true })'), "本机删除、对端修改");
  assert.equal(a.run('conflictKind({ kind: "modify-delete", localExists: true, remoteExists: false })'), "本机修改、对端删除");
  assert.equal(a.run('conflictKind("add-add")'), "双方同名新建");

  const requested = [];
  a.context.fetch = async url => {
    requested.push(url);
    return { ok: false, status: 400, json: async () => ({ error: "配对请求不存在或已经过期" }) };
  };
  const button = { dataset: { id: "../../paired-devices/peer-1" }, disabled: false };
  await a.listeners.click({
    target: {
      closest: sel => sel === ".reject-pair" ? button : null,
      classList: { contains: () => false },
      matches: () => false
    }
  });
  assert.equal(requested[0], "/api/pair/requests/..%2F..%2Fpaired-devices%2Fpeer-1");
  assert.equal(requested[1], "/api/status");
  assert.equal(button.disabled, false);
});
