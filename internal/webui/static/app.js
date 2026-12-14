const state = { data: null, modal: null, selectedId: null, activeConflict: null, pairSession: null, modalGeneration: 0, statusRequest: 0, shareLimit: 24, conflictLimit: 20, activityLimit: 10, activityShare: "", autoSaving: new Map(), etags: new Map(), toastTimer: null, pendingConfirm: null };
const $ = selector => document.querySelector(selector);
const cssEscape = value => (typeof CSS !== "undefined" && CSS.escape) ? CSS.escape(value) : String(value).replace(/["\\]/g, "\\$&");
const escapeHTML = (value = "") => String(value).replace(/[&<>'"]/g, char => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", "'": "&#39;", '"': "&quot;" })[char]);


function setContent(selector, html) {
  const node = $(selector);
  if (node._renderedHTML === html) return;
  // Do not interrupt a keyboard edit while a background refresh is in flight.
  if (node.contains(document.activeElement) && document.activeElement.matches("input, select, textarea")) return;
  node.innerHTML = html;
  node._renderedHTML = html;
}

const deviceIllustration = '<svg viewBox="0 0 64 48" fill="none" aria-hidden="true"><circle class="orbit" cx="32" cy="24" r="21" stroke="#aec7ac" stroke-dasharray="3 5"/><rect x="5" y="12" width="28" height="21" rx="6" fill="#d8e6d0" stroke="#698668" stroke-width="1.5"/><path d="M14 38h11m-5-5v5" stroke="#698668" stroke-width="1.5"/><rect x="40" y="16" width="17" height="28" rx="5" fill="#f8faf6" stroke="#698668" stroke-width="1.5"/><path d="M46 39h5" stroke="#698668" stroke-linecap="round"/></svg>';
const folderIllustration = '<svg viewBox="0 0 64 48" fill="none" aria-hidden="true"><rect x="18" y="4" width="32" height="31" rx="8" fill="#dce8d5" transform="rotate(10 34 20)"/><path d="M7 17a6 6 0 0 1 6-6h11l5 6h22a6 6 0 0 1 6 6v15a6 6 0 0 1-6 6H13a6 6 0 0 1-6-6Z" fill="#e7eedc" stroke="#789371" stroke-width="1.5"/><path d="m26 29 5-5 5 5m-5-5v12" stroke="#53764d" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/></svg>';

function modalFocusable() {
  return [...$(".modal").querySelectorAll('button:not(:disabled), input:not(:disabled), select:not(:disabled), textarea:not(:disabled), a[href], [tabindex="0"]')].filter(node => node.getClientRects().length);
}

async function api(path, options = {}) {
  const { conditional = false, headers: customHeaders = {}, ...fetchOptions } = options;
  const headers = { "Content-Type": "application/json", ...customHeaders };
  if (conditional && state.etags.has(path)) headers["If-None-Match"] = state.etags.get(path);
  const response = await fetch(path, { headers, ...fetchOptions });
  if (conditional && response.status === 304) return { notModified: true };
  const body = await response.json().catch(() => ({}));
  if (!response.ok) {
    const error = new Error(body.error || `请求失败 (${response.status})`);
    error.details = body;
    error.status = response.status;
    throw error;
  }
  const etag = response.headers?.get?.("ETag");
  if (etag) state.etags.set(path, etag);
  else if (conditional) state.etags.delete(path);
  return body;
}

function toast(message, error = false) {
  const node = $("#toast");
  node.textContent = message;
  node.setAttribute?.("role", error ? "alert" : "status");
  node.className = `toast show${error ? " error" : ""}`;
  clearTimeout(state.toastTimer);
  state.toastTimer = setTimeout(() => { node.className = "toast"; node.setAttribute?.("role", "status"); }, error ? 5500 : 2800);
}

function formatPairCountdown(expiresAt) {
  if (!expiresAt) return "60 秒内有效";
  const seconds = Math.ceil((new Date(expiresAt).getTime() - Date.now()) / 1000);
  if (!Number.isFinite(seconds)) return "60 秒内有效";
  if (seconds <= 0) return "已过期，请重新发起配对";
  return `剩余 ${seconds} 秒`;
}

function updatePairCountdowns() {
  if (typeof document === "undefined" || !document.querySelectorAll) return;
  document.querySelectorAll(".pair-countdown[data-expires]").forEach(node => {
    const next = formatPairCountdown(node.dataset.expires);
    if (node.textContent !== next) node.textContent = next;
  });
}

function countConflictMarkers(text = "") {
  return (String(text).match(/^<<<<<<< /gm) || []).length;
}

function hasConflictMarkers(text = "") {
  return /^(<<<<<<<|=======|>>>>>>>)/m.test(String(text));
}

function updateMergeMarkerHint() {
  const note = $("#merge-marker-note");
  const editor = $("#merge-content");
  if (!note || !editor) return;
  const count = countConflictMarkers(editor.value);
  if (count > 0) {
    note.textContent = `含 ${count} 处冲突标记`;
    note.hidden = false;
  } else if (hasConflictMarkers(editor.value)) {
    note.textContent = "含未清理的冲突分隔符";
    note.hidden = false;
  } else {
    note.textContent = "";
    note.hidden = true;
  }
}

function shareNameById(shareId, fallback = "") {
  return fallback || state.data?.shares?.find(share => share.id === shareId)?.name || "";
}

async function copyText(value) {
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(value);
      return true;
    } catch {}
  }
  if (typeof document === "undefined" || !document.createElement || !document.body) return false;
  const area = document.createElement("textarea");
  area.value = String(value);
  area.setAttribute("readonly", "");
  area.style.cssText = "position:fixed;opacity:0;pointer-events:none;left:-9999px";
  document.body.appendChild(area);
  area.select();
  let copied = false;
  try { copied = Boolean(document.execCommand?.("copy")); } catch {}
  area.remove();
  return copied;
}

function showFormError(form, message) {
  const problem = form?.querySelector?.("[data-form-error]") || form?.querySelector?.(".form-error");
  if (problem) problem.textContent = message;
  else toast(message, true);
}

function showInlineConfirm(container, { message, confirmLabel, cancelLabel = "取消", danger = false, onConfirm, returnFocus }) {
  state.pendingConfirm = { container, onConfirm, returnFocus };
  container.hidden = false;
  container.dataset.danger = danger ? "true" : "false";
  container.querySelector("p").textContent = message;
  const ok = container.querySelector("[data-inline-confirm-ok]");
  const cancel = container.querySelector("[data-inline-confirm-cancel]");
  ok.textContent = confirmLabel;
  ok.className = `button small${danger ? " danger" : " primary"}`;
  cancel.textContent = cancelLabel;
  ok.disabled = false;
  cancel.disabled = false;
  cancel.focus();
}

function hideInlineConfirm(restoreFocus = true) {
  const current = state.pendingConfirm;
  if (!current) return;
  current.container.hidden = true;
  state.pendingConfirm = null;
  if (restoreFocus && current.returnFocus?.isConnected) current.returnFocus.focus();
}

const timeOfDay = new Intl.DateTimeFormat("zh-CN", { hour: "2-digit", minute: "2-digit" });
const monthAndTime = new Intl.DateTimeFormat("zh-CN", { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

function formatTime(value) {
  if (!value || value.startsWith("0001-")) return "从未";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "未知时间";
  return date.toDateString() === new Date().toDateString() ? `今天 ${timeOfDay.format(date)}` : monthAndTime.format(date);
}

async function refresh(silent = false) {
  const request = ++state.statusRequest;
  try {
    const data = await api("/api/status", { conditional: Boolean(state.data) });
    if (request !== state.statusRequest) return;
    $(".service-state").classList.remove("offline");
    $(".service-state").setAttribute?.("aria-label", "服务在线");
    setContent(".service-state", "<i></i>服务在线");
    if (data?.notModified) return;
    state.data = data;
    render();
  } catch (error) {
    if (request !== state.statusRequest) return;
    $(".service-state").classList.add("offline");
    $(".service-state").setAttribute?.("aria-label", "服务离线");
    setContent(".service-state", "<i></i>服务离线");
    if (!silent) toast(error.message, true);
  }
}

function render() {
  if (typeof renderTourInvite === "function") renderTourInvite();
  const { device, shares, activities } = state.data;
  $("#add-share").hidden = !shares.length || $("#sync-workspace").hidden;
  const note = $("#background-note span");
  if (note) note.textContent = state.data.trayEnabled
    ? "关页后仍在后台同步，可从系统托盘打开或退出。"
    : "关页后仍在后台运行。";
  const addresses = device.addresses || [];
  const address = addresses.find(item => !item.startsWith("127.")) || addresses[0] || "";
  const addressesOpen = $("#device-card .device-addresses")?.open;
  const extraAddresses = addresses.length > 1
    ? `<details class="device-addresses"${addressesOpen ? " open" : ""}><summary>全部 ${addresses.length} 个连接地址</summary><ul>${addresses.map(item => `<li><span>${escapeHTML(item)}</span><button class="text-button" data-copy="${escapeHTML(item)}">复制</button></li>`).join("")}</ul></details>` : "";
  setContent("#device-card", `<div class="device-top"><div><div class="device-label">当前设备</div><div class="device-name">${escapeHTML(device.name)}</div></div><div class="device-tools"><div class="platform">${escapeHTML(device.platform)}</div><button class="text-button edit-device">修改名称</button></div></div><div class="address-line"><span>${escapeHTML(address)}</span><button class="text-button" data-copy="${escapeHTML(address)}">复制地址</button></div>${extraAddresses}`);
  renderAttention();
  renderDevices();
  $("#share-count").textContent = `${shares.length} 个文件夹`;
  renderShareList(shares);
  if (typeof renderTransferDevices === "function" && !$("#transfer-workspace").hidden) renderTransferDevices();
  renderConflicts();
  renderActivities(activities || [], shares || []);
}

function renderActivities(activities, shares) {
  $("#activity-section").hidden = !activities.length;
  const filter = $("#activity-filter");
  if (filter) {
    const valid = shares.some(share => share.id === state.activityShare);
    if (state.activityShare && !valid) state.activityShare = "";
    const showFilter = shares.length >= 2;
    filter.hidden = !showFilter;
    if (showFilter) {
      const options = `<option value="">全部文件夹</option>` + shares.map(share => `<option value="${escapeHTML(share.id)}" ${share.id === state.activityShare ? "selected" : ""}>${escapeHTML(share.name)}</option>`).join("");
      if (filter._options !== options && document.activeElement !== filter) {
        filter.innerHTML = options;
        filter._options = options;
        filter.value = state.activityShare;
      }
    }
  }
  const filtered = state.activityShare ? activities.filter(item => item.shareId === state.activityShare) : activities;
  const more = $("#activity-more");
  if (more) more.hidden = filtered.length <= state.activityLimit;
  setContent("#activity-list", filtered.length ? filtered.slice(0, state.activityLimit).map(activityRow).join("") : `<div class="no-activity">${state.activityShare ? "此文件夹暂无同步记录。" : "设备配对或同步开始后，记录会显示在这里。"}</div>`);
}

function renderAttention() {
  const list = $("#attention-list");
  const entries = [];
  (state.data.pairingRequests || []).forEach(request => {
    const expires = request.expiresAt || "";
    const countdown = `<span class="pair-countdown" data-expires="${escapeHTML(expires)}">${escapeHTML(formatPairCountdown(expires))}</span>`;
    const key = `pair:${request.id}`;
    const signature = `${key}:${request.deviceName || ""}:${request.code || ""}:${expires}`;
    const html = `<div class="attention-card" data-attention-key="${escapeHTML(key)}"><div><strong>${escapeHTML(request.deviceName)} 请求配对</strong><p>${request.code ? `请在发起设备输入验证码 · ${countdown}` : countdown}</p></div>${request.code ? `<button type="button" class="pair-code pair-code-copy" data-copy="${escapeHTML(request.code)}" title="点击复制验证码" aria-label="配对验证码 ${escapeHTML(request.code)}，点击复制">${escapeHTML(request.code)}</button>` : `<div class="choice-actions"><button class="button small approve-pair" data-id="${escapeHTML(request.id)}">允许</button><button class="button small danger reject-pair" data-id="${escapeHTML(request.id)}">拒绝</button></div>`}</div>`;
    entries.push({ key, signature, html });
  });
  (state.data.shareInvitations || []).forEach(invite => {
    const key = `invite:${invite.id}`;
    const signature = `${key}:${invite.deviceName || ""}:${invite.name || ""}`;
    const html = `<div class="attention-card" data-attention-key="${escapeHTML(key)}"><div><strong>${escapeHTML(invite.deviceName)} 邀请同步“${escapeHTML(invite.name)}”</strong><p>选择本地文件夹即可加入同步。</p></div><div class="choice-actions"><button class="button small accept-invite" data-id="${escapeHTML(invite.id)}">选择文件夹</button><button class="button ghost small reject-invite" data-id="${escapeHTML(invite.id)}">忽略</button></div></div>`;
    entries.push({ key, signature, html });
  });
  if (!list.children || typeof document === "undefined" || !document.createElement) {
    setContent("#attention-list", entries.map(entry => entry.html).join(""));
    return;
  }
  const existing = new Map([...list.children].map(node => [node.dataset?.attentionKey, node]));
  entries.forEach((entry, index) => {
    let card = existing.get(entry.key);
    existing.delete(entry.key);
    if (!card || card._signature !== entry.signature) {
      const template = document.createElement("template");
      template.innerHTML = entry.html;
      const next = template.content.firstElementChild;
      next._signature = entry.signature;
      if (card) card.replaceWith(next);
      card = next;
    }
    if (list.children[index] !== card) list.insertBefore(card, list.children[index] || null);
  });
  existing.forEach(card => card.remove());
  updatePairCountdowns();
}

function renderDevices() {
  const paired = state.data?.pairedDevices || [];
  const nearby = (state.data?.nearbyDevices || []).filter(device => !device.paired);
  const title = paired.length ? "管理设备" : "添加设备";
  $("#add-device").textContent = title;
  $("#device-count").textContent = `${paired.length} 台已配对 · ${nearby.length} 台附近设备`;
  if (state.modal === "unpair") return;

  const cards = [...paired.map(device => peerCard(device, true)), ...nearby.map(device => peerCard(device, false))].join("");
  const focused = document.activeElement;
  const focusedPeer = (focused?.matches(".unpair-device") && paired.some(device => device.id === focused.dataset.id))
    || (focused?.matches(".pair-device") && nearby.some(device => device.id === focused.dataset.id));
  if (!focusedPeer || !$("#device-list").contains(focused)) {
    setContent("#device-list", cards || `<div class="empty"><div><div class="empty-symbol">${deviceIllustration}</div><h3>正在发现附近设备</h3><p>同一局域网设备会自动显示，也可在右上角输入地址连接。</p></div></div>`);
  }
  if (state.modal === "nearby") {
    $("#modal-title").textContent = title;
    if (!focusedPeer || !$("#dialog-device-list").contains(focused)) {
      setContent("#dialog-device-list", cards || `<div class="no-activity">暂未发现局域网内的其他设备。</div>`);
    }
  }
}

function peerCard(device, paired) {
  const online = Boolean(device.online);
  const fingerprint = device.fingerprint || (device.publicKey ? device.publicKey.slice(0, 16) : "");
  return `<article class="peer-card"><div class="peer-top"><div><div class="peer-name">${escapeHTML(device.name)}</div><div class="peer-detail" title="${escapeHTML(fingerprint)}">${escapeHTML(fingerprint)}</div></div><span class="peer-state ${online ? "online" : ""}"><i></i>${online ? "在线" : "离线"}</span></div><div class="peer-footer">${paired ? `<span class="trust-badge">已安全配对</span><button class="button small danger unpair-device" data-id="${escapeHTML(device.id)}" aria-label="取消与 ${escapeHTML(device.name)} 的配对">取消配对</button>` : `<span class="muted">附近设备</span><button class="button small pair-device" data-id="${escapeHTML(device.id)}" data-address="${escapeHTML((device.addresses || [])[0] || "")}">配对</button>`}</div></article>`;
}

function statusText(share) {
  if (share.state === "disconnected") return "文件夹连接已断开 · 本地文件保留";
  if (share.state === "unpaired") return "已取消配对 · 本地文件保留";
  if (share.state === "pending") return "等待对方接受邀请";
  if (share.state === "legacy") return "需要重新配对并邀请";
  const status = share.status || {};
  if (status.state === "syncing") return status.message || "同步中…";
  if (status.state === "error") return status.message || "同步失败";
  if (status.state === "paused") return status.message || "文件夹同步已暂停";
  if (status.state === "waiting") return status.message || "等待对端恢复同步";
  if (hasLastSync(status)) return `${status.message && status.message !== "同步完成" ? status.message : "已同步"} · ${formatTime(status.lastSync)}`;
  return status.message || "等待首次同步";
}

function hasLastSync(status) {
  return Boolean(status?.lastSync && !String(status.lastSync).startsWith("0001-"));
}

function lastSuccessfulSync(status) {
  return (status.state === "paused" || status.state === "waiting") && hasLastSync(status) ? `上次同步成功 · ${formatTime(status.lastSync)}` : "";
}

function shareStatusID(id) {
  return `share-status-${String(id).replace(/[^a-zA-Z0-9_-]/g, "-") || "folder"}`;
}

function syncButtonState(share) {
  const mode = share.status?.state;
  if (share.state !== "active") return { label: "立即同步", disabled: true };
  if (mode === "paused") return { label: "已暂停", paused: true };
  if (mode === "syncing") return { label: "同步中", disabled: true };
  return { label: "立即同步" };
}

function shareCard(share) {
  const status = share.status || { state: "idle" };
  const active = share.state === "active";
  const sync = syncButtonState(share);
  const saving = state.autoSaving.has(share.id);
  const automatic = saving ? state.autoSaving.get(share.id) : share.autoSync;
  const members = share.members || [];
  const names = members.filter(member => member.deviceId !== state.data?.device?.id && member.state !== "unpaired").map(member => memberLabel(member));
  const pendingWriteBack = share.localRole === "follower" && members.some(member => member.writeBackPending);
  const followerMode = pendingWriteBack ? "仅接收更新（待确认回传）" : roleLabel("follower", members[0]?.allowWriteBack);
  const group = names.length ? `<div class="share-devices">${share.localRole === "follower" ? followerMode + " · " : ""}${escapeHTML(names.join("、"))}</div>` : "";
  const review = pendingWriteBack
    ? '<button class="button small review-writeback">查看待回传修改</button>' : "";
  const canInvite = (active || share.state === "disconnected") && share.localRole !== "follower";
  const statusID = shareStatusID(share.id);
  const syncAttributes = [
    sync.disabled ? "disabled" : "",
    sync.paused ? 'aria-disabled="true"' : "",
    `aria-describedby="${escapeHTML(statusID)}"`
  ].filter(Boolean).join(" ");

  return `<article class="share-card" data-share-id="${escapeHTML(share.id)}"><div class="share-header"><div class="folder-icon"></div><div class="card-actions"><button class="button small sync-button" ${syncAttributes}>${sync.label}</button>${canInvite ? '<button class="button small invite-member">添加设备</button>' : ""}<button class="button ghost small open-share" aria-label="打开 ${escapeHTML(share.name)} 本地文件夹">打开</button><button class="icon-button more edit-button" aria-label="${escapeHTML(share.name)}的同步设置">•••</button></div></div><div class="share-name">${escapeHTML(share.name)}</div><div class="share-path" title="${escapeHTML(share.path)}">${escapeHTML(share.path)}</div>${group}${review}<div class="share-meta"><div class="share-feedback"><div class="status ${escapeHTML(status.state || "idle")}" id="${escapeHTML(statusID)}" role="status" aria-live="polite" aria-atomic="true"><i class="status-dot" aria-hidden="true"></i><span>${escapeHTML(statusText(share))}</span></div><small class="last-success"${lastSuccessfulSync(status) ? "" : " hidden"}>${escapeHTML(lastSuccessfulSync(status))}</small></div><label class="auto-control"><span>自动</span><span class="switch"><input class="auto-toggle" type="checkbox" ${automatic ? "checked" : ""} ${!active || saving ? "disabled" : ""}><i class="slider"></i></span></label></div></article>`;
}

function renderShareList(shares) {
  const list = $("#share-list");
  $("#share-more").hidden = shares.length <= state.shareLimit;
  if (!shares.length) {
    setContent("#share-list", emptyShares());
    return;
  }
  if (list._renderedHTML !== null) { list.replaceChildren(); list._renderedHTML = null; }
  const existing = new Map([...list.children].map(card => [card.dataset.shareId, card]));
  shares.slice(0, state.shareLimit).forEach((share, index) => {
    const html = shareCard(share);
    let card = existing.get(share.id);
    existing.delete(share.id);
    if (!card || card._html !== html) {
      const structure = shareCard({ ...share, status: undefined });
      if (card && (card._structure === structure || card.contains(document.activeElement))) {
        // The status region must stay mounted for assistive technology to
        // announce a change. Keep keyboard focus when a folder goes offline.
        const status = card.querySelector(".status");
        const message = statusText(share);
        status.className = "status " + (share.status?.state || "idle");
        if (status.lastElementChild.textContent !== message) status.lastElementChild.textContent = message;
        const previous = card.querySelector(".last-success");
        const recency = lastSuccessfulSync(share.status || {});
        if (previous.textContent !== recency) previous.textContent = recency;
        previous.hidden = !recency;
        const button = card.querySelector(".sync-button");
        const sync = syncButtonState(share);
        if (!button.hasAttribute("data-requesting")) {
          if (button.textContent !== sync.label) button.textContent = sync.label;
          button.disabled = Boolean(sync.disabled);
          if (sync.paused) button.setAttribute("aria-disabled", "true");
          else button.removeAttribute("aria-disabled");
        }
        card._html = card._structure === structure ? html : null;
      } else {
        const template = document.createElement("template");
        template.innerHTML = html;
        const next = template.content.firstElementChild;
        if (card) card.replaceWith(next);
        next._html = html;
        next._structure = structure;
        card = next;
      }
    }
    if (list.children[index] !== card) list.insertBefore(card, list.children[index] || null);
  });
  existing.forEach(card => card.remove());
}

function memberLabel(member) {
  return state.data?.pairedDevices?.find(device => device.id === member.deviceId)?.name || member.deviceName || member.deviceId;
}

function roleLabel(role, writeBack) {
  if (role !== "follower") return "共同编辑";
  return writeBack ? "跟随，可回传修改" : "仅接收更新";
}

function emptyShares() {
  const hasPaired = Boolean(state.data?.pairedDevices?.length);
  return `<div class="empty"><div><div class="empty-symbol">${folderIllustration}</div><h3>从第一个同步文件夹开始</h3><p>${hasPaired ? "选择一个本地文件夹，邀请已配对设备同步。" : "连接另一台设备后，即可开始同步本地文件夹。"}</p><button class="button primary" id="empty-add">添加同步文件夹</button></div></div>`;
}

function conflictRowHTML(item) {
  const folder = shareNameById(item.shareId, item.shareName);
  const label = folder ? `${folder} / ${item.path}` : item.path;
  return `<div class="conflict-row" data-conflict-id="${escapeHTML(item.id)}"><div><div class="conflict-path">${escapeHTML(label)}</div><div class="conflict-kind">${escapeHTML(conflictKind(item))} · ${escapeHTML(item.localDevice)} / ${escapeHTML(item.remoteDevice)}</div></div><button class="button small resolve-conflict" data-id="${escapeHTML(item.id)}">查看并合并</button></div>`;
}

function renderConflicts() {
  const conflicts = (state.data.conflicts || []).filter(item => item.status === "pending");
  $("#conflict-section").classList.toggle("hidden", conflicts.length === 0);
  $("#conflict-count").textContent = `${conflicts.length} 个待解决`;
  const more = $("#conflict-more");
  if (more) more.hidden = conflicts.length <= state.conflictLimit;
  const visible = conflicts.slice(0, state.conflictLimit);
  const list = $("#conflict-list");
  if (!list.children || typeof document === "undefined" || !document.createElement) {
    setContent("#conflict-list", visible.map(conflictRowHTML).join(""));
    return;
  }
  const existing = new Map([...list.children].map(node => [node.dataset?.conflictId, node]));
  visible.forEach((item, index) => {
    const html = conflictRowHTML(item);
    let row = existing.get(item.id);
    existing.delete(item.id);
    if (!row || (row._html !== html && !row.contains(document.activeElement))) {
      const template = document.createElement("template");
      template.innerHTML = html;
      const next = template.content.firstElementChild;
      next._html = html;
      if (row) row.replaceWith(next);
      row = next;
    }
    if (list.children[index] !== row) list.insertBefore(row, list.children[index] || null);
  });
  existing.forEach(row => row.remove());
}

function conflictKind(item) {
  if (item && typeof item === "object") {
    if (item.localExists === false && item.remoteExists) return "本机删除、对端修改";
    if (item.localExists && item.remoteExists === false) return "本机修改、对端删除";
    return conflictKind(item.kind);
  }
  return ({ "modify-modify": "双方都修改", "add-add": "双方同名新建", "modify-delete": "本机修改、对端删除", "delete-modify": "本机删除、对端修改" })[item] || "文件冲突";
}

function activityRow(item) {
  return `<div class="activity-row"><i class="activity-mark ${escapeHTML(item.level)}"></i><span>${escapeHTML(item.message)}</span><time class="activity-time">${escapeHTML(formatTime(item.time))}</time></div>`;
}

function openModal(html, mode, initialFocus) {
  if (!state.modal) state.returnFocus = document.activeElement;
  const changing = Boolean(state.modal);
  const generation = ++state.modalGeneration;
  state.modal = mode;
  $(".modal").classList.toggle("wide-modal", mode === "conflict");
  const body = $("#modal-content");
  body.innerHTML = html;
  if (changing && body.animate && !matchMedia("(prefers-reduced-motion: reduce)").matches) {
    body.getAnimations().forEach(animation => animation.cancel());
    body.animate([{opacity:.45}, {opacity:1}], {duration:parseFloat(getComputedStyle(body).getPropertyValue("--feedback")),easing:"ease-out"});
  }
  state.pendingConfirm = null;
  $("#modal-backdrop").hidden = false;
  $("#modal-backdrop").inert = false;
  $("#modal-backdrop").classList.remove("hidden");
  document.body.style.overflow = "hidden";
  $(".shell").inert = true;
  requestAnimationFrame(() => {
    if (generation !== state.modalGeneration) return;
    const content = $("#modal-content");
    if (!initialFocus && content.contains(document.activeElement)) return;
    const target = (initialFocus && content.querySelector(initialFocus)) || content.querySelector("input, select, textarea, button") || $("#close-modal");
    target?.focus();
  });
}

function closeModal() {
  const closingMode = state.modal;
  $("#modal-backdrop").hidden = true;
  $("#modal-backdrop").inert = true;
  $("#modal-backdrop").classList.add("hidden");
  state.modalGeneration++;
  state.resumeInvite = null;
  state.modal = null;
  state.selectedId = null;
  state.activeConflict = null;
  state.unpairReturn = null;
  state.pendingConfirm = null;
  $(".modal").classList.remove("wide-modal");
  document.body.style.overflow = "";
  $(".shell").inert = false;
  if (typeof location !== "undefined" && typeof history !== "undefined") {
    if (closingMode === "transfer-settings" && location.hash === "#transfer/settings") history.replaceState(null, "", "#transfer");
    if (closingMode === "update" && location.hash === "#updates") history.replaceState(null, "", $("#transfer-workspace")?.hidden ? "#sync" : "#transfer");
  }
  if (state.returnFocus?.isConnected) state.returnFocus.focus({ preventScroll: true });
  state.returnFocus = null;
}

function dismissModal() {
  if (state.modal === "unpair" && state.unpairReturn) {
    const previous = state.unpairReturn;
    state.selectedId = null;
    state.unpairReturn = null;
    openNearby(previous);
    return;
  }
  if (state.resumeInvite?.draft && ["nearby","pair"].includes(state.modal)) {
    const resume = state.resumeInvite;
    state.resumeInvite = null;
    openShareInvite(state.data.shares.find(share => share.id === resume.shareID), resume.draft);
    return;
  }
  closeModal();
}

function openNearby(previous) {
  const hasPaired = Boolean(state.data?.pairedDevices?.length);
  const intro = state.resumeInvite
    ? '<p class="modal-intro">先连接另一台设备，配对后继续添加文件夹。</p>'
    : hasPaired ? "" : '<p class="modal-intro">同一局域网中打开 PolySync 的设备会自动显示。</p>';
  openModal(`<h2 id="modal-title">${hasPaired ? "管理设备" : "添加设备"}</h2>${intro}<div class="device-grid modal-device-grid" id="dialog-device-list"></div><form id="manual-pair-form"><div class="field"><label for="manual-address">手动地址</label><div class="path-input"><input class="input" id="manual-address" required placeholder="输入对方地址，如 192.168.1.20:45123"><button class="button ghost" type="submit">连接</button></div></div><p class="form-error" id="manual-error" role="alert"></p></form><div class="modal-actions"><button class="button primary" data-close>完成</button></div>`, "nearby", previous && `.unpair-device[data-id="${cssEscape(previous.id)}"]`);
  if (previous) $("#manual-address").value = previous.address;
  renderDevices();
}

function openUnpair(id) {
  const device = (state.data.pairedDevices || []).find(item => item.id === id);
  if (!device) return;
  state.unpairReturn = state.modal === "nearby" ? { id, address: $("#manual-address").value } : null;
  const affected = state.data.shares.filter(share => share.state !== "unpaired" && (share.peerDeviceId === id || share.members?.some(member => member.deviceId === id)));
  const count = affected.filter(share => !share.members?.some(member => member.deviceId !== id && member.deviceId !== state.data.device?.id && member.state === "active")).length;
  const kept = affected.length - count;
  const scopeNote = `${count ? `关联的 ${count} 个同步文件夹将停用。` : ""}${kept ? `其余 ${kept} 个多设备文件夹将继续与其他设备同步。` : ""}`;
  openModal(`<h2 id="modal-title">取消配对</h2><p class="modal-intro">取消与“${escapeHTML(device.name)}”的配对后，本机将不再接受它的随传或同步。${scopeNote}本地文件、工作区和历史记录会保留。</p><p class="modal-intro">此操作仅在本机生效，对方需单独取消配对。之后如需重新连接，请在双方取消配对后重新验证，并创建新的同步邀请。</p><form id="unpair-form"><p id="unpair-error" role="alert"></p><div class="modal-actions"><button class="button ghost" type="button" data-close>保留配对</button><button class="button danger" type="submit">取消配对</button></div></form>`, "unpair");
  state.selectedId = id;
}

async function beginPair(deviceId, address, trigger) {
  const generation = state.modalGeneration;
  const oldText = trigger.textContent;
  trigger.disabled = true;
  trigger.textContent = "正在连接…";
  const problem = state.modal === "nearby" && $("#manual-error");
  if (problem) problem.textContent = "";
  try {
    const result = await api("/api/pair/start", { method: "POST", body: JSON.stringify({ deviceId, address }) });
    if (generation !== state.modalGeneration) return;
    state.pairSession = result.sessionId;
    const peerLabel = result.deviceName ? `“${escapeHTML(result.deviceName)}”` : "另一台设备";
    const countdown = result.expiresAt ? `<span class="pair-countdown" data-expires="${escapeHTML(result.expiresAt)}">${escapeHTML(formatPairCountdown(result.expiresAt))}</span>` : "60 秒内有效";
    openModal(`<h2 id="modal-title">输入配对验证码</h2><p class="modal-intro">在${peerLabel}上允许请求并输入六位验证码（${countdown}）。</p><form id="pair-form"><div class="field"><label for="pair-code-input">六位验证码</label><input id="pair-code-input" class="input pair-entry" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}" maxlength="6" required placeholder="000000"></div><p class="form-error" data-form-error role="alert"></p><div class="modal-actions"><button class="button ghost" type="button" data-close>取消</button><button class="button primary" type="submit">完成配对</button></div></form>`, "pair");
  } catch (error) {
    if (generation !== state.modalGeneration) return;
    if (problem) problem.textContent = error.message;
    else toast(error.message, true);
  } finally {
    trigger.disabled = false;
    trigger.textContent = oldText;
  }
}

function openShareInvite(share, draft, preferred) {
  const hasCollaborator = share?.members?.some(member => member.role === "collaborator" && member.state === "active") || (share && !share.localRole && share.peerDeviceId);
  const collaboratorNote = hasCollaborator
    ? "修改会经本机传递。要在本机关机时继续同步，请在另外两台协作设备间也连接这个文件夹。"
    : "";
  const memberIDs = new Set([...(share?.members || []).filter(member => member.state !== "unpaired").map(member => member.deviceId), share?.peerDeviceId]);
  const devices = (state.data?.pairedDevices || []).filter(device => !memberIDs.has(device.id));
  if (!devices.length) {
    state.resumeInvite = { shareID: share?.id, known: (state.data?.pairedDevices || []).map(device => device.id) };
    return openNearby();
  }
  const online = devices.filter(device => device.online);
  const previous = preferred || draft?.device;
  const chosen = devices.some(device => device.id === previous) ? previous : online.length === 1 ? online[0].id : devices.length === 1 ? devices[0].id : "";
  const options = devices.map(device => `<option value="${escapeHTML(device.id)}" ${device.id === chosen ? "selected" : ""}>${escapeHTML(device.name)} · ${device.online ? "在线" : "离线"}</option>`).join("");
  const local = share ? "" : `${pathField()}<details class="advanced"><summary>名称与同步频率</summary><div class="field"><label for="share-name">显示名称</label><input class="input" id="share-name" maxlength="80" placeholder="默认使用文件夹名称"></div><label class="check-row"><input id="auto-sync" type="checkbox" checked> 在线时自动同步</label><div class="field"><label for="interval">检查间隔</label><select class="select" id="interval"><option value="30">30 秒</option><option value="60">1 分钟</option><option value="300">5 分钟</option></select></div></details>`;
  state.selectedId = share?.id || null;
  const intro = share ? `<p class="modal-intro">${escapeHTML(share.name)} · ${escapeHTML(share.path)}</p>` : "";
  openModal(`<h2 id="modal-title">${share ? "为文件夹添加设备" : "添加同步文件夹"}</h2>${intro}<form id="invite-form">${local}<div class="field"><label for="target-device">邀请设备</label><select class="select" id="target-device" required>${chosen ? "" : '<option value="">选择一台设备</option>'}${options}</select><button class="text-button" type="button" id="invite-pair">连接其他设备</button></div><div class="field"><label for="invite-role">同步方式</label><select class="select" id="invite-role"><option value="collaborator">共同编辑</option><option value="follower">跟随此文件夹</option></select><small id="role-note" data-collaborator-note="${collaboratorNote}" ${collaboratorNote ? "" : "hidden"}>${collaboratorNote}</small></div><label class="check-row" id="write-back-row" hidden><input type="checkbox" id="allow-write-back"> 允许这台设备回传修改</label><p class="form-error" data-form-error role="alert"></p><div class="modal-actions sticky-actions"><button class="button ghost" type="button" data-close>取消</button><button class="button primary" type="submit">发送邀请</button></div></form>`, "invite", share ? "#target-device" : "#share-path");
  if (draft) {
    $("#invite-role").value = draft.role;
    $("#invite-role").dispatchEvent(new Event("change", {bubbles:true}));
    $("#allow-write-back").checked = draft.write;
    if (!share) {
      $("#share-path").value = draft.path;
      $("#share-name").value = draft.name;
      $("#interval").value = draft.interval;
      $("#auto-sync").checked = draft.auto;
      $("#invite-form details").open = draft.advanced;
    }
  }

}

function pathField(value = "") {
  return `<div class="field"><label for="share-path">本地文件夹</label><div class="path-input"><input class="input" id="share-path" required value="${escapeHTML(value)}" placeholder="输入绝对路径"><button class="button ghost browse-button" type="button">浏览…</button></div></div>`;
}

function openAcceptInvitation(id) {
  const invite = state.data.shareInvitations.find(item => item.id === id);
  if (!invite) return;
  const existing = state.data.shares.find(item => item.id === invite.shareId);
  state.selectedId = id;
  openModal(`<h2 id="modal-title">接受同步邀请</h2><p class="modal-intro">${escapeHTML(invite.deviceName)} 希望同步“${escapeHTML(invite.name)}”。${existing ? "将使用本机已有的文件夹。" : "请选择这台设备上的对应文件夹。"}</p><p class="invite-mode">同步方式 · ${escapeHTML(roleLabel(invite.role, invite.allowWriteBack))}</p><form id="accept-form">${existing ? `<p class="share-path">${escapeHTML(existing.path)}</p>` : pathField()}<label class="check-row"><input id="auto-sync" type="checkbox" checked> 在线时自动同步</label><p class="form-error" data-form-error role="alert"></p><div class="modal-actions"><button class="button ghost" type="button" data-close>取消</button><button class="button primary" type="submit">接受并同步</button></div></form>`, "accept");
}

async function openConflict(id) {
  openModal('<h2 id="modal-title">解决文件冲突</h2><p id="conflict-loading" role="status">正在读取文件版本…</p>', "conflict");
  const generation = state.modalGeneration;
  try {
    const content = await api(`/api/conflicts/${encodeURIComponent(id)}`);
    if (generation !== state.modalGeneration) return;
    state.selectedId = id;
    const c = content.conflict;
    state.activeConflict = c;
    const folder = shareNameById(c.shareId, content.shareName);
    const titlePath = folder ? `${folder} / ${c.path}` : c.path;
    const pane = (paneID, label, value, deleted = false) => `<div class="merge-pane${deleted ? " deleted-pane" : ""}"><label for="${paneID}">${escapeHTML(label)}${deleted ? " · 已删除" : ""}</label><textarea id="${paneID}" class="merge-text" readonly${deleted ? ' placeholder="此设备已删除该文件"' : ""}>${escapeHTML(value)}</textarea></div>`;
    const base = c.baseHash ? pane("merge-base", "共同旧版本", content.base) : "";
    const panes = content.text ? `${base ? "" : '<p class="modal-intro">没有可核对的共同版本，请比较两台设备的内容。</p>'}
      <div class="merge-grid${base ? "" : " two-versions"}">${base}${pane("merge-local", c.localDevice, content.local, c.localExists === false)}${pane("merge-remote", c.remoteDevice, content.remote, c.remoteExists === false)}</div>
      <div class="field"><div class="field-head"><label for="merge-content">合并结果</label><small class="merge-marker-note" id="merge-marker-note" hidden></small></div><textarea class="merge-text merge-editor" id="merge-content">${escapeHTML(content.merged)}</textarea></div>`
      : '<div class="warning">这是二进制文件或文件过大，不能在浏览器中进行文本合并。</div>';
    openModal(`<h2 id="modal-title">解决文件冲突</h2><p class="modal-intro">${escapeHTML(titlePath)} · ${escapeHTML(conflictKind(c))}</p>${panes}<p class="form-error" id="conflict-error" data-form-error role="alert"></p><div class="inline-confirm" id="conflict-confirm" hidden><p></p><div class="inline-confirm-actions"><button class="button ghost small" type="button" data-inline-confirm-cancel>取消</button><button class="button small" type="button" data-inline-confirm-ok></button></div></div><div class="choice-actions conflict-actions"><button class="button ghost small" type="button" data-close>取消</button><button class="button small resolve-choice" data-choice="local">使用本机版本</button><button class="button small resolve-choice" data-choice="remote">使用对端版本</button><button class="button small danger resolve-choice" data-choice="delete">删除文件</button>${content.text ? `<button class="button primary small resolve-choice" data-choice="merged">保存合并结果</button>` : ""}</div>`, "conflict");
    if (content.text) updateMergeMarkerHint();
  } catch (error) { if (generation === state.modalGeneration) $("#conflict-loading").textContent = error.message; }
}

async function openWriteBack(share, message = "") {
  const id = share.id;
  openModal(`<h2 id="modal-title">确认回传修改</h2><p class="modal-intro">${escapeHTML(share.name)} · 允许后，本机修改将发送到邀请设备。</p><div id="writeback-preview" role="status">正在比较文件…</div><div class="modal-actions"><button class="button ghost" data-close>稍后处理</button><button class="button primary" id="confirm-writeback" disabled>允许回传</button></div>`, "writeback", "[data-close]");
  const generation = state.modalGeneration;
  state.selectedId = id;
  try {
    const preview = await api(`/api/shares/${encodeURIComponent(id)}/writeback-preview`);
    if (generation !== state.modalGeneration) return;
    const list = preview.paths || [];
    const labels = {added:"新增", modified:"修改", deleted:"删除"};
    $("#writeback-preview").innerHTML = `${message ? `<p class="form-error">${escapeHTML(message)}</p>` : ""}<p>新增 ${escapeHTML(preview.added)} 项 · 修改 ${escapeHTML(preview.modified)} 项 · 删除 ${escapeHTML(preview.deleted)} 项</p>${list.length ? `<ul class="review-files">${list.map(item => `<li><span>${escapeHTML(labels[item.change] || item.change)}</span> ${escapeHTML(item.path)}</li>`).join("")}</ul>` : ""}${list.length < preview.added + preview.modified + preview.deleted ? "<p>仅显示前 50 项。</p>" : ""}`;
    state.writeBackToken = preview.token;
    $("#confirm-writeback").disabled = false;
  } catch (error) {
    if (generation !== state.modalGeneration) return;
    $("#writeback-preview").textContent = error.message;
  }
}

async function confirmWriteBack(button) {
  const generation = state.modalGeneration;
  const share = state.data.shares.find(item => item.id === state.selectedId);
  if (!share) return;
  button.disabled = true;
  try {
    await api(`/api/shares/${encodeURIComponent(share.id)}/writeback-confirm`, {method:"POST", body:JSON.stringify({token:state.writeBackToken})});
    (share.members || []).forEach(member => { member.writeBackPending = false; member.allowWriteBack = true; });
    if (generation === state.modalGeneration) closeModal();
    render();
    await refresh(true);
    toast("已允许回传本机修改");
  } catch (error) {
    if (generation !== state.modalGeneration) return;
    if (error.status === 409) return openWriteBack(share, error.message);
    $("#writeback-preview").textContent = error.message;
    button.disabled = false;
  }
}

function memberRow(share, member) {
  const name = escapeHTML(memberLabel(member));
  const managesFollower = share.localRole === "collaborator" && member.role === "follower" && member.state === "active";
  const retry = member.state === "pending" && share.localRole === "collaborator"
    ? `<button class="button small retry-invite" type="button" data-id="${escapeHTML(member.deviceId)}">重发邀请</button>` : "";
  const rights = managesFollower
    ? `<button class="button ghost small" type="button" data-member-action="write">${member.allowWriteBack ? "关闭回传" : "允许回传"}</button>` : "";
  const mode = roleLabel(share.localRole === "follower" ? "follower" : member.role, member.allowWriteBack);
  return `<details class="member-row" data-member-id="${escapeHTML(member.deviceId)}"><summary>${name}<small>${mode}${member.state === "pending" ? " · 等待接受" : ""}</small></summary><div class="member-actions">${rights}${retry}<button type="button" class="button ghost small" data-member-action="remove">断开此连接</button></div><div class="member-confirm" hidden><p></p><button class="button ghost small" type="button" data-member-action="cancel">取消</button> <button class="button small" type="button" data-member-action="confirm"></button></div><p class="form-error" role="alert"></p></details>`;
}

async function actOnMember(button) {
  const row = button.closest(".member-row");
  const group = state.data.shares.find(share => share.id === state.selectedId);
  const member = group?.members?.find(item => item.deviceId === row.dataset.memberId);
  if (!member) return;
  const confirm = row.querySelector(".member-confirm");
  const actions = row.querySelector(".member-actions");
  const error = row.querySelector(".form-error");
  const action = button.dataset.memberAction;
  if (action === "cancel") {
    confirm.hidden = true;
    actions.hidden = false;
    error.textContent = "";
    actions.querySelector(`[data-member-action="${row.dataset.intent}"]`)?.focus();
    return;
  }
  if (action !== "confirm") {
    row.dataset.intent = action;
    row.dataset.write = String(!member.allowWriteBack);
    actions.hidden = true;
    confirm.hidden = false;
    const remove = action === "remove", enable = !member.allowWriteBack;
    confirm.querySelector("p").textContent = remove
      ? `断开与“${memberLabel(member)}”的此文件夹连接？本地文件、设备配对及其他设备的连接都会保留。`
      : enable ? "允许这台设备回传修改？已有的本地改动需要对方确认后才能发送。" : "关闭回传后，这台设备只接收更新。本地文件将保留。";
    confirm.querySelector('[data-member-action="confirm"]').textContent = remove ? "断开连接" : enable ? "允许回传" : "关闭回传";
    confirm.querySelector('[data-member-action="cancel"]').focus();
    return;
  }
  const remove = row.dataset.intent === "remove";
  button.disabled = true;
  const cancel = confirm.querySelector('[data-member-action="cancel"]');
  cancel.disabled = true;
  error.textContent = "";
  const url = `/api/shares/${encodeURIComponent(group.id)}/members/${encodeURIComponent(member.deviceId)}`;
  try {
    await api(url, remove ? {method:"DELETE"} : {method:"PUT", body:JSON.stringify({allowWriteBack:row.dataset.write === "true"})});
    await refresh(true);
    toast(remove ? "已断开文件夹连接，本地文件保留" : "回传权限已更新");
    if (!row.isConnected) return;
    const newGroup = state.data.shares.find(share => share.id === group.id);
    const updated = newGroup?.members?.find(item => item.deviceId === member.deviceId);
    if (updated && !remove) {
      const template = document.createElement("template");
      template.innerHTML = memberRow(newGroup, updated);
      const replacement = template.content.firstElementChild;
      row.replaceWith(replacement);
      replacement.querySelector("summary").focus();
    } else {
      const roster = row.parentElement;
      row.remove();
      if (!roster.querySelector(".member-row")) roster.remove();
      ($("#edit-form .member-row summary") || $("#share-name")).focus();
    }
  } catch (problem) {
    error.textContent = problem.message;
    button.disabled = false;
    cancel.disabled = false;
    button.focus();
  }
}

function openEdit(id) {
  const share = state.data.shares.find(item => item.id === id);
  state.selectedId = id;
  const members = share.members || [];
  const roster = members.length ? `<section class="member-list"><h3>同步设备</h3>${members.map(member => memberRow(share, member)).join("")}</section>` : "";
  const lockedPath = Boolean(share.localRole);
  const pathControl = lockedPath
    ? `<div class="field"><label>本地文件夹</label><div class="readonly-path" title="${escapeHTML(share.path)}">${escapeHTML(share.path)}</div><input type="hidden" id="share-path" value="${escapeHTML(share.path)}"><small>如需更换目录，请移除配置后新建邀请。</small></div>`
    : pathField(share.path);
  const editableMembers = members.filter(member => member.state !== "unpaired");
  const addressFields = editableMembers.length
    ? editableMembers.map((member, idx) => `<div class="field"><label for="member-address-${idx}">${escapeHTML(memberLabel(member))} 的连接地址</label><input class="input member-address-input" id="member-address-${idx}" data-member-id="${escapeHTML(member.deviceId)}" value="${escapeHTML(member.address || "")}" placeholder="IP:端口，例如 192.168.1.20:45123"></div>`).join("")
    : `<div class="field"><label for="peer-address">连接地址</label><input class="input" id="peer-address" value="${escapeHTML(share.peerAddress || "")}"></div>`;
  openModal(`<h2 id="modal-title">同步设置</h2><form id="edit-form">${roster}<div class="field"><label for="share-name">显示名称</label><input class="input" id="share-name" value="${escapeHTML(share.name)}"></div>${pathControl}<details class="advanced"><summary>连接与检查间隔</summary>${addressFields}<div class="form-row"><label class="check-row"><input id="auto-sync" type="checkbox" ${share.autoSync ? "checked" : ""}> 自动同步</label><div class="field"><label for="interval">检查间隔（秒）</label><input class="input" id="interval" type="number" min="5" max="86400" value="${share.intervalSeconds}"></div></div></details><p class="form-error" data-form-error role="alert"></p><div class="modal-actions"><button class="button ghost" type="button" data-close>取消</button><button class="button primary" type="submit">保存</button></div><div class="danger-zone"><div><strong>移除同步配置</strong><p>不会删除本地文件。</p></div><button type="button" class="button danger small delete-share">移除</button></div><div class="inline-confirm" id="delete-share-confirm" hidden><p></p><div class="inline-confirm-actions"><button class="button ghost small" type="button" data-inline-confirm-cancel>保留配置</button><button class="button danger small" type="button" data-inline-confirm-ok>确认移除</button></div></div></form>`, "edit");
}

function openDeviceSettings() {
  openModal(`<h2 id="modal-title">设备名称</h2><form id="device-form"><div class="field"><label for="device-name">名称</label><input class="input" id="device-name" maxlength="80" required value="${escapeHTML(state.data.device.name)}"></div><p class="form-error" data-form-error role="alert"></p><div class="modal-actions"><button class="button ghost" type="button" data-close>取消</button><button class="button primary" type="submit">保存</button></div></form>`, "device");
}

async function pickFolder(button) {
  const input = $("#share-path");
  button.disabled = true;
  try {
    const result = await api("/api/pick-folder", { method: "POST", body: "{}" });
    if (result.cancelled) return;
    if (input?.isConnected && result.path) input.value = result.path;
  }
  catch (error) { toast(error.message, true); }
  finally { button.disabled = false; }
}

document.addEventListener("click", async event => {
  const brand = event.target.closest(".topbar .brand");
  if (brand && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) {
    event.preventDefault();
    if (typeof location !== "undefined" && location.hash !== "#sync" && location.hash !== "") location.hash = "#sync";
    else if (typeof setWorkspace === "function") setWorkspace("sync");
    return;
  }
  if (event.target.closest("#toast")) {
    clearTimeout(state.toastTimer);
    $("#toast").className = "toast";
    $("#toast").setAttribute?.("role", "status");
    return;
  }
  if (event.target.closest("[data-inline-confirm-cancel]")) return hideInlineConfirm(true);
  if (event.target.closest("[data-inline-confirm-ok]")) {
    const action = state.pendingConfirm;
    if (!action) return;
    const ok = action.container.querySelector("[data-inline-confirm-ok]");
    const cancel = action.container.querySelector("[data-inline-confirm-cancel]");
    ok.disabled = true;
    cancel.disabled = true;
    try { await action.onConfirm(); }
    finally {
      if (action.container.isConnected && state.pendingConfirm === action) {
        ok.disabled = false;
        cancel.disabled = false;
      }
    }
    return;
  }
  const unpair = event.target.closest(".unpair-device");
  if (unpair) return openUnpair(unpair.dataset.id);
  const target = event.target;
  if (target.closest("#activity-more")) {
    state.activityLimit += 20;
    renderActivities(state.data?.activities || [], state.data?.shares || []);
    return;
  }
  if (target.closest("#conflict-more")) {
    const pending = (state.data?.conflicts || []).filter(item => item.status === "pending");
    const first = pending[state.conflictLimit];
    state.conflictLimit += 20;
    renderConflicts();
    if (first) $(`[data-conflict-id="${cssEscape(first.id)}"] .resolve-conflict`)?.focus();
    return;
  }
  if (target.closest("#share-more")) {
    const first = state.data.shares[state.shareLimit];
    state.shareLimit += 24;
    renderShareList(state.data.shares);
    if (first) $(`[data-share-id="${cssEscape(first.id)}"] .edit-button`)?.focus();
    return;
  }
  if (target.closest("#confirm-writeback")) return confirmWriteBack(target.closest("#confirm-writeback"));
  if (target.closest(".review-writeback")) {
    const share = state.data.shares.find(item => item.id === target.closest(".share-card").dataset.shareId);
    return openWriteBack(share);
  }
  const memberAction = target.closest("[data-member-action]");
  if (memberAction) return actOnMember(memberAction);
  const retry = target.closest(".retry-invite");
  if (retry) {
    const share = state.data.shares.find(item => item.id === state.selectedId);
    const member = share?.members?.find(item => item.deviceId === retry.dataset.id && item.state === "pending");
    if (!member) return;
    retry.disabled = true;
    retry.textContent = "正在发送…";
    try {
      await api(`/api/shares/${encodeURIComponent(share.id)}/members`, {method:"POST", body:JSON.stringify({deviceId:member.deviceId, role:member.role, allowWriteBack:member.allowWriteBack})});
      toast("邀请已重新发送");
    } catch (error) { toast(error.message, true); }
    finally { retry.disabled = false; retry.textContent = "重发邀请"; await refresh(true); }
    return;
  }
  if (target.closest("#invite-pair")) {
    state.resumeInvite = { shareID:state.selectedId, known:state.data.pairedDevices.map(device => device.id), draft:{
      device:$("#target-device").value, role:$("#invite-role").value, write:$("#allow-write-back").checked,
      path:$("#share-path")?.value, name:$("#share-name")?.value, interval:$("#interval")?.value,
      auto:$("#auto-sync")?.checked, advanced:$("#invite-form details")?.open
    }};
    return openNearby();
  }
  if (target.closest("#add-device")) return openNearby();
  if (target.closest("#add-share") || target.closest("#empty-add")) return openShareInvite();
  if (target.closest(".edit-device")) return openDeviceSettings();
  if (target.closest("#close-modal") || target.matches("[data-close]")) return dismissModal();
  if (target.classList.contains("browse-button")) return pickFolder(target);
  const copy = target.closest("[data-copy]");
  if (copy) {
    const label = copy.classList.contains("pair-code-copy") ? "验证码已复制" : "地址已复制";
    if (await copyText(copy.dataset.copy)) toast(label);
    else toast("无法访问剪贴板，请手动复制。", true);
    return;
  }
  const pair = target.closest(".pair-device");
  if (pair) return beginPair(pair.dataset.id, pair.dataset.address, pair);
  const approve = target.closest(".approve-pair");
  if (approve) {
    approve.disabled = true;
    try { await api(`/api/pair/requests/${encodeURIComponent(approve.dataset.id)}/approve`, { method: "POST", body: "{}" }); }
    catch (error) { toast(error.message, true); }
    finally { approve.disabled = false; await refresh(true); }
    return;
  }
  const reject = target.closest(".reject-pair");
  if (reject) {
    reject.disabled = true;
    try { await api(`/api/pair/requests/${encodeURIComponent(reject.dataset.id)}`, { method: "DELETE" }); }
    catch (error) { toast(error.message, true); }
    finally { reject.disabled = false; await refresh(true); }
    return;
  }
  const accept = target.closest(".accept-invite");
  if (accept) return openAcceptInvitation(accept.dataset.id);
  const rejectInvite = target.closest(".reject-invite");
  if (rejectInvite) {
    rejectInvite.disabled = true;
    try {
      await api(`/api/share-invitations/${encodeURIComponent(rejectInvite.dataset.id)}`, { method: "DELETE" });
      toast("已忽略该同步邀请");
    } catch (error) { toast(error.message, true); }
    finally { rejectInvite.disabled = false; await refresh(true); }
    return;
  }
  const conflict = target.closest(".resolve-conflict");
  if (conflict) return openConflict(conflict.dataset.id);
  const resolve = target.closest(".resolve-choice");
  if (resolve) {
    const choice = resolve.dataset.choice;
    const executeResolve = async () => {
      const generation = state.modalGeneration;
      const errNode = $("#conflict-error");
      if (errNode) errNode.textContent = "";
      resolve.disabled = true;
      try {
        await api(`/api/conflicts/${encodeURIComponent(state.selectedId)}/resolve`, { method: "POST", body: JSON.stringify({ choice, content: $("#merge-content")?.value || "" }) });
        if (generation === state.modalGeneration) closeModal();
        toast("冲突已解决，正在同步");
        await refresh(true);
      } catch (error) {
        resolve.disabled = false;
        if (errNode?.isConnected) errNode.textContent = error.message;
        else toast(error.message, true);
      }
    };
    const box = $("#conflict-confirm");
    if (choice === "delete") {
      return showInlineConfirm(box, { message: "删除这份文件并把删除操作同步到关联设备？", confirmLabel: "确认删除", danger: true, onConfirm: executeResolve, returnFocus: resolve });
    }
    if (["local", "remote"].includes(choice)) {
      const deletesFile = state.activeConflict && (choice === "local" ? state.activeConflict.localExists === false : state.activeConflict.remoteExists === false);
      if (deletesFile) {
        return showInlineConfirm(box, { message: "所选设备已删除此文件；确认后将在本机删除并同步到关联设备？", confirmLabel: "确认删除", danger: true, onConfirm: executeResolve, returnFocus: resolve });
      }
      return showInlineConfirm(box, { message: "使用选中的版本替换冲突文件，并同步到关联设备？", confirmLabel: "确认替换", danger: false, onConfirm: executeResolve, returnFocus: resolve });
    }
    if (choice === "merged" && hasConflictMarkers($("#merge-content")?.value || "")) {
      return showInlineConfirm(box, { message: "合并结果中仍包含冲突标记（<<<<<<< / ======= / >>>>>>>），确定直接保存吗？", confirmLabel: "仍要保存", danger: false, onConfirm: executeResolve, returnFocus: resolve });
    }
    return executeResolve();
  }
  const card = target.closest(".share-card");
  if (target.closest(".open-share") && card) {
    const button = target.closest(".open-share");
    button.disabled = true;
    try {
      await api(`/api/shares/${encodeURIComponent(card.dataset.shareId)}/open`, { method: "POST", body: "{}" });
      toast("已打开本地文件夹");
    } catch (error) { toast(error.message, true); }
    finally { button.disabled = false; }
    return;
  }
  if (target.closest(".invite-member") && card) return openShareInvite(state.data.shares.find(share => share.id === card.dataset.shareId));
  if (target.closest(".edit-button") && card) return openEdit(card.dataset.shareId);
  const sync = target.closest(".sync-button");
  if (sync && card) {
    if (sync.disabled || sync.getAttribute("aria-disabled") === "true") return;
    sync.setAttribute("data-requesting", "");
    sync.disabled = true;
    sync.textContent = "正在请求…";
    try {
      await api(`/api/shares/${encodeURIComponent(card.dataset.shareId)}/sync`, { method: "POST", body: "{}" });
      toast("已请求同步");
    } catch (error) { toast(error.message, true); }
    finally {
      sync.removeAttribute("data-requesting");
      sync.disabled = false;
      sync.textContent = "立即同步";
      await refresh(true);
    }
    return;
  }
  if (target.closest(".delete-share")) {
    const button = target.closest(".delete-share");
    const share = state.data.shares.find(item => item.id === state.selectedId);
    if (!share) return;
    showInlineConfirm($("#delete-share-confirm"), {
      message: `移除“${share.name}”的同步配置？本地文件不会被删除。`,
      confirmLabel: "确认移除",
      cancelLabel: "保留配置",
      danger: true,
      returnFocus: button,
      onConfirm: async () => {
        try {
          await api(`/api/shares/${encodeURIComponent(share.id)}`, { method: "DELETE" });
          closeModal();
          toast("同步配置已移除");
          await refresh();
        } catch (error) {
          showFormError($("#edit-form"), error.message);
          hideInlineConfirm(true);
        }
      }
    });
  }
});

document.addEventListener("change", async event => {
  if (event.target.id === "activity-filter") {
    state.activityShare = event.target.value;
    state.activityLimit = 10;
    renderActivities(state.data?.activities || [], state.data?.shares || []);
    return;
  }
  if (event.target.id === "invite-role") {
    const follow = event.target.value === "follower";
    $("#write-back-row").hidden = !follow;
    const note = $("#role-note");
    const nextNote = follow ? "单向接收更新；对方本机编辑默认只留在本地。" : note.dataset.collaboratorNote;
    note.textContent = nextNote;
    note.hidden = !nextNote;
    return;
  }
  const toggle = event.target;
  if (!toggle.classList.contains("auto-toggle")) return;
  const share = state.data.shares.find(item => item.id === toggle.closest(".share-card").dataset.shareId);
  if (!share || state.autoSaving.has(share.id)) return;
  const checked = toggle.checked;
  state.autoSaving.set(share.id, checked);
  toggle.disabled = true;
  try {
    await api(`/api/shares/${encodeURIComponent(share.id)}`, { method:"PUT", body:JSON.stringify({name:share.name, path:share.path, peerAddress:share.peerAddress || "", autoSync:checked, intervalSeconds:share.intervalSeconds})});
    share.autoSync = checked;
    toast(checked ? "已开启自动同步" : "已关闭自动同步");
  } catch (error) {
    toggle.checked = !checked;
    toast(error.message, true);
  } finally {
    state.autoSaving.delete(share.id);
    toggle.disabled = false;
    await refresh(true);
  }
});

document.addEventListener("input", event => {
  if (event.target?.id === "pair-code-input") {
    const cleaned = event.target.value.replace(/\D+/g, "").slice(0, 6);
    if (event.target.value !== cleaned) event.target.value = cleaned;
  } else if (event.target?.id === "merge-content") {
    updateMergeMarkerHint();
  }
});
document.addEventListener("submit", async event => {
  if (!["manual-pair-form", "pair-form", "unpair-form", "invite-form", "accept-form", "edit-form", "device-form"].includes(event.target.id)) return;
  event.preventDefault();
  const form = event.target;
  const generation = state.modalGeneration;
  const submit = form.querySelector("button[type=submit]");
  if (form.id === "manual-pair-form") {
    const rawAddr = $("#manual-address").value.trim().replace(/^https?:\/\//i, "").replace(/\/+$/, "");
    $("#manual-address").value = rawAddr;
    return beginPair("", rawAddr, submit);
  }
  if (form.id === "device-form") {
    const trimmedName = $("#device-name").value.trim();
    $("#device-name").value = trimmedName;
    if (!trimmedName) {
      showFormError(form, "请输入设备名称");
      $("#device-name").focus();
      return;
    }
  }
  const priorError = form.querySelector?.("[data-form-error]");
  if (priorError) priorError.textContent = "";
  submit.disabled = true;
  const idleText = submit.textContent;
  submit.textContent = form.id === "invite-form" ? "正在发送…" : "处理中…";
  const finish = () => { if (generation === state.modalGeneration) closeModal(); };
  try {
    if (event.target.id === "unpair-form") {
      $("#unpair-error").textContent = "";
      await api(`/api/paired-devices/${encodeURIComponent(state.selectedId)}`, { method: "DELETE" });
      finish(); toast("已取消配对，本地文件保留"); await refresh();
      if (!state.modal) $("#add-device").focus({ preventScroll: true });
    } else if (event.target.id === "pair-form") {
      await api("/api/pair/confirm", { method: "POST", body: JSON.stringify({ sessionId: state.pairSession, code: $("#pair-code-input").value }) });
      await refresh();
      if (generation !== state.modalGeneration) return;
      const resume = state.resumeInvite;
      state.resumeInvite = null;
      if (resume && state.data?.pairedDevices?.length) {
        const added = state.data.pairedDevices.filter(device => !resume.known.includes(device.id));
        openShareInvite(state.data.shares.find(item => item.id === resume.shareID), resume.draft, added.length === 1 ? added[0].id : undefined);
      } else finish();
      toast("设备配对成功");
    } else if (event.target.id === "invite-form") {
      const role = $("#invite-role").value;
      const invitation = { deviceId: $("#target-device").value, role, allowWriteBack: role === "follower" && $("#allow-write-back").checked };
      const shareID = state.selectedId;
      if (!shareID) Object.assign(invitation, { name: $("#share-name").value, path: $("#share-path").value, autoSync: $("#auto-sync").checked, intervalSeconds: Number($("#interval").value) });
      await api(shareID ? `/api/shares/${encodeURIComponent(shareID)}/members` : "/api/shares/invite", { method: "POST", body: JSON.stringify(invitation) });
      finish(); toast("同步邀请已发送"); await refresh();
    } else if (event.target.id === "accept-form") {
      await api(`/api/share-invitations/${encodeURIComponent(state.selectedId)}/accept`, { method: "POST", body: JSON.stringify({ path: $("#share-path")?.value || "", autoSync: $("#auto-sync").checked, intervalSeconds: 30 }) });
      finish(); toast("已接受邀请并连接文件夹"); await refresh();
    } else if (event.target.id === "edit-form") {
      const share = state.data.shares.find(item => item.id === state.selectedId);
      const memberInputs = [...form.querySelectorAll(".member-address-input")];
      const payload = { name: $("#share-name").value, path: $("#share-path").value, peerAddress: $("#peer-address")?.value ?? (share.peerAddress || ""), autoSync: $("#auto-sync").checked, intervalSeconds: Number($("#interval").value) };
      if (memberInputs.length) {
        payload.memberAddresses = Object.fromEntries(memberInputs.map(input => [input.dataset.memberId, input.value.trim()]));
      }
      await api(`/api/shares/${encodeURIComponent(share.id)}`, { method: "PUT", body: JSON.stringify(payload) });
      finish(); toast("设置已保存"); await refresh();
    } else if (event.target.id === "device-form") {
      await api("/api/settings", { method: "PUT", body: JSON.stringify({ deviceName: $("#device-name").value }) });
      finish(); toast("设备名称已更新，重启后刷新 mDNS 名称"); await refresh();
    }
  } catch (error) {
    if (form.id === "invite-form") {
      await refresh(true);
      if (generation === state.modalGeneration && error.details?.id) {
        state.selectedId = error.details.id;
        submit.dataset.retry = "true";
        // This invitation already exists on disk. Retries must keep the same grant.
        for (const control of form.querySelectorAll("input, select, .browse-button, #invite-pair")) control.disabled = true;
      }
    }
    if (generation !== state.modalGeneration) return;
    submit.disabled = false;
    submit.textContent = submit.dataset?.retry ? "重试发送" : idleText;
    if (event.target.id === "unpair-form" && state.modal === "unpair") {
      $("#unpair-error").textContent = error.message;
      if (document.activeElement === document.body) submit.focus();
    } else {
      showFormError(form, error.message);
    }
  }
});

$("#modal-backdrop").addEventListener("click", event => { if (event.target.id === "modal-backdrop") dismissModal(); });
document.addEventListener("keydown", event => {
  if (!state.modal) return;
  if (event.key === "Escape") {
    event.preventDefault();
    if (state.pendingConfirm) { hideInlineConfirm(true); return; }
    const memberCancel = $("#modal-content")?.querySelector?.('.member-confirm:not([hidden]) [data-member-action="cancel"]');
    if (memberCancel) { memberCancel.click(); return; }
    dismissModal();
    return;
  }
  if (event.key !== "Tab") return;
  const elements = modalFocusable();
  const first = elements[0], last = elements[elements.length - 1];
  if (!first) return;
  if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last.focus(); }
  else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
});
refresh();
setInterval(() => { if (!document.hidden) refresh(true); }, 2500);
setInterval(() => { if (!document.hidden) updatePairCountdowns(); }, 1000);
document.addEventListener("visibilitychange", () => { if (!document.hidden) { refresh(true); updatePairCountdowns(); } });
