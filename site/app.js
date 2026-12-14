const RELEASE_API = "https://api.github.com/repos/Leoforever123/Polysync/releases/latest";
const packagePatterns = {
  "ubuntu-amd64": /^polysync_[\d.]+-\d+_amd64\.deb$/,
  "ubuntu-arm64": /^polysync_[\d.]+-\d+_arm64\.deb$/,
  "arch-x86_64": /^polysync-[\d.]+-\d+-x86_64\.pkg\.tar\.zst$/,
};

function detectPlatform(device) {
  const ua = device.userAgent || "";
  if (/iPhone|iPad|iPod/i.test(ua) || (/Mac/.test(device.platform) && device.maxTouchPoints > 1)) return "ios";
  if (/Android/i.test(ua)) return "android";
  const os = device.userAgentData?.platform || device.platform || ua;
  if (/Win/i.test(os)) return "windows";
  if (/Mac/i.test(os)) return "mac";
  if (/Linux/i.test(os)) return "linux";
  return "unknown";
}

const platform = detectPlatform(navigator);

function selectRecommendation() {
  const cards = [...document.querySelectorAll(".download-card")];
  for (const card of cards) card.classList.remove("recommended");
  const match = cards.find(card => card.dataset.platform === platform && !card.dataset.unavailable);
  const ownButton = document.querySelector("#recommended-download");
  if (!ownButton) return;
  const label = document.querySelector("#recommended-label");
  const automatic = match && platform === "windows";
  ownButton.href = automatic ? match.href : "#downloads";
  if (automatic) {
    match.classList.add("recommended");
    label.textContent = "Windows x64";
  } else {
    label.textContent = ({
      android: "查看 Android 实验版安装说明",
      mac: "选择 Apple 芯片或 Intel 版本",
      linux: "选择 Ubuntu、Arch 或通用版",
      ios: "iOS 暂无客户端，可在电脑上安装",
    })[platform] || "选择你的平台";
  }
}

const picker = document.querySelector("#download-platform");
function filterDownloads() {
  const selection = picker?.value || "all";
  const cards = [...document.querySelectorAll(".download-card")];
  for (const card of cards) {
    card.hidden = Boolean(card.dataset.unavailable) || (selection !== "all" && selection !== card.dataset.platform);
  }
  document.querySelector("#no-platform-download").hidden = cards.some(card => !card.hidden);
  for (const note of document.querySelectorAll("[data-note]")) {
    note.hidden = selection !== "all" && !note.dataset.note.split(" ").includes(selection);
  }
}

if (picker) {
  const known = ["windows", "mac", "linux", "android"].includes(platform);
  picker.value = known ? platform : "all";
  document.querySelector("#platform-picker").hidden = false;
  picker.addEventListener("change", filterDownloads);
}

async function refreshRelease() {
  try {
    const response = await fetch(RELEASE_API, { headers: { Accept: "application/vnd.github+json" } });
    if (!response.ok) return;
    const release = await response.json();
    if (!release.tag_name || !Array.isArray(release.assets) || !release.assets.length) return;
    const assets = new Map(release.assets.map(asset => [asset.name, asset.browser_download_url]));
    for (const element of document.querySelectorAll("[data-asset]")) {
      let name = element.dataset.asset;
      const pattern = packagePatterns[element.dataset.package];
      if (pattern) name = [...assets.keys()].find(candidate => pattern.test(candidate));
      if (element.dataset.platform === "windows" && element.dataset.portable !== "true") {
        name = assets.has("polysync-windows-amd64.msi") ? "polysync-windows-amd64.msi" : "polysync-windows-amd64.exe";
        element.querySelector("small").textContent = name.endsWith(".msi") ? "x64 · MSI 安装包" : "x64 · 免安装 EXE";
      }
      if (element.dataset.platform === "android" && assets.has("polysync-android-arm64-preview.apk")) {
        name = "polysync-android-arm64-preview.apk";
        element.querySelector("small").textContent = "Android 10+ · ARM64 · 可与 dev.4 并装";
        document.querySelector("#android-note").textContent = "已安装预览版可以直接更新，保留配对和工作区。使用 dev.4 的设备需重新配对，需要的文件可从旧应用导出。";
      }
      const url = assets.get(name);
      if (!url) {
        // The experimental Android channel has its own release and installation identity.
        if (element.dataset.platform !== "android") {
          element.dataset.unavailable = "true";
          element.hidden = true;
        }
        continue;
      }
      delete element.dataset.unavailable;
      element.dataset.asset = name;
      element.href = url;
      if (pattern) {
        for (const command of document.querySelectorAll("[data-install]")) {
          if (command.dataset.install === element.dataset.package) {
            const installer = element.dataset.package === "arch-x86_64" ? "sudo pacman -U" : "sudo apt install";
            command.textContent = installer + " ./" + name;
          }
        }
      }
    }
    for (const element of document.querySelectorAll("[data-version]")) element.textContent = release.tag_name;
  } catch {
    // Offline visitors can still use the explicitly versioned links shipped with the page.
  }
}

const stageScenes = {
  sync: {
    left: "已保存 · 刚刚",
    right: "已同步 · SHA-256 ✓",
    link: "LAN · 0 字节经云端",
    title: "项目工作区 /",
    badge: "mDNS 自动发现 · Ed25519 已固定",
    files: [
      ["design-spec.md", "双向一致 · 18 KB"],
      ["prototype.fig", "局域网直传完成 · 42 MB"],
      ["notes.txt", "共同基线已更新"],
    ],
  },
  transfer: {
    left: "后台发送 · 100%",
    right: "自动暂存 · 已校验",
    link: "内网直传 · 关页继续发",
    title: "随传暂存区 /",
    badge: "无需建同步目录 · 单批 16 GiB",
    files: [
      ["demo-4k-cut.mp4", "已收件并校验 · 1.8 GiB"],
      ["release-build.zip", "已收件并校验 · 312 MB"],
      ["slides-final.pdf", "可一键另存到任意位置 · 24 MB"],
    ],
  },
  merge: {
    left: "离线编辑第 1 行",
    right: "并行补充第 18 行",
    link: "保留双端版本 · 零覆盖",
    title: "研发周报.md",
    badge: "行级三方合并 · 历史副本已归档",
    files: [
      ["第 1–8 行（MacBook）", "无冲突段落 · 自动合并"],
      ["第 18–26 行（台式主机）", "无冲突段落 · 自动合并"],
      ["history/研发周报.md", "覆盖前原件已留档保护"],
    ],
  },
};

function initLanStage() {
  if (typeof window === "undefined") return;
  const stage = document.querySelector("#lan-stage");
  if (!stage) return;
  const tabs = [...stage.querySelectorAll(".stage-tab")];
  if (!tabs.length) return;
  const feed = document.querySelector("#stage-feed");
  const keys = Object.keys(stageScenes);
  let activeIndex = 0;
  let hovered = false;
  let focused = false;
  let manual = false;

  function applyScene(key, announce = false) {
    const scene = stageScenes[key];
    if (!scene) return;
    activeIndex = keys.indexOf(key);
    if (feed) feed.setAttribute("aria-live", announce ? "polite" : "off");
    stage.dataset.pulsing = "true";
    window.setTimeout(() => { delete stage.dataset.pulsing; }, 180);
    for (const tab of tabs) {
      const selected = tab.dataset.scene === key;
      tab.setAttribute("aria-selected", String(selected));
      tab.setAttribute("tabindex", selected ? "0" : "-1");
    }
    document.querySelector("#stage-left-state").textContent = scene.left;
    document.querySelector("#stage-right-state").textContent = scene.right;
    document.querySelector("#stage-link-label").textContent = scene.link;
    document.querySelector("#stage-title").textContent = scene.title;
    document.querySelector("#stage-badge").textContent = scene.badge;
    const list = document.querySelector("#stage-files");
    list.replaceChildren(...scene.files.map(([name, status]) => {
      const item = document.createElement("li");
      const left = document.createElement("span");
      const right = document.createElement("em");
      left.textContent = name;
      right.textContent = status;
      item.append(left, right);
      return item;
    }));
  }

  for (const tab of tabs) {
    tab.addEventListener("click", () => { manual = true; applyScene(tab.dataset.scene, true); });
    tab.addEventListener("keydown", event => {
      if (!["ArrowRight", "ArrowLeft", "Home", "End"].includes(event.key)) return;
      event.preventDefault();
      manual = true;
      let nextIndex = tabs.indexOf(tab);
      if (event.key === "Home") nextIndex = 0;
      else if (event.key === "End") nextIndex = tabs.length - 1;
      else nextIndex = (nextIndex + (event.key === "ArrowRight" ? 1 : -1) + tabs.length) % tabs.length;
      const next = tabs[nextIndex];
      next.focus();
      applyScene(next.dataset.scene, true);
    });
  }
  stage.addEventListener("mouseenter", () => { hovered = true; });
  stage.addEventListener("mouseleave", () => { hovered = false; });
  stage.addEventListener("focusin", () => { focused = true; });
  stage.addEventListener("focusout", () => { focused = false; });

  if (!window.matchMedia?.("(prefers-reduced-motion: reduce)").matches) {
    window.setInterval(() => {
      if (!manual && !hovered && !focused && !document.hidden) applyScene(keys[(activeIndex + 1) % keys.length], false);
    }, 4600);
  }
}

filterDownloads();
selectRecommendation();
initLanStage();
refreshRelease().then(() => { filterDownloads(); selectRecommendation(); });
