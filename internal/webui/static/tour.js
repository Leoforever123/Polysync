const tourSteps = [
  { target: "#device-card", title: "这是你的当前设备", text: "设备名称帮助你认出这台电脑。连接地址可用于手动配对，点击「修改名称」可以换个好记的名字。" },
  { target: "#add-device", title: "先连接另一台设备", text: "在这里发现同一局域网中的电脑，或输入对方的地址。配对后，也可以在这里管理设备。" },
  { target: "#device-list", title: "配对一次，之后放心传", text: "首次连接时，在对方允许请求后输入六位验证码。成功后设备会显示「已安全配对」。这里先了解流程，不需要现在完成配对。" },
  { target: "#add-share", title: "添加要同步的文件夹", text: "配对完成后，点击「添加同步」，选好本地文件夹和目标设备，点击「发送邀请」。默认共同编辑，也可以让对方仅接收更新。" },
  { target: "#share-list", title: "在另一台电脑接受邀请", text: "发送后，这里会显示「等待对方接受邀请」。请在另一台电脑的 PolySync 页面点击邀请中的「选择文件夹」，选好对应的本地文件夹，再点击「接受并同步」，开始首次同步。" },
  { target: "#share-list", title: "在这里查看和管理同步", text: "文件夹卡片显示同步进度、上次同步时间或失败原因。可以点击「立即同步」，也可以用「自动」开关控制定时检查。尚未添加文件夹时，这里会显示添加入口。" },
  { target: ".workspace-nav > div", title: "同步，或只是随手传", text: "「同步」让文件夹持续保持一致；「随传」用于临时发送文件，已配对设备自动接收，在工作台另存即可。" },
  { target: "#background-note", title: "关掉页面，后台仍在", text: "Windows 右下角的 PolySync 图标是后台入口：双击打开页面，右键可立即同步、发送文件或退出应用。上传交给后台后，关掉页面也能继续发送。" }
];
const tourState = { index: -1, returnFocus: null, key: "polysync-tour-v1", raf: 0 };
function tourStorage(value) { try { if (value) localStorage.setItem(tourState.key, value); return localStorage.getItem(tourState.key); } catch { return null; } }
function renderTourInvite() {
  const newWorkspace = state.data && !state.data.shares?.length && !state.data.pairedDevices?.length;
  const show = newWorkspace && !$("#sync-workspace").hidden && tourState.index < 0 && !tourStorage();
  $("#tour-invite").hidden = !show;
  $("#help-tour").hidden = show;
}
function tourTarget(step) {
  if (step.target === "#add-share" && $("#add-share").hidden) return $("#empty-add") || $("#share-list");
  return $(step.target);
}
function positionTour() {
  if (tourState.index < 0) return;
  const target = tourTarget(tourSteps[tourState.index]);
  if (!target) return;
  const rect = target.getBoundingClientRect();
  const spotlight = $("#tour-spotlight"), bubble = $("#tour-bubble");
  const pad = 6;
  Object.assign(spotlight.style, { left: rect.left - pad + "px", top: rect.top - pad + "px", width: rect.width + pad * 2 + "px", height: rect.height + pad * 2 + "px" });
  const width = bubble.offsetWidth, height = bubble.offsetHeight, gap = 22, margin = 12;
  const below = rect.bottom + pad + gap;
  const above = rect.top - pad - gap - height;
  let top;
  if (below + height <= innerHeight - margin) top = below;
  else if (above >= margin) top = above;
  else top = Math.max(margin, Math.min(innerHeight - height - margin, rect.bottom > innerHeight / 2 ? margin : innerHeight - height - margin));
  const left = Math.max(margin, Math.min(innerWidth - width - margin, rect.left));
  Object.assign(bubble.style, { left: left + "px", top: top + "px" });
}
function ensureTourRoom(target) {
  const bubble = $("#tour-bubble");
  if (!target || !bubble) return;
  const rect = target.getBoundingClientRect();
  const pad = 6, gap = 22, margin = 12, height = bubble.offsetHeight;
  const fitsBelow = rect.bottom + pad + gap + height <= innerHeight - margin;
  const fitsAbove = rect.top - pad - gap - height >= margin;
  if (fitsBelow || fitsAbove) return;
  if (rect.height + pad * 2 + gap + height + margin * 2 <= innerHeight) {
    const desiredTop = margin + pad;
    window.scrollBy({ top: rect.top - desiredTop, behavior: "instant" });
    const after = target.getBoundingClientRect();
    if (after.bottom + pad + gap + height > innerHeight - margin) {
      const desiredBottom = innerHeight - margin - pad;
      window.scrollBy({ top: after.bottom - desiredBottom, behavior: "instant" });
    }
  }
}
function showTourStep(index) {
  tourState.index = index;
  const step = tourSteps[index];
  $("#tour-title").textContent = step.title;
  let copy = step.text;
  if (step.target === "#add-share" && $("#add-share").hidden) {
    copy = "配对完成后，点击「添加同步文件夹」，选好本地文件夹和目标设备，点击「发送邀请」。默认共同编辑，也可以让对方仅接收更新。";
  } else if (step.target === "#background-note" && state.data && !state.data.trayEnabled) {
    copy = "关闭页面后服务仍在运行。如果从终端启动，回到终端按 Ctrl+C 退出。上传交给后台后，可以放心关闭页面。";
  }
  $("#tour-copy").textContent = copy;
  $("#tour-count").textContent = (index + 1) + " / " + tourSteps.length;
  $("#tour-prev").disabled = index === 0;
  $("#tour-next").textContent = index === tourSteps.length - 1 ? "开始使用" : "下一步";
  tourState.observer?.disconnect();
  const target = tourTarget(step);
  if (typeof ResizeObserver !== "undefined" && target) { tourState.observer = new ResizeObserver(positionTour); tourState.observer.observe(target); }
  target?.scrollIntoView({ block: "center", behavior: "instant" });
  ensureTourRoom(target);
  positionTour(); requestAnimationFrame(() => { ensureTourRoom(target); positionTour(); });
  $("#tour-next").focus({ preventScroll: true });
}
function startTour() {
  if (state.modal) { tourState.pending = true; return; }
  tourState.pending = false;
  if (tourState.index >= 0) return;
  tourState.returnFocus = document.activeElement;
  tourState.workspace = $("#transfer-workspace").hidden ? "sync" : "transfer";
  setWorkspace("sync"); $("#tour-invite").hidden = true;
  $("#tour-layer").hidden = false; $(".shell").inert = true;
  showTourStep(0);
}
function endTour(status = "skipped") {
  tourStorage(status);
  tourState.observer?.disconnect();
  tourState.index = -1; $("#tour-layer").hidden = true; $(".shell").inert = false;
  setWorkspace(tourState.workspace || "sync");
  renderTourInvite();
  const target = tourState.returnFocus;
  if (target?.isConnected && target.getClientRects().length) target.focus(); else $("#help-tour").focus();
  if (location.hash === "#tour") history.replaceState(null, "", "#sync");
}
if (typeof document !== "undefined") {
  renderTourInvite();
  document.addEventListener("click", event => {
    const id = event.target.closest("button")?.id;
    if (id === "help-tour" || id === "tour-start") startTour();
    if (id === "tour-dismiss") { tourStorage("skipped"); renderTourInvite(); $("#help-tour").focus({preventScroll:true}); }
    if (id === "tour-skip") endTour();
    if (id === "tour-prev" && tourState.index > 0) showTourStep(tourState.index - 1);
    if (id === "tour-next") { if (tourState.index === tourSteps.length - 1) endTour("completed"); else showTourStep(tourState.index + 1); }
  });
  document.addEventListener("keydown", event => {
    if (event.defaultPrevented) return;
    if (tourState.index < 0) return;
    if (event.key === "Escape") { event.preventDefault(); endTour(); }
    if (event.key === "Tab") {
      const nodes = [...$("#tour-bubble").querySelectorAll("button:not(:disabled)")];
      const first = nodes[0], last = nodes.at(-1);
      if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last.focus(); }
      else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
    }
  });
  new MutationObserver(() => { if (tourState.pending && !state.modal) startTour(); }).observe($("#modal-backdrop"), { attributes: true, attributeFilter: ["class"] });
  const scheduleTourPosition = () => {
    if (tourState.index < 0 || tourState.raf) return;
    tourState.raf = requestAnimationFrame(() => {
      tourState.raf = 0;
      positionTour();
    });
  };
  window.addEventListener("resize", scheduleTourPosition);
  window.addEventListener("scroll", scheduleTourPosition, { passive: true });
  if (location.hash === "#tour") startTour();
}
