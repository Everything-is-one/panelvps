"use strict";

// PanelVPS 前端
// 零构建：直接操作 DOM，不引入框架。
// 安全约定：所有动态文本走 textContent，绝不拼接 innerHTML。

// PV_BASE 是「访问后缀」，由 index.html 里的 <meta name="pv-base"> 注入。
// 启用后面板只认 /<后缀>/... ，接口与静态资源都得带上它。
//
// 结尾斜杠必须去掉：留着会拼出 "//api/v1/..."，而 "//" 开头在浏览器里是
// 协议相对 URL，主机名会变成 "api"，所有请求打空。（v0.4.0–v0.4.12 的服务端
// 在后缀为空时正好注入 "/"，就是踩的这个坑。）
const PV_BASE = ((document.querySelector('meta[name="pv-base"]') || {}).content || "").replace(/\/+$/, "");

// 拼接带访问后缀的绝对路径。
function pvURL(path) {
  return PV_BASE + path;
}

const state = {
  csrf: "",
  user: null,
  initialized: true,
  view: "overview",
  timer: null,
  proxies: null,
  // 每次 renderApp 递增。异步回调在写 DOM 前对一下代次，
  // 避免上一页还在飞的请求回来把新页面的内容覆盖掉。
  gen: 0,
  // 当前视图的取消信号：切页时 abort，挂起的 GET 立即结束，
  // 不会出现「切走了还在等一个卡住的请求」。
  abort: null,
  // 最近一次检查到的版本信息（未检查为 null）。
  update: null,
  updateProbe: null,
  updateCheck: null,
  updateProbed: false,
};

const app = () => document.getElementById("app");

// 本文件被加载时的版本号（由服务端在 index.html 里注入 ?v=）。
// 与接口返回的面板版本不一致，说明浏览器拿的是旧脚本。
const FE_VERSION = (() => {
  try {
    const src = document.currentScript && document.currentScript.src;
    return src ? new URL(src, location.href).searchParams.get("v") || "" : "";
  } catch (e) { return ""; }
})();

function cookie(name) {
  const m = document.cookie.match(new RegExp("(?:^|; )" + name + "=([^;]*)"));
  return m ? decodeURIComponent(m[1]) : "";
}

function el(tag, attrs, children) {
  const node = document.createElement(tag);
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === "class") node.className = v;
      else if (k === "text") node.textContent = v;
      else if (k.startsWith("on")) node.addEventListener(k.slice(2), v);
      else node.setAttribute(k, v === true ? "" : v);
    }
  }
  (children || []).filter(Boolean).forEach((c) => node.appendChild(c));
  return node;
}

function abortError(name, message) {
  const e = new Error(message);
  e.name = name;
  e.aborted = true;
  return e;
}

// 切页主动取消的请求不算错误，调用方直接安静返回。
function isCancel(e) {
  return !!e && (e.name === "AbortError" || e.name === "CanceledError");
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// api 统一带超时与「切页取消」。
//
// 以前只有裸 fetch：网络抽风或者连接被中间设备挂住时，Promise 永远不落地，
// 页面就停在「空白、不报错」的状态，只能整页刷新——这正是概览偶尔
// 「切回来什么都没有」的来源。现在 GET 默认 12 秒超时、切页即取消，
// 网络层失败再自动重试一次。
async function api(method, path, body, opts) {
  const o = opts || {};
  const timeoutMs = o.timeout || (method === "GET" ? 12000 : 60000);
  const retries = method === "GET" && o.retry !== false ? 1 : 0;

  for (let attempt = 0; ; attempt++) {
    const ctrl = new AbortController();
    let reason = null;
    const timer = setTimeout(() => {
      reason = abortError("TimeoutError", "请求超时（" + Math.round(timeoutMs / 1000) + " 秒）");
      ctrl.abort();
    }, timeoutMs);
    // 只有读请求跟随视图生命周期；写请求不能因为用户切页就丢掉。
    // detached 用于「任务进度」这类跨页面的轮询：切页也继续盯着。
    const viewSignal = method === "GET" && !o.detached ? (o.signal || (state.abort && state.abort.signal)) : null;
    const onViewAbort = () => {
      reason = abortError("AbortError", "已切换页面");
      ctrl.abort();
    };
    if (viewSignal) viewSignal.addEventListener("abort", onViewAbort);
    try {
      if (viewSignal && viewSignal.aborted) throw abortError("AbortError", "已切换页面");
      const headers = { "Accept": "application/json" };
      if (method !== "GET") {
        headers["Content-Type"] = "application/json";
        headers["X-CSRF-Token"] = state.csrf || cookie("pv_csrf");
      }
      const res = await fetch(pvURL(path), {
        method,
        headers,
        credentials: "same-origin",
        body: body ? JSON.stringify(body) : undefined,
        signal: ctrl.signal,
      });
      let data = null;
      try { data = await res.json(); } catch (_) { /* 空响应 */ }
      if (!res.ok) {
        const msg = (data && data.msg) || ("请求失败 (" + res.status + ")");
        const err = new Error(msg);
        err.status = res.status;
        throw err;
      }
      // 统一拆信封：调用方直接拿 data，避免到处写 res.data.xxx
      if (data && data.code === 0 && "data" in data) return data.data;
      return data;
    } catch (e) {
      if (reason) throw reason;
      if (e && e.name === "AbortError") throw abortError("AbortError", "请求已取消");
      // fetch 的网络层失败是 TypeError（断网、连接被重置）。重试一次再放弃。
      const network = e instanceof TypeError;
      if (network && attempt < retries) {
        await sleep(320);
        continue;
      }
      if (network) throw new Error("无法连接面板服务（网络中断或服务未响应）");
      throw e;
    } finally {
      clearTimeout(timer);
      if (viewSignal) viewSignal.removeEventListener("abort", onViewAbort);
    }
  }
}

function fmtBytes(n) {
  if (!n) return "0";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0, v = n;
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
  return v.toFixed(i === 0 ? 0 : 1) + " " + units[i];
}

// 内存的小字对照用的整数 MB：这行和标题挤在一起，小数位会把标题顶成省略号
function mbRough(n) {
  return Math.round(numv(n) / 1048576) + " MB";
}

function pct(used, total) {
  if (!total) return 0;
  return Math.min(100, Math.round((used / total) * 100));
}

// 指标字段容错：后端还没升级到带这个字段时按 0 处理，不要显示成 NaN。
function numv(v) {
  return typeof v === "number" && isFinite(v) ? v : 0;
}

// 千分位：目录里动辄十几万文件，184233 一眼看不出量级
function fmtNum(n) {
  const v = Number(n) || 0;
  return v.toLocaleString("en-US");
}

// 占用率对应的进度条档位：危险/警告/正常。
function barClass(percent) {
  return percent >= 90 ? "bar crit" : percent >= 75 ? "bar warn" : "bar";
}

function bar(percent) {
  if (Array.isArray(percent)) return barStack(percent);
  const inner = el("i");
  const box = el("div", { class: barClass(percent) }, [inner]);
  inner.style.width = percent + "%";
  return box;
}

// 分段进度条：内存要同时标出「已用」和「可回收缓存」，
// 剩下没画的宽度就是空闲。各段按占总量百分比给宽度，累计超过 100 的部分截掉。
function barStack(segs) {
  const box = el("div", { class: "bar stacked" });
  let used = 0;
  for (const seg of segs) {
    const w = Math.max(0, Math.min(100 - used, Number(seg.pct) || 0));
    if (w <= 0) continue;
    used += w;
    const inner = el("i", { class: seg.cls || "" });
    inner.style.width = w + "%";
    if (seg.title) inner.title = seg.title;
    box.appendChild(inner);
  }
  return box;
}

function statCard(key, value, desc, percent, topKind) {
  const kids = [el("div", { class: "k", text: key }), el("div", { class: "v", text: value })];
  if (percent !== undefined) kids.push(bar(percent));
  // desc 既可以是字符串，也可以是一个已构造好的节点（内存卡片要带色点图例）
  if (desc) kids.push(typeof desc === "string" ? el("div", { class: "d", text: desc }) : desc);
  if (topKind) {
    // 角标要和浮层的内容对上：磁盘是逐目录明细、内存是「构成 + 进程」，
    // 只有 CPU 真的是「前 5」。提示语和实际行为不一致，用户就会一直只 hover 不点。
    kids[0].appendChild(el("span", { class: "stat-more", text: topKind === "cpu" ? "前 5" : "明细" }));
    const box = el("div", { class: "stat" }, kids);
    bindTopTip(box, topKind, key);
    if (topKind === "disk") {
      box.classList.add("stat-clickable");
      box.title = "点击查看磁盘占用明细";
      box.addEventListener("click", () => openDiskUsage("/"));
      // 卡片本身可聚焦（bindTopTip 给的 tabIndex），键盘也要能打开明细
      box.addEventListener("keydown", (e) => {
        if (e.key === "Enter" || e.key === " ") { e.preventDefault(); openDiskUsage("/"); }
      });
    }
    return box;
  }
  return el("div", { class: "stat" }, kids);
}

// ---------- 资源排行浮层 ----------
//
// 概览的 CPU / 内存 / 磁盘卡片在鼠标移上去时展示「占用靠前的几名」。
// 用原生 title 做不到表格，所以自己画一个 fixed 定位的浮层：
// fixed 而不是 absolute，卡片所在容器有 overflow 时会把它裁掉。
const TOP_LABEL = { cpu: "CPU 占用", mem: "内存占用", disk: "磁盘占用" };
const topCache = new Map();
// 最近一次的资源快照。内存浮层要用它把「已用」拆开讲，
// 而排行接口只回进程列表，构成部分来自 /system/stat。
let memSnap = null;
let topTipEl = null;
let topShowTimer = null;
let topHideTimer = null;
let topSeq = 0;

function topTip() {
  if (topTipEl) return topTipEl;
  topTipEl = el("div", { class: "top-tip", role: "tooltip" });
  topTipEl.style.display = "none";
  // 浮层本身可 hover：从卡片移进浮层时不能消失，否则鼠标一动就没了
  topTipEl.addEventListener("mouseenter", () => clearTimeout(topHideTimer));
  topTipEl.addEventListener("mouseleave", () => scheduleHideTip());
  document.body.appendChild(topTipEl);
  window.addEventListener("scroll", () => hideTopTip(), true);
  window.addEventListener("resize", () => hideTopTip());
  return topTipEl;
}

function hideTopTip() {
  clearTimeout(topShowTimer);
  topSeq++;
  if (topTipEl) topTipEl.style.display = "none";
}

function scheduleHideTip() {
  clearTimeout(topHideTimer);
  topHideTimer = setTimeout(hideTopTip, 180);
}

async function fetchTop(kind) {
  const hit = topCache.get(kind);
  if (hit && Date.now() - hit.at < 5000) return hit.data;
  const data = await api("GET", "/api/v1/system/top?kind=" + kind + "&limit=5");
  topCache.set(kind, { at: Date.now(), data: data });
  return data;
}

// pid 非空时这一行挂一个「卸载」：看到某个进程吃内存，最自然的下一步就是
// 「这东西能删吗」。反查包名交给后端（/proc/<pid>/exe → dpkg -S），
// 前端只负责把 PID 递过去。
function topTipRow(name, value, ratio, sub, pid) {
  const fill = el("i");
  fill.style.width = Math.max(2, Math.min(100, ratio)) + "%";
  const act = pid ? el("button", {
    class: "link top-act",
    text: "卸载",
    title: "查出这个进程属于哪个软件包并卸载",
    onclick: (e) => { e.stopPropagation(); purgeByPid(pid, name); },
  }) : null;
  return el("div", { class: "top-row" }, [
    el("div", { class: "top-row-main" }, [
      el("span", { class: "top-name", text: name, title: name }),
      el("span", { class: "top-tail" }, [act, el("span", { class: "top-val", text: value })]),
    ]),
    el("div", { class: "top-track" }, [fill]),
    sub ? el("div", { class: "top-sub", text: sub }) : null,
  ]);
}

// 磁盘不是「进程排行」：真正吃空间的是目录和文件。所以磁盘卡片的浮层
// 走另一个接口（/system/disk-usage），异步扫描后按目录大小排序。
async function fetchDiskUsage(path, refresh) {
  return api("GET", "/api/v1/system/disk-usage?path=" + encodeURIComponent(path) + (refresh ? "&refresh=1" : ""));
}

function diskTipRows(report) {
  const items = (report.items || []).filter((it) => it.size > 0).slice(0, 5);
  if (!items.length) return [el("div", { class: "top-empty", text: "该目录下没有可统计的文件" })];
  const max = items[0].size || 1;
  const rows = items.map((it) => topTipRow(
    it.name + (it.is_dir ? "/" : ""),
    fmtBytes(it.size),
    (it.size / max) * 100,
    pct(it.size, report.total) + "% · " + fmtNum(it.files) + " 个文件",
  ));
  rows.push(el("div", {
    class: "top-foot",
    text: "合计 " + fmtBytes(report.total) + " · " + (report.partial ? "未扫完，点击卡片看明细" : "点击卡片查看明细"),
  }));
  return rows;
}

// 首次扫描可能要几秒，浮层里就地显示进度并轮询，不让用户以为没反应。
async function diskTipLoop(tip, seq, card) {
  const body = tip.querySelector(".top-body");
  for (let i = 0; i < 120; i++) {
    let st;
    try {
      st = await fetchDiskUsage("/", false);
    } catch (e) {
      if (seq === topSeq) body.replaceChildren(el("div", { class: "top-empty", text: e.message }));
      return;
    }
    if (seq !== topSeq) return;
    if (st.state === "running") {
      body.replaceChildren(el("div", {
        class: "top-empty",
        text: "正在统计目录大小… 已扫描 " + fmtNum(st.scanned) + " 个文件 · " + (st.elapsed_ms / 1000).toFixed(0) + "s",
      }));
      tipPosition(tip, card.getBoundingClientRect());
      await new Promise((r) => setTimeout(r, 700));
      continue;
    }
    if (st.state === "failed") {
      body.replaceChildren(el("div", { class: "top-empty", text: st.error || "扫描失败" }));
      return;
    }
    body.replaceChildren.apply(body, diskTipRows(st.report || {}));
    tipPosition(tip, card.getBoundingClientRect());
    return;
  }
  if (seq === topSeq) body.replaceChildren(el("div", { class: "top-empty", text: "扫描时间过长，请点击卡片查看" }));
}

function topTipBody(kind, data) {
  if (kind === "mem") return memTipBody(data);
  const items = data.items || [];
  if (!data.supported || !items.length) {
    return [el("div", { class: "top-empty", text: data.reason || "暂无可展示的数据" })];
  }
  let max = 1;
  for (const it of items) {
    const v = it.cpu_pct;
    if (v > max) max = v;
  }
  return items.map((it) => topTipRow(it.name, (it.cpu_pct || 0).toFixed(1) + "%", (it.cpu_pct / max) * 100,
    "PID " + it.pid + " · 内存 " + fmtBytes(it.rss), it.pid));
}

// 内存构成：把「已用」再往下拆一层。
//
// 起因是一个必然会问的问题：卡片写「已用 291 MB」，往下看前 5 名进程只有
// 76 MB，剩下的去哪了？答案分散在四个地方——另外几十个小进程、内核自己
// （slab / 页表 / 内核栈）、tmpfs、以及「冷缓存」：缓存里内核认为不一定
// 收得回的那块。它们都不属于「进程排行」，但不写出来，这个数就永远像
// 凭空冒出来的。
//
// 「已用」与 free 的 used 同口径（总量 - 可用），所以冷缓存会出现这里；
// 它是 free 比 htop 多报的那 150MB 的来源，单列出来才解释得清。
function memPartsBlock(s) {
  const p = s.mem_parts;
  const used = numv(s.mem_used);
  // 颜色只用一个强调色 + 四档灰：面板的约束是单调色系，
  // 五块彩色会把「已用」这个主次关系冲淡。
  const parts = [
    { key: "anon", name: "进程匿名", v: numv(p.anon), color: "var(--accent)",
      hint: "堆、栈、Go heap：所有进程加总，不只前 5" },
    { key: "shmem", name: "tmpfs / 共享内存", v: numv(p.shmem), color: "#7d8aa3",
      hint: "没有 swap 时收不回来，所以算在已用里" },
    { key: "kernel", name: "内核", v: numv(p.kernel), color: "#98a3b8",
      hint: "不可回收 slab、内核栈、页表" },
    { key: "cold", name: "页缓存（未计入可用）", v: numv(p.cold), color: "#a4aebf",
      hint: "还是页缓存，只是内核按 min(缓存/2, 水位) 判断不一定收得回；free 的 used 把它算成占用" },
    { key: "other", name: "其它", v: numv(p.other), color: "#c0c8d6",
      hint: "per-cpu、vmalloc、驱动缓冲、预留等没被单独统计的内核分配" },
  ].filter((x) => x.v > 0);
  if (!parts.length) return [];

  const segs = parts.map((x) => {
    const i = el("i");
    i.style.width = Math.max(0.6, (x.v / used) * 100) + "%";
    i.style.background = x.color;
    i.title = x.name + " " + fmtBytes(x.v);
    return i;
  });

  const rows = parts.map((x) => el("div", { class: "mp-row", title: x.hint }, [
    el("span", { class: "mp-dot", style: "background:" + x.color }),
    el("span", { class: "mp-name", text: x.name }),
    el("span", { class: "mp-val", text: fmtBytes(x.v) }),
    el("span", { class: "mp-share", text: pct(x.v, used) + "%" }),
  ]));

  // 比对用的三档写在一行：用户拿 free -m 对照时，最容易卡住的就是这几个数。
  // 只写整 MB：这行要和左边的标题抢宽度，带一位小数会把标题挤成省略号。
  let sub = "可回收 " + mbRough(s.mem_cache) + " · 空闲 " + mbRough(s.mem_free);
  const cacheAll = numv(s.mem_cache_all);
  if (cacheAll > 0) sub += " · 缓存合计 " + mbRough(cacheAll);

  const out = [
    el("div", { class: "mp-head" }, [
      el("span", { text: "已用 " + fmtBytes(used) + " 的构成" }),
      el("span", { class: "mp-sub", text: sub }),
    ]),
    el("div", { class: "mp-bar" }, segs),
    ...rows,
  ];

  // 口径必须写明白：面板的「已用」就是 free 的 used，不是 htop 顶部那条。
  // 两者差的是「冷缓存」——它仍是缓存，但 free 按内核的判断算成了占用。
  const avail = numv(s.mem_available);
  if (avail > 0) {
    out.push(el("div", {
      class: "mp-note",
      text: "已用 = 总量 - 内核估算可用（" + fmtBytes(avail) + "），与 free 的 used 一致；可回收的缓存已算在可用里。",
    }));
  }
  return out;
}

function memTipBody(data) {
  const nodes = [];
  const used = numv(memSnap && memSnap.mem_used);
  if (memSnap && memSnap.mem_parts && used > 0) {
    nodes.push(...memPartsBlock(memSnap));
    // 「能不能清」这件事只在这里提一句：用户看到缓存占得多，第一反应就是想清掉，
    // 得让他知道去哪清，以及清了也动不了进程内存。
    if (numv(memSnap.mem_cache) > 0) {
      nodes.push(el("div", { class: "mp-note", text: "可回收的缓存可以在「清理」页释放。" }));
    }
  }

  const items = data.items || [];
  if (!data.supported || !items.length) {
    nodes.push(el("div", { class: "top-empty", text: data.reason || "暂无可展示的数据" }));
    return nodes;
  }
  if (nodes.length) {
    nodes.push(el("div", { class: "mp-sep" }));
    nodes.push(el("div", { class: "mp-head", text: "占用最多的 " + items.length + " 个进程" }));
  }

  let max = 1;
  for (const it of items) {
    if (it.rss > max) max = it.rss;
  }
  for (const it of items) {
    nodes.push(topTipRow(it.name, fmtBytes(it.rss), (it.rss / max) * 100,
      "PID " + it.pid + " · 占内存 " + (it.mem_pct || 0).toFixed(1) + "%", it.pid));
  }

  // 前 5 名之外的进程。不写这一行，用户会以为剩余的量都凭空没了。
  // 但 RSS 之和会重复计入共享库，通常还大于「已用」，所以这句提醒必不可少。
  const sum = numv(data.proc_rss_sum);
  const count = numv(data.proc_count);
  if (count > items.length && sum > 0) {
    let top = 0;
    for (const it of items) top += numv(it.rss);
    nodes.push(el("div", {
      class: "top-foot",
      text: "其余 " + (count - items.length) + " 个进程合计 " + fmtBytes(Math.max(0, sum - top)) + "（RSS 相加、含共享页，比已用偏大）",
    }));
  } else {
    nodes.push(el("div", { class: "top-foot", text: "RSS 会重复计算共享页，不应与上面的已用直接相减" }));
  }
  return nodes;
}

async function showTopTip(card, kind, label) {
  const seq = ++topSeq;
  const tip = topTip();
  const rect = card.getBoundingClientRect();
  const isDisk = kind === "disk";
  // 内存浮层先讲「已用怎么来的」，再列进程，所以标题不能写「前 5」。
  const title = isDisk ? "占空间最多的目录" : kind === "mem" ? "内存" : (TOP_LABEL[kind] || label) + "前 5";
  tip.replaceChildren(
    el("div", { class: "top-head" }, [
      el("span", { class: "top-title", text: title }),
      el("span", { class: "top-stamp", text: isDisk ? "逐目录统计" : "近 5 秒" }),
    ]),
    el("div", { class: "top-body" }, [el("div", { class: "top-empty", text: isDisk ? "正在统计目录大小…" : "采样中…" })]),
  );
  tip.style.display = "block";
  tip.style.visibility = "hidden";
  tipPosition(tip, rect);
  tip.style.visibility = "";

  if (isDisk) {
    await diskTipLoop(tip, seq, card);
    return;
  }

  try {
    const data = await fetchTop(kind);
    if (seq !== topSeq) return;
    tip.querySelector(".top-body").replaceChildren.apply(tip.querySelector(".top-body"), topTipBody(kind, data));
    tipPosition(tip, card.getBoundingClientRect());
  } catch (e) {
    if (seq !== topSeq) return;
    tip.querySelector(".top-body").replaceChildren(el("div", { class: "top-empty", text: e.message }));
  }
}

// 优先放在卡片下方；下方放不下就翻到上方，左右夹在视口里。
function tipPosition(tip, rect) {
  const pad = 12;
  const w = tip.offsetWidth || 300;
  const h = tip.offsetHeight || 120;
  let left = rect.left;
  if (left + w > window.innerWidth - pad) left = window.innerWidth - w - pad;
  if (left < pad) left = pad;
  let top = rect.bottom + 8;
  if (top + h > window.innerHeight - pad) top = rect.top - h - 8;
  if (top < pad) top = pad;
  tip.style.left = Math.round(left) + "px";
  tip.style.top = Math.round(top) + "px";
}

function bindTopTip(card, kind, label) {
  card.classList.add("stat-has-top");
  card.tabIndex = 0;
  card.setAttribute("aria-label", label + "：悬停或聚焦查看占用排行");
  const show = () => {
    clearTimeout(topShowTimer);
    clearTimeout(topHideTimer);
    topShowTimer = setTimeout(() => showTopTip(card, kind, label), 120);
  };
  card.addEventListener("mouseenter", show);
  card.addEventListener("mouseleave", () => { clearTimeout(topShowTimer); scheduleHideTip(); });
  card.addEventListener("focus", show);
  card.addEventListener("blur", () => scheduleHideTip());
}

// ---------- 磁盘占用明细 ----------
//
// 「一共用了 48G」没有意义，用户要知道的是哪个目录吃掉的。
// 弹窗里按目录大小排，点目录继续下钻，直到找到具体文件。
function parentPath(p) {
  if (!p || p === "/") return "/";
  const cut = p.replace(/\/+$/, "");
  const i = cut.lastIndexOf("/");
  return i <= 0 ? "/" : cut.slice(0, i);
}

function openDiskUsage(startPath) {
  let path = startPath || "/";
  let seq = 0;
  let timer = null;
  const body = el("div");
  const m = modal("磁盘占用分析", [body], () => {
    seq++;
    if (timer) clearTimeout(timer);
  });
  m.box.style.maxWidth = "780px";

  const stop = () => { if (timer) { clearTimeout(timer); timer = null; } };

  const paintProgress = (st) => {
    body.replaceChildren(
      el("div", { class: "du-head" }, [el("span", { class: "mono du-path", text: st.path || path })]),
      el("div", { class: "du-progress" }, [
        el("div", { class: "du-spinner" }),
        el("span", { text: "正在统计目录大小…" }),
        el("span", { class: "hint mono", text: fmtNum(st.scanned) + " 个文件 · " + (st.elapsed_ms / 1000).toFixed(1) + "s" }),
      ]),
      el("div", { class: "hint", style: "margin-top:10px", text: "首次统计需要遍历目录，几秒到几十秒不等；结果会缓存 3 分钟。" }),
    );
  };

  const paintError = (text) => {
    body.replaceChildren(
      el("div", { class: "msg err", text: text }),
      el("div", { class: "row", style: "margin-top:10px" }, [
        el("button", { class: "ghost", text: "重试", onclick: () => load(false) }),
      ]),
    );
  };

  const paintReport = (report) => {
    const head = el("div", { class: "du-head" }, [
      el("span", { class: "mono du-path", text: report.path }),
      el("div", { class: "spacer" }),
      el("button", { class: "ghost", text: "垃圾清理", onclick: () => { m.close(); renderApp("junk"); } }),
      path !== "/" ? el("button", { class: "ghost", text: "上一级", onclick: () => { path = parentPath(path); load(false); } }) : null,
      el("button", { class: "ghost", text: "重新扫描", onclick: () => load(true) }),
    ]);

    const items = (report.items || []).filter((it) => it.size > 0);
    const summary = el("div", { class: "hint", text:
      "合计 " + fmtBytes(report.total) + " · " + fmtNum(report.files) + " 个文件 · 用时 " + (report.elapsed_ms / 1000).toFixed(1) + "s" +
      (report.partial ? " · 未扫完（超时或文件过多，数字偏小）" : "") });

    if (!items.length) {
      body.replaceChildren(head, summary, el("div", { class: "empty", style: "padding:26px 0", text: "该目录下没有文件" }));
      return;
    }

    const rows = items.map((it) => {
      const nameEl = it.is_dir
        ? el("button", { class: "link", text: it.name + "/", onclick: () => { path = it.path; load(false); } })
        : el("span", { text: it.name });
      return el("tr", {}, [
        el("td", { class: "du-name" }, [nameEl]),
        el("td", { class: "mono du-size", text: fmtBytes(it.size) }),
        el("td", {}, [el("div", { class: "du-share" }, [
          el("div", { class: "du-bar" }, [bar(pct(it.size, report.total))]),
          el("span", { class: "mono muted", text: pct(it.size, report.total) + "%" }),
        ])]),
        el("td", { class: "mono muted", text: fmtNum(it.files) }),
      ]);
    });

    body.replaceChildren(
      head,
      summary,
      el("div", { class: "table-wrap", style: "margin-top:10px" }, [
        el("table", { class: "data du-table" }, [
          el("thead", {}, [el("tr", {}, [
            el("th", { text: "名称" }),
            el("th", { text: "大小" }),
            el("th", { text: "占本目录" }),
            el("th", { text: "文件数" }),
          ])]),
          el("tbody", {}, rows),
        ]),
      ]),
      el("div", { class: "hint", style: "margin-top:10px", text: "点目录名继续下钻；数字按实际占用块统计，与 du 口径一致（不跨文件系统）。包缓存、已轮转日志与临时文件可在「清理」页一键回收。" }),
    );
  };

  const load = async (refresh) => {
    const my = ++seq;
    stop();
    body.replaceChildren(el("div", { class: "hint", text: "读取中…" }));
    try {
      const st = await fetchDiskUsage(path, refresh);
      if (my !== seq) return;
      if (st.state === "running") {
        paintProgress(st);
        timer = setTimeout(() => load(false), 800);
        return;
      }
      if (st.state === "failed") { paintError(st.error || "扫描失败"); return; }
      paintReport(st.report || {});
    } catch (e) {
      if (my === seq) paintError(e.message);
    }
  };

  load(false);
}

function badge(text, kind) {
  return el("span", { class: "badge" + (kind ? " " + kind : ""), text: text });
}

function modal(title, bodyNodes, onClose) {
  const close = () => { overlay.remove(); if (onClose) onClose(); };
  const box = el("div", { class: "modal" }, [
    el("div", { class: "modal-head" }, [
      el("h3", { text: title }),
      el("button", { class: "ghost", text: "关闭", onclick: close }),
    ]),
    el("div", { class: "modal-body" }, bodyNodes),
  ]);
  const overlay = el("div", { class: "overlay", onclick: (e) => { if (e.target === overlay) close(); } }, [box]);
  document.body.appendChild(overlay);
  return { close, box };
}

// ---------- 登录 ----------

function renderLogin(message) {
  resetView();
  const username = el("input", { id: "u", autocomplete: "username", placeholder: "用户名" });
  const password = el("input", { id: "p", type: "password", autocomplete: "current-password", placeholder: "密码" });
  const msg = el("div", { class: "msg" + (message ? " err" : ""), text: message || "" });
  const btn = el("button", { type: "submit", text: "登录" });

  const form = el("form", {}, [
    field("用户名", username),
    field("密码", password),
    el("div", { class: "login-actions" }, [btn]),
    msg,
  ]);

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    btn.disabled = true;
    msg.className = "msg";
    msg.textContent = "验证中…";
    try {
      const data = await api("POST", "/api/v1/auth/login", {
        username: username.value.trim(),
        password: password.value,
      });
      state.user = data.user;
      if (data.must_change_password) renderChangePassword(true);
      else renderApp("overview");
    } catch (err) {
      msg.className = "msg err";
      msg.textContent = err.message;
      btn.disabled = false;
    }
  });

  app().className = "login-wrap";
  app().replaceChildren(el("div", { class: "card login-card" }, [
    el("div", { class: "login-brand" }, [
      el("span", { class: "brand-mark", text: "PV" }),
      el("div", { class: "brand-text" }, [
        el("strong", { text: "PanelVPS" }),
        el("span", { text: "服务器面板" }),
      ]),
    ]),
    el("h1", { text: "登录" }),
    el("p", { class: "sub", text: "输入账号密码继续" }),
    form,
  ]));
  setTimeout(() => username.focus(), 50);
}

// ---------- 首次改密 ----------

function renderChangePassword(forced) {
  resetView();
  const oldPwd = el("input", { type: "password", autocomplete: "current-password", placeholder: "当前密码" });
  const newPwd = el("input", { type: "password", autocomplete: "new-password", placeholder: "新密码（至少 12 位，两类字符）" });
  const again = el("input", { type: "password", autocomplete: "new-password", placeholder: "再次输入" });
  const msg = el("div", { class: "msg" });
  const btn = el("button", { type: "submit", text: "保存" });

  const form = el("form", {}, [
    forced ? el("p", { class: "sub", text: "首次登录，请先设置新密码。" }) : null,
    field("当前密码", oldPwd),
    field("新密码", newPwd, "至少 12 位，且包含两类字符"),
    field("确认新密码", again),
    el("div", { class: "login-actions" }, [btn]),
    msg,
  ]);

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    if (newPwd.value !== again.value) {
      msg.className = "msg err";
      msg.textContent = "两次输入的新密码不一致";
      return;
    }
    btn.disabled = true;
    try {
      await api("POST", "/api/v1/auth/password", { current: oldPwd.value, new: newPwd.value });
      msg.className = "msg ok";
      msg.textContent = "已修改，正在进入…";
      setTimeout(() => renderApp("overview"), 600);
    } catch (err) {
      msg.className = "msg err";
      msg.textContent = err.message;
      btn.disabled = false;
    }
  });

  app().className = "login-wrap";
  app().replaceChildren(el("div", { class: "card login-card" }, [
    el("h1", { text: forced ? "设置新密码" : "修改密码" }),
    form,
  ]));
  setTimeout(() => oldPwd.focus(), 50);
}

// ---------- 外壳 ----------

// 导航图标：单路径线性图标，统一 24 视窗、1.7 描边。
// 关键约束：所有图形的墨迹范围都控制在 x/y 的 4–20 之间（即 16×16 的
// 中心方框），否则同一列图标的视觉宽度会差 1–2px，排起来就"不齐"。
// 新增条目照这个尺子画，别再引入 3..21 那种 18 宽的图标。
const NAV_ICONS = {
  overview: "M4 4h6v6H4zM14 4h6v6h-6zM4 14h6v6H4zM14 14h6v6h-6z",
  proxy: "M4 8h16M8 4 4 8l4 4M20 16H4M16 12l4 4-4 4",
  relay: "M4 4h5v5H4zM15 15h5v5h-5zM9 6.5h6a2 2 0 0 1 2 2V15",
  sites: "M12 4a8 8 0 1 0 0 16 8 8 0 0 0 0-16M4 12h16M12 4c2.1 2.2 3.2 4.9 3.2 8S14.1 17.8 12 20c-2.1-2.2-3.2-4.9-3.2-8S9.9 6.2 12 4",
  users: "M9 11.5a3.4 3.4 0 1 0 0-6.8 3.4 3.4 0 0 0 0 6.8M3.8 19.2v-1.1a4.9 4.9 0 0 1 4.9-4.9h1.1a4.9 4.9 0 0 1 4.9 4.9v1.1M15.8 4.9a3.3 3.3 0 0 1 0 6.4M16.4 13.3a4.5 4.5 0 0 1 3.8 4.5v1.4",
  files: "M4 6.5A1.5 1.5 0 0 1 5.5 5h3.8l2 2h6.2A2.5 2.5 0 0 1 20 9.5V17a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2z",
  terminal: "M4 5.5A1.5 1.5 0 0 1 5.5 4h13A1.5 1.5 0 0 1 20 5.5v13A1.5 1.5 0 0 1 18.5 20h-13A1.5 1.5 0 0 1 4 18.5zM8 10l3 2.5L8 15M13 15h4",
  firewall: "M12 4l7.8 2.9v5.2c0 4.6-3.2 7.7-7.8 8.8-4.6-1.1-7.8-4.2-7.8-8.8V6.9z",
  logs: "M4 6h1.6M8 6h12M4 12h1.6M8 12h12M4 18h1.6M8 18h6",
  junk: "M5 7h14M9.5 7V5.2c0-.7.5-1.2 1.2-1.2h2.6c.7 0 1.2.5 1.2 1.2V7M7 7l.8 11.2c.05.9.8 1.6 1.7 1.6h5c.9 0 1.65-.7 1.7-1.6L17 7M10 11v5M14 11v5",
  store: "M4.5 8h15l-1 12h-13zM8.5 8V6.5a3.5 3.5 0 0 1 7 0V8",
  backup: "M4 7c0-1.7 3.6-3 8-3s8 1.3 8 3-3.6 3-8 3-8-1.3-8-3m0 0v10c0 1.7 3.6 3 8 3s8-1.3 8-3V7M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3",
  settings: "M4 7h4M12 7h8M4 17h8M16 17h4M10 5a2 2 0 1 0 0 4 2 2 0 0 0 0-4M14 15a2 2 0 1 0 0 4 2 2 0 0 0 0-4",
};

// 导航分组：条目多了以后平铺成一长列很难扫，按「网络 / 系统」分两段，
// 段标题用小号灰字，视觉上形成节奏。
const NAV_GROUPS = [
  ["", [["overview", "概览"]]],
  ["网络", [["proxy", "代理"], ["users", "用户"], ["relay", "中转"], ["sites", "网站"], ["firewall", "安全"]]],
  ["系统", [["files", "文件"], ["terminal", "终端"], ["logs", "日志"], ["junk", "清理"],
            ["store", "软件"], ["backup", "备份"], ["settings", "设置"]]],
];

const VIEW_META = {
  overview: ["概览", "资源占用、系统环境与常用入口"],
  proxy: ["代理", "Xray 入站、用户与订阅"],
  users: ["用户", "所有入站下的账号：流量、到期与状态"],
  relay: ["中转", "端口转发：把本机流量透传到目标地址"],
  sites: ["网站", "Nginx 站点与证书"],
  files: ["文件", "浏览、编辑服务器文件"],
  terminal: ["终端", "以 root 身份执行命令"],
  firewall: ["安全", "防火墙、封禁与外网扫描爆破记录"],
  logs: ["日志", "面板运行日志与系统日志"],
  junk: ["清理", "包缓存、日志归档、临时文件、悬空镜像与内存缓存"],
  store: ["软件", "软件商店与系统已安装包：装什么、卸什么都在这里"],
  backup: ["备份", "数据库、配置与站点打包"],
  settings: ["设置", "访问方式、账号与路径配置"],
};

function icon(name, size) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("width", size || 18);
  svg.setAttribute("height", size || 18);
  svg.setAttribute("fill", "none");
  svg.setAttribute("stroke", "currentColor");
  svg.setAttribute("stroke-width", "1.7");
  svg.setAttribute("stroke-linecap", "round");
  svg.setAttribute("stroke-linejoin", "round");
  svg.setAttribute("aria-hidden", "true");
  const p = document.createElementNS(ns, "path");
  p.setAttribute("d", NAV_ICONS[name] || NAV_ICONS.overview);
  svg.appendChild(p);
  return svg;
}

// 离开当前视图：停掉轮询、取消在飞的读请求、执行清理钩子。
// 之前定时器只在 renderApp 里清，登录页 / 改密页不清——概览的 3 秒轮询
// 会活到登录页上，401 一来又把登录页整块重画，看着像「页面自己刷掉了」。
function resetView() {
  state.gen++;
  if (state.abort) {
    try { state.abort.abort(); } catch (_) { /* 已经取消过 */ }
  }
  state.abort = new AbortController();
  if (state.timer) { clearInterval(state.timer); state.timer = null; }
  if (typeof state.cleanup === "function") {
    try { state.cleanup(); } catch (_) { /* 清理失败不影响切换 */ }
  }
  state.cleanup = null;
  // 这些是页面级缓存函数，切走后必须失效，否则别的页面会调到旧闭包
  window.__proxyRefresh = null;
  window.__relayRefresh = null;
}

function renderApp(view) {
  state.view = view || state.view || "overview";
  resetView();

  const logout = async () => {
    try { await api("POST", "/api/v1/auth/logout", {}); } catch (_) { /* 忽略 */ }
    state.user = null;
    renderLogin("");
  };

  const navButton = ([key, label]) => {
    const kids = [icon(key), el("span", { text: label })];
    // 有新版本时给「设置」加一个小圆点，不打开设置也能看到提示
    if (key === "settings" && state.update && state.update.available) {
      kids.push(el("span", { class: "nav-dot", title: "有新版本 " + state.update.latest }));
    }
    return el("button", {
      class: "nav-item" + (state.view === key ? " active" : ""),
      "data-key": key,
      onclick: () => renderApp(key),
      title: label,
    }, kids);
  };
  const navItems = NAV_GROUPS.map(([label, items]) => el("div", { class: "nav-group" },
    (label ? [el("div", { class: "nav-label", text: label })] : []).concat(items.map(navButton))));

  const username = state.user ? state.user.username : "admin";
  const sidebar = el("aside", { class: "sidebar" }, [
    el("div", { class: "brand" }, [
      el("span", { class: "brand-mark", text: "PV" }),
      el("div", { class: "brand-text" }, [
        el("strong", { text: "PanelVPS" }),
        el("span", { text: "服务器面板" }),
      ]),
    ]),
    el("nav", { class: "nav" }, navItems),
    el("div", { class: "sidebar-foot" }, [
      el("div", { class: "user-chip" }, [
        el("span", { class: "avatar", text: username.slice(0, 1).toUpperCase() }),
        el("div", { class: "user-meta" }, [
          el("strong", { text: username }),
          el("span", { text: "已登录" }),
        ]),
      ]),
      el("button", { class: "ghost block", text: "退出登录", onclick: logout }),
    ]),
  ]);

  const meta = VIEW_META[state.view] || VIEW_META.overview;
  const topbar = el("header", { class: "topbar" }, [
    el("div", {}, [
      el("h1", { text: meta[0] }),
      el("p", { class: "sub", text: meta[1] }),
    ]),
    el("div", { class: "row" }, [
      el("button", { class: "ghost", text: "改密码", onclick: () => renderChangePassword(false) }),
    ]),
  ]);

  const content = el("div", { id: "view", class: "view" });
  app().className = "shell";
  app().replaceChildren(sidebar, el("main", { class: "main" }, [
    el("div", { class: "main-inner" }, [topbar, content]),
  ]));

  switch (state.view) {
    case "proxy": renderProxyView(content); break;
    case "users": renderUsersView(content); break;
    case "relay": renderRelayView(content); break;
    case "sites": renderSitesView(content); break;
    case "files": renderFilesView(content); break;
    case "terminal": renderTerminalView(content); break;
    case "firewall": renderSecurityView(content); break;
    case "logs": renderLogsView(content); break;
    case "junk": renderJunkView(content); break;
    case "store": renderStoreView(content); break;
    case "backup": renderBackupView(content); break;
    case "settings": renderSettingsView(content); break;
    default: renderOverviewView(content);
  }

  // 每次会话只探一次；失败静默，设置页可手动重试
  autoUpdateProbe();
}

// ---------- 概览 ----------

// 骨架卡沿用正式卡片的骨架（标题 / 数值 / 进度条 / 说明），
// 数据回来时高度不变，不会整页往上跳。
function statSkeleton(key, withBar) {
  return statCard(key, "—", "读取中…", withBar ? 0 : undefined);
}

function tableNoticeRow(text, cols, action) {
  const cell = el("td", { colspan: String(cols || 2), class: "table-notice" }, [el("span", { text: text })]);
  if (action) cell.appendChild(action);
  return el("tr", {}, [cell]);
}

// 内存卡片的明细行：色点 + 「已用 / 可回收 / 空闲」三个数。
//
// 只写「已用 / 总量」是不够的：内核会把空闲内存大量拿去做页缓存，
// 于是同一条曲线在升级面板、解压大文件之后会突然抬起来，看着像泄漏。
// 把可回收的缓存单独标出来，用户才能判断「要不要动手」——
// 缓存高不用管，已用高才要查。
//
// 口径与 free(1) 完全对齐：已用 = 总量 - MemAvailable，可回收 = 可用 - 空闲，
// 空闲 = MemFree，三档之和正好是总量。free 的 used 把「冷缓存」算成占用
// （htop 不算），差额在浮层里单列，不作解释；这也是面板最常被拿来对照的数。
// 内存水位：决定进度条与图例色点的颜色档位（图例必须跟着条走，
// 否则会出现「条是红的、图例圆点还是靛蓝」这种自相矛盾的画面）。
function memLevel(s) {
  const usedPct = pct(numv(s.mem_used), numv(s.mem_total));
  return usedPct >= 90 ? "crit" : usedPct >= 75 ? "warn" : "";
}

function memLegend(s) {
  const total = numv(s.mem_total);
  const used = numv(s.mem_used);
  const cache = numv(s.mem_cache);
  if (total <= 0) return "—";
  const free = typeof s.mem_free === "number" ? numv(s.mem_free) : Math.max(0, total - used - cache);
  const level = memLevel(s);
  const item = (cls, text) => el("span", { class: "lg-item" }, [
    el("i", { class: "lg-dot " + cls }), el("span", { text }),
  ]);
  const items = [item("used " + level, "已用 " + fmtBytes(used))];
  // 可回收 = 可用 - 空闲：内核认为内存一紧就能丢掉的那部分页缓存
  if (cache > 0) items.push(item("cache", "可回收 " + fmtBytes(cache)));
  items.push(item("free", "空闲 " + fmtBytes(free)));
  items.push(el("span", { class: "lg-total", text: (s.container ? "限额 " : "共 ") + fmtBytes(total) }));
  return el("div", { class: "d legend" }, items);
}

// 内存进度条的两段：已用（按水位变色）+ 可回收缓存（中性灰）。
// 返回数组时 bar() 走分段渲染，剩余部分就是空闲。
function memBars(s) {
  const total = numv(s.mem_total);
  const used = numv(s.mem_used);
  const cache = numv(s.mem_cache);
  if (total <= 0) return 0; // 没有数据时退回普通空进度条
  const level = memLevel(s);
  return [
    {
      pct: pct(used, total),
      cls: "used" + (level ? " " + level : ""),
      title: "已用 " + fmtBytes(used) + " / 共 " + fmtBytes(total) + "（与 free 的 used 一致）",
    },
    { pct: pct(cache, total), cls: "cache", title: "可回收缓存 " + fmtBytes(cache) + "（内存吃紧时内核会先丢掉这部分）" },
  ];
}

function renderOverviewView(root) {
  // 当前视图代次：异步回调回来时若已经切页，就别再动这份 DOM
  const gen = state.gen;
  const alive = () => gen === state.gen;

  const banner = el("div", { class: "banner", text: "", style: "display:none" });
  // 先摆骨架：请求再慢也看得到卡片与表头，不会是一片空白
  const grid = el("div", { class: "grid stat-grid" }, [
    statSkeleton("CPU", true), statSkeleton("内存", true), statSkeleton("磁盘", true), statSkeleton("面板占用", false),
  ]);
  let loaded = false;
  const infoBody = el("tbody", {}, [tableNoticeRow("读取中…", 2)]);
  const sysBody = el("tbody", {}, [tableNoticeRow("读取中…", 2)]);
  const status = el("div", { class: "msg" });

  root.replaceChildren(
    banner,
    grid,
    // 面板信息与系统环境并排：两块都是键值表，条目数接近，
    // 单列铺开会在 1440 以上的屏幕上留出一大片空白。
    el("div", { class: "grid g2 overview-meta" }, [
      el("div", { class: "card section" }, [el("h2", { text: "面板信息" }), el("table", {}, [infoBody])]),
      el("div", { class: "card section" }, [el("h2", { text: "系统环境" }), el("table", {}, [sysBody])]),
    ]),
    status,
  );

  const num = (v) => (typeof v === "number" && isFinite(v) ? v : 0);

  // 本地时间的秒针。切页后 alive() 变假，下一拍自己停掉。
  let clockTimer = null;

  // 主机信息基本不变，只取一次；资源指标才需要轮询
  const loadHost = async () => {
    try {
      const d = await api("GET", "/api/v1/system/info");
      if (!alive()) return;
      const o = d.os || {};
      const tzName = d.timezone || "-";
      const hasOffset = typeof d.tz_offset_sec === "number";
      // Windows 开发环境下 time.Local 的名字就是 "Local"，没有参考价值，
      // 这时只显示 UTC 偏移。
      const tzText = !hasOffset ? tzName
        : (tzName === "-" || tzName === "Local" ? fmtUTCOffset(d.tz_offset_sec)
          : tzName + "（" + fmtUTCOffset(d.tz_offset_sec) + "）");
      // 服务器时区偏移（秒）。拿不到时退回浏览器偏移，至少不会算出离谱的时间。
      const srvOff = hasOffset ? d.tz_offset_sec : -new Date().getTimezoneOffset() * 60;
      // 与浏览器时区的差：负数是服务器更早，正数是更晚。差值不足 1 分钟就当同一时区，
      // 不值得单独占一行行。
      const offDiff = srvOff - (-new Date().getTimezoneOffset() * 60);
      const offDiffers = Math.abs(offDiff) >= 60;

      // 服务器时间每秒走一格：用「服务器时刻 - 本机时刻」的差值校正，并按
      // 服务器时区换算墙钟（见 serverWall）。整张表里服务器时刻只写一处，
      // 免得两行写着同一个数还互相对不上。
      const tzNow = el("span", { class: "tz-now mono" });
      const rows = [
        ["主机名", o.hostname],
        ["发行版", o.distro],
        ["内核", o.kernel],
        ["架构", o.arch],
        ["CPU 核数", o.cpu_cores ? String(o.cpu_cores) : "-"],
        ["运行环境", d.cgroup ? "cgroup " + d.cgroup : "-"],
      ];
      sysBody.replaceChildren.apply(sysBody, rows.map(([k, v]) =>
        el("tr", {}, [el("th", { text: k }), el("td", { class: "mono", text: String(v || "-") })])));

      // 时区行：名字 + 偏移 + 服务器现在几点（带日期，日志时间戳直接对着看）。
      const tzCell = el("td", {}, [el("span", { class: "mono", text: tzText }), tzNow]);
      sysBody.appendChild(el("tr", {}, [el("th", { text: "时区" }), tzCell]));

      // 时差单独一行：服务器比你快多少 / 慢多少，后面跟本机此刻的钟作参照。
      // 同一时区就没什么可说的，这一行不插。
      const diffMine = offDiffers ? el("span", { class: "tz-mine" }) : null;
      if (offDiffers) {
        const diffCell = el("td", { class: "mono", text: fmtOffsetDiff(offDiff) });
        diffCell.appendChild(diffMine);
        sysBody.appendChild(el("tr", {}, [el("th", { text: "与你的时差" }), diffCell]));
      }

      if (typeof d.unix === "number" && d.unix > 0) {
        const drift = d.unix * 1000 - Date.now();
        const tick = () => {
          if (!alive()) { clearInterval(clockTimer); return; }
          const w = serverWall(drift, srvOff);
          tzNow.textContent = "现在 " + w.date + " " + w.time;
          if (offDiffers) diffMine.textContent = "你的本地 " + fmtHMSText(new Date());
        };
        tick();
        if (clockTimer) clearInterval(clockTimer);
        clockTimer = setInterval(tick, 1000);
      } else if (d.local_time) {
        tzNow.textContent = "现在 " + d.local_time;
        if (offDiffers) diffMine.textContent = "你的本地 " + fmtHMSText(new Date());
      } else {
        tzNow.textContent = "-";
      }
    } catch (e) {
      if (!alive() || isCancel(e)) return;
      if (e.status === 401) { renderLogin("会话已失效，请重新登录"); return; }
      sysBody.replaceChildren(tableNoticeRow("系统信息读取失败：" + e.message + " ", 2,
        el("button", { class: "ghost", text: "重试", onclick: () => loadHost() })));
    }
  };

  const refresh = async () => {
    try {
      const data = await api("GET", "/api/v1/system/stat");
      if (!alive()) return;
      const s = data.metrics || {};
      memSnap = s; // 内存浮层用它渲染「已用」的构成
      loaded = true;
      // 有没有读数看 cpu_ready，不看 cpu_pct 的真假值：
      // 空闲机器算出来就是 0%，以前会被当成「没数据」画成一条杠。
      const cpuReady = s.cpu_ready !== false;
      const cpuPct = num(s.cpu_pct);
      grid.replaceChildren(
        statCard("CPU", cpuReady ? cpuPct.toFixed(1) + "%" : "—",
          (s.container ? "宿主负载 " : "负载 ") + num(s.load1).toFixed(2) + " / " + num(s.load5).toFixed(2) + " / " + num(s.load15).toFixed(2),
          cpuReady ? Math.round(cpuPct) : 0, "cpu"),
        statCard("内存", fmtBytes(s.mem_used), memLegend(s), memBars(s), "mem"),
        statCard("磁盘", fmtBytes(s.disk_used), "共 " + fmtBytes(s.disk_total), pct(s.disk_used, s.disk_total), "disk"),
        statCard("面板占用", fmtBytes(s.panel_rss), num(s.goroutines) + " goroutines"),
      );

      if (!s.supported) {
        banner.style.display = "block";
        banner.textContent = "当前系统不是 Linux，系统指标不可用（仅用于本地开发调试）。";
      }

      const up = num(s.uptime_sec);
      const rows = [
        ["面板端口", data.listen],
        ["监听范围", data.loopback ? "仅本机（安全）" : "对外网开放"],
        ["数据目录", data.data_dir],
        ["数据库", data.db_path],
        ["审计条数", String(data.audit_count)],
        ["版本", data.version],
        // 别写成「已扣可回收缓存」：宿主机口径的已用是 `总量 - MemAvailable`，
        // 而 MemAvailable 只把内核判定收得回的那部分缓存算进去，剩下的页缓存
        // （浮层里的「页缓存（未计入可用）」）仍留在已用里，说「已扣」会让人以为
        // 缓存全扣干净了。cgroup 口径才是真减了文件页，两种得分开写。
        //
        // 也别写成公式：这一格在 960 下只有 248px，而这里的单元格带
        // `overflow-wrap: anywhere`（连 nbsp 都会断开），「总量 - MemAvailable」
        // 必然被劈成两行。说清「缓存已算进可用」即可，公式在悬停浮层里有。
        ["采集口径", s.container ? "cgroup 限额（已扣可回收文件页）" : "宿主机 /proc（可回收缓存计入可用）"],
        ["运行时长", Math.floor(up / 3600) + " 小时 " + Math.floor((up % 3600) / 60) + " 分"],
      ];
      infoBody.replaceChildren.apply(infoBody, rows.map(([k, v]) =>
        el("tr", {}, [el("th", { text: k }), el("td", { class: "mono", text: String(v === undefined || v === null || v === "" ? "-" : v) })])));
      status.className = "msg";
      status.replaceChildren();
    } catch (err) {
      if (!alive() || isCancel(err)) return;
      if (err.status === 401) { renderLogin("会话已失效，请重新登录"); return; }
      // 出错也要给出可操作的东西，而不是留着空卡片
      // 两个位置各要一个按钮：同一个节点 append 到第二处会从第一处移走
      const retryBtn = () => el("button", { class: "ghost", text: "立即重试", onclick: () => refresh() });
      // 首次就没拿到数据：把「加载中」换成明确的失败态，
      // 否则一直转着，看起来像卡死。已有数据则保留，避免轮询抖一下就把表清空。
      if (!loaded) {
        grid.replaceChildren(
          statCard("CPU", "—", "读取失败", 0),
          statCard("内存", "—", "读取失败", 0),
          statCard("磁盘", "—", "读取失败", 0),
          statCard("面板占用", "—", "读取失败"),
        );
        infoBody.replaceChildren(tableNoticeRow("面板信息读取失败 ", 2, retryBtn()));
      }
      status.className = "msg err";
      status.replaceChildren(
        el("span", { text: "指标读取失败：" + err.message + " " }),
        retryBtn(),
      );
    }
  };

  // 定时器同步挂上：若等 refresh() 的 await 回来再赋值，
  // 用户在这期间切页会导致 clearInterval 落空，留下一个野轮询。
  loadHost();
  refresh();
  state.timer = setInterval(() => { if (alive()) refresh(); }, 3000);

  // 浏览器会把后台标签页的定时器节流到每分钟一次甚至冻结，
  // 切回标签页时立刻补一次，避免看到几分钟前的数字。
  const onVisible = () => {
    if (document.visibilityState === "visible" && alive()) refresh();
  };
  document.addEventListener("visibilitychange", onVisible);
  state.cleanup = () => document.removeEventListener("visibilitychange", onVisible);
}

// ---------- 代理 ----------

function renderProxyView(root) {
  const banner = el("div", { class: "banner", text: "", style: "display:none" });
  const statusLine = el("div", { class: "row wrap" });
  const hostInput = el("input", { placeholder: "服务器公网 IP 或域名", style: "max-width:280px" });
  const hostMsg = el("div", { class: "msg" });
  const list = el("div", {});
  const err = el("div", { class: "msg err" });

  root.replaceChildren(
    banner,
    el("div", { class: "card" }, [
      el("div", { class: "card-head" }, [
        el("h2", { text: "Xray 状态" }),
        el("div", { class: "row" }, [
          el("button", { class: "ghost", text: "重新下发配置", onclick: () => applyConfig(root) }),
          el("button", { class: "ghost", text: "刷新流量", onclick: () => collectTraffic(root) }),
        ]),
      ]),
      statusLine,
    ]),
    el("div", { class: "card section" }, [
      el("h2", { text: "分享链接地址" }),
      el("p", { class: "sub", text: "客户端连接用的公网地址。默认取当前访问域名，VPS 上建议填真实 IP 或域名。地址后面不用带面板端口——链接里的端口取入站自己的；只有 NAT / 端口映射的机器才要写端口，例如 1.2.3.4:30986。" }),
      el("div", { class: "row wrap" }, [
        hostInput,
        el("button", { class: "ghost", text: "保存", onclick: async () => {
          hostMsg.className = "msg";
          hostMsg.textContent = "保存中…";
          try {
            const r = await api("PUT", "/api/v1/proxies/preferences", { public_host: hostInput.value.trim() });
            hostMsg.className = "msg ok";
            hostMsg.textContent = "已保存：" + r.host;
            if (window.__proxyRefresh) window.__proxyRefresh();
          } catch (e) {
            hostMsg.className = "msg err";
            hostMsg.textContent = e.message;
          }
        } }),
      ]),
      hostMsg,
    ]),
    el("div", { class: "section card" }, [
      el("div", { class: "card-head" }, [
        el("h2", { text: "入站" }),
        el("button", { class: "ghost", text: "+ 新建入站", onclick: () => inboundForm(null) }),
      ]),
      list,
    ]),
    err,
  );

  const refresh = async () => {
    try {
      const data = await api("GET", "/api/v1/proxies");
      state.proxies = data;
      paintStatus(statusLine, data.status, banner);
      if (document.activeElement !== hostInput) hostInput.value = data.host || "";
      paintInbounds(list, data);
      err.textContent = "";
    } catch (e) {
      if (e.status === 401) { renderLogin("会话已失效，请重新登录"); return; }
      err.textContent = e.message;
    }
  };

  window.__proxyRefresh = refresh;
  refresh();
  state.timer = setInterval(refresh, 5000);
}

function paintStatus(box, st, banner) {
  if (!st.available) {
    banner.style.display = "block";
    banner.textContent = "未安装 Xray：代理功能不可用。安装后重启面板即可（或在配置文件里指定 xray_bin）。";
    box.replaceChildren(badge("不可用", "warn"));
    return;
  }
  banner.style.display = st.running ? "none" : "block";
  if (!st.running) banner.textContent = "Xray 未运行：" + (st.last_error || "点击「重新下发配置」尝试启动");

  const up = st.uptime_sec || 0;
  box.replaceChildren(
    badge(st.running ? "运行中" : "已停止", st.running ? "ok" : "warn"),
    el("span", { class: "mono", text: "PID " + (st.pid || "-") }),
    el("span", { class: "mono", text: "运行 " + Math.floor(up / 3600) + "h" + Math.floor((up % 3600) / 60) + "m" }),
    el("span", { class: "mono", text: st.version ? st.version.split(" ").slice(0, 2).join(" ") : "" }),
    el("span", { class: "mono", text: "API :" + st.api_port }),
  );
}

function paintInbounds(root, data) {
  if (!data.inbounds.length) {
    root.replaceChildren(el("p", { class: "sub", text: "还没有入站。点击右上角「新建入站」开始。" }));
    return;
  }
  root.replaceChildren.apply(root, data.inbounds.map((ib) => inboundCard(ib, data)));
}

// ---------- 用户相关的展示小件 ----------

function fmtDate(d) {
  if (!(d instanceof Date) || isNaN(d.getTime())) return "—";
  const p = (n) => String(n).padStart(2, "0");
  return d.getFullYear() + "-" + p(d.getMonth() + 1) + "-" + p(d.getDate());
}

// 到期日不能只显示一个 - 号：用户最常问的就是「还剩几天」。
// 这里同时给日期和剩余天数，过期用红色划掉，快到期用琥珀色。
function expiryCell(ts, tag) {
  const td = el("td", { class: "expiry" });
  if (!ts) {
    td.appendChild(el("span", { class: "when", text: "永久" }));
    return td;
  }
  const d = new Date(ts);
  if (isNaN(d.getTime())) {
    td.appendChild(el("span", { class: "when", text: "—" }));
    return td;
  }
  const days = Math.ceil((d.getTime() - Date.now()) / 86400000);
  const left = days < 0 ? "已过期 " + (-days) + " 天" : days === 0 ? "今天到期" : "剩 " + days + " 天";
  if (days < 0) td.className = "expiry expired";
  else if (days <= 7) td.className = "expiry soon";
  td.appendChild(el("span", { class: "when", text: fmtDate(d) }));
  td.appendChild(el("span", { class: "left", text: left }));
  if (tag) td.title = tag;
  return td;
}

// active 已经把「停用 / 过期 / 超额」三种情况都算进去了，但用户需要知道
// 具体是哪一种，否则一排「受限」等于没说。
function statusBadge(c) {
  if (!c.enabled) return badge("已停用", "warn");
  if (c.expires_at && new Date(c.expires_at).getTime() < Date.now()) return badge("已过期", "err");
  if (c.total_bytes > 0 && c.up + c.down >= c.total_bytes) return badge("已超额", "err");
  return c.active ? badge("正常", "ok") : badge("受限", "warn");
}

// 上一次清零的说明。面板里能清流量的只有两处（自然月结算、手动重置），
// 「已用流量突然变 0」必须能在这一行自己解释清楚，而不是让人去翻日志。
function resetHint(c) {
  if (!c.last_reset_at) return "";
  const d = new Date(c.last_reset_at * 1000);
  const pad = (n) => String(n).padStart(2, "0");
  const when = pad(d.getMonth() + 1) + "-" + pad(d.getDate());
  const kind = c.last_reset_kind === "manual" ? "手动清零" : "自然月清零";
  return when + " " + kind + (c.last_reset_bytes > 0 ? " " + fmtBytes(c.last_reset_bytes) : "");
}

function usedCell(c) {
  const up = c.up || 0;
  const down = c.down || 0;
  const used = fmtBytes(up + down);
  const td = el("td", { class: "mono", text: c.total_bytes > 0 ? used + " / " + fmtBytes(c.total_bytes) : used });
  // 「按月」和「一次性」必须一眼能分：同样是 0 / 200 GB，一个会回血，
  // 一个用完就断，用户被断线时的第一反应完全不同。
  if (c.cycle === "monthly") {
    td.appendChild(el("span", { class: "cycle-tag", text: "按月" }));
    if (c.cycle_reset_at) {
      td.title = "每月 1 号清零 · 下次重置 " + fmtDate(new Date(c.cycle_reset_at));
    }
  } else if (c.total_bytes > 0) {
    td.title = "一次性配额，用完为止，不会按月恢复";
  }
  // 上传 / 下载拆开列：不少服务商按双向计费，对账单时得能拿这两个数自己核。
  // 上面的合计数就是 up + down，与 statusBadge 判「已超额」用的是同一个口径。
  const split = trafficSplit(c);
  td.appendChild(split);
  const hint = resetHint(c);
  if (hint) {
    td.appendChild(el("div", { class: "hint pkg-sub", text: "上次 " + hint, title: "上次清零：" + hint }));
    td.title = (td.title ? td.title + " · " : "") + "上次清零：" + hint;
  }
  return td;
}

// trafficSplit 给「已用流量」补一行上传 / 下载明细。
// 合计与 quota 判定都按双向（up + down）算，这里把两个方向摊开，
// 避免只看一个总数时误以为是单向用量。
function trafficSplit(c) {
  const up = c.up || 0;
  const down = c.down || 0;
  // fmtBytes(0) 是 "0"，明细里补成 "0 B"，两个方向并排时不至于看起来像缺了单位
  const b = (n) => (n > 0 ? fmtBytes(n) : "0 B");
  // 每个方向各自 nowrap：列窄时只允许在「 · 」处折行，
  // 不能让「204.8」和「MB」被拆到两行（数字和单位必须是一个整体）。
  const line = el("div", { class: "hint mono traffic-split" }, [
    el("span", { text: "上传 " + b(up) }),
    el("span", { class: "sep", text: " · " }),
    el("span", { text: "下载 " + b(down) }),
  ]);
  line.title = "配额按上传 + 下载（双向）合计：上传 " + b(up) + "，下载 " + b(down);
  return line;
}

function inboundCard(ib, data) {
  const meta = [
    ib.protocol.toUpperCase(),
    ib.network,
    ib.security === "none" ? "无加密" : ib.security.toUpperCase(),
  ].join(" · ");

  const rows = ib.clients.map((c) => {
    const quota = c.total_bytes > 0
      ? fmtBytes(c.up + c.down) + " / " + fmtBytes(c.total_bytes)
      : fmtBytes(c.up + c.down);
    const quotaCell = el("td", { class: "mono", text: quota });
    if (c.cycle === "monthly") {
      quotaCell.appendChild(el("span", { class: "cycle-tag", text: "按月" }));
    }
    quotaCell.appendChild(trafficSplit(c));
    const lastReset = resetHint(c);
    if (lastReset) quotaCell.title = "上次清零：" + lastReset;
    const actions = el("div", { class: "row" }, [
      el("button", { class: "link", text: "链接", onclick: () => showLink(c) }),
      el("button", { class: "link", text: "编辑", onclick: () => clientForm(ib, c) }),
      el("button", { class: "link", text: c.enabled ? "禁用" : "启用", onclick: () => toggleClient(c) }),
      el("button", { class: "link danger", text: "删除", onclick: () => removeClient(c) }),
    ]);
    return el("tr", {}, [
      el("td", {}, [
        el("div", { text: c.email }),
        el("div", { class: "mono muted", text: c.secret.slice(0, 18) + (c.secret.length > 18 ? "…" : "") }),
      ]),
      quotaCell,
      expiryCell(c.expires_at),
      el("td", {}, [statusBadge(c)]),
      el("td", { class: "right" }, [actions]),
    ]);
  });

  const table = el("table", { class: "clients" }, [
    el("thead", {}, [el("tr", {}, [
      el("th", { text: "用户" }),
      el("th", { text: "已用流量", title: "上传 + 下载（双向）合计；下行一栏的数字是各自方向的用量" }),
      el("th", { text: "到期" }),
      el("th", { text: "状态" }), el("th", { text: "" }),
    ])]),
    el("tbody", {}, rows.length ? rows : [el("tr", {}, [el("td", { colspan: "5", class: "muted", text: "暂无用户" })])]),
  ]);

  const detail = ib.security === "reality"
    ? "SNI " + (ib.options.server_names || []).join(", ") + " · 目标 " + (ib.options.dest || "-")
    : ib.security === "tls"
      ? "证书 " + (ib.options.cert_file || "-")
      : ib.network === "ws" ? "路径 " + (ib.options.ws_path || "/") : "";

  return el("div", { class: "inbound" }, [
    el("div", { class: "inbound-head" }, [
      el("div", {}, [
        el("div", { class: "row" }, [
          el("strong", { text: ib.remark || ib.tag }),
          badge(meta, "plain"),
          ib.enabled ? null : badge("已停用", "warn"),
        ]),
        el("div", {
          class: "mono muted",
          text: (() => {
            // 入站自己的对外端口优先，其次是设置里的全局端口
            const pub = ib.public_port > 0 ? ib.public_port : (data.public_port || 0);
            return (pub > 0 ? ":" + ib.port + " → 公网 " + pub : ":" + ib.port)
              + "  " + detail + "  流量 ↑" + fmtBytes(ib.up) + " ↓" + fmtBytes(ib.down);
          })(),
        }),
      ]),
      el("div", { class: "row actions-inline" }, [
        el("button", { class: "ghost", text: "编辑", onclick: () => inboundForm(ib) }),
        el("button", { class: "ghost", text: "复制链接", onclick: (ev) => copyInboundLink(ib, ev.target) }),
        el("button", { class: "ghost", text: "+ 用户", onclick: () => clientForm(ib, null) }),
        el("button", { class: "ghost", text: ib.enabled ? "停用" : "启用", onclick: () => toggleInbound(ib) }),
        el("div", { class: "tool-divider" }),
        el("button", { class: "ghost danger", text: "删除", onclick: () => removeInbound(ib) }),
      ]),
    ]),
    table,
  ]);
}

// 复制文本。面板一般是 http://IP:端口 打开的，navigator.clipboard 在
// 非安全上下文里根本不存在，所以老办法 execCommand 才是主路径。
async function copyText(text) {
  if (!text) return false;
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch (_) { /* 落到下面 */ }
  const ta = el("textarea", { text: text });
  ta.style.position = "fixed";
  ta.style.top = "-1000px";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try { ok = document.execCommand("copy"); } catch (_) { ok = false; }
  ta.remove();
  return ok;
}

function copyWithFeedback(btn, text, doneText) {
  copyText(text).then((ok) => {
    const old = btn.textContent;
    btn.textContent = ok ? (doneText || "已复制") : "复制失败";
    setTimeout(() => { btn.textContent = old; }, 2000);
  });
}

async function copyInboundLink(ib, btn) {
  const list = ib.clients || [];
  const c = list.find((x) => x.enabled) || list[0];
  if (!c) {
    alert("这个入站还没有用户，先点「+ 用户」创建一个。");
    return;
  }
  if (!c.link) {
    alert("还没填服务器公网地址，无法生成链接。请在上方「公网地址」里填 IP 或域名后保存；NAT 机器要写 IP:对外端口。");
    return;
  }
  copyWithFeedback(btn, c.link, "已复制连接");
}

function showLink(client) {
  const link = client.link || "";
  const box = el("div", {}, [
    el("p", { class: "sub", text: "把链接导入客户端，或用手机扫码。" }),
    el("textarea", { class: "link-box", rows: "4", readonly: true, text: link }),
    el("div", { class: "row", style: "margin-top:12px" }, [
      el("button", { class: "ghost", text: "复制链接", onclick: (ev) => copyWithFeedback(ev.target, link, "已复制") }),
    ]),
    el("div", { class: "qr" }, [
      el("img", { src: pvURL("/api/v1/proxies/clients/" + client.id + "/qr"), alt: "二维码", width: "240", height: "240" }),
    ]),
  ]);
  if (!link) {
    box.insertBefore(el("div", { class: "msg err", text: "尚未配置公网地址，无法生成链接。" }), box.firstChild);
  }
  modal(client.email + " 的连接信息", [box]);
}

async function applyConfig(root) {
  try {
    const r = await api("POST", "/api/v1/proxies/apply", {});
    const a = r;
    if (a.ok) {
      modal("配置已下发", [el("p", { class: "mono", text: a.message })]);
      if (window.__proxyRefresh) window.__proxyRefresh();
    } else {
      modal("下发失败", [
        el("p", { class: "msg err", text: a.message }),
        el("pre", { class: "log", text: a.output || "" }),
      ]);
    }
  } catch (e) {
    modal("下发失败", [el("p", { class: "msg err", text: e.message })]);
  }
}

async function collectTraffic(root) {
  try {
    await api("POST", "/api/v1/proxies/traffic/collect", {});
    if (window.__proxyRefresh) window.__proxyRefresh();
  } catch (e) {
    modal("刷新失败", [el("p", { class: "msg err", text: e.message })]);
  }
}

function field(label, node, hint) {
  return el("div", { class: "field" }, [
    el("label", { text: label }),
    node,
    hint ? el("div", { class: "hint", text: hint }) : null,
  ]);
}

function select(options, value) {
  const s = el("select", {});
  options.forEach((o) => {
    const val = Array.isArray(o) ? o[0] : o;
    const label = Array.isArray(o) ? o[1] : o;
    const opt = el("option", { value: val, text: label });
    if (val === value) opt.selected = true;
    s.appendChild(opt);
  });
  return s;
}

// 端口随机：20xxx–59xxx，避开常见服务与面板自身端口段，撞了后端会提示
function randomPort() {
  return 20000 + Math.floor(Math.random() * 40000);
}

function inboundForm(existing) {
  const o = (existing && existing.options) || {};
  const protocol = select(["vless", "vmess", "trojan", "shadowsocks"], existing ? existing.protocol : "vless");
  const network = select(["tcp", "ws", "grpc"], existing ? existing.network : "tcp");
  const security = select(["none", "tls", "reality"], existing ? existing.security : "reality");
  const listen = el("input", { value: existing ? (existing.listen || "0.0.0.0") : "0.0.0.0" });
  const port = el("input", {
    type: "number", min: "1", max: "65535", style: "flex:1;min-width:0",
    value: String(existing ? existing.port : randomPort()),
  });
  const portRoll = el("button", {
    class: "ghost", text: "随机", style: "flex:0 0 auto",
    onclick: () => { port.value = String(randomPort()); },
  });
  const publicPort = el("input", {
    type: "number", min: "1", max: "65535",
    value: existing && existing.public_port ? String(existing.public_port) : "",
    placeholder: "留空 = 与监听端口相同",
  });
  const remark = el("input", { placeholder: "例如：东京节点", value: existing ? (existing.remark || "") : "" });
  const dest = el("input", { value: o.dest || "www.cloudflare.com:443", placeholder: "REALITY 伪装目标 host:port" });
  const sni = el("input", {
    value: (o.server_names && o.server_names.length ? o.server_names.join(", ") : "www.cloudflare.com"),
    placeholder: "serverNames，多个用逗号分隔",
  });
  const wsPath = el("input", { value: o.ws_path || "/", placeholder: "WebSocket 路径" });
  const certFile = el("input", { value: o.cert_file || "", placeholder: "/etc/ssl/fullchain.pem" });
  const keyFile = el("input", { value: o.key_file || "", placeholder: "/etc/ssl/privkey.pem" });
  const ssMethod = select([
    "2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm", "2022-blake3-chacha20-poly1305",
  ], o.method || "2022-blake3-aes-128-gcm");
  const msg = el("div", { class: "msg" });

  const realityBox = el("div", {}, [
    field("伪装目标（dest）", dest, "建议用大站 443，且目标站支持 TLS1.3；只填域名会自动补 :443"),
    field("SNI / serverNames", sni, "必须与目标站同域，客户端靠它伪装"),
    el("div", { class: "hint", text: "私钥、公钥、shortId 都由服务端自动生成，不用填，公钥会自动写进分享链接。流控 xtls-rprx-vision 只在 TCP 上生效，创建用户时会自动带上；gRPC 不支持流控，留空即可。" }),
  ]);
  const tlsBox = el("div", {}, [field("证书路径", certFile), field("私钥路径", keyFile)]);
  const wsBox = el("div", {}, [field("WebSocket 路径", wsPath)]);
  const ssBox = el("div", {}, [field("加密方式", ssMethod, "2022 系列支持多用户，密钥自动生成")]);

  const syncVisible = () => {
    realityBox.style.display = security.value === "reality" ? "block" : "none";
    tlsBox.style.display = security.value === "tls" ? "block" : "none";
    wsBox.style.display = network.value === "ws" && protocol.value !== "shadowsocks" ? "block" : "none";
    ssBox.style.display = protocol.value === "shadowsocks" ? "block" : "none";
    // SS 只能是 tcp + none
    if (protocol.value === "shadowsocks") {
      network.value = "tcp";
      security.value = "none";
      network.disabled = true;
      security.disabled = true;
    } else {
      network.disabled = false;
      security.disabled = false;
    }
    if (protocol.value !== "vless" && security.value === "reality") security.value = "none";
  };
  [protocol, network, security].forEach((s) => s.addEventListener("change", syncVisible));
  syncVisible();

  const submit = el("button", { text: existing ? "保存" : "创建入站", onclick: async () => {
    submit.disabled = true;
    msg.className = "msg";
    msg.textContent = existing ? "保存中…" : "创建中…";
    const options = {};
    if (security.value === "reality") {
      options.dest = dest.value.trim();
      options.server_names = sni.value.split(",").map((s) => s.trim()).filter(Boolean);
    }
    if (security.value === "tls") {
      options.cert_file = certFile.value.trim();
      options.key_file = keyFile.value.trim();
    }
    if (network.value === "ws") options.ws_path = wsPath.value.trim() || "/";
    if (protocol.value === "shadowsocks") options.method = ssMethod.value;

    try {
      const body = {
        remark: remark.value.trim(),
        protocol: protocol.value,
        listen: listen.value.trim(),
        port: parseInt(port.value, 10),
        public_port: parseInt(publicPort.value, 10) || 0,
        network: network.value,
        security: security.value,
        options,
      };
      const r = existing
        ? await api("PATCH", "/api/v1/proxies/inbounds/" + existing.id, body)
        : await api("POST", "/api/v1/proxies/inbounds", body);
      const a = r.apply;
      if (a && !a.ok) {
        msg.className = "msg err";
        msg.textContent = "已保存但下发失败：" + a.message;
        submit.disabled = false;
        return;
      }
      closeModal();
      if (window.__proxyRefresh) window.__proxyRefresh();
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
      submit.disabled = false;
    }
  } });

  const m = modal(existing ? "编辑入站" : "新建入站", [
    field("备注", remark, "只影响显示与分享链接里的备注名"),
    field("协议", protocol),
    el("div", { class: "row" }, [
      field("监听地址", listen, "0.0.0.0 = IPv4 + IPv6 同时监听"),
      field("端口", el("div", { class: "row", style: "gap:6px" }, [port, portRoll]), "默认随机，被占用会提示换一个"),
    ]),
    field("对外端口", publicPort,
      "只有 NAT / 端口映射的机器才要填：商家把公网 30986 转发到容器内 47736 时填 30986。独立 IP 或走 IPv6 时留空——填了会把错误端口写进分享链接。"),
    field("传输方式", network, "REALITY 选 tcp 或 grpc；ws 一般配合 CDN"),
    wsBox,
    field("安全类型", security, "reality 不需要证书，也最省事"),
    realityBox,
    tlsBox,
    ssBox,
    submit,
    msg,
  ]);
  function closeModal() { m.close(); }
}

function clientForm(ib, existing) {
  const isEdit = !!existing;
  const email = el("input", {
    value: isEdit ? existing.email : "",
    placeholder: "用户标识，例如 alice",
  });
  const quota = el("input", {
    type: "number", min: "0", step: "0.1",
    value: isEdit && existing.total_bytes > 0
      ? String(Math.round(existing.total_bytes / 1073741824 * 100) / 100)
      : "",
    placeholder: "0 表示不限",
  });
  const expiry = el("input", { type: "date" });
  const cycle = select([
    ["none", "一次性（用完为止）"],
    ["monthly", "每月 1 号重置"],
  ], isEdit ? (existing.cycle || "none") : "none");
  const forever = el("input", { type: "checkbox" });
  const enabled = el("input", { type: "checkbox" });

  if (isEdit && existing.expires_at) {
    const d = new Date(existing.expires_at);
    if (!isNaN(d.getTime())) expiry.value = fmtDate(d);
  }
  forever.checked = !(isEdit && existing.expires_at);
  enabled.checked = isEdit ? !!existing.enabled : true;

  const syncForever = () => {
    expiry.disabled = forever.checked;
    if (forever.checked) expiry.value = "";
  };
  forever.addEventListener("change", syncForever);
  syncForever();

  const msg = el("div", { class: "msg" });

  const submit = el("button", { text: isEdit ? "保存" : "创建用户", onclick: async () => {
    if (!forever.checked && !expiry.value) {
      msg.className = "msg err";
      msg.textContent = "请选择到期日期，或勾选「永久有效」";
      return;
    }
    submit.disabled = true;
    msg.className = "msg";
    msg.textContent = isEdit ? "保存中…" : "创建中…";

    const body = {
      email: email.value.trim(),
      total_bytes: 0,
      enabled: enabled.checked,
      cycle: cycle.value,
    };
    const gb = parseFloat(quota.value);
    if (!isNaN(gb) && gb > 0) body.total_bytes = Math.round(gb * 1024 * 1024 * 1024);
    if (!forever.checked && expiry.value) {
      body.expires_at = new Date(expiry.value + "T23:59:59").toISOString();
    } else if (isEdit) {
      body.clear_expiry = true;
    }

    try {
      const url = isEdit
        ? "/api/v1/proxies/clients/" + existing.id
        : "/api/v1/proxies/inbounds/" + ib.id + "/clients";
      const r = await api(isEdit ? "PATCH" : "POST", url, body);
      const a = r && r.apply;
      if (a && !a.ok) {
        msg.className = "msg err";
        msg.textContent = "已保存但下发失败：" + a.message;
        submit.disabled = false;
        return;
      }
      m.close();
      if (window.__proxyRefresh) window.__proxyRefresh();
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
      submit.disabled = false;
    }
  } });

  const resetTraffic = isEdit ? el("button", { class: "ghost", text: "重置已用流量", onclick: async () => {
    if (!confirm("把 " + existing.email + " 的上下行流量清零？配额与到期时间不变。")) return;
    try {
      await api("POST", "/api/v1/proxies/clients/" + existing.id + "/reset", {});
      msg.className = "msg ok";
      msg.textContent = "已清零";
      if (window.__proxyRefresh) window.__proxyRefresh();
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  } }) : null;

  const title = isEdit
    ? "编辑用户 · " + existing.email
    : "为 " + (ib.remark || ib.tag) + " 添加用户";
  const m = modal(title, [
    field("用户标识", email, "全局唯一；Xray 用它区分流量归属"),
    el("div", { class: "row" }, [
      field("流量配额（GB）", quota, "留空或 0 表示不限"),
      field("流量周期", cycle, "每月 1 号 00:00 清零"),
    ]),
    field("到期日期", el("div", { class: "row", style: "gap:12px" }, [
      expiry,
      el("label", { class: "check-inline" }, [forever, el("span", { text: "永久有效" })]),
    ]), "到期后 Xray 拒绝握手，可随时改"),
    el("label", { class: "row", style: "margin-top:4px" }, [enabled, el("span", { text: "启用该用户" })]),
    el("div", { class: "actions" }, [submit, resetTraffic]),
    isEdit && resetHint(existing)
      ? el("div", {
        class: "hint",
        // 合计用等号摊开成两个方向：重置前想估算重来一次的额度，得知道
        // 用量是「下载为主」还是「上传为主」，光看一个总数看不出来。
        text: "上次清零：" + resetHint(existing) + "（现在 "
          + fmtBytes(existing.up + existing.down)
          + " = 上传 " + fmtBytes(existing.up) + " + 下载 " + fmtBytes(existing.down) + "）",
      })
      : null,
    msg,
  ]);
}

async function toggleClient(c) {
  try {
    await api("PATCH", "/api/v1/proxies/clients/" + c.id, {
      email: c.email, enabled: !c.enabled, total_bytes: c.total_bytes,
      expires_at: c.expires_at || undefined,
    });
    if (window.__proxyRefresh) window.__proxyRefresh();
  } catch (e) { alert(e.message); }
}

async function removeClient(c) {
  if (!confirm("确定删除用户 " + c.email + "？该操作会立刻断开其连接。")) return;
  try {
    await api("DELETE", "/api/v1/proxies/clients/" + c.id, {});
    if (window.__proxyRefresh) window.__proxyRefresh();
  } catch (e) { alert(e.message); }
}

async function toggleInbound(ib) {
  try {
    await api("PATCH", "/api/v1/proxies/inbounds/" + ib.id, { enabled: !ib.enabled });
    if (window.__proxyRefresh) window.__proxyRefresh();
  } catch (e) { alert(e.message); }
}

async function removeInbound(ib) {
  if (!confirm("确定删除入站 " + (ib.remark || ib.tag) + "？其下所有用户会一并删除。")) return;
  try {
    await api("DELETE", "/api/v1/proxies/inbounds/" + ib.id, {});
    if (window.__proxyRefresh) window.__proxyRefresh();
  } catch (e) { alert(e.message); }
}

// ---------- 用户管理 ----------

// 代理页是「按入站看用户」，用户多了以后没人愿意一个一个入站点开找。
// 这里把所有入站下的用户摊平成一张表，流量 / 到期 / 状态 / 编辑都在一处。
function renderUsersView(root) {
  const summary = el("div", { class: "grid stat-grid" });
  const search = el("input", { placeholder: "搜索用户或入站…", style: "max-width:240px" });
  const filter = select([
    ["all", "全部用户"], ["active", "正常"], ["expiring", "7 天内到期"],
    ["expired", "已过期"], ["disabled", "已停用"],
  ], "all");
  filter.style.maxWidth = "170px";
  const wrap = el("div", { class: "table-wrap freeze" });
  const msg = el("div", { class: "msg" });
  const foot = el("div", { class: "hint" });
  let data = { inbounds: [] };

  const dayLeft = (ts) => ts ? Math.ceil((new Date(ts).getTime() - Date.now()) / 86400000) : null;

  const paint = () => {
    const q = search.value.trim().toLowerCase();
    const mode = filter.value;
    const rows = [];

    let total = 0, expired = 0, soon = 0, disabled = 0, upTotal = 0, downTotal = 0;
    for (const ib of data.inbounds) {
      for (const c of ib.clients) {
        total++;
        upTotal += c.up || 0;
        downTotal += c.down || 0;
        const left = dayLeft(c.expires_at);
        if (!c.enabled) disabled++;
        else if (left !== null && left < 0) expired++;
        else if (left !== null && left <= 7) soon++;

        if (q && !(c.email + " " + (ib.remark || "") + " " + ib.tag).toLowerCase().includes(q)) continue;
        const isExpired = left !== null && left < 0;
        if (mode === "active" && (!c.enabled || isExpired)) continue;
        if (mode === "expiring" && !(c.enabled && left !== null && left >= 0 && left <= 7)) continue;
        if (mode === "expired" && !isExpired) continue;
        if (mode === "disabled" && c.enabled) continue;

        rows.push(el("tr", {}, [
          el("td", {}, [
            el("div", { class: "app-name", text: c.email, title: c.email }),
            el("div", {
              class: "mono muted",
              text: c.secret.slice(0, 16) + (c.secret.length > 16 ? "…" : ""),
              title: c.secret,
            }),
          ]),
          el("td", {}, [
            el("div", { text: ib.remark || ib.tag, title: ib.remark || ib.tag }),
            el("div", {
              class: "hint mono",
              text: ib.protocol.toUpperCase() + " · :" + ib.port,
              title: "入站 " + (ib.remark || ib.tag) + " · " + ib.protocol.toUpperCase() + " · 端口 " + ib.port,
            }),
          ]),
          usedCell(c),
          expiryCell(c.expires_at),
          el("td", {}, [statusBadge(c)]),
          el("td", {}, [el("div", { class: "row" }, [
            el("button", { class: "link", text: "链接", onclick: () => showLink(c) }),
            el("button", { class: "link", text: "编辑", onclick: () => clientForm(ib, c) }),
            el("button", { class: "link", text: c.enabled ? "禁用" : "启用", onclick: () => toggleClient(c) }),
            el("button", { class: "link danger", text: "删除", onclick: () => removeClient(c) }),
          ])]),
        ]));
      }
    }

    summary.replaceChildren(
      statCard("用户总数", String(total), data.inbounds.length + " 个入站"),
      statCard("7 天内到期", String(soon), soon ? "记得提前续期" : "暂无"),
      statCard("已过期", String(expired), expired ? "这些用户已无法连接" : "暂无"),
      statCard("已停用", String(disabled), "手动关闭的账号"),
    );

    wrap.replaceChildren(rows.length
      ? el("table", { class: "data store-table users-table" }, [
        el("thead", {}, [el("tr", {}, ["用户", "所属入站", "已用流量", "到期", "状态", "操作"]
          .map((h) => el("th", h === "已用流量"
            ? { text: h, title: "上传 + 下载（双向）合计；下面一行是上传 / 下载各自方向的用量" }
            : { text: h })))]),
        el("tbody", {}, rows),
      ])
      : emptyHint(data.inbounds.length ? "没有符合条件的用户" : "还没有用户：先到「代理」页建一个入站，再给入站加用户"));
    // 上传 / 下载分开列：服务商按双向计费时，整机用量得能和后台账单对上。
    // 用词与表格里的明细行保持一致（同一页不混用「上行/下行」）。
    foot.textContent = "共 " + total + " 位用户 · 上传 " + fmtBytes(upTotal) + " · 下载 " + fmtBytes(downTotal)
      + " · 合计 " + fmtBytes(upTotal + downTotal)
      + (rows.length !== total ? " · 当前筛出 " + rows.length + " 位" : "");
  };

  const load = async () => {
    try {
      data = await api("GET", "/api/v1/proxies");
      msg.textContent = "";
      paint();
    } catch (e) {
      if (e.status === 401) { renderLogin("会话已失效，请重新登录"); return; }
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  search.addEventListener("input", paint);
  filter.addEventListener("change", paint);
  window.__proxyRefresh = load;

  root.replaceChildren(
    summary,
    card("用户", [
      el("div", { class: "row wrap toolbar" }, [
        search, filter,
        el("div", { class: "spacer" }),
        el("button", { text: "+ 新建用户", onclick: () => quickUserForm() }),
        el("button", { class: "ghost", text: "刷新", onclick: load }),
      ]),
      msg, wrap, foot,
    ]),
  );
  load();
}

// 用户页的「新建」不先选入站会很别扭，所以先让用户挑一个入站再开表单。
function quickUserForm() {
  api("GET", "/api/v1/proxies").then((d) => {
    if (!(d.inbounds || []).length) {
      modal("先创建入站", [el("p", { class: "sub", text: "还没有任何入站，用户在入站下创建。去「代理」页新建一个入站吧。" })]);
      return;
    }
    const known = d.inbounds.filter((ib) => ib.enabled);
    const list = known.length ? known : d.inbounds;
    const sel = select(list.map((ib) => [String(ib.id), (ib.remark || ib.tag) + " · " + ib.protocol.toUpperCase() + " :" + ib.port]), String(list[0].id));
    const m = modal("选择入站", [
      field("入站", sel, "用户归属哪个入站，决定协议与端口"),
      el("div", { class: "row" }, [
        el("button", { text: "下一步", onclick: () => {
          const ib = list.find((x) => String(x.id) === sel.value);
          m.close();
          clientForm(ib, null);
        } }),
      ]),
    ]);
  }).catch((e) => alert(e.message));
}

// ---------- 通用小部件 ----------

function card(title, nodes, extra) {
  const head = el("div", { class: "card-head" }, [
    el("h2", { text: title }),
    extra ? el("div", { class: "row" }, extra) : null,
  ]);
  return el("div", { class: "card section" }, [head].concat(nodes));
}

function fmtTime(s) {
  if (!s) return "—";
  const d = new Date(s);
  if (isNaN(d.getTime())) return String(s);
  const p = (n) => String(n).padStart(2, "0");
  return d.getFullYear() + "-" + p(d.getMonth() + 1) + "-" + p(d.getDate()) +
    " " + p(d.getHours()) + ":" + p(d.getMinutes());
}

// fmtHMSText 只取「HH:MM:SS」，用于并排显示用户自己的本地时刻。
function fmtHMSText(d) {
  const p = (n) => String(n).padStart(2, "0");
  return p(d.getHours()) + ":" + p(d.getMinutes()) + ":" + p(d.getSeconds());
}

// serverWall 把「现在 + 时钟漂移 + 服务器时区偏移」换算成服务器的墙钟。
//
// 不能直接 `new Date(now + drift).getHours()`：getHours 用的是**浏览器**时区。
// VPS 大多跑 UTC，用户在国内是 UTC+8，那样算出来的是用户自己的时间——屏幕上
// 「时区 UTC（UTC+00:00）」和「本地时间 22:58」并排放着，两个数互相矛盾，
// 而且看着还挺像对的。先把偏移加到时间戳上，再一律用 getUTC* 读，
// 得到的才是服务器时区里的年月日时分秒。
function serverWall(driftMs, offSec) {
  const d = new Date(Date.now() + driftMs + offSec * 1000);
  const p = (n) => String(n).padStart(2, "0");
  return {
    date: d.getUTCFullYear() + "-" + p(d.getUTCMonth() + 1) + "-" + p(d.getUTCDate()),
    time: p(d.getUTCHours()) + ":" + p(d.getUTCMinutes()) + ":" + p(d.getUTCSeconds()),
  };
}

// fmtUTCOffset 把秒级偏移打成 UTC+08:00 / UTC-05:30。
function fmtUTCOffset(sec) {
  const sign = sec < 0 ? "-" : "+";
  const abs = Math.abs(sec);
  const h = Math.floor(abs / 3600);
  const m = Math.floor((abs % 3600) / 60);
  return "UTC" + sign + String(h).padStart(2, "0") + ":" + String(m).padStart(2, "0");
}

// fmtOffsetDiff 把「服务器偏移 - 本机偏移」打成「慢 8 小时」这种人话。
// 只写 UTC+00:00 还得自己相减，直接给方向和差值，一眼就知道日志上的时间
// 该往哪边调。半小时时区（UTC+05:30）也能说清，不是整天数。
function fmtOffsetDiff(diffSec) {
  const abs = Math.abs(diffSec);
  if (abs < 60) return "基本一致";
  let h = Math.floor(abs / 3600);
  let m = Math.round((abs % 3600) / 60);
  if (m === 60) { h += 1; m = 0; }
  const span = [h ? h + " 小时" : "", m ? m + " 分" : ""].filter(Boolean).join(" ");
  return (diffSec < 0 ? "慢 " : "快 ") + span;
}

function simpleTable(headers, rows) {
  return el("table", { class: "data" }, [
    el("thead", {}, [el("tr", {}, headers.map((h) => el("th", { text: h })))]),
    el("tbody", {}, rows),
  ]);
}

// ---------- 版本检查 ----------
//
// 自动检查走服务端缓存（10 分钟内不重复回源），手动检查强制回源。
// 打开面板时静默探一次，打开设置页时再确认一次——都失败也不打扰人，
// 只有设置页里会显示失败原因和重试按钮。

const UPDATE_TTL_MS = 10 * 60 * 1000;

function updateAge(u) {
  if (!u || !u.checked_at) return Infinity;
  const t = Date.parse(u.checked_at);
  return isNaN(t) ? Infinity : Date.now() - t;
}

function applyUpdateInfo(u) {
  if (!u) return;
  state.update = u;
  syncUpdateBadge();
}

// 侧边栏「设置」上的小圆点：不打开设置也能看到有新版本
function syncUpdateBadge() {
  const on = !!(state.update && state.update.available);
  document.querySelectorAll('.nav-item[data-key="settings"]').forEach((btn) => {
    let dot = btn.querySelector(".nav-dot");
    if (on) {
      if (!dot) {
        dot = el("span", { class: "nav-dot" });
        btn.appendChild(dot);
      }
      dot.title = "有新版本 " + state.update.latest;
    } else if (dot) {
      dot.remove();
    }
  });
}

// 同一时刻只允许一个检查请求：启动探测与设置页自动检查可能撞在一起
function checkUpdate(force) {
  if (state.updateCheck) return state.updateCheck;
  state.updateCheck = api("POST", "/api/v1/updates/check", { force: !!force }, { timeout: 30000 })
    .then((u) => { applyUpdateInfo(u); return u; })
    .finally(() => { state.updateCheck = null; });
  return state.updateCheck;
}

// 启动时静默探测：先读服务端缓存，过期才回源。失败完全安静。
async function autoUpdateProbe() {
  if (state.updateProbed) return state.updateProbe;
  state.updateProbed = true;
  state.updateProbe = (async () => {
    try {
      // detached：探测独立于页面切换，否则刚登录就点别的页会把请求掐掉，
      // 本次会话就再也不会自动检查了。
      const d = await api("GET", "/api/v1/updates/state", null, { timeout: 8000, detached: true });
      if (d && d.update) applyUpdateInfo(d.update);
      if (updateAge(d && d.update) > UPDATE_TTL_MS) await checkUpdate(false);
    } catch (_) {
      // 断网 / GitHub 不可达：不提示，设置页里可以手动重试
    } finally {
      state.updateProbe = null;
    }
  })();
  return state.updateProbe;
}

function emptyHint(text) {
  return el("div", { class: "empty", text: text });
}

// ---------- 文件管理 ----------

function renderFilesView(root) {
  let cwd = "";
  const pathBar = el("div", { class: "path-bar mono", text: "/" });
  const listBox = el("div", { class: "table-wrap freeze" });
  const msg = el("div", { class: "msg" });
  const fileInput = el("input", { type: "file", multiple: true, style: "display:none" });

  // 批量选择状态：selected 存路径，rowCbs/rowEls 让「全选」「shift 连选」
  // 能直接回写行内复选框与高亮，不必整表重绘。
  const selected = new Set();
  const rowCbs = new Map();
  const rowEls = new Map();
  let listed = [];
  let lastPick = -1;

  const headCb = el("input", { type: "checkbox", title: "全选当前目录" });
  const selBar = el("div", { class: "selection-bar", style: "display:none" });
  const selText = el("span", { class: "selection-text" });
  const selBytes = el("span", { class: "selection-size" });
  const searchInput = el("input", { type: "search", placeholder: "搜索当前目录及子目录的文件名…" });
  const exitSearchBtn = el("button", { class: "link", text: "退出搜索", style: "display:none" });
  let searching = false;

  const syncSelection = () => {
    let bytes = 0, files = 0;
    for (const e of listed) {
      const on = selected.has(e.path);
      const cb = rowCbs.get(e.path);
      if (cb) cb.checked = on;
      const tr = rowEls.get(e.path);
      if (tr) tr.classList.toggle("selected", on);
      if (on && !e.is_dir) { bytes += e.size || 0; files++; }
    }
    const n = selected.size;
    selBar.style.display = n ? "" : "none";
    selText.textContent = "已选 " + n + " 项";
    const parts = [];
    if (bytes) parts.push(fmtBytes(bytes));
    if (files < n) parts.push("含目录");
    selBytes.textContent = parts.join(" · ");
    headCb.checked = n > 0 && n === listed.length;
    headCb.indeterminate = n > 0 && n < listed.length;
  };

  const packDownload = () => {
    const paths = Array.from(selected);
    if (!paths.length) return alert("请先勾选文件");
    if (paths.length > 200) return alert("一次最多打包 200 项，请分批下载");
    const q = paths.map((p) => "path=" + encodeURIComponent(p)).join("&");
    msg.className = "msg ok";
    msg.textContent = "正在打包 " + paths.length + " 项，浏览器随后开始下载…";
    window.location.href = pvURL("/api/v1/files/batch-download?" + q);
  };

  const packToServer = async () => {
    const paths = Array.from(selected);
    if (!paths.length) return alert("请先勾选文件");
    const dest = prompt("压缩包保存路径", joinPath(cwd, "archive-" + Date.now() + ".tar.gz"));
    if (!dest) return;
    try {
      await api("POST", "/api/v1/files/archive", { paths: paths, dest: dest });
      refresh();
    } catch (e) { alert(e.message); }
  };

  const refresh = async () => {
    msg.className = "msg";
    msg.textContent = "读取中…";
    try {
      const data = await api("GET", "/api/v1/files?path=" + encodeURIComponent(cwd) + "&hidden=1");
      pathBar.textContent = "/" + (data.path || "");
      pathBar.classList.remove("searching");
      searching = false;
      exitSearchBtn.style.display = "none";
      selected.clear();
      renderList(data);
      msg.textContent = "";
    } catch (err) {
      if (err.status === 401) { renderLogin("会话已失效，请重新登录"); return; }
      msg.className = "msg err";
      msg.textContent = err.message;
    }
  };

  // 搜索不做索引，直接在实时目录树上遍历（默认 6 层 / 200 条上限）。
  // 结果表比普通列表多一列「所在目录」，因为同名文件在不同目录里很常见。
  const renderSearchResults = (d, q) => {
    const items = d.items || [];
    listed = [];
    rowCbs.clear();
    rowEls.clear();
    lastPick = -1;
    syncSelection();
    // 路径栏平时是「当前目录」的输入框样式；搜索时它只是状态说明，
    // 若保持同样的 38px 边框盒子，会和工具栏里的搜索框并排成两个输入框。
    pathBar.textContent = "搜索「" + q + "」· 范围 /" + (cwd || "");
    pathBar.classList.add("searching");
    selBar.style.display = "none";
    exitSearchBtn.style.display = "";

    if (!items.length) {
      listBox.replaceChildren(el("div", { class: "hint", style: "padding:28px;text-align:center", text: "没有匹配的文件或目录" }));
      return;
    }
    const rows = items.map((e) => {
      const name = el("span", { class: "file-name" + (e.is_dir ? " dir" : ""), text: e.name + (e.is_link ? " ↗" : "") });
      name.addEventListener("click", () => {
        if (e.is_dir) { cwd = e.path; exitSearch(); } else { openFile(e.path); }
      });
      const parent = e.path.includes("/") ? e.path.slice(0, e.path.lastIndexOf("/")) : "";
      return el("tr", {}, [
        el("td", {}, [name]),
        el("td", { class: "mono muted", text: "/" + parent }),
        el("td", { class: "mono", text: e.is_dir ? "—" : fmtBytes(e.size) }),
        el("td", { class: "mono", text: fmtTime(e.mod_time) }),
        el("td", {}, [el("div", { class: "row" }, [
          el("button", { class: "link", text: "定位", onclick: () => {
            cwd = e.is_dir ? e.path : parent;
            exitSearch();
          } }),
          e.is_dir ? null : el("button", { class: "link", text: "下载", onclick: () => {
            window.location.href = pvURL("/api/v1/files/download?path=" + encodeURIComponent(e.path));
          } }),
        ])]),
      ]);
    });
    listBox.replaceChildren(el("table", { class: "data files" }, [
      el("thead", {}, [el("tr", {}, [
        el("th", { text: "名称" }),
        el("th", { text: "所在目录" }),
        el("th", { text: "大小" }),
        el("th", { text: "修改时间" }),
        el("th", { text: "操作" }),
      ])]),
      el("tbody", {}, rows),
    ]));
  };

  const exitSearch = () => {
    searchInput.value = "";
    searching = false;
    refresh();
  };

  const runSearch = async () => {
    const q = searchInput.value.trim();
    if (!q) { exitSearch(); return; }
    msg.className = "msg";
    msg.textContent = "搜索中…（大目录可能要几秒）";
    try {
      const d = await api("GET", "/api/v1/files/search?path=" + encodeURIComponent(cwd) +
        "&q=" + encodeURIComponent(q) + "&limit=200&depth=6", null, { timeout: 30000 });
      searching = true;
      renderSearchResults(d, q);
      msg.className = "msg";
      msg.textContent = "「" + q + "」找到 " + (d.items || []).length + " 项" +
        (d.truncated ? "，已到上限，缩小目录再试更准" : "");
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  const openFile = async (path) => {
    try {
      const data = await api("GET", "/api/v1/files/content?path=" + encodeURIComponent(path));
      if (data.binary) {
        window.location.href = pvURL("/api/v1/files/download?path=" + encodeURIComponent(path));
        return;
      }
      const ta = el("textarea", { class: "editor", spellcheck: "false" });
      ta.value = data.content;
      const info = el("div", { class: "hint", text: data.size + " 字节 · UTF-8" });
      const save = el("button", { text: "保存" });
      const m = modal("编辑 " + path, [info, ta, el("div", { class: "row", style: "margin-top:12px" }, [save])]);
      ta.style.height = "50vh";
      save.addEventListener("click", async () => {
        save.disabled = true;
        try {
          await api("PUT", "/api/v1/files/content", { path: path, content: ta.value });
          m.close();
          refresh();
        } catch (e) {
          alert(e.message);
        } finally { save.disabled = false; }
      });
      setTimeout(() => ta.focus(), 50);
    } catch (e) { alert(e.message); }
  };

  const rename = async (path) => {
    const to = prompt("新路径（可含子目录）", path);
    if (!to || to === path) return;
    try {
      await api("POST", "/api/v1/files/rename", { from: path, to: to, overwrite: false });
      refresh();
    } catch (e) { alert(e.message); }
  };

  const removePaths = (paths) => {
    if (!paths.length) return alert("请先勾选文件");
    const permanent = el("input", { type: "checkbox" });
    const go = el("button", { text: "移入回收站" });
    const tip = el("div", { class: "hint", text: "默认移入回收站，保留 7 天，期间可以在「回收站」里原样恢复。" });
    const m = modal("删除 " + paths.length + " 项", [
      el("div", { class: "warn-box", text: "删除的是服务器上的真实文件。系统关键目录、挂载点、面板自身的数据与配置目录会被服务端直接拒绝，勾选也没用。" }),
      el("pre", { class: "log", text: paths.join("\n") }),
      el("label", { class: "row", style: "margin-top:10px" }, [permanent, el("span", { text: "彻底删除（不放进回收站，不可恢复）" })]),
      tip,
      el("div", { class: "actions" }, [
        go, el("button", { class: "ghost", text: "取消", onclick: () => m.close() }),
      ]),
    ]);
    permanent.addEventListener("change", () => {
      go.className = permanent.checked ? "danger" : "";
      go.textContent = permanent.checked ? "彻底删除" : "移入回收站";
      tip.textContent = permanent.checked
        ? "彻底删除不经过回收站，删除后无法恢复，点下去还会再要求输入一次 DELETE。"
        : "默认移入回收站，保留 7 天，期间可以在「回收站」里原样恢复。";
    });
    go.addEventListener("click", async () => {
      if (permanent.checked) {
        const w = prompt("彻底删除后无法恢复。输入 DELETE 继续：");
        if (w !== "DELETE") return;
      }
      go.disabled = true;
      try {
        const res = await api("POST", "/api/v1/files/delete", {
          paths: paths, confirm: "DELETE", permanent: permanent.checked,
        });
        m.close();
        msg.className = "msg ok";
        msg.textContent = res.trashed
          ? "已移入回收站 " + res.trashed + " 项"
          : "已彻底删除 " + res.deleted + " 项";
        refresh();
      } catch (e) {
        alert(e.message);
      } finally {
        go.disabled = false;
      }
    });
  };

  const openTrash = async () => {
    const body = el("div");
    modal("回收站", [body]);

    const act = async (fn) => {
      try { await fn(); await loadTrash(); await refresh(); }
      catch (e) { alert(e.message); }
    };

    const paint = (d) => {
      if (!d.items.length) {
        body.replaceChildren(
          el("div", { class: "empty", text: "回收站是空的" }),
          el("div", { class: "hint", style: "margin-top:8px", text: "目录：" + d.dir }),
        );
        return;
      }
      const rows = d.items.map((it) => {
        const restore = el("button", { class: "link", text: "恢复", onclick: () => act(() =>
          api("POST", "/api/v1/trash/restore", { ids: [it.id] })) });
        const kill = el("button", { class: "link danger", text: "彻底删除", onclick: () => {
          const w = prompt("彻底删除「" + it.name + "」后不可恢复，输入 DELETE 继续：");
          if (w !== "DELETE") return;
          act(() => api("POST", "/api/v1/trash/delete", { ids: [it.id], confirm: "DELETE" }));
        } });
        return el("tr", {}, [
          el("td", { text: it.name + (it.is_dir ? "/" : "") }),
          el("td", { class: "mono", text: "/" + it.original }),
          el("td", { class: "mono", text: it.is_dir ? "—" : fmtBytes(it.size) }),
          el("td", { class: "mono", text: fmtTime(it.deleted_at) }),
          el("td", {}, [el("div", { class: "row" }, [restore, kill])]),
        ]);
      });
      body.replaceChildren(
        el("div", { class: "row spread" }, [
          el("span", { class: "hint", text: d.count + " 项 · " + fmtBytes(d.bytes) + " · 自动保留 7 天" }),
          el("button", { class: "ghost danger", text: "清空回收站", onclick: () => {
            const w = prompt("清空回收站后不可恢复，输入 DELETE 继续：");
            if (w !== "DELETE") return;
            act(() => api("POST", "/api/v1/trash/delete", { all: true, confirm: "DELETE" }));
          } }),
        ]),
        el("div", { class: "table-wrap", style: "margin-top:10px" },
          [simpleTable(["名称", "原路径", "大小", "删除时间", "操作"], rows)]),
        el("div", { class: "hint", style: "margin-top:10px", text: "目录：" + d.dir }),
      );
    };

    const loadTrash = async () => {
      body.replaceChildren(el("div", { class: "hint", text: "读取中…" }));
      try { paint(await api("GET", "/api/v1/trash")); }
      catch (e) { body.replaceChildren(el("div", { class: "msg err", text: e.message })); }
    };
    loadTrash();
  };

  const renderList = (data) => {
    listed = data.entries || [];
    rowCbs.clear();
    rowEls.clear();
    lastPick = -1;

    const rows = [];
    if (data.parent !== "" || data.path !== "") {
      const up = el("button", { class: "link", text: ".. 上一级", onclick: () => { cwd = data.parent; refresh(); } });
      rows.push(el("tr", { class: "row-up" }, [el("td", { colSpan: 5 }, [up])]));
    }
    for (const e of listed) {
      const cb = el("input", { type: "checkbox", "aria-label": "选择 " + e.name });
      const onToggle = (ev) => {
        const idx = listed.findIndex((x) => x.path === e.path);
        if (ev.shiftKey && lastPick >= 0 && idx >= 0) {
          const a = Math.min(lastPick, idx), b = Math.max(lastPick, idx);
          for (let i = a; i <= b; i++) selected.add(listed[i].path);
        } else if (cb.checked) {
          selected.add(e.path);
        } else {
          selected.delete(e.path);
        }
        lastPick = idx;
        syncSelection();
      };
      cb.addEventListener("click", onToggle);
      const checkCell = el("td", { class: "check" }, [cb]);
      // 点整格都能选中，避免只有 15px 的小方块可点
      checkCell.addEventListener("click", (ev) => {
        if (ev.target === cb) return;
        cb.checked = !cb.checked;
        onToggle(ev);
      });

      const name = el("span", { class: "file-name" + (e.is_dir ? " dir" : ""), text: e.name + (e.is_link ? " ↗" : "") });
      name.addEventListener("click", () => {
        if (e.is_dir) { cwd = e.path; refresh(); } else { openFile(e.path); }
      });
      const actions = el("div", { class: "row" }, [
        e.is_dir ? null : el("button", { class: "link", text: "下载", onclick: () => {
          window.location.href = pvURL("/api/v1/files/download?path=" + encodeURIComponent(e.path));
        } }),
        el("button", { class: "link", text: "重命名", onclick: () => rename(e.path) }),
        el("button", { class: "link danger", text: "删除", onclick: () => removePaths([e.path]) }),
      ]);
      const tr = el("tr", {}, [
        checkCell,
        el("td", {}, [name]),
        el("td", { class: "mono", text: e.is_dir ? "—" : fmtBytes(e.size) }),
        el("td", { class: "mono", text: fmtTime(e.mod_time) }),
        el("td", {}, [actions]),
      ]);
      rowCbs.set(e.path, cb);
      rowEls.set(e.path, tr);
      rows.push(tr);
    }

    syncSelection();
    if (!listed.length) {
      listBox.replaceChildren(el("div", { class: "hint", style: "padding:28px;text-align:center", text: "空目录" }));
      return;
    }
    listBox.replaceChildren(el("table", { class: "data files" }, [
      el("thead", {}, [el("tr", {}, [
        el("th", { class: "check" }, [headCb]),
        el("th", { text: "名称" }),
        el("th", { text: "大小" }),
        el("th", { text: "修改时间" }),
        el("th", { text: "操作" }),
      ])]),
      el("tbody", {}, rows),
    ]));
  };

  headCb.addEventListener("change", () => {
    if (headCb.checked) listed.forEach((e) => selected.add(e.path));
    else selected.clear();
    lastPick = -1;
    syncSelection();
  });

  selBar.replaceChildren(
    el("div", { class: "selection-info" }, [selText, selBytes]),
    el("div", { class: "spacer" }),
    el("button", { class: "ghost", text: "打包下载", onclick: packDownload }),
    el("button", { class: "ghost", text: "打包到服务器", onclick: packToServer }),
    el("button", { class: "ghost danger", text: "删除所选", onclick: () => removePaths(Array.from(selected)) }),
    el("button", { class: "link", text: "取消选择", onclick: () => { selected.clear(); lastPick = -1; syncSelection(); } }),
  );

  // 工具栏按「上传 / 批量 / 搜索 / 目录」分组，中间用竖线断开：
  // 六个同等权重的按钮排成一排会糊成一条，分组后一眼能找到主操作。
  const toolbar = el("div", { class: "row wrap toolbar" }, [
    el("button", { text: "上传文件", onclick: () => fileInput.click() }),
    el("button", { class: "ghost", text: "新建目录", onclick: async () => {
      const name = prompt("目录名");
      if (!name) return;
      try { await api("POST", "/api/v1/files/mkdir", { path: joinPath(cwd, name) }); refresh(); }
      catch (e) { alert(e.message); }
    } }),
    el("button", { class: "ghost", text: "新建文件", onclick: async () => {
      const name = prompt("文件名");
      if (!name) return;
      try { await api("PUT", "/api/v1/files/content", { path: joinPath(cwd, name), content: "" }); refresh(); }
      catch (e) { alert(e.message); }
    } }),
    el("div", { class: "tool-divider" }),
    el("button", { class: "ghost", text: "回收站", onclick: openTrash }),
    el("div", { class: "tool-divider" }),
    el("div", { class: "search-box" }, [
      searchInput,
      el("button", { class: "ghost", text: "搜索", onclick: runSearch }),
      exitSearchBtn,
    ]),
    el("div", { class: "spacer" }),
    el("button", { class: "ghost", text: "刷新", onclick: () => { searchInput.value = ""; refresh(); } }),
  ]);

  searchInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter") { e.preventDefault(); runSearch(); }
    if (e.key === "Escape") { exitSearch(); }
  });
  exitSearchBtn.addEventListener("click", () => exitSearch());

  fileInput.addEventListener("change", async () => {
    if (!fileInput.files.length) return;
    const fd = new FormData();
    for (const f of fileInput.files) fd.append("file", f);
    msg.className = "msg";
    msg.textContent = "上传中…";
    try {
      const res = await fetch(pvURL("/api/v1/files/upload?path=" + encodeURIComponent(cwd)), {
        method: "POST",
        body: fd,
        credentials: "same-origin",
        headers: { "X-CSRF-Token": state.csrf || cookie("pv_csrf") },
      });
      const data = await res.json();
      if (!res.ok) throw new Error(data.msg || "上传失败");
      msg.textContent = "已上传 " + data.data.files.length + " 个文件";
      fileInput.value = "";
      refresh();
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  });

  root.replaceChildren(
    card("文件管理", [
      el("div", { class: "path-row" }, [pathBar]),
      toolbar,
      selBar,
      msg,
      listBox,
      fileInput,
    ]),
  );
  refresh();
}

function joinPath(base, name) {
  return (base ? base.replace(/\/$/, "") + "/" : "") + name.replace(/^\/+/, "");
}

// ---------- Web 终端 ----------

function stripAnsi(s) {
  return s
    .replace(/\x1b\][^\x07]*\x07/g, "")
    .replace(/\x1b\[[0-9;?]*[ -/]*[@-~]/g, "")
    .replace(/\x1b[()][A-Z0-9]/g, "")
    .replace(/\r/g, "");
}

function renderTerminalView(root) {
  if (typeof window.Terminal !== "function" || !(window.FitAddon && window.FitAddon.FitAddon)) {
    renderTerminalFallback(root);
    return;
  }

  // 双标签：每个标签一套独立的 xterm + WebSocket，切标签只切显示，
  // 会话不重建——否则跑着 apt 的时候瞄一眼另一个终端，回来命令就断了。
  // 上限与后端一致（maxTerminalSessions = 2）。
  const MAX_TABS = 2;
  const tabsBar = el("div", { class: "term-tabs" });
  const panes = el("div");
  const empty = el("div", { class: "hint", style: "padding:26px;text-align:center", text: "还没有会话，点上面的「+ 新建标签」开一个" });
  const sessions = [];
  // 让配色开关能改到已经建好的终端（applyLogTheme 遍历这个数组）
  liveTerms = sessions;
  let seq = 0;
  let activeId = 0;

  const active = () => sessions.find((s) => s.id === activeId) || null;

  const syncTabBar = () => {
    const tabs = sessions.map((s) => {
      const dot = el("span", { class: "term-dot " + s.dot });
      const close = el("button", { class: "term-tab-close", text: "×", title: "关闭标签" });
      close.addEventListener("click", (ev) => { ev.stopPropagation(); closeTab(s.id); });
      return el("div", {
        class: "term-tab" + (s.id === activeId ? " active" : ""),
        title: s.title,
        onclick: () => activate(s.id),
      }, [dot, el("span", { class: "term-tab-label", text: s.title }), close]);
    });
    if (sessions.length < MAX_TABS) tabs.push(addBtn);
    tabsBar.replaceChildren.apply(tabsBar, tabs);
    empty.style.display = sessions.length ? "none" : "";
  };

  const activate = (id) => {
    activeId = id;
    for (const s of sessions) s.pane.classList.toggle("active", s.id === id);
    syncTabBar();
    const s = active();
    if (!s) return;
    // 刚显示出来的容器才有尺寸，fit 必须等下一帧
    requestAnimationFrame(() => {
      try { s.fit.fit(); } catch (_) { /* 还没布局好 */ }
      s.dim.textContent = s.term.cols + " × " + s.term.rows;
      if (s.ws && s.ws.readyState === WebSocket.OPEN) {
        s.ws.send(JSON.stringify({ type: "resize", cols: s.term.cols, rows: s.term.rows }));
      }
      s.term.focus();
    });
  };

  const setBadge = (s, text, cls, dot) => {
    s.badgeEl.className = "badge " + (cls || "plain");
    s.badgeEl.textContent = text;
    s.dot = dot || "idle";
    syncTabBar();
  };

  const send = (s, data) => {
    if (s.ws && s.ws.readyState === WebSocket.OPEN) s.ws.send(JSON.stringify({ type: "input", data: data }));
  };

  const connect = async (s) => {
    if (s.ws) { try { s.ws.close(); } catch (_) { /* 已关闭 */ } s.ws = null; }
    s.msg.className = "msg";
    s.msg.textContent = "正在申请终端票据…";
    setBadge(s, "连接中", "warn", "connecting");
    try {
      const t = await api("POST", "/api/v1/terminal/ticket", {});
      const proto = location.protocol === "https:" ? "wss" : "ws";
      const ws = new WebSocket(proto + "://" + location.host + pvURL("/api/v1/terminal/ws?ticket=") +
        encodeURIComponent(t.ticket) + "&cols=" + s.term.cols + "&rows=" + s.term.rows);
      s.ws = ws;
      ws.binaryType = "arraybuffer";
      ws.onopen = () => {
        // 连上之后状态点已经是「已连接」，这行提示再写一遍就是重复：
        // 清空即可（空节点靠 CSS :empty 收掉，不留空白）。
        s.msg.className = "msg";
        s.msg.textContent = "";
        setBadge(s, "已连接", "ok", "open");
        try { s.fit.fit(); } catch (_) { /* 忽略 */ }
        s.term.focus();
        ws.send(JSON.stringify({ type: "resize", cols: s.term.cols, rows: s.term.rows }));
      };
      ws.onmessage = (ev) => {
        if (typeof ev.data === "string") {
          try {
            const m = JSON.parse(ev.data);
            if (m.type === "exit") {
              s.term.write("\r\n\x1b[2m[会话结束]\x1b[0m\r\n");
              s.msg.textContent = "会话已结束";
              setBadge(s, "已结束", "plain", "idle");
            } else if (m.type === "error") {
              s.msg.className = "msg err";
              s.msg.textContent = m.data;
              setBadge(s, "错误", "err", "error");
            }
          } catch (_) {
            s.term.write(ev.data);
          }
          return;
        }
        // 二进制帧原样交给 xterm：ANSI 序列与多字节字符由它自己处理
        s.term.write(new Uint8Array(ev.data));
      };
      ws.onclose = () => {
        if (s.dot === "open") {
          setBadge(s, "已断开", "plain", "idle");
          s.msg.className = "msg";
          s.msg.textContent = "连接已断开";
        }
      };
      ws.onerror = () => {
        s.msg.className = "msg err";
        s.msg.textContent = "连接失败：确认「设置 → 基本设置」已启用 Web 终端，且同时打开的会话不超过 2 个";
        setBadge(s, "失败", "err", "error");
      };
    } catch (e) {
      s.msg.className = "msg err";
      s.msg.textContent = e.message;
      setBadge(s, "未连接", "plain", "idle");
    }
  };

  const closeTab = (id) => {
    const idx = sessions.findIndex((s) => s.id === id);
    if (idx < 0) return;
    const s = sessions[idx];
    try { if (s.ws) s.ws.close(); } catch (_) { /* 已关闭 */ }
    try { if (s.ro) s.ro.disconnect(); } catch (_) { /* 忽略 */ }
    try { s.term.dispose(); } catch (_) { /* 忽略 */ }
    s.pane.remove();
    sessions.splice(idx, 1);
    if (activeId === id) {
      const next = sessions[Math.max(0, idx - 1)];
      activeId = next ? next.id : 0;
      if (next) activate(next.id);
      else syncTabBar();
    } else {
      syncTabBar();
    }
  };

  const createSession = () => {
    const id = ++seq;
    const host = el("div", { class: "term-host" });
    const badgeEl = el("span", { class: "badge plain", text: "未连接" });
    const dim = el("span", { class: "hint mono", text: "—" });
    const msg = el("div", { class: "msg" });
    // 状态行：左「连接状态 + 尺寸」，右「清屏 / 重连」。
    // 两个动作是辅助性的，用小号按钮——38px 的实心块放在 13px 的状态文字
    // 旁边会把整行撑高、还会顶到标签栏底线上。
    const clearBtn = el("button", { class: "ghost btn-sm", text: "清屏" });
    const reBtn = el("button", { class: "ghost btn-sm", text: "重连" });
    const pane = el("div", { class: "term-pane" }, [
      el("div", { class: "row wrap term-status" }, [
        badgeEl, dim, el("div", { class: "spacer" }), clearBtn, reBtn,
      ]),
      msg,
      host,
    ]);
    panes.appendChild(pane);

    const s = { id, title: "终端 " + id, host, pane, msg, badgeEl, dim, ws: null, dot: "idle", ro: null };
    sessions.push(s);

    const term = new Terminal({
      cursorBlink: true,
      cursorStyle: "block",
      fontSize: 13,
      fontFamily: '"JetBrains Mono", ui-monospace, SFMono-Regular, "Cascadia Code", Consolas, monospace',
      lineHeight: 1.3,
      scrollback: 5000,
      convertEol: false,
      // 配色跟日志框共用一个开关（见 applyLogTheme）
      theme: TERM_THEME[logTheme()],
    });
    const fit = new FitAddon.FitAddon();
    term.loadAddon(fit);
    s.term = term;
    s.fit = fit;

    term.open(host);
    term.onData((d) => send(s, d));
    term.onResize(({ cols, rows }) => {
      dim.textContent = cols + " × " + rows;
      if (s.ws && s.ws.readyState === WebSocket.OPEN) {
        s.ws.send(JSON.stringify({ type: "resize", cols, rows }));
      }
    });
    // 选中即复制：剪贴板 API 只在 HTTPS / localhost 下可用，失败就算了
    term.onSelectionChange(() => {
      const sel = term.getSelection();
      if (sel && navigator.clipboard) navigator.clipboard.writeText(sel).catch(() => {});
    });

    clearBtn.addEventListener("click", () => term.clear());
    reBtn.addEventListener("click", () => connect(s));

    const ro = new ResizeObserver(() => {
      if (!pane.classList.contains("active")) return;
      try { fit.fit(); } catch (_) { /* 忽略 */ }
    });
    ro.observe(host);
    s.ro = ro;
    return s;
  };

  const addTab = () => {
    if (sessions.length >= MAX_TABS) return;
    const s = createSession();
    activate(s.id);
    connect(s);
  };
  const addBtn = el("button", { class: "term-tab-add", text: "+ 新建标签", title: "最多同时 2 个会话" });
  addBtn.addEventListener("click", addTab);

  root.replaceChildren(card("Web 终端", [
    el("div", { class: "hint", text: "以 root 运行，不需要 sudo（sudo 用的是 setuid 二进制，已被沙箱挡住）；Ctrl+C 中断，Ctrl+Shift+V 粘贴。会话最长 30 分钟，同时最多 2 个。" }),
    tabsBar,
    panes,
    empty,
    el("div", { class: "actions", style: "justify-content:space-between" }, [
      el("span", { class: "hint", text: "终端默认关闭，到「设置 → 基本设置」勾选「启用 Web 终端」即可生效，不用重启。" }),
      el("button", { class: "ghost", text: "去设置", onclick: () => renderApp("settings") }),
    ]),
  ], [logThemeButton()]));

  syncTabBar();
  addTab();

  state.cleanup = () => {
    for (const s of sessions) {
      try { if (s.ws) s.ws.close(); } catch (_) { /* 忽略 */ }
      try { if (s.ro) s.ro.disconnect(); } catch (_) { /* 忽略 */ }
      try { s.term.dispose(); } catch (_) { /* 忽略 */ }
    }
    liveTerms = [];
  };
}


// 兜底渲染：vendor 里的 xterm 没加载成功时仍能连着看输出（功能有限）。
function renderTerminalFallback(root) {
  const out = el("pre", { class: "term", tabindex: "0" });
  const msg = el("div", { class: "msg" });
  const cols = el("span", { class: "mono", text: "—" });
  let ws = null;
  let buffer = "";

  const size = () => {
    const rect = out.getBoundingClientRect();
    const c = Math.max(40, Math.floor(rect.width / 7.4));
    const r = Math.max(10, Math.floor(rect.height / 17));
    cols.textContent = c + " × " + r;
    return { c: c, r: r };
  };

  const append = (text) => {
    buffer += text;
    if (buffer.length > 300000) buffer = buffer.slice(-200000);
    out.textContent = buffer;
    out.scrollTop = out.scrollHeight;
  };
  const send = (s) => { if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "input", data: s })); };

  const connect = async () => {
    try {
      const t = await api("POST", "/api/v1/terminal/ticket", {});
      const dim = size();
      const proto = location.protocol === "https:" ? "wss" : "ws";
      ws = new WebSocket(proto + "://" + location.host + pvURL("/api/v1/terminal/ws?ticket=") +
        encodeURIComponent(t.ticket) + "&cols=" + dim.c + "&rows=" + dim.r);
      ws.binaryType = "arraybuffer";
      ws.onopen = () => { msg.className = "msg ok"; msg.textContent = "已连接（简化渲染）"; out.focus(); };
      ws.onmessage = (ev) => {
        if (typeof ev.data === "string") {
          try {
            const m = JSON.parse(ev.data);
            if (m.type === "exit") append("\n[会话结束]\n");
            if (m.type === "error") { msg.className = "msg err"; msg.textContent = m.data; }
          } catch (_) { append(ev.data); }
          return;
        }
        append(stripAnsi(new TextDecoder("utf-8").decode(new Uint8Array(ev.data))));
      };
      ws.onclose = () => { msg.className = "msg"; msg.textContent = "连接已断开"; };
      ws.onerror = () => { msg.className = "msg err"; msg.textContent = "WebSocket 连接失败"; };
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  const keyMap = {
    Enter: "\r", Backspace: "\x7f", Tab: "\t", Escape: "\x1b",
    ArrowUp: "\x1b[A", ArrowDown: "\x1b[B", ArrowRight: "\x1b[C", ArrowLeft: "\x1b[D",
    Home: "\x1b[H", End: "\x1b[F", Delete: "\x1b[3~", PageUp: "\x1b[5~", PageDown: "\x1b[6~",
  };
  out.addEventListener("keydown", (e) => {
    if (e.ctrlKey && e.key.length === 1) {
      const code = e.key.toUpperCase().charCodeAt(0) - 64;
      if (code >= 0 && code < 32) { e.preventDefault(); send(String.fromCharCode(code)); return; }
    }
    if (keyMap[e.key]) { e.preventDefault(); send(keyMap[e.key]); return; }
    if (e.key.length === 1) { e.preventDefault(); send(e.key); }
  });
  out.addEventListener("paste", (e) => { e.preventDefault(); send(e.clipboardData.getData("text")); });

  root.replaceChildren(card("Web 终端", [
    el("div", { class: "term-bar" }, [
      el("button", { text: "连接", onclick: connect }),
      el("button", { class: "ghost", text: "清屏", onclick: () => { buffer = ""; out.textContent = ""; } }),
      el("span", { class: "hint", text: "尺寸 " }, [cols]),
      el("span", { class: "hint", text: "简化渲染：未加载到终端组件，光标与全角字符可能不准" }),
    ]),
    msg,
    out,
  ]));
  setTimeout(connect, 100);
}

// ---------- 安全 ----------
//
// 原来这一页只叫「防火墙」，只有规则和封禁列表。可运维时真正想知道的是
// 「谁在打我、打的是什么」——这跟「我挡了谁」本来就是同一件事，
// 所以合并成一页：攻击记录在最上面，规则 / 封禁 / SSH 防护依次往下。

const SEC_SOURCE = {
  ssh: ["SSH 爆破", "warn"],
  panel: ["面板撞库", "err"],
  web: ["网站扫描", "muted"],
};

function renderSecurityView(root) {
  const statusBox = el("div");
  const rulesBox = el("div");
  const bansBox = el("div");
  const sshBox = el("div");
  const recBox = el("div");
  const recMsg = el("div", { class: "msg" });
  const msg = el("div", { class: "msg" });

  const winSel = select([
    ["10", "最近 10 分钟"], ["60", "最近 1 小时"], ["1440", "最近 24 小时"], ["10080", "最近 7 天"],
  ], "1440");

  const load = async () => {
    try {
      const data = await api("GET", "/api/v1/firewall");
      const st = data.status;
      const permCount = (st.bans || []).filter((b) => b.permanent).length;
      const pending = data.pending_adopt || [];

      // 切换默认策略。两种模式的差别对非运维用户几乎不可见（界面都只是
      // 一张规则列表），所以确认框必须把「点了以后哪些端口会通、哪些会断」
      // 讲清楚，而不是只问一句要不要切。
      const toggleMode = async () => {
        const toWL = !st.whitelist;
        const detail = toWL
          ? (pending.length
              ? "未列出的端口将被拒绝。下列在监端口会自动放行：\n  " + pending.join("、")
              : "未列出的端口将被拒绝。当前没有检测到需要对外的在监端口。")
          : "所有端口恢复可连通，规则只用来拦特定来源。";
        if (!confirm((toWL ? "切换为「默认拒绝」？" : "切回「默认放行」？") + "\n\n" + detail +
          "\n\nSSH 与面板端口始终强制放行，不会把你锁在外面。")) return;
        try {
          const r = await api("POST", "/api/v1/firewall/mode", { mode: toWL ? "whitelist" : "blacklist" });
          msg.className = "msg ok";
          msg.textContent = toWL
            ? "已切换为默认拒绝" + (r.adopted && r.adopted.length ? "，自动放行 " + r.adopted.length + " 个在监端口" : "")
            : "已切回默认放行";
          load();
        } catch (e) {
          msg.className = "msg err";
          msg.textContent = e.message;
        }
      };

      const kids = [
        el("div", { class: "grid stat-grid" }, [
          statCard("后端", st.backend === "nft" ? "nftables" : st.backend === "iptables" ? "iptables-legacy" : "不可用",
            st.supported ? "已就绪" : (st.reason || "")),
          statCard("模式", st.whitelist ? "默认拒绝" : "默认放行",
            st.whitelist ? "白名单：除已放行的端口外一律拒绝" : "黑名单：所有端口都能连，规则只用来拦"),
          statCard("SSH 端口", (data.ssh_ports || []).join(", "), "始终优先放行"),
          statCard("封禁数", String((st.bans || []).length),
            permCount ? "其中永久 " + permCount + " 条" : "到期自动解除"),
        ]),
      ];

      if (!st.whitelist) {
        kids.push(el("div", { class: "banner", style: "margin-top:12px" }, [
          el("div", {}, [
            el("strong", { text: "当前是「默认放行」：" }),
            el("span", { text: "规则列表里没有的端口本来就能连通，防火墙只负责拦你显式加进去的 IP 或端口。" }),
          ]),
          el("div", { style: "margin-top:6px", text: "如果你以为它在挡所有未放行的端口，需要切到「默认拒绝」——建议先看下面会放行哪些端口再决定。" }),
        ]));
      }

      kids.push(el("div", { class: "actions", style: "margin-top:14px" }, [
        el("button", { class: st.whitelist ? "ghost" : "", text: st.whitelist ? "切回默认放行" : "切换为默认拒绝", onclick: toggleMode }),
        el("span", { class: "hint", text: st.whitelist
          ? "切换会把链尾策略改回 accept，已放行的规则保留。"
          : "切换会把链尾策略改为 drop，并自动放行当前对外监听的端口。" }),
      ]));
      kids.push(el("div", { class: "hint mono", text: "持久化文件：" + (data.persist_path || "-") }));
      statusBox.replaceChildren(...kids);

      const rows = (data.rules || []).map((r) => {
        const del = el("button", { class: "link danger", text: "删除", onclick: async () => {
          if (!confirm("删除规则 #" + r.id + "？")) return;
          try { await api("DELETE", "/api/v1/firewall/rules/" + r.id, {}); load(); }
          catch (e) { alert(e.message); }
        } });
        return el("tr", {}, [
          el("td", { class: "mono", text: "#" + r.id }),
          el("td", {}, [badge(r.action === "accept" ? "放行" : "拒绝", r.action === "accept" ? "ok" : "err")]),
          el("td", { text: r.proto }),
          el("td", { class: "mono", text: r.port || "*" }),
          el("td", { class: "mono", text: r.source || "任意" }),
          el("td", { text: r.comment || "" }),
          el("td", {}, [del]),
        ]);
      });
      rulesBox.replaceChildren(rows.length ? simpleTable(["ID", "动作", "协议", "端口", "来源", "备注", ""], rows) : emptyHint("还没有规则"));

      const bans = st.bans || [];
      const banRows = bans.map((b) => el("tr", {}, [
        el("td", { class: "mono", text: b.ip }),
        el("td", { class: "mono", text: b.permanent ? "永久" : (b.expires_at ? fmtTime(b.expires_at) : "手动") }),
        el("td", {}, [el("button", { class: "link", text: "解封", onclick: async () => {
          try { await api("DELETE", "/api/v1/firewall/bans/" + encodeURIComponent(b.ip), {}); load(); }
          catch (e) { alert(e.message); }
        } })]),
      ]));
      bansBox.replaceChildren(banRows.length ? simpleTable(["IP", "到期", ""], banRows) : emptyHint("当前没有封禁记录"));
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  const loadSSH = async () => {
    try {
      const d = await api("GET", "/api/v1/security/ssh?minutes=10");
      if (!d.supported) {
        sshBox.replaceChildren(emptyHint(d.reason || "SSH 日志不可用（非 Linux 或没有 journalctl）"));
        return;
      }
      const rows = (d.counts || []).slice(0, 10).map((c) => el("tr", {}, [
        el("td", { class: "mono", text: c.ip }),
        el("td", {}, [badge(String(c.count), c.count >= d.threshold ? "err" : "warn")]),
        el("td", {}, [el("button", { class: "link", text: "封禁 " + d.ban_minutes + " 分钟", onclick: async () => {
          try { await api("POST", "/api/v1/firewall/bans", { ip: c.ip, minutes: d.ban_minutes }); load(); loadRecords(); }
          catch (e) { alert(e.message); }
        } })]),
      ]));
      sshBox.replaceChildren(
        el("div", { class: "hint", text: "最近 10 分钟失败次数，阈值 " + d.threshold + " 次自动封禁 " + d.ban_minutes + " 分钟；防护当前" + (d.guard ? "已开启" : "已关闭") }),
        rows.length ? simpleTable(["来源 IP", "失败次数", "操作"], rows) : emptyHint("最近没有 SSH 失败记录"),
      );
    } catch (e) {
      sshBox.replaceChildren(emptyHint(e.message));
    }
  };

  let banMinutesDefault = 60;
  let permaThreshold = 10;

  const banIP = async (ip, permanent) => {
    try {
      await api("POST", "/api/v1/firewall/bans", permanent
        ? { ip: ip, permanent: true }
        : { ip: ip, minutes: banMinutesDefault });
      await load();
      loadRecords();
    } catch (e) {
      alert(e.message);
    }
  };

  const loadRecords = async () => {
    recMsg.className = "msg";
    recMsg.textContent = "读取中…";
    recBox.replaceChildren(el("div", { class: "hint", text: "汇总日志中…" }));
    try {
      const d = await api("GET", "/api/v1/security/records?minutes=" + winSel.value, null, { timeout: 20000 });
      banMinutesDefault = d.ban_minutes || 60;
      permaThreshold = d.perma_threshold || 0;

      const bits = [];
      bits.push(d.ssh && d.ssh.supported ? "SSH 失败 " + d.ssh.count + " 次" : "SSH 日志不可用");
      bits.push(d.panel && d.panel.supported ? "面板登录失败 " + d.panel.count + " 次" : "面板审计不可用");
      bits.push(d.web && d.web.supported ? "网站扫描探测 " + d.web.count + " 次（" + (d.web.extra || "") + "）" : "网站日志不可用");
      const reasons = [d.ssh, d.panel, d.web]
        .filter((x) => x && !x.supported && x.reason)
        .map((x) => x.reason);

      recMsg.className = "msg";
      recMsg.textContent = bits.join(" · ");

      const records = d.records || [];
      const rows = records.map((r) => {
        const src = SEC_SOURCE[r.source] || [r.source, "muted"];
        // 归属地列：优先用后端拼好的「国家 省 市」，老服务端没有 addr
        // 字段时退回国家名。列宽固定、超出省略号，悬停看全文（附国家代码）。
        const geo = r.addr || r.country || "—";
        const geoTip = r.country_code ? geo + "（" + r.country_code + "）" : geo;
        const geoCell = el("td", {}, [
          el("span", { class: "sec-geo", text: geo, title: geoTip }),
        ]);
        // 窄屏（≤1180）容不下七列：那一档隐藏独立的归属地列，把地址缩成
        // 一行小字挂在 IP 下面，省出的宽度留给「操作」——否则按钮会被
        // 挤出容器直接看不见。宽屏下这行不显示。
        const ipCell = el("td", { class: "mono sec-ip" }, [
          el("span", { text: r.ip }),
          el("span", { class: "sec-ip-geo", text: geo, title: geoTip }),
        ]);
        // 过硬的 IP 直接给「永久封禁」：临时封一小时对这类来源没有意义，
        // 放出来它还会接着打。
        const overLimit = permaThreshold > 0 && r.count >= permaThreshold;
        let action;
        if (r.banned) {
          action = badge(r.permanent ? "已永久封禁" : "已封禁", "plain");
        } else {
          action = el("button", {
            class: "link" + (overLimit ? " danger" : ""),
            text: overLimit ? "永久封禁" : "封禁 " + banMinutesDefault + " 分钟",
            title: overLimit ? "失败 " + r.count + " 次，超过 " + permaThreshold + " 次阈值" : "",
            onclick: () => banIP(r.ip, overLimit),
          });
        }
        return el("tr", {}, [
          el("td", {}, [badge(src[0], src[1])]),
          ipCell,
          geoCell,
          el("td", {}, [badge(String(r.count), r.count >= 20 ? "err" : "warn")]),
          el("td", { class: "mono muted", text: r.last || "-" }),
          el("td", {}, [el("span", { class: "sec-detail", text: r.detail || "", title: r.detail || "" })]),
          el("td", {}, [action]),
        ]);
      });

      recBox.replaceChildren.apply(recBox, [
        rows.length ? el("table", { class: "data sec-table" }, [
          el("thead", {}, [el("tr", {}, ["来源", "IP", "归属地", "次数", "最近一次", "详情", "操作"].map((h) => el("th", { text: h })))]),
          el("tbody", {}, rows),
        ]) : emptyHint("这段时间内没有扫描或爆破记录"),
        reasons.length ? el("div", { class: "hint", style: "margin-top:10px", text: "部分数据源不可用：" + reasons.join("；") }) : null,
        el("div", { class: "hint", style: "margin-top:10px", text:
          "SSH 超过 " + (d.threshold || 5) + " 次失败会自动封禁 " + (d.ban_minutes || 60) + " 分钟"
          + (permaThreshold > 0 ? "，超过 " + permaThreshold + " 次直接永久封禁" : "")
          + "；扫描探测只做记录，不会自动封（误封正常爬虫的代价更高）。" }),
      ].filter(Boolean));
    } catch (e) {
      recMsg.className = "msg err";
      recMsg.textContent = e.message;
      recBox.replaceChildren();
    }
  };

  // 五个控件 + 按钮挤在一行时，每项只能分到 100 多像素，
  // 标签全靠 placeholder，填到一半就不知道自己在填什么。
  const addForm = el("form", { class: "form-grid" }, [
    field("动作", select([["accept", "放行"], ["drop", "拒绝"]], "accept")),
    field("协议", select([["tcp", "TCP"], ["udp", "UDP"], ["any", "全部"]], "tcp")),
    field("端口", el("input", { placeholder: "80 或 8000-8100" })),
    field("来源", el("input", { placeholder: "IP / CIDR，可空" })),
    field("备注", el("input", { placeholder: "可空" })),
    el("div", { class: "form-actions" }, [
      el("span", { class: "hint", text: "新增后需点上方「下发规则到内核」才会生效" }),
      el("button", { type: "submit", text: "添加规则" }),
    ]),
  ]);
  addForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    const kids = addForm.querySelectorAll("select, input");
    try {
      await api("POST", "/api/v1/firewall/rules", {
        action: kids[0].value, proto: kids[1].value,
        port: kids[2].value.trim(), source: kids[3].value.trim(), comment: kids[4].value.trim(),
      });
      kids[2].value = ""; kids[3].value = ""; kids[4].value = "";
      load();
    } catch (err) { alert(err.message); }
  });

  const applyBtn = el("button", { text: "下发规则到内核", onclick: async () => {
    if (!confirm("将重建 panelvps 表并立即生效。\nSSH 与面板端口会被自动放行。继续？")) return;
    try {
      const r = await api("POST", "/api/v1/firewall/apply", {});
      msg.className = "msg ok";
      msg.textContent = "已下发（" + r.backend + "），共 " + (r.ssh_ports || []).length + " 个 SSH 端口被强制放行";
      load();
    } catch (err) {
      msg.className = "msg err";
      msg.textContent = err.message;
    }
  } });

  winSel.addEventListener("change", loadRecords);

  const manualBan = (() => {
    const ip = el("input", { placeholder: "IP 地址", style: "max-width:200px" });
    const minutes = el("input", { placeholder: "分钟", value: "60", style: "max-width:100px" });
    const perm = el("input", { type: "checkbox" });
    const btn = el("button", { text: "封禁", onclick: async () => {
      try {
        const body = perm.checked
          ? { ip: ip.value.trim(), permanent: true }
          : { ip: ip.value.trim(), minutes: parseInt(minutes.value, 10) || 60 };
        await api("POST", "/api/v1/firewall/bans", body);
        ip.value = "";
        load();
        loadRecords();
      } catch (e) { alert(e.message); }
    } });
    return el("div", { class: "row wrap" }, [
      ip, minutes,
      el("label", { class: "row check-inline" }, [perm, el("span", { text: "永久" })]),
      btn,
    ]);
  })();

  root.replaceChildren(
    card("安全概览", [msg, statusBox, el("div", { class: "actions" }, [applyBtn])]),
    el("div", { class: "card section" }, [
      el("div", { class: "card-head" }, [
        el("div", {}, [el("h2", { text: "外网攻击记录" })]),
        el("div", { class: "row" }, [winSel, el("button", { class: "ghost", text: "刷新", onclick: loadRecords })]),
      ]),
      el("p", { class: "sub", text: "三个入口合在一起看：SSH 爆破来自 journald，面板撞库来自审计日志，网站扫描来自 Nginx / Apache 的访问日志。" }),
      recMsg,
      recBox,
    ]),
    card("防火墙规则", [addForm, rulesBox]),
    card("封禁管理", [manualBan, bansBox]),
    card("SSH 爆破防护", [sshBox]),
  );

  load();
  loadSSH();
  loadRecords();
}

// ---------- 日志 / 终端配色 ----------
//
// 黑底是默认：长时间盯日志、看终端输出更省眼。但截图、投屏、打印的场合
// 黑块很扎眼，所以给一个本地开关。只存在浏览器里（localStorage），不进配置——
// 它纯属显示偏好，换台电脑看不出来是正常的。
const LOG_THEME_KEY = "panelvps.logTheme";

// 两套 xterm 调色板。浅色不是把深色反过来：ANSI 的绿/黄在白底上必须压暗，
// 否则 `绿字 + 白底` 直接糊成一片。
const TERM_THEME = {
  dark: {
    background: "#0d1117", foreground: "#d1d7e0", cursor: "#7aa2f7", cursorAccent: "#0d1117",
    selectionBackground: "rgba(122,162,247,.30)",
    black: "#1b1f27", red: "#f7768e", green: "#9ece6a", yellow: "#e0af68",
    blue: "#7aa2f7", magenta: "#bb9af7", cyan: "#7dcfff", white: "#c0caf5",
    brightBlack: "#5a6478", brightRed: "#ff9aae", brightGreen: "#b9f27c", brightYellow: "#ffd68a",
    brightBlue: "#9ab8ff", brightMagenta: "#d4b0ff", brightCyan: "#a4e4ff", brightWhite: "#ffffff",
  },
  light: {
    background: "#fbfcfd", foreground: "#24292f", cursor: "#4f46e5", cursorAccent: "#fbfcfd",
    selectionBackground: "rgba(79,70,229,.18)",
    black: "#24292f", red: "#c1121f", green: "#1a7f37", yellow: "#8a5a00",
    blue: "#0b5cad", magenta: "#8250df", cyan: "#0e7490", white: "#6e7781",
    brightBlack: "#57606a", brightRed: "#d1242f", brightGreen: "#1f883d", brightYellow: "#bf8700",
    brightBlue: "#0969da", brightMagenta: "#a475f9", brightCyan: "#1b7c83", brightWhite: "#24292f",
  },
};

// 当前活着的终端（切页后置空）。改配色时要同时改已经建好的终端，
// 否则得刷新页面才生效。
let liveTerms = [];

function logTheme() {
  try { return localStorage.getItem(LOG_THEME_KEY) === "light" ? "light" : "dark"; } catch (e) { return "dark"; }
}

function applyLogTheme(mode) {
  const m = mode === "light" ? "light" : "dark";
  document.body.classList.toggle("log-light", m === "light");
  for (const s of liveTerms) {
    if (s && s.term) s.term.options.theme = TERM_THEME[m];
  }
  document.querySelectorAll("[data-log-theme]").forEach((b) => {
    b.textContent = m === "light" ? "深色底" : "浅色底";
    b.title = m === "light" ? "切回深色（长时间看日志更省眼）" : "切成浅色（截图、投屏、打印）";
  });
  try { localStorage.setItem(LOG_THEME_KEY, m); } catch (e) { /* 隐私模式下写不进去，不影响本次显示 */ }
}

// 两个入口（日志页、终端）共用同一套文案与状态
function logThemeButton() {
  const b = el("button", { class: "ghost btn-sm", "data-log-theme": "1", text: "浅色底", onclick: () => {
    applyLogTheme(logTheme() === "light" ? "dark" : "light");
  } });
  b.title = "切成浅色（截图、投屏、打印）";
  return b;
}

// ---------- 日志 ----------

function renderLogsView(root) {
  const sourceSel = select([], "panel");
  const linesSel = select([["100", "100 行"], ["200", "200 行"], ["500", "500 行"], ["1000", "1000 行"]], "200");
  const pre = el("pre", { class: "log tall", text: "" });
  const msg = el("div", { class: "msg" });
  // 大小这行单独放：它是「要不要清理」的唯一依据，不能只在悬停或下拉里出现
  const sizeLine = el("div", { class: "hint log-size", text: "统计中…" });
  const auto = el("input", { type: "checkbox" });
  const cleanBtn = el("button", { class: "ghost danger", text: "清理…", onclick: () => clean() });
  let sources = [];
  let journalBytes = 0;
  // 最近一次读到的结果：确认框里的「当前多大」用它，比来源列表新鲜
  let lastRead = null;

  const current = () => sources.find((s) => s.key === sourceSel.value) || {};

  // 文件来源：这次读到的真实文件大小（每 3 秒自动刷新都会更新）。
  // journal 来源：journald 的总占用，单条单元的量没有便宜的查法。
  const paintSize = (d) => {
    const s = current();
    const bits = [];
    if (s.kind === "file") {
      const size = d && typeof d.size === "number" ? d.size : s.size;
      bits.push("文件大小 " + fmtBytes(numv(size)));
      const mt = (d && d.mtime) || s.mtime;
      if (mt) bits.push("最后写入 " + fmtTime(mt));
    } else if (s.kind === "journal") {
      bits.push("journald 合计 " + fmtBytes(journalBytes));
      bits.push("该来源不单独统计");
    }
    sizeLine.textContent = bits.join(" · ") || "";
    // journal 来源清理的是全机日志，措辞也要跟着变
    cleanBtn.textContent = s.kind === "journal" ? "回收 journald…" : "清空此日志…";
    cleanBtn.disabled = !s.key;
  };

  const load = async () => {
    msg.className = "msg";
    msg.textContent = "读取中…";
    try {
      const d = await api("GET", "/api/v1/logs?source=" + encodeURIComponent(sourceSel.value) + "&lines=" + linesSel.value);
      lastRead = d;
      pre.textContent = (d.lines || []).join("\n") || "（无内容）";
      pre.scrollTop = pre.scrollHeight;
      msg.textContent = d.note || (d.has_more ? "已显示末尾 " + linesSel.value + " 行" : "");
      paintSize(d);
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  const loadSources = async () => {
    try {
      const d = await api("GET", "/api/v1/logs/sources");
      sources = d.items || [];
      journalBytes = numv(d.journal_bytes);
      const keep = sourceSel.value;
      sourceSel.replaceChildren.apply(sourceSel, sources.map((s) =>
        el("option", { value: s.key, text: sourceOption(s) })));
      if (sources.some((s) => s.key === keep)) sourceSel.value = keep;
      paintSize(null);
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  // 清空是不可逆的：文案必须写清「清谁、多大、会不会影响别的服务」，
  // 再让用户点一次确认。后端还要 confirm=CLEAN，两层都要过。
  const clean = async () => {
    const s = current();
    if (!s.key) return;
    const isFile = s.kind === "file";
    const fresh = lastRead && lastRead.source === s.key ? numv(lastRead.size) : 0;
    const before = isFile ? (fresh || numv(s.size)) : journalBytes;
    let text;
    if (isFile) {
      text = "将清空「" + s.label + "」\n" + (s.detail || "") +
        "\n当前 " + fmtBytes(before) + "\n\n文件本身会保留，nginx / 面板继续往同一个文件写，" +
        "不用重启任何服务。已写入的内容无法恢复。";
    } else {
      text = "将执行 journalctl --vacuum-size=50M，把 journald 的全部日志压到 50 MB 以下。" +
        "\n当前 " + fmtBytes(before) + "\n\n注意：journald 是全机共用的，" +
        "其它服务（SSH、系统日志等）的旧记录会一起被删掉。";
    }
    if (!confirm(text)) return;
    msg.className = "msg";
    msg.textContent = "清理中…";
    try {
      const r = await api("POST", "/api/v1/logs/clean", { source: s.key, confirm: "CLEAN", target_mb: 50 });
      await loadSources();
      await load();
      msg.className = "msg ok";
      msg.textContent = r.note + (numv(r.freed) > 0 ? "，释放 " + fmtBytes(numv(r.freed)) : "");
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  const setupAuto = () => {
    if (state.timer) { clearInterval(state.timer); state.timer = null; }
    if (auto.checked) state.timer = setInterval(load, 3000);
  };

  loadSources().then(load);

  sourceSel.addEventListener("change", load);
  linesSel.addEventListener("change", load);
  auto.addEventListener("change", setupAuto);

  root.replaceChildren(card("日志", [
    el("div", { class: "row wrap toolbar" }, [
      sourceSel, linesSel,
      el("label", { class: "row check-inline" }, [auto, el("span", { text: "自动刷新" })]),
      el("div", { class: "spacer" }),
      logThemeButton(),
      cleanBtn,
      el("button", { class: "ghost", text: "刷新", onclick: () => { loadSources(); load(); } }),
    ]),
    sizeLine,
    msg, pre,
    el("div", { class: "hint", text: "六个来源都是固定白名单，不接受任意路径。清空文件用的是截断而不是删除：删掉之后 nginx 会继续往一个谁也打不开的旧 inode 里写，日志从此消失。" }),
  ]));
}

// 下拉里的来源带上大小：选之前就知道哪个日志在涨
function sourceOption(s) {
  let t = s.label;
  if (s.kind === "file" && numv(s.size) > 0) t += " · " + fmtBytes(s.size);
  if (!s.present) t += "（不可用）";
  return t;
}

// ---------- 磁盘垃圾清理 ----------
//
// 这个页面回答的不是「谁占了大头」（那是磁盘下钻），而是「哪些一看就是垃圾、
// 可以现在收掉」。所以每一项都要写清删什么、不碰什么；只有 safe 项默认勾选，
// journald / Docker / 回收站这种有外部影响的留给用户自己决定。
function renderJunkView(root) {
  const gen = state.gen;
  const alive = () => gen === state.gen;

  let report = null;
  let timer = null;
  let seq = 0;
  let busy = false;
  let scanning = false;
  // 用户动过勾选后，重新扫描不再覆盖他的选择（否则每扫一次就白勾一次）
  let touched = false;
  const selected = new Set();
  const rowRefs = [];

  const tbody = el("tbody", {}, [tableNoticeRow("正在扫描…", 5)]);
  const msg = el("div", { class: "msg" });
  const summary = el("div", { class: "hint", text: "正在统计各类垃圾的占用…" });
  const diskLine = el("div", { class: "hint", text: "" });
  const selText = el("span", { class: "selection-text" });
  const selBytes = el("span", { class: "selection-size" });
  // 这两个 span 必须挂进选择栏，否则显示出来是一条空色带
  const selBar = el("div", { class: "selection-bar", style: "display:none" }, [selText, selBytes]);
  const headCb = el("input", { type: "checkbox", title: "全选可清理项" });
  const scanBtn = el("button", { class: "ghost", text: "重新扫描", onclick: () => load(true) });
  const cleanBtn = el("button", {
    class: "ghost danger", text: "清理选中", disabled: true,
    onclick: () => { if (selected.size) clean(Array.from(selected)); },
  });

  const items = () => (report && report.items) || [];
  const cleanable = () => items().filter((it) => it.present && numv(it.bytes) > 0);

  const syncBar = () => {
    let bytes = 0, n = 0;
    for (const it of items()) {
      if (!selected.has(it.key)) continue;
      n++;
      bytes += numv(it.bytes);
    }
    selBar.style.display = n ? "" : "none";
    selText.textContent = "已选 " + n + " 项";
    selBytes.textContent = fmtBytes(bytes);
    const list = cleanable();
    const on = list.filter((it) => selected.has(it.key)).length;
    headCb.checked = list.length > 0 && on === list.length;
    headCb.indeterminate = on > 0 && on < list.length;
    headCb.disabled = list.length === 0;
    cleanBtn.disabled = busy || scanning || n === 0;
    scanBtn.disabled = busy || scanning;
  };

  const applySelection = () => {
    for (const r of rowRefs) {
      const on = selected.has(r.it.key);
      r.cb.checked = on;
      r.tr.classList.toggle("selected", on);
    }
    syncBar();
  };

  const paint = (rep) => {
    report = rep;
    rowRefs.length = 0;
    if (!touched) {
      selected.clear();
      for (const it of items()) {
        if (it.default_on && it.present && numv(it.bytes) > 0) selected.add(it.key);
      }
    } else {
      // 清理或重扫后某些类别可能不再可清，勾选里不能留幽灵键
      for (const k of Array.from(selected)) {
        if (!cleanable().some((it) => it.key === k)) selected.delete(k);
      }
    }

    const rows = items().map((it) => {
      const cb = el("input", { type: "checkbox" });
      cb.disabled = !(it.present && numv(it.bytes) > 0);
      const tr = el("tr", {}, []);
      cb.addEventListener("change", () => {
        touched = true;
        if (cb.checked) selected.add(it.key); else selected.delete(it.key);
        tr.classList.toggle("selected", cb.checked);
        syncBar();
      });

      const hint = el("div", { class: "hint junk-hint" });
      if (!it.present) hint.textContent = it.note || "当前位置不存在或不可用";
      else if (numv(it.bytes) === 0) hint.textContent = it.note || "没有可清理的内容";
      else hint.textContent = it.hint + (it.note ? "（" + it.note + "）" : "");

      const size = numv(it.bytes) > 0
        ? el("span", { text: fmtBytes(it.bytes) })
        : el("span", { class: "muted", text: "0 B" });

      tr.replaceChildren(
        el("td", { class: "check" }, [cb]),
        el("td", { class: "junk-item" }, [
          el("div", { class: "junk-name" }, [
            el("strong", { text: it.label }),
            it.risk === "caution" ? badge("注意影响", "warn") : badge("可放心清理", "ok"),
          ]),
          el("div", { class: "mono muted junk-detail", text: it.detail }),
          hint,
        ]),
        el("td", { class: "mono" }, [size]),
        el("td", { class: "mono muted", text: it.files ? fmtNum(it.files) : "—" }),
        el("td", {}, [
          it.present && numv(it.bytes) > 0
            ? el("button", { class: "link danger", text: "清理", onclick: () => clean([it.key]) })
            : el("span", { class: "muted", text: "—" }),
        ]),
      );
      rowRefs.push({ it, cb, tr });
      return tr;
    });

    tbody.replaceChildren.apply(tbody, rows.length ? rows : [tableNoticeRow("没有可扫描的类别", 5)]);
    applySelection();

    const safe = items().filter((it) => it.risk === "safe" && it.present && numv(it.bytes) > 0);
    const safeBytes = safe.reduce((a, it) => a + numv(it.bytes), 0);
    summary.textContent = items().length
      ? "合计可回收 " + fmtBytes(numv(rep.total)) + " · " + fmtNum(numv(rep.files)) + " 个文件" +
        (safe.length ? "；其中安全项 " + fmtBytes(safeBytes) : "")
      : "";
  };

  const paintProgress = (st) => {
    summary.textContent = "正在扫描：" + (st.current || "…") +
      "（" + numv(st.done) + "/" + numv(st.total) + " 项）";
    if (!report) {
      tbody.replaceChildren(tableNoticeRow(
        "正在统计各类垃圾的占用… 已完成 " + numv(st.done) + "/" + numv(st.total) + " 项", 5));
    }
    syncBar();
  };

  const load = async (refresh) => {
    const my = ++seq;
    if (timer) { clearTimeout(timer); timer = null; }
    scanning = true;
    syncBar();
    msg.className = "msg";
    msg.textContent = "";
    try {
      const st = await api("GET", "/api/v1/system/junk" + (refresh ? "?refresh=1" : ""));
      if (!alive() || my !== seq) return;
      if (st.state === "running") {
        paintProgress(st);
        // 与磁盘占用分析同一节奏：扫描是后台任务，700ms 问一次进度
        timer = setTimeout(() => { if (alive() && my === seq) load(false); }, 700);
        return;
      }
      scanning = false;
      paint(st.report || { items: [] });
    } catch (e) {
      if (!alive() || my !== seq || isCancel(e)) return;
      scanning = false;
      msg.className = "msg err";
      msg.textContent = "扫描失败：" + e.message;
      summary.textContent = "";
      syncBar();
    }
  };

  // ---- 内存缓存 ----
  // 与磁盘垃圾放在同一页：都是「把占着但没用的东西放掉」，用户不该去两个地方找。
  // 但它不是删除动作——丢的是内核随时能重建的缓存，没有文件、没有路径。
  const memBtn = el("button", { class: "ghost", text: "释放缓存", disabled: true, onclick: () => dropCache() });
  const memLine = el("div", { class: "hint", text: "正在读取内存状况…" });
  const memBarBox = el("div", {});
  // 空 msg 会留下 28px 的空白（min-height + margin），这张卡本来就短，先藏起来
  const memMsg = el("div", { class: "msg", style: "display:none" });
  let memState = null;

  const paintMemory = (st) => {
    memState = st;
    const m = st.snapshot || {};
    const total = numv(m.total), avail = numv(m.available), free = numv(m.free);
    // 与概览同一套口径：已用 = 总量 - 可用，可回收 = 可用 - 空闲。
    const used = Math.max(0, total - avail);
    const cache = Math.max(0, avail - free);
    const cacheAll = numv(m.cache_all);

    if (!st.supported) {
      memLine.textContent = st.reason || "当前环境不支持内存清理";
      memBarBox.replaceChildren();
      memBtn.disabled = true;
      memBtn.title = st.reason || "";
      return;
    }
    const share = total > 0 ? used / total : 0;
    memLine.textContent = "已用 " + fmtBytes(used) + " / 共 " + fmtBytes(total) +
      " · 可回收 " + fmtBytes(cache) + " · 空闲 " + fmtBytes(free) +
      (cacheAll > 0 ? " · 缓存合计 " + fmtBytes(cacheAll) : "");
    memBarBox.replaceChildren(bar([
      { pct: pct(used, total), cls: "used" + (share >= 0.9 ? " crit" : share >= 0.75 ? " warn" : ""),
        title: "已用 " + fmtBytes(used) },
      { pct: pct(cache, total), cls: "cache", title: "可回收缓存 " + fmtBytes(cache) },
    ]));
    memBtn.disabled = !st.can_clean;
    memBtn.title = st.can_clean ? "" : (st.reason || "");
    if (!st.can_clean && st.reason) memLine.textContent += "　—— " + st.reason;
  };

  const loadMemory = async () => {
    try {
      const st = await api("GET", "/api/v1/system/memory");
      if (!alive()) return;
      paintMemory(st);
    } catch (e) {
      if (!isCancel(e) && alive()) memLine.textContent = "读取内存状况失败：" + e.message;
    }
  };

  // 不删任何东西，所以确认框的重点不是「不可恢复」，而是「别指望它省内存」：
  // 丢缓存会让「已用」立刻变好看，进程占用却一分没动，不写清楚就是在骗人。
  const dropCache = async () => {
    const ask = "将丢弃系统缓存：\n" +
      "· 页缓存（文件内容、目录项、索引节点）\n" +
      "· 可回收的 slab\n\n" +
      "影响：\n" +
      "· 不会减少任何进程占用，swap 也不动\n" +
      "· 「已用」会下降，降的是页缓存；系统需要重新读盘，短时间内变慢属正常\n" +
      "· 数据库的 buffer pool 属于进程内存，不受影响\n\n" +
      "继续？";
    if (!confirm(ask)) return;
    memBtn.disabled = true;
    memMsg.className = "msg";
    memMsg.style.display = "";
    memMsg.textContent = "正在刷脏页并丢弃缓存…";
    try {
      const r = await api("POST", "/api/v1/system/memory/clean",
        { level: 3, confirm: "CLEAN" }, { timeout: 120000 });
      memMsg.className = "msg ok";
      memMsg.textContent = r.note || "已清理。";
      if (memState) paintMemory(Object.assign({}, memState, { snapshot: r.after }));
    } catch (e) {
      memMsg.className = "msg err";
      memMsg.textContent = "清理失败：" + e.message;
    } finally {
      loadMemory();
    }
  };

  const memCard = el("div", { class: "card section" }, [
    el("div", { class: "card-head" }, [
      el("div", {}, [
        el("h2", { text: "内存缓存" }),
        el("div", { class: "sub", text: "只丢弃可回收的页缓存与 slab，不动进程内存、不动 swap" }),
      ]),
      memBtn,
    ]),
    memLine,
    memBarBox,
    memMsg,
    el("div", { class: "hint", style: "margin-top:10px", text: "清理前后都是真实读数：缓存合计降了多少、可用内存涨了多少，做完写在这里。进程占用不会因此减少——这是「丢缓存」不是「省内存」。" }),
  ]);

  const loadDisk = async () => {
    try {
      const d = await api("GET", "/api/v1/system/stat");
      if (!alive()) return;
      const m = d.metrics || {};
      const total = numv(m.disk_total), used = numv(m.disk_used);
      diskLine.textContent = total > 0
        ? "磁盘已用 " + fmtBytes(used) + " / 共 " + fmtBytes(total) +
          "，可用 " + fmtBytes(Math.max(0, total - used))
        : "当前系统读不到磁盘容量（非 Linux 开发环境）";
    } catch (e) {
      if (!isCancel(e) && alive()) diskLine.textContent = "";
    }
  };

  // 不可逆：确认框逐条列出「清什么、多大、有什么影响」，与后端的
  // confirm=CLEAN 是两层，误点一次按钮不会直接删东西。
  const clean = async (keys) => {
    const picked = items().filter((it) => keys.indexOf(it.key) >= 0);
    if (!picked.length) return;
    const total = picked.reduce((a, it) => a + numv(it.bytes), 0);
    const lines = picked.map((it) => "· " + it.label + " — " + fmtBytes(numv(it.bytes)) +
      (it.files ? "（" + fmtNum(it.files) + " 个文件）" : ""));
    const caution = picked.filter((it) => it.risk === "caution");
    let text = "将永久清理以下内容：\n" + lines.join("\n") + "\n合计 " + fmtBytes(total) + "。";
    if (caution.length) {
      text += "\n\n注意影响：\n" + caution.map((it) => "· " + it.label + "：" + it.hint).join("\n");
    }
    text += "\n\n删除后无法恢复，确认继续？";
    if (!confirm(text)) return;

    busy = true;
    syncBar();
    msg.className = "msg";
    msg.textContent = "清理中…";
    try {
      const r = await api("POST", "/api/v1/system/junk/clean",
        { keys, confirm: "CLEAN" }, { timeout: 180000 });
      const errs = (r.items || []).filter((x) => x.error);
      const notes = (r.items || []).filter((x) => x.note && !x.error)
        .map((x) => x.label + "：" + x.note);
      msg.className = errs.length ? "msg err" : "msg ok";
      msg.textContent = "已释放 " + fmtBytes(numv(r.freed)) + "（" + fmtNum(numv(r.files)) + " 个文件）" +
        (notes.length ? "。" + notes.join("；") : "") +
        (errs.length ? "；失败 " + errs.length + " 项：" +
          errs.map((x) => x.label + "（" + x.error + "）").join("；") : "");
      selected.clear();
      touched = false;
      report = null;
      await load(true);
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = "清理失败：" + e.message;
    } finally {
      busy = false;
      syncBar();
    }
  };

  headCb.addEventListener("change", () => {
    touched = true;
    if (headCb.checked) cleanable().forEach((it) => selected.add(it.key));
    else selected.clear();
    applySelection();
  });

  loadMemory();
  loadDisk();
  load(false);

  root.replaceChildren(memCard, card("磁盘垃圾", [
    el("div", { class: "row wrap toolbar" }, [
      scanBtn,
      el("span", { class: "tool-divider" }),
      el("span", { class: "hint", text: "只处理白名单位置，正在写的日志与运行中的容器不碰" }),
      el("div", { class: "spacer" }),
      cleanBtn,
    ]),
    diskLine,
    selBar,
    summary,
    msg,
    el("div", { class: "table-wrap" }, [
      el("table", { class: "data junk-table" }, [
        el("thead", {}, [el("tr", {}, [
          el("th", { class: "check" }, [headCb]),
          el("th", { text: "类别" }),
          el("th", { text: "占用" }),
          el("th", { text: "文件数" }),
          el("th", { text: "操作" }),
        ])]),
        tbody,
      ]),
    ]),
    el("div", { class: "hint", text: "白名单：APT 安装包、journald、已轮转日志、/tmp 与 /var/tmp 中 7 天未修改的顶层文件、崩溃转储、/root 下的构建缓存、Docker 悬空镜像、面板回收站。占用按文件逻辑大小统计，与 du 的块占用可能略有差异；标「注意影响」的项默认不勾选。" }),
  ]));

  // 切页时停掉轮询，避免回来时还在改旧 DOM
  state.cleanup = () => {
    if (timer) clearTimeout(timer);
    timer = null;
    seq++;
  };
}

// ---------- 中转 ----------

function renderRelayView(root) {
  const list = el("div", {});
  const err = el("div", { class: "msg err" });
  const total = el("div", { class: "mono muted" });

  root.replaceChildren(
    el("div", { class: "card section" }, [
      el("h2", { text: "中转（端口转发）" }),
      el("p", { class: "sub", text: "把本机端口收到的字节原样转发到目标地址。规则跑在「中转机」上——也就是你能直连的那台机器，通常和跑代理的机器不是同一台。" }),
      el("p", { class: "sub", text: "协议内容全程透传：REALITY、TLS、gRPC 都不受影响，服务端不用改任何配置。客户端只要把地址换成中转机的地址和端口。" }),
      el("p", { class: "hint", text: "命令行也能跑：panelvps relay -listen :8443 -to 目标IP:端口（不需要装面板、不建数据库）。" }),
    ]),
    el("div", { class: "card section" }, [
      el("div", { class: "card-head" }, [
        el("div", {}, [el("h2", { text: "规则" }), total]),
        el("button", { class: "ghost", text: "+ 新建中转", onclick: () => relayForm(null, refresh) }),
      ]),
      list,
    ]),
    err,
  );

  const refresh = async () => {
    try {
      const data = await api("GET", "/api/v1/relays");
      paintRelays(list, data.rules || []);
      const sum = (data.rules || []).reduce((a, r) => ({
        up: a.up + (r.stats.up || 0), down: a.down + (r.stats.down || 0),
        active: a.active + (r.stats.active || 0),
      }), { up: 0, down: 0, active: 0 });
      total.textContent = "共 " + (data.rules || []).length + " 条 · 上行 " + fmtBytes(sum.up)
        + " · 下行 " + fmtBytes(sum.down) + " · 活跃连接 " + sum.active;
      err.textContent = "";
    } catch (e) {
      if (e.status === 401) { renderLogin("会话已失效，请重新登录"); return; }
      err.textContent = e.message;
    }
  };

  window.__relayRefresh = refresh;
  refresh();
  state.timer = setInterval(refresh, 5000);
}

function paintRelays(box, rules) {
  if (!rules.length) {
    box.replaceChildren(el("p", { class: "sub", text: "还没有中转规则。点击右上角「新建中转」开始。" }));
    return;
  }
  box.replaceChildren.apply(box, rules.map(relayCard));
}

function relayCard(r) {
  const st = r.stats || {};
  const netLabel = r.network === "both" ? "TCP + UDP" : r.network.toUpperCase();
  const statusBadge = r.enabled
    ? (st.running ? badge("运行中", "ok") : badge("未监听", "warn"))
    : badge("已停用", "warn");

  const detail = el("div", { class: "mono muted" },
    [el("span", { text: ":" + r.listen_port + " → " + r.target + "   " + netLabel
      + "   ↑" + fmtBytes(st.up || 0) + " ↓" + fmtBytes(st.down || 0)
      + "   连接 " + (st.active || 0) + " / " + (st.total || 0) })]);

  const body = [
    el("div", { class: "row" }, [
      el("strong", { text: r.name || ("中转-" + r.listen_port) }),
      statusBadge,
    ]),
    detail,
  ];
  if (st.last_error) {
    body.push(el("div", { class: "hint", style: "color:var(--danger)", text: st.last_error }));
  }

  return el("div", { class: "inbound" }, [
    el("div", { class: "inbound-head" }, [
      el("div", {}, body),
      el("div", { class: "row" }, [
        el("button", { class: "ghost", text: "编辑", onclick: () => relayForm(r, () => window.__relayRefresh && window.__relayRefresh()) }),
        el("button", {
          class: "ghost", text: r.enabled ? "停用" : "启用",
          onclick: () => toggleRelay(r),
        }),
        el("button", { class: "ghost danger", text: "删除", onclick: () => removeRelay(r) }),
      ]),
    ]),
  ]);
}

async function toggleRelay(r) {
  try {
    await api("POST", "/api/v1/relays/" + r.id + "/toggle", {});
    if (window.__relayRefresh) window.__relayRefresh();
  } catch (e) {
    modal("操作失败", [el("p", { class: "msg err", text: e.message })]);
  }
}

async function removeRelay(r) {
  const del = async () => {
    await api("DELETE", "/api/v1/relays/" + r.id, {});
    m.close();
    if (window.__relayRefresh) window.__relayRefresh();
  };
  const delBtn = el("button", { class: "danger", text: "删除规则", onclick: async () => {
    delBtn.disabled = true;
    try { await del(); } catch (e) { msg.className = "msg err"; msg.textContent = e.message; delBtn.disabled = false; }
  } });
  const msg = el("div", { class: "msg" });
  const m = modal("删除中转规则", [
    el("p", { text: "确定删除「" + (r.name || r.listen_port) + "」吗？删除后监听端口会立即释放。" }),
    el("div", { class: "row" }, [
      el("button", { class: "ghost", text: "取消", onclick: () => m.close() }),
      delBtn,
    ]),
    msg,
  ]);
}

function relayForm(existing, after) {
  const name = el("input", { placeholder: "例如：回家中转", value: existing ? (existing.name || "") : "" });
  const listen = el("input", { value: existing ? (existing.listen || "0.0.0.0") : "0.0.0.0" });
  const port = el("input", {
    type: "number", min: "1", max: "65535",
    value: existing ? String(existing.listen_port) : String(randomPort()),
    style: "flex:1;min-width:0",
  });
  const roll = el("button", { class: "ghost", text: "随机", style: "flex:0 0 auto", onclick: () => { port.value = String(randomPort()); } });
  const target = el("input", { placeholder: "目标IP:端口，例如 204.197.163.238:47736", value: existing ? (existing.target || "") : "" });
  const network = select([["tcp", "TCP"], ["udp", "UDP"], ["both", "TCP + UDP"]], existing ? existing.network : "tcp");
  const msg = el("div", { class: "msg" });

  const submit = el("button", { text: existing ? "保存" : "创建", onclick: async () => {
    submit.disabled = true;
    msg.className = "msg";
    msg.textContent = existing ? "保存中…" : "创建中…";
    const body = {
      name: name.value.trim(),
      listen: listen.value.trim() || "0.0.0.0",
      listen_port: parseInt(port.value, 10) || 0,
      target: target.value.trim(),
      network: network.value,
    };
    try {
      if (existing) await api("PATCH", "/api/v1/relays/" + existing.id, body);
      else await api("POST", "/api/v1/relays", body);
      m.close();
      if (after) after();
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
      submit.disabled = false;
    }
  } });

  const m = modal(existing ? "编辑中转" : "新建中转", [
    field("名称", name, "只影响显示"),
    el("div", { class: "row" }, [
      field("监听地址", listen, "0.0.0.0 = 全网卡（含 IPv6）"),
      field("监听端口", el("div", { class: "row", style: "gap:6px" }, [port, roll]), "客户端连这个端口"),
    ]),
    field("目标地址", target, "中转机要能访问到的地址：host:port"),
    field("协议", network, "代理流量选 TCP；游戏/UDP 应用才需要 UDP"),
    el("div", { class: "hint", text: "填完后客户端连接「中转机 IP:监听端口」即可，协议的其余参数一律不变。" }),
    submit,
    msg,
  ]);
}

// ---------- 网站 ----------

function renderSitesView(root) {
  const banner = el("div", { class: "banner", style: "display:none" });
  const listBox = el("div");
  const msg = el("div", { class: "msg" });
  let meta = { nginx: {}, root: "", email: "" };

  const load = async () => {
    try {
      const d = await api("GET", "/api/v1/sites");
      meta = d;
      const n = d.nginx || {};
      if (!n.ok) {
        banner.style.display = "block";
        banner.textContent = "Nginx 不可用：" + (n.message || "未安装或配置校验未通过") +
          "。可到「商店」安装 Nginx 后再试。";
      } else {
        banner.style.display = "none";
      }
      const cards = (d.items || []).map((s) => siteCard(s, load));
      listBox.replaceChildren(cards.length ? el("div", { class: "grid g2" }, cards) : emptyHint("还没有站点"));
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  const newBtn = el("button", { text: "新建站点", onclick: () => siteForm(load, meta) });

  root.replaceChildren(
    card("网站", [
      banner,
      el("div", { class: "row wrap toolbar" }, [
        newBtn,
        el("button", { class: "ghost", text: "刷新", onclick: load }),
        el("div", { class: "spacer" }),
        el("span", { class: "hint mono", text: "站点根目录：" + (meta.root || "/var/www") }),
      ]),
      msg,
      listBox,
    ]),
  );
  load();
}

function siteCard(s, reload) {
  const sslBadge = s.ssl
    ? badge("HTTPS · 到期 " + (s.cert_expiry || "?"), "ok")
    : badge("HTTP", "warn");
  const actions = el("div", { class: "row wrap" }, [
    el("button", { class: "ghost", text: "重新下发", onclick: async () => {
      try { await api("POST", "/api/v1/sites/" + s.id + "/apply", {}); reload(); }
      catch (e) { alert(e.message); }
    } }),
    el("button", { class: "ghost", text: "查看配置", onclick: async () => {
      try {
        const d = await api("GET", "/api/v1/sites/" + s.id + "/preview");
        const pre = el("pre", { class: "log tall", text: d.config });
        modal("Nginx 配置 · " + d.path, [pre]);
      } catch (e) { alert(e.message); }
    } }),
    s.ssl ? null : el("button", { class: "ghost", text: "申请证书", onclick: async () => {
      if (!confirm("将为 " + s.domain + " 申请 Let's Encrypt 证书并启用 HTTPS。\n请确认域名已解析到本机且 80 端口可访问。")) return;
      try {
        const job = await api("POST", "/api/v1/sites/" + s.id + "/ssl", {});
        watchJob(job, reload);
      } catch (e) { alert(e.message); }
    } }),
    el("button", { class: "link danger", text: "删除", onclick: async () => {
      if (!confirm("删除站点 " + s.domain + " 的 Nginx 配置？网站文件会保留。")) return;
      try { await api("DELETE", "/api/v1/sites/" + s.id + "?confirm=1", {}); reload(); }
      catch (e) { alert(e.message); }
    } }),
  ]);

  return el("div", { class: "card site-card" }, [
    el("div", { class: "row spread" }, [
      el("div", {}, [el("h3", { text: s.domain }), el("div", { class: "hint mono", text: s.root })]),
      sslBadge,
    ]),
    el("div", { class: "row wrap", style: "margin:10px 0" }, [
      badge(s.kind === "php" ? "PHP " + s.php_version : "静态", "muted"),
      badge("端口 " + s.port, "muted"),
      badge(s.enabled ? "已启用" : "已停用", s.enabled ? "ok" : "warn"),
    ]),
    actions,
  ]);
}

function siteForm(reload, meta) {
  const name = el("input", { placeholder: "站点名（小写字母/数字/-）" });
  const domain = el("input", { placeholder: "example.com" });
  const kind = select([["static", "静态站点"], ["php", "PHP 站点"]], "static");
  const php = el("input", { placeholder: "PHP 版本，如 8.2", value: "8.2" });
  const port = el("input", { placeholder: "80", value: "80" });
  const createRoot = el("input", { type: "checkbox" });
  createRoot.checked = true;

  const body = [
    field("站点名", name, "会生成 panelvps-<name>.conf"),
    field("域名", domain, "多个域名请分别建站"),
    field("类型", kind),
    field("PHP 版本", php, "仅 PHP 站点需要；需先安装对应 php-fpm"),
    field("HTTP 端口", port),
    el("label", { class: "row" }, [createRoot, el("span", { text: "同时创建站点目录与占位首页" })]),
    el("div", { class: "hint", text: "站点根目录会落在 " + (meta.root || "/var/www") + " 之下；证书申请前请先让域名解析到本机。" }),
    el("div", { class: "msg err" }),
  ];
  const submit = el("button", { text: "创建并下发" });
  const m = modal("新建站点", body.concat([el("div", { class: "actions" }, [submit])]));
  const errBox = body[body.length - 1];

  submit.addEventListener("click", async () => {
    submit.disabled = true;
    try {
      await api("POST", "/api/v1/sites", {
        name: name.value.trim(), domain: domain.value.trim(), kind: kind.value,
        php_version: php.value.trim(), port: parseInt(port.value, 10) || 80,
        create_root: createRoot.checked,
      });
      m.close();
      reload();
    } catch (e) {
      errBox.textContent = e.message;
    } finally { submit.disabled = false; }
  });
}

// ---------- 软件商店 ----------

// 软件 logo：品牌色圆角瓷片 + 白色线性图形（24 网格，统一 1.9 描边）。
// 不引外链图片：面板经常部署在没外网 DNS 的机器上，图片挂了整列都会变成碎图标。
const APP_LOGOS = {
  nginx: { bg: "#009639", d: "M6 18.5V5.5l12 13V5.5" },
  docker: {
    bg: "#2496ED",
    d: "M4 15h16c0 2.8-2.4 5-5.6 5H9.6C6.4 20 4 17.8 4 15zM6.5 11.8h3v3h-3zM10.5 11.8h3v3h-3zM14.5 11.8h3v3h-3z",
  },
  redis: { bg: "#D63A2F", d: "M4 8.5 12 4.5l8 4-8 4zM4 12.2l8 4 8-4M4 15.9l8 4 8-4" },
  mariadb: {
    bg: "#003545",
    d: "M4 7c0-1.7 3.6-3 8-3s8 1.3 8 3-3.6 3-8 3-8-1.3-8-3m0 0v10c0 1.7 3.6 3 8 3s8-1.3 8-3V7M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3",
  },
  php: { bg: "#777BB4", d: "M8.5 7.5 4.5 12l4 4.5M15.5 7.5l4 4.5-4 4.5M13 5.5 11 18.5" },
  git: {
    bg: "#F05032",
    d: "M7 6.7v10.6M8.7 14.5h4.3a4 4 0 0 0 4-4V8.7M5.3 5a1.7 1.7 0 1 0 3.4 0 1.7 1.7 0 1 0-3.4 0M5.3 17a1.7 1.7 0 1 0 3.4 0 1.7 1.7 0 1 0-3.4 0M15.3 7a1.7 1.7 0 1 0 3.4 0 1.7 1.7 0 1 0-3.4 0",
  },
  htop: { bg: "#0F766E", d: "M5 18V10M10 18V5M15 18v-5M20 18V8M4 20.5h16" },
  curl: { bg: "#1B4B66", d: "M12 4v12M8 12l4 4 4-4M4 20h16" },
  certbot: {
    bg: "#2C6ECB",
    d: "M12 4l7 2.6v5c0 4.3-2.9 7.2-7 8.3-4.1-1.1-7-4-7-8.3v-5zM9 11.5l2.2 2.2 4.3-4.3",
  },
  unzip: { bg: "#C2801A", d: "M5 4.5h14v15H5zM12 4.5v15M12 7.5h2M12 10.5h-2M12 13.5h2M12 16.5h-2" },
  xray: { bg: "#5B4BE0", d: "M5 5l14 14M19 5 5 19" },
  sqlite3: { bg: "#0F4C81", d: "M5 19c6.5 1 12.5-4 14-14-8.5 0-13.5 5-14 14zM5 19l7.5-7.5" },
};

function appLogo(slug, size) {
  const s = size || 36;
  const meta = APP_LOGOS[slug] || { bg: "#64748b", d: "M7 7h10v10H7z" };
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("viewBox", "0 0 36 36");
  svg.setAttribute("width", s);
  svg.setAttribute("height", s);
  svg.setAttribute("class", "app-logo");
  svg.setAttribute("aria-hidden", "true");

  const rect = document.createElementNS(ns, "rect");
  rect.setAttribute("width", "36");
  rect.setAttribute("height", "36");
  rect.setAttribute("rx", "10");
  rect.setAttribute("fill", meta.bg);

  const g = document.createElementNS(ns, "g");
  g.setAttribute("transform", "translate(6 6)");
  g.setAttribute("fill", "none");
  g.setAttribute("stroke", "#fff");
  g.setAttribute("stroke-width", "1.9");
  g.setAttribute("stroke-linecap", "round");
  g.setAttribute("stroke-linejoin", "round");
  g.setAttribute("opacity", ".96");
  const p = document.createElementNS(ns, "path");
  p.setAttribute("d", meta.d);
  g.appendChild(p);

  svg.appendChild(rect);
  svg.appendChild(g);
  return svg;
}

// 软件管理分成「商店」和「已安装软件」两页：
//
// 商店只认内嵌清单（12 个），而用户 SSH 装的 TigerVNC、XFCE 这些根本不在
// 清单里——偏偏它们才是吃内存的大头。两个视角共用同一个入口，装与卸不用去
// 两个地方找。上次选的页签记在 localStorage 里，刷新不会跳回商店。
function renderStoreView(root) {
  const KEY = "pv-soft-tab";
  let tab = localStorage.getItem(KEY) === "packages" ? "packages" : "store";
  const tabs = [
    ["store", "商店"],
    ["packages", "已安装软件"],
  ];
  const btns = tabs.map(([k, label]) => el("button", { text: label, "data-k": k }));
  const seg = el("div", { class: "seg" }, btns);
  const host = el("div");

  const paint = () => {
    btns.forEach((b) => b.classList.toggle("on", b.dataset.k === tab));
    localStorage.setItem(KEY, tab);
    if (tab === "packages") renderPackagesPane(host);
    else renderStorePane(host);
  };
  btns.forEach((b) => b.addEventListener("click", () => { tab = b.dataset.k; paint(); }));

  root.replaceChildren(el("div", { class: "seg-wrap" }, [seg]), host);
  paint();
}

function renderStorePane(root) {
  const search = el("input", { placeholder: "搜索软件…", style: "max-width:240px" });
  const cat = select([["", "全部类别"]], "");
  const viewSel = select([["list", "列表"], ["card", "卡片"]], localStorage.getItem("pv-store-view") || "list");
  cat.style.maxWidth = "160px";
  viewSel.style.maxWidth = "110px";
  const grid = el("div");
  const listBox = el("div", { class: "table-wrap freeze" });
  const msg = el("div", { class: "msg" });
  let all = [];
  let supported = true;

  const matches = () => {
    const q = search.value.trim().toLowerCase();
    const c = cat.value;
    return all.filter((m) =>
      (!c || m.category === c) &&
      (!q || (m.name + " " + m.slug + " " + m.summary).toLowerCase().includes(q)));
  };

  const paint = () => {
    const items = matches();
    // 已安装永远排在最上面：用户回商店十次有九次是来看「我装了什么 / 能不能卸」，
    // 混在一起按 slug 排序会让已安装项散落在中间。
    const installed = items.filter((m) => m.installed);
    const rest = items.filter((m) => !m.installed);
    const listMode = viewSel.value === "list";
    grid.style.display = listMode ? "none" : "";
    listBox.style.display = listMode ? "" : "none";
    localStorage.setItem("pv-store-view", viewSel.value);
    if (!items.length) {
      grid.replaceChildren();
      listBox.replaceChildren(emptyHint("没有匹配的软件"));
      return;
    }
    if (listMode) {
      listBox.replaceChildren(storeTable(installed, rest, supported, () => load()));
    } else {
      grid.replaceChildren.apply(grid, [
        storeGroup("已安装", installed, "ok", supported, () => load()),
        storeGroup("可安装", rest, "muted", supported, () => load()),
      ].filter(Boolean));
    }
  };

  const load = async () => {
    try {
      const d = await api("GET", "/api/v1/store");
      all = d.items || [];
      supported = d.supported;
      if (!supported) {
        msg.className = "msg err";
        msg.textContent = d.reason;
      }
      const cats = Array.from(new Set(all.map((m) => m.category)));
      cat.replaceChildren(el("option", { value: "", text: "全部类别" }),
        ...cats.map((k) => el("option", { value: k, text: k })));
      paint();
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  search.addEventListener("input", paint);
  cat.addEventListener("change", paint);
  viewSel.addEventListener("change", paint);

  // 软件商店是「沙箱挡路」最先暴露的地方：apt 装包要写 /usr /etc /var，
  // 而旧单元的 ProtectSystem 会让 dpkg 在 unpack 阶段报 read-only file
  // system —— 四十行日志之后才失败，用户看到的却只是「安装失败」。
  // 单元与内置版本不一致时进门就说，别等到装了一半。
  const unitWarn = el("div", { class: "banner update-banner", style: "display:none" });
  (async () => {
    try {
      const u = await api("GET", "/api/v1/system/unit");
      if (!u.present || u.match) return;
      unitWarn.style.display = "";
      unitWarn.replaceChildren(
        el("span", { text: "磁盘上的服务单元是旧版本：它的沙箱策略会让装包报 read-only file system。" }),
        el("button", { class: "ghost", text: "去设置同步", onclick: () => renderApp("settings") }),
      );
    } catch (_) {
      // 非 Linux、无 systemd、或接口不可用：不打扰
    }
  })();

  root.replaceChildren(card("软件商店", [
    el("div", { class: "hint", text: "清单是声明式的（apt / 下载 / 解压 / 写文件 / 路径 / 服务 / 校验），不含自由脚本。安装会真实调用 apt 或下载二进制，可能需要几分钟。" }),
    unitWarn,
    el("div", { class: "row wrap toolbar" }, [search, cat, viewSel,
      el("div", { class: "spacer" }),
      el("button", { class: "ghost", text: "刷新", onclick: load })]),
    msg, listBox, grid,
  ]));
  load();
}

// ---------- 已安装软件（dpkg 视角） ----------

// 判据只有一个参照物：**面板自己是什么时候装进来的**。
//
// 面板落地之前磁盘上的一切都来自镜像，不管你当时在不在场。这个时刻写在各
// 安装产物的 btime 里（数据目录、配置文件、服务单元），是文件系统的事实，
// 不用从 apt 日志里推断——前三版判据全败在同一点上：镜像构建脚本跑的是
//
//	apt-get -y install intel-microcode locales vim wget cloud-init ...
//
// 和你自己敲的逐字相同，日志里没有任何字段能区分「构建脚本」和「真人」。
//
// 「能不能卸」和「是不是你的」这版彻底分开：面板之前就在的包（镜像自带的
// VNC 桌面正是用户想卸的东西）照样给入口，只是降级显示、写明「面板安装前」。
function renderPackagesPane(root) {
  const search = el("input", { placeholder: "搜索包名或说明…", style: "max-width:260px" });
  const kindSel = select([["post", "面板装好后"], ["pre", "面板安装前"], ["running", "运行中"], ["all", "全部"]], "post");
  kindSel.style.maxWidth = "150px";
  const sortSel = select([["time", "按装于"], ["size", "按体积"], ["name", "按名称"]], "time");
  sortSel.style.maxWidth = "120px";
  const msg = el("div", { class: "msg" });
  const baseLine = el("div", { class: "hint" });
  const wrap = el("div", { class: "table-wrap freeze" });
  const foot = el("div", { class: "hint", style: "margin-top:10px" });
  let all = [];
  let supported = true;
  let base = { at: 0, source: "" };
  let counts = { post: 0, pre: 0, protected: 0, running: 0, dep: 0 };

  const pad2 = (n) => String(n).padStart(2, "0");
  const fmtStamp = (sec) => {
    const d = new Date(sec * 1000);
    return d.getFullYear() + "-" + pad2(d.getMonth() + 1) + "-" + pad2(d.getDate())
      + " " + pad2(d.getHours()) + ":" + pad2(d.getMinutes());
  };

  // 把分界线写成人能核对的一句话：日期 + 这个时间是哪儿读出来的。
  const paintBase = () => {
    baseLine.textContent = base.at
      ? "面板装于 " + fmtStamp(base.at) + "（取自" + (base.source || "安装产物") + "的创建时间）。这个时间之前就在磁盘上的包，一律算「面板安装前」——镜像构建那批 apt 命令和你敲的逐字相同，日志里分不出来。"
      : "查不到面板的安装时间（数据目录、配置文件、服务单元都读不到时间戳），已把全部包按「面板安装前」处理。";
  };

  // 装于时间只在 dpkg 日志里有记录时才是非零；查不到的排到最后，
  // 别让它们插进时间线中间，看着像是某个具体日子装的。
  const byTime = (a, b) => {
    const ta = a.installed_at || 0, tb = b.installed_at || 0;
    if (ta !== tb) return tb - ta;
    return (b.size_kb || 0) - (a.size_kb || 0);
  };

  const view = () => {
    const q = search.value.trim().toLowerCase();
    let items = all.filter((p) => !q || (p.name + " " + p.summary).toLowerCase().includes(q));
    switch (kindSel.value) {
      case "post": items = items.filter((p) => p.era === "post"); break;
      case "pre": items = items.filter((p) => p.era !== "post"); break;
      case "running": items = items.filter((p) => p.running); break;
    }
    if (sortSel.value === "name") return items.slice().sort((a, b) => a.name.localeCompare(b.name));
    if (sortSel.value === "size") return items.slice().sort((a, b) => (b.size_kb - a.size_kb) || a.name.localeCompare(b.name));
    return items.slice().sort(byTime);
  };

  // 禁卸的包按原因细分标签：库和「Priority: required」都是禁卸，
  // 但读者关心的是哪一种。
  const sysLabel = (p) => {
    const w = p.protected || "";
    if (w.startsWith("库文件")) return "系统库";
    if (w.includes("Essential") || w.includes("required")) return "系统必需";
    if (w.includes("重要")) return "系统重要";
    return "系统组件";
  };

  // 副行一行字：禁卸的写理由，其余写装于哪天。
  const subText = (p) => {
    if (p.removable === false) return p.protected || "系统组件";
    const at = p.installed_at ? "装于 " + fmtDate(new Date(p.installed_at * 1000)) : "装于时间未知（日志已轮转）";
    return p.kind === "dep" ? at + " · 自动依赖" : at;
  };

  const actCell = (p) => {
    // 硬闸：Essential / required / 当前内核 / 库 / 黑名单。禁卸理由放 title。
    if (p.removable === false) return el("td", { title: p.protected || "" }, [badge(sysLabel(p), "muted")]);
    // 面板安装前就在的包：能卸，但入口降一级——它不是用户装的东西。
    if (p.era !== "post") {
      return el("td", {}, [el("button", {
        class: "link quiet", text: "仍要卸载",
        title: "面板安装前就在这个系统里。卸之前先看清连带清单。",
        onclick: () => purgeDialog(p.name, load),
      })]);
    }
    return el("td", {}, [el("button", { class: "link danger", text: "卸载", onclick: () => purgeDialog(p.name, load) })]);
  };

  const paint = () => {
    const items = view();
    if (!items.length) {
      const box = [];
      if (search.value.trim()) {
        box.push(el("div", { text: "没有匹配的软件包" }));
      } else if (kindSel.value === "post") {
        // 空表是正确答案，不是故障：得把话说清楚，否则看着像页面坏了。
        box.push(el("div", { text: base.at
          ? "面板装好以来，系统里没有通过 apt / dpkg 新增过任何软件包。"
          : "读不到面板的安装时间，暂时没有能归到「面板装好后」的包。" }));
        box.push(el("div", { class: "hint", style: "margin-top:8px", text: "Xray 这类从商店装的程序是直接下载的二进制，不进 dpkg，本来就不在这张表里。" }));
        box.push(el("div", { class: "row", style: "justify-content:center;margin-top:12px" }, [
          el("button", { class: "ghost", text: "看全部 " + all.length + " 个包", onclick: () => { kindSel.value = "all"; paint(); } }),
          el("button", { class: "ghost", text: "看运行中的 " + counts.running + " 个", onclick: () => { kindSel.value = "running"; paint(); } }),
        ]));
      } else {
        box.push(el("div", { text: "这一类里没有包" }));
        box.push(el("button", {
          class: "ghost", text: "查看全部软件包", style: "margin-top:10px",
          onclick: () => { kindSel.value = "all"; paint(); },
        }));
      }
      wrap.replaceChildren(el("div", { class: "empty" }, box));
      foot.textContent = "";
      return;
    }

    const rows = items.map((p) => {
      const locked = p.removable === false;
      const old = !locked && p.era !== "post";
      const sub = subText(p);
      return el("tr", { class: locked ? "pkg-row-off" : (old ? "pkg-row-old" : "") }, [
        el("td", {}, [
          el("div", { class: "pkg-name", title: p.running ? p.name + "（有进程正在运行）" : p.name }, [
            // 绿点 = 此刻有进程从这个包跑着。全表唯一不靠推断的判断依据。
            p.running ? el("span", { class: "run-dot" }) : null,
            el("span", { text: p.name }),
          ]),
          el("div", { class: "hint pkg-sub", text: sub, title: sub }),
        ]),
        el("td", { class: "mono", text: p.version, title: p.version }),
        el("td", { class: "mono", text: fmtBytes(p.size_kb * 1024) }),
        el("td", { class: "sub", title: p.summary || "" }, [
          el("div", { class: "clamp2", text: p.summary || "—" }),
        ]),
        actCell(p),
      ]);
    });

    wrap.replaceChildren(el("table", { class: "data pkg-table" }, [
      el("thead", {}, [el("tr", {}, ["软件包", "版本", "占用", "说明", "操作"]
        .map((h) => el("th", { text: h })))]),
      el("tbody", {}, rows),
    ]));

    const sum = items.reduce((n, p) => n + p.size_kb, 0);
    let txt = "共 " + all.length + " 个 · 面板装好后 " + counts.post + " 个 · 面板安装前 " + counts.pre + " 个";
    if (counts.protected) txt += "（其中禁卸 " + counts.protected + " 个）";
    if (items.length !== all.length) txt += " · 当前显示 " + items.length + " 个";
    foot.textContent = txt + " · 本页合计 " + fmtBytes(sum * 1024);
  };

  const load = async () => {
    try {
      const d = await api("GET", "/api/v1/packages");
      all = d.items || [];
      supported = d.supported !== false;
      base = d.baseline || { at: 0, source: "" };
      counts = d.counts || { post: 0, pre: 0, protected: 0, running: 0, dep: 0 };
      msg.className = supported ? "msg" : "msg err";
      msg.textContent = supported ? "" : (d.reason || "当前系统不支持包管理");
      paintBase();
      paint();
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  search.addEventListener("input", paint);
  kindSel.addEventListener("change", paint);
  sortSel.addEventListener("change", paint);

  root.replaceChildren(card("已安装软件", [
    baseLine,
    el("div", { class: "hint", text: "绿点 = 此刻有进程正从这个包跑着。卸载前先跑一次模拟，把会连带删掉的包摊开——镜像自带的桌面环境也能卸，只是先看清连带清单；系统必需包、库文件、内核、SSH 一律禁卸。" }),
    el("div", { class: "row wrap toolbar" }, [search, kindSel, sortSel,
      el("div", { class: "spacer" }),
      el("button", { class: "ghost", text: "刷新", onclick: load })]),
    msg, wrap, foot,
  ]));
  load();
}

// purgeDialog 是卸载任何系统包的唯一入口（商店页的包、概览里的进程都走这里）。
//
// 三道闸：先看模拟清单（apt 会连带删什么），再要求手打包名，最后才发请求。
// 少了任何一道，一次误点就可能把 xorg 连同 xfce 删掉——而这些包重装要
// 联网、要几分钟，用户还没有 SSH 之外的退路。
async function purgeDialog(name, onDone) {
  let prev;
  try {
    prev = await api("GET", "/api/v1/packages/" + encodeURIComponent(name) + "/preview");
  } catch (e) {
    modal("无法卸载 " + name, [el("div", { class: "msg err", text: e.message })]);
    return;
  }

  const removes = prev.removes || [];
  const others = removes.filter((n) => n !== name);
  const auto = el("input", { type: "checkbox", checked: true });
  const confirmInput = el("input", { placeholder: name, autocomplete: "off" });
  const msg = el("div", { class: "msg" });
  const go = el("button", { class: "danger", text: "确认卸载", disabled: true });

  const nodes = [];

  if (prev.blocked) {
    nodes.push(el("div", { class: "warn-box", text: prev.blocked }));
  } else {
    nodes.push(el("div", { class: "hint", text: others.length
      ? "除了 " + name + "，下面这些包也会被一起删除（依赖它们或与它们同源，apt 已算好）："
      : "只会删除这一个包，没有连带影响。" }));
    if (others.length) {
      nodes.push(el("div", { class: "purge-list" }, others.map((n) => el("span", { class: "purge-chip", text: n }))));
    }
    if (prev.freed_kb > 0) {
      nodes.push(el("div", { class: "hint", text: "预计释放 " + fmtBytes(prev.freed_kb * 1024) + "（apt 模拟值）" }));
    }
    nodes.push(el("label", { class: "row", style: "margin-top:12px" }, [
      auto, el("span", { text: "同时清理不再被需要的依赖（autoremove）" }),
    ]));
    nodes.push(field("输入包名 " + name + " 确认", confirmInput,
      "删除后重装需要联网重新下载，且不会恢复原来的配置。"));
    nodes.push(el("div", { class: "actions" }, [go]));
    nodes.push(msg);
  }

  // 被拦下时标题别再写「卸载」：正文说的正是不给卸，标题写卸载会自相矛盾。
  const m = modal(prev.blocked ? "无法卸载 " + name : "卸载 " + name, nodes);

  confirmInput.addEventListener("input", () => {
    go.disabled = confirmInput.value.trim() !== name;
  });
  confirmInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !go.disabled) go.click();
  });

  go.addEventListener("click", async () => {
    go.disabled = true;
    msg.className = "msg";
    msg.textContent = "正在提交卸载任务…";
    try {
      const job = await api("POST", "/api/v1/packages/" + encodeURIComponent(name) + "/uninstall",
        { autoremove: auto.checked });
      m.close();
      // 卸载会改变机器状态，刷新由调用方决定：商店页重读包列表，
      // 概览则什么都不做——把人从概览踢到商店页才是最莫名其妙的。
      watchJob(job, (j) => { if (j.status === "ok" && onDone) onDone(); });
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
      go.disabled = false;
    }
  });
}

// 概览的进程行只给了 PID。反查包名放在服务端：/proc/<pid>/exe 才是真身，
// 按进程名猜会错——Xorg / Xtigervnc / Xvnc 三个名字对应两个不同的包。
async function purgeByPid(pid, procName) {
  hideTopTip();
  let d;
  try {
    d = await api("GET", "/api/v1/packages/owner?pid=" + pid);
  } catch (e) {
    modal("无法卸载 " + procName, [
      el("div", { class: "msg err", text: e.message }),
      el("div", { class: "hint", text: "这类程序需要到「终端」里手动处理；面板只管系统包（dpkg）装的软件。" }),
    ]);
    return;
  }
  if (d.protected) {
    modal("受保护的软件包 · " + d.package, [
      el("div", { class: "warn-box", text: d.protected }),
      el("div", { class: "hint", text: "卸载它大概率会让服务器无法登录或启动，面板拒绝执行。" }),
    ]);
    return;
  }
  purgeDialog(d.package);
}

// 卡片视图的分组：标题 + 数量，下面接一组卡片。
function storeGroup(label, items, kind, supported, reload) {
  if (!items.length) return null;
  return el("div", { class: "store-group" }, [
    el("div", { class: "store-group-head" }, [
      el("h2", { text: label }),
      badge(String(items.length), kind),
      el("div", { class: "sep" }),
    ]),
    el("div", { class: "grid g2" }, items.map((m) => storeCard(m, supported, reload))),
  ]);
}

// storeTable 用表格展示，适合一眼扫过全部软件与安装状态。
// 已安装 / 未安装用一条组内分隔行分开，表头只有一份且冻结在容器顶部。
function storeTable(installed, rest, supported, reload) {
  const head = el("tr", {}, ["软件", "类别", "说明", "内存", "磁盘", "状态", "操作"]
    .map((h) => el("th", { text: h })));
  const body = el("tbody");

  const group = (label, items, kind) => {
    if (!items.length) return;
    body.appendChild(el("tr", { class: "store-group-row" }, [
      el("td", { colspan: "7" }, [
        el("span", { class: "store-group-name", text: label }),
        badge(String(items.length), kind),
      ]),
    ]));
    items.forEach((m) => body.appendChild(storeRow(m, supported, reload)));
  };
  group("已安装", installed, "ok");
  group("未安装", rest, "muted");

  return el("table", { class: "store-table" }, [el("thead", {}, [head]), body]);
}

// 版本号里常带整段说明（xray 的 installed_version 是
// "26.11.9 (Xray, Penetrates Everything.) 676eaf6 (go1.27.5 ...)"），
// 表格里只留版本号本身，完整串交给 title，悬停能看全。
function shortVersion(v) {
  const s = String(v || "").trim();
  if (!s) return "";
  const m = s.match(/^[0-9][0-9A-Za-z.+~:_-]*/);
  return m ? m[0] : s.split(/\s+/)[0];
}

function storeRow(m, supported, reload) {
  const acts = storeActions(m, supported, reload, true);
  const instVer = String(m.installed_version || "").trim();
  let state;
  if (m.installed) {
    // 版本号可能很长（curl 的 deb 后缀、xray 的描述串），
    // 文本包一层再给 ellipsis；直接放 badge 里因为 nowrap 只能硬裁。
    state = badge("", "ok");
    state.appendChild(el("span", { class: "badge-text", text: "已装 " + (shortVersion(instVer) || "✓") }));
    if (instVer) state.title = instVer;
  } else {
    state = badge(riskText[m.risk] || m.risk, m.risk === "high" ? "err" : m.risk === "medium" ? "warn" : "muted");
  }

  return el("tr", {}, [
    el("td", {}, [el("div", { class: "app-cell" }, [
      appLogo(m.slug),
      el("div", { class: "app-text" }, [
        el("div", { class: "app-name", text: m.name, title: m.name }),
        el("div", { class: "mono app-slug", text: m.slug + " · " + m.version, title: m.slug + " · " + m.version }),
      ]),
    ])]),
    el("td", { text: m.category || "-" }),
    // 说明最多两行，多的截断；title 里给全文
    el("td", { class: "sub", title: m.summary || "" }, [
      el("div", { class: "clamp2", text: m.summary || "" }),
    ]),
    el("td", { class: "mono", text: m.memory_mb + "MB" }),
    el("td", { class: "mono", text: m.disk_mb + "MB" }),
    el("td", {}, [state]),
    el("td", {}, [el("div", { class: "row" }, acts)]),
  ]);
}

const riskText = { low: "低风险", medium: "中风险", high: "高风险" };

function storeActions(m, supported, reload, compact) {
  const cls = compact ? "ghost btn-sm" : "ghost";
  const acts = [
    el("button", { class: cls, text: compact ? "步骤" : "查看步骤", title: "查看安装步骤", onclick: async () => {
      try {
        const d = await api("GET", "/api/v1/store/" + m.slug + "/plan?mode=install");
        const lines = (d.steps || []).map((s) => "• " + s).join("\n");
        modal(m.name + " · 安装步骤", [
          el("pre", { class: "log", text: lines || "（无）" }),
          el("div", { class: "hint", text: "这些步骤会以 root 身份真实执行；失败时自动尝试回滚。" }),
        ]);
      } catch (e) { alert(e.message); }
    } }),
  ];

  if (m.installed) {
    acts.push(el("button", { class: compact ? "ghost danger btn-sm" : "ghost danger", text: "卸载", onclick: async () => {
      if (!confirm("卸载 " + m.name + "？会停止服务并 purge 相关软件包。")) return;
      try {
        const job = await api("POST", "/api/v1/store/" + m.slug + "/uninstall", {});
        watchJob(job, reload);
      } catch (e) { alert(e.message); }
    } }));
  } else if (supported) {
    acts.push(el("button", { class: compact ? "btn-sm" : "", text: "安装", onclick: async () => {
      if (m.risk === "high" && !confirm("该软件标记为高风险：" + (m.warning || "") + "\n\n仍要继续？")) return;
      else if (m.risk !== "high" && !confirm("安装 " + m.name + "？预计占用内存 " + m.memory_mb + "MB。")) return;
      try {
        const job = await api("POST", "/api/v1/store/" + m.slug + "/install", { force: false });
        watchJob(job, reload);
      } catch (e) { alert(e.message); }
    } }));
  } else {
    // 不支持时不是一个「动作」，用标签而不是按钮：整列 12 个同样的靛蓝按钮
    // 会把页面压成一堵色墙，也让真正可点的「安装」失去重点。
    acts.push(el("span", { class: "badge muted", text: "仅 Linux 可安装" }));
  }
  return acts;
}

function storeCard(m, supported, reload) {
  const acts = el("div", { class: "row wrap" }, storeActions(m, supported, reload));

  return el("div", { class: "card store-card" }, [
    el("div", { class: "row spread" }, [
      el("div", { class: "app-cell" }, [
        appLogo(m.slug, 40),
        el("div", { class: "app-text" }, [
          el("h3", { text: m.name }),
          el("div", { class: "hint mono", text: m.slug + " · " + m.version }),
        ]),
      ]),
      m.installed ? badge("已安装", "ok") : badge(riskText[m.risk] || m.risk, m.risk === "high" ? "err" : m.risk === "medium" ? "warn" : "muted"),
    ]),
    el("p", { class: "sub", text: m.summary }),
    el("div", { class: "row wrap", style: "margin:8px 0" }, [
      badge("内存 " + m.memory_mb + "MB", "muted"),
      badge("磁盘 " + m.disk_mb + "MB", "muted"),
      m.ports && m.ports.length ? badge("端口 " + m.ports.join("/"), "muted") : null,
      m.installed && m.installed_version ? badge("版本 " + m.installed_version, "muted") : null,
    ]),
    m.warning ? el("div", { class: "warn-box", text: m.warning }) : null,
    acts,
  ]);
}

// ---------- 备份 ----------

function renderBackupView(root) {
  const listBox = el("div");
  const msg = el("div", { class: "msg" });
  const note = el("input", { placeholder: "备注（可选）", style: "max-width:280px" });

  const load = async () => {
    try {
      const d = await api("GET", "/api/v1/backups");
      const rows = (d.items || []).map((f) => el("tr", {}, [
        el("td", { class: "mono", text: f.name }),
        el("td", { class: "mono", text: fmtBytes(f.size) }),
        el("td", { class: "mono", text: fmtTime(f.mod_time) }),
        el("td", {}, [el("div", { class: "row wrap" }, [
          el("button", { class: "link", text: "下载", onclick: () => {
            window.location.href = pvURL("/api/v1/backups/" + encodeURIComponent(f.name) + "/download");
          } }),
          el("button", { class: "link", text: "恢复", onclick: async () => {
            if (!confirm("恢复会用备份中的数据库覆盖当前数据，并重启面板。\n当前状态会先自动备份一份。\n\n确定恢复 " + f.name + "？")) return;
            try {
              const r = await api("POST", "/api/v1/backups/" + encodeURIComponent(f.name) + "/restore", { confirm: "RESTORE" });
              msg.className = "msg ok";
              msg.textContent = r.message || "已开始恢复";
              if (r.restart_required) setTimeout(() => location.reload(), 8000);
            } catch (e) { alert(e.message); }
          } }),
          el("button", { class: "link danger", text: "删除", onclick: async () => {
            if (!confirm("删除备份 " + f.name + "？")) return;
            try { await api("DELETE", "/api/v1/backups/" + encodeURIComponent(f.name), {}); load(); }
            catch (e) { alert(e.message); }
          } }),
        ])]),
      ]));
      listBox.replaceChildren(
        rows.length ? simpleTable(["文件", "大小", "时间", "操作"], rows) : emptyHint("还没有备份"),
        el("div", { class: "hint", text: "备份目录：" + (d.dir || "-") + "，自动保留最近 " + (d.keep || 30) + " 份" }),
      );
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  root.replaceChildren(card("备份与恢复", [
    el("div", { class: "row wrap toolbar" }, [
      note,
      el("button", { text: "立即备份", onclick: async () => {
        try {
          const job = await api("POST", "/api/v1/backups", { note: note.value.trim() });
          note.value = "";
          watchJob(job, load);
        } catch (e) { alert(e.message); }
      } }),
      el("div", { class: "spacer" }),
      el("button", { class: "ghost", text: "刷新", onclick: load }),
    ]),
    el("div", { class: "hint", text: "备份包含数据库一致性快照（VACUUM INTO）、配置文件与版本信息；不包含网站文件与 Xray 二进制。" }),
    msg, listBox,
  ]));
  load();
}

// ---------- 设置 ----------

function renderSettingsView(root) {
  const msg = el("div", { class: "msg" });
  const host = el("input", { placeholder: "服务器公网 IP 或域名" });
  const webhook = el("input", { placeholder: "https://example.com/webhook" });
  const guard = el("input", { type: "checkbox" });
  const threshold = el("input", { placeholder: "5", style: "max-width:100px" });
  const permaThresh = el("input", { placeholder: "10", style: "max-width:100px" });
  const geoChk = el("input", { type: "checkbox" });
  const terminalChk = el("input", { type: "checkbox" });
  // 访问后缀
  const apInput = el("input", { placeholder: "留空表示关闭", class: "mono" });
  const apMsg = el("div", { class: "msg" });
  const info = el("tbody");
  const updateBox = el("div");
  let updateCard = null;

  // 「发现新版本」横幅：设置页一打开就能看到，不用先滚到底部
  const showUpdateBanner = (u) => {
    if (!u || !u.available || root.querySelector(".update-banner")) return;
    const go = () => { if (updateCard) updateCard.scrollIntoView({ behavior: "smooth", block: "center" }); };
    root.insertBefore(el("div", { class: "banner update-banner" }, [
      el("span", { text: "发现新版本 " + u.latest + "（当前 " + u.current + "），可一键下载替换。" }),
      el("button", { class: "ghost", text: "查看更新", onclick: go }),
    ]), root.firstChild);
  };

  // 访问方式（原「控制」页，收进设置）
  const accessPort = el("input", { type: "number", min: "1", max: "65535", style: "max-width:130px" });
  const accessPublic = el("input", { type: "checkbox" });
  const accessInfo = el("div");
  const accessMsg = el("div", { class: "msg" });

  // 账号
  const accountBox = el("div");

  const paintAccess = (a) => {
    accessPort.value = a.port ? String(a.port) : "";
    accessPublic.checked = !!a.public;
    const kids = [
      el("div", { class: "row wrap" }, [
        badge(a.public ? "外网可访问" : "仅本机", a.public ? "warn" : "ok"),
        el("span", { class: "mono", text: a.listen || "-" }),
      ]),
    ];
    (a.urls || []).forEach((u) => kids.push(el("div", { style: "margin-top:6px" }, [
      el("a", { class: "mono", href: u, target: "_blank", rel: "noreferrer", text: u }),
    ])));
    if (!(a.urls || []).length && a.public) {
      kids.push(el("div", { class: "hint", text: "没有探测到可用地址，请用服务器公网 IP:" + a.port }));
    }
    if ((a.local_ips || []).length) {
      kids.push(el("div", { class: "hint", text: "本机网卡地址：" + a.local_ips.join("、") }));
    }
    kids.push(a.public
      ? el("div", { class: "banner", style: "margin-top:12px", text: "面板对外开放，而且只提供 HTTP。请使用强密码，并确认云厂商安全组放行了 " + a.port + "/tcp。" })
      : el("div", { class: "hint", text: "只监听 127.0.0.1，需要通过 SSH 隧道访问。" }));
    accessInfo.replaceChildren.apply(accessInfo, kids);
  };

  const saveAccess = async () => {
    const port = parseInt(accessPort.value, 10);
    if (!port || port < 1 || port > 65535) {
      accessMsg.className = "msg err"; accessMsg.textContent = "端口应在 1–65535 之间"; return;
    }
    const pub = accessPublic.checked;
    if (!confirm("面板会重启，当前页面断开约 3 秒。" + (pub ? "" : "\n改为仅本机后，只能通过 SSH 隧道访问。"))) return;
    accessMsg.className = "msg"; accessMsg.textContent = "保存中…";
    try {
      const r = await api("PUT", "/api/v1/control/access", { port, public: pub, confirm: "ACCESS" });
      const extra = (r.warnings || []).length ? " " + r.warnings.join("；") : "";
      accessMsg.className = "msg ok";
      accessMsg.textContent = "已保存" + (r.restarting ? "，面板重启中…" : "") + extra;
      if (!r.restarting) return;
      const h = location.hostname;
      if (r.public && location.protocol === "http:" && h !== "127.0.0.1" && h !== "localhost" && h !== "::1") {
        setTimeout(() => { location.href = location.protocol + "//" + h + ":" + r.port + PV_BASE + "/"; }, 4500);
      } else if (!r.public) {
        accessMsg.textContent = "已保存，服务重启后请通过 SSH 隧道访问 127.0.0.1:" + r.port;
      }
    } catch (e) {
      accessMsg.className = "msg err"; accessMsg.textContent = e.message;
    }
  };

  const showPasswordModal = (pwd) => {
    const input = el("input", { readonly: true, class: "mono" });
    input.value = pwd;
    const m = modal("新密码（只显示一次）", [
      el("div", { class: "hint", text: "请立即保存。关闭后无法再次查看，只能重新重置。" }),
      input,
      el("div", { class: "actions" }, [
        el("button", { text: "复制", onclick: async () => {
          try { await navigator.clipboard.writeText(pwd); }
          catch (_) { input.select(); document.execCommand("copy"); }
        } }),
        el("button", { class: "ghost", text: "我已保存，去登录", onclick: () => m.close() }),
      ]),
    ], () => {
      state.user = null;
      renderLogin("密码已重置，请用新密码登录");
    });
  };

  const resetRandom = async () => {
    if (!confirm("生成新的随机密码，并踢掉所有已登录会话？")) return;
    try {
      const r = await api("POST", "/api/v1/control/password", { mode: "random", confirm: "RESET" });
      showPasswordModal(r.password);
    } catch (e) { alert(e.message); }
  };

  const paintAccount = (a) => {
    accountBox.replaceChildren(
      el("div", { class: "row wrap" }, [
        badge(a.username || "admin", "plain"),
        el("span", { class: "hint", text: a.last_login_at
          ? "上次登录 " + fmtTime(a.last_login_at) + (a.last_login_ip ? " · " + a.last_login_ip : "")
          : "还没有登录记录" }),
      ]),
      el("div", { class: "actions" }, [
        el("button", { class: "ghost", text: "修改密码（需旧密码）", onclick: () => renderChangePassword(false) }),
        el("button", { class: "ghost danger", text: "重置为随机密码", onclick: resetRandom }),
      ]),
      el("div", { class: "hint", text: "重置会立即踢掉所有会话，新密码只显示一次。" }),
    );
  };

  const load = async () => {
    try {
      const d = await api("GET", "/api/v1/settings");
      host.value = d.public_host || "";
      webhook.value = d.alert_webhook || "";
      guard.checked = !!(d.ssh_guard && d.ssh_guard.enabled);
      threshold.value = d.ssh_guard ? d.ssh_guard.threshold : 5;
      permaThresh.value = d.ssh_guard ? (d.ssh_guard.perma_threshold || 0) : 10;
      geoChk.checked = d.geoip !== false;
      apInput.value = d.access_path || "";
      paintAccess(d.access || {});
      paintAccount(d.account || {});
      const p = d.panel || {};
      terminalChk.checked = !!p.terminal_enabled;
      // 面板版本 / 监听地址 / 数据目录 / 数据库 这四项在概览的「面板信息」
      // 里已经有一份，这里只列概览没有的路径类配置，避免两页重复。
      const rows = [
        ["文件根目录", p.file_root], ["站点根目录", p.sites_root],
        ["Nginx 配置", p.nginx_conf], ["备份目录", p.backup_dir],
        ["证书邮箱", p.cert_email || "未设置"], ["更新仓库", p.update_repo],
        ["配置文件", p.config_path || "-"],
      ];
      info.replaceChildren.apply(info, rows.map(([k, v]) =>
        el("tr", {}, [el("th", { text: k }), el("td", { class: "mono", text: String(v || "-") })])));
      paintUpdate(d.update);
      if (d.update && d.update.available) showUpdateBanner(d.update);
      autoCheck(d.update);
      loadUnit();
      if (FE_VERSION && p.version && p.version !== FE_VERSION) {
        const stale = el("div", { class: "msg err", style: "margin-bottom:12px" }, [
          el("span", { text: "当前页面用的是旧版前端（" + FE_VERSION + "），服务端已是 " + p.version + "，部分设置项可能显示不全。" }),
          el("button", { class: "ghost", text: "刷新页面", style: "margin-left:10px", onclick: () => location.reload() }),
        ]);
        root.insertBefore(stale, root.firstChild);
      }
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  };

  const paintUpdate = (u) => {
    if (!u) {
      updateBox.replaceChildren(el("div", { class: "hint", text: "尚未检查更新" }));
      return;
    }
    applyUpdateInfo(u);
    const body = [
      el("div", { class: "row wrap log-status" }, [
        badge("当前 " + u.current, "muted"),
        u.available ? badge("可更新到 " + u.latest, "ok") : badge("已是最新", "ok"),
        el("span", { class: "hint", text: "检查于 " + fmtTime(u.checked_at) + " · 每次打开会自动检查" }),
      ]),
    ];
    if (u.notes) body.push(el("pre", { class: "log", text: u.notes }));
    if (u.available) {
      body.push(el("div", { class: "actions" }, [
        el("button", { text: "下载并替换二进制", onclick: async () => {
          if (!confirm("将下载 " + u.asset_name + "（" + fmtBytes(u.asset_size) + "）并替换当前二进制。\n替换后需要重启面板才能生效。")) return;
          try {
            const job = await api("POST", "/api/v1/updates/apply", { tag: u.latest });
            watchJob(job, null);
          } catch (e) { alert(e.message); }
        } }),
      ]));
    }
    updateBox.replaceChildren.apply(updateBox, body);
  };

  // 打开设置页就自动检查：服务端 10 分钟内复用缓存，不会把 GitHub 限流打满。
  // 有缓存且新鲜时只回填、不发请求；过期才真正回源。
  // 手动检查（force=true）：每次都真正回源，失败可原地重试
  const manualCheck = async () => {
    updateBox.replaceChildren(el("div", { class: "hint", text: "检查中…" }));
    try {
      const u = await checkUpdate(true);
      paintUpdate(u);
      if (u && u.available) showUpdateBanner(u);
    } catch (e) {
      updateBox.replaceChildren(
        el("div", { class: "msg err", text: "检查失败：" + e.message }),
        el("div", { class: "actions" }, [
          el("button", { class: "ghost", text: "重试", onclick: manualCheck }),
        ]),
      );
    }
  };

  const autoCheck = async (cached) => {
    if (cached && updateAge(cached) <= UPDATE_TTL_MS) { applyUpdateInfo(cached); return; }
    const line = el("div", { class: "hint", text: "正在自动检查新版本…" });
    if (cached) updateBox.appendChild(line);
    else updateBox.replaceChildren(line);
    try {
      const u = await checkUpdate(false);
      paintUpdate(u);
      if (u && u.available) showUpdateBanner(u);
    } catch (e) {
      line.className = "msg err";
      line.textContent = "自动检查失败：" + e.message;
      if (!cached) {
        updateBox.replaceChildren(line, el("div", { class: "actions" }, [
          el("button", { class: "ghost", text: "重试", onclick: manualCheck }),
        ]));
      }
    }
  };

  // 服务单元自检：设置页的「版本更新」只替换二进制，不换 /etc/systemd 下的单元。
  // 旧单元里的沙箱策略会挡住新功能（v0.3.5 之前装 Xray 报 read-only 就是这个）。
  const unitBox = el("div", { class: "hint", text: "检查中…" });
  const loadUnit = async () => {
    let u;
    try {
      u = await api("GET", "/api/v1/system/unit");
    } catch (e) {
      unitBox.replaceChildren(el("div", { class: "hint", text: "无法读取服务单元状态：" + e.message }));
      return;
    }
    if (!u.present) {
      unitBox.replaceChildren(el("div", { class: "hint", text: u.reason || "未找到服务单元" }));
      return;
    }
    if (u.match) {
      unitBox.replaceChildren(el("div", { class: "row wrap" }, [
        badge("与服务版本一致", "ok"),
        el("span", { class: "hint mono", text: u.path }),
      ]));
      return;
    }
    unitBox.replaceChildren(
      el("div", { class: "row wrap" }, [
        badge("需要更新", "warn"),
        el("span", { class: "hint mono", text: u.path }),
      ]),
      el("div", { class: "warn-box", style: "margin-top:10px", text: "磁盘上的单元是旧版本：升级只换了二进制，没换 systemd 单元。旧单元的沙箱策略会挡住新功能，比如软件商店装 Xray 报 read-only file system。" }),
      el("div", { class: "actions" }, [
        el("button", { text: "用内置版本覆盖", onclick: async () => {
          if (!confirm("将用当前版本内置的单元覆盖：\n" + u.path + "\n\n旧文件会先备份为 .bak-时间戳，然后执行 systemd daemon-reload。覆盖后需要重启面板才生效。")) return;
          try {
            const r = await api("POST", "/api/v1/system/unit/sync", {});
            unitBox.replaceChildren(el("div", { class: "msg ok", text: (r.backup ? "已更新，旧单元备份在 " + r.backup + "。" : "已更新。") + "现在点下面的「重启面板」让它生效。" }));
          } catch (e) { alert(e.message); }
        } }),
      ]),
    );
  };

  const save = el("button", { text: "保存设置", onclick: async () => {
    msg.className = "msg";
    msg.textContent = "保存中…";
    try {
      await api("PUT", "/api/v1/settings", {
        public_host: host.value.trim(),
        alert_webhook: webhook.value.trim(),
        ssh_guard_enabled: guard.checked,
        ssh_guard_threshold: parseInt(threshold.value, 10) || 5,
        ssh_guard_perma_threshold: parseInt(permaThresh.value, 10) || 0,
        geoip: geoChk.checked,
        terminal_enabled: terminalChk.checked,
      });
      msg.className = "msg ok";
      msg.textContent = "已保存";
      load();
    } catch (e) {
      msg.className = "msg err";
      msg.textContent = e.message;
    }
  } });

  // 访问后缀：把登录入口从 / 挪到 /<后缀>/，扫描器敲 / 只会拿到 404。
  const saveAccessPath = async () => {
    const v = apInput.value.trim().replace(/^\/+|\/+$/g, "");
    if (v && !/^[A-Za-z0-9._~-]{2,64}$/.test(v)) {
      apMsg.className = "msg err";
      apMsg.textContent = "只能用字母、数字与 . _ ~ -，长度 2–64";
      return;
    }
    if (v && v.length < 6) {
      if (!confirm("后缀 " + v + " 太短，容易被猜出来。仍要使用吗？")) return;
    }
    if (!confirm(v
      ? "启用后只有 /" + v + "/ 能打开面板，其余路径一律 404。\n保存后当前页面会自动跳转，请记好这个地址。"
      : "关闭后任何路径都能打开登录页，扫描器会重新发现它。继续？")) return;
    apMsg.className = "msg";
    apMsg.textContent = "保存中…";
    try {
      await api("PUT", "/api/v1/settings", { access_path: v });
      const next = (v ? "/" + v : "") + "/";
      apMsg.className = "msg ok";
      apMsg.textContent = "已生效，正在跳转到 " + next;
      setTimeout(() => { location.href = next; }, 600);
    } catch (e) {
      apMsg.className = "msg err";
      apMsg.textContent = e.message;
    }
  };

  const randomAccessPath = () => {
    const b = new Uint8Array(8);
    crypto.getRandomValues(b);
    apInput.value = Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
  };

  const restart = el("button", { class: "ghost danger", text: "重启面板", onclick: async () => {
    if (!confirm("重启 panelvps 服务？网站与代理不会中断，面板会断开约 3 秒。")) return;
    try {
      await api("POST", "/api/v1/system/restart", { confirm: "RESTART" });
      msg.className = "msg ok";
      msg.textContent = "正在重启，5 秒后自动刷新…";
      setTimeout(() => location.reload(), 5000);
    } catch (e) { alert(e.message); }
  } });

  root.replaceChildren(
    card("访问方式", [
      accessInfo,
      el("label", { class: "row", style: "margin-top:12px" }, [
        accessPublic, el("span", { text: "允许通过 IP + 端口访问" }),
      ]),
      el("label", { class: "row", style: "margin-top:8px" }, [
        el("span", { text: "端口" }), accessPort,
        el("span", { class: "hint", text: "1–65535，保存后面板自动重启" }),
      ]),
      el("div", { class: "actions" }, [
        el("button", { text: "保存并重启面板", onclick: saveAccess }),
        el("span", { class: "hint", text: "保存后服务端会重启，页面约 3 秒后自动重连" }),
      ]),
      accessMsg,
    ]),
    card("账号", [accountBox]),
    card("访问后缀（隐藏登录入口）", [
      el("p", { class: "sub", text: "启用后面板只认 /<后缀>/ 这个入口，直接访问 / 或常见的扫描路径（/.env、/wp-login.php）都会返回 404，扫描器看不出这里有个面板。" }),
      el("div", { class: "row wrap" }, [
        apInput,
        el("button", { class: "ghost", text: "随机生成", onclick: randomAccessPath }),
        el("button", { text: "保存并跳转", onclick: saveAccessPath }),
      ]),
      el("div", { class: "hint", text: "这是收窄暴露面，不是认证：密码、登录限流与 HTTPS 仍然是真正的防线。忘了后缀可以用命令行 panelvps 的第 12 项查看或修改。" }),
      apMsg,
    ]),
    card("基本设置", [
      field("公网地址", host, "用于生成分享链接；可填 IP、域名。端口只在 NAT / 端口映射时填，别填面板自己的访问端口"),
      field("告警 Webhook", webhook, "留空则关闭。事件以 JSON POST 推送，5 分钟内相同标题只发一次"),
      el("label", { class: "row" }, [guard, el("span", { text: "启用 SSH 爆破自动封禁" })]),
      field("失败次数阈值", threshold, "窗口 10 分钟（配置项 ssh_guard_window）"),
      field("永久封禁阈值", permaThresh, "窗口内失败达到这个次数直接长期封禁，0 表示关闭。默认 10"),
      el("label", { class: "row", style: "margin-top:8px" }, [geoChk, el("span", { text: "解析攻击来源的 IP 归属地" })]),
      el("div", { class: "hint", text: "归属地需要出网查询（只发送攻击者 IP），失败时该列显示「—」，不影响其他功能。" }),
      el("label", { class: "row", style: "margin-top:8px" }, [terminalChk, el("span", { text: "启用 Web 终端" })]),
      el("div", { class: "hint", text: "打开后立即生效，不需要重启；写入配置文件 terminal_enabled。终端以 root 身份执行命令，请确保面板本身足够安全。" }),
      el("div", { class: "actions" }, [save, restart]),
      msg,
    ]),
    card("路径与配置", [
      el("div", { class: "hint", text: "面板版本、监听地址、数据目录与数据库在概览的「面板信息」里，这里只列路径类配置。" }),
      el("table", {}, [info]),
    ]),
    card("服务单元", [unitBox]),
    (updateCard = card("版本更新", [
      el("div", { class: "hint", text: "打开本页会自动检查；也可以随时手动回源。更新从 GitHub Release 下载，校验 sha256 后原子替换，保留上一版" }),
      updateBox,
    ], [el("button", { class: "ghost btn-sm", text: "检查更新", onclick: manualCheck })])),
  );
  load();
}

// ---------- 任务进度 ----------

function watchJob(job, onDone) {
  const logBox = el("pre", { class: "log tall", text: "排队中…" });
  const m = modal("执行中 · " + (job.target || job.kind), [logBox]);
  const timer = setInterval(async () => {
    try {
      const j = await api("GET", "/api/v1/system/jobs/" + job.id, null, { detached: true, retry: false });
      logBox.textContent = j.log || "…";
      logBox.scrollTop = logBox.scrollHeight;
      if (j.status !== "running") {
        clearInterval(timer);
        const h = m.box.querySelector("h3");
        if (h) h.textContent = j.status === "ok" ? "完成" : "失败";
        if (j.error) logBox.textContent += "\n\n错误：" + j.error;
        if (onDone) onDone(j);
      }
    } catch (e) {
      clearInterval(timer);
      if (e.status === 401) renderLogin("会话已失效，请重新登录");
    }
  }, 1200);
  return m;
}

// ---------- 启动 ----------

async function boot() {
  // 日志 / 终端配色是浏览器本地偏好，进页面先落地，避免黑框闪一下再变白
  applyLogTheme(logTheme());
  try {
    const data = await api("GET", "/api/v1/auth/state");
    state.csrf = data.csrf;
    state.initialized = data.initialized;

    if (!data.authenticated) {
      renderLogin(data.initialized ? "" : "尚未初始化账号，请查看安装日志中的初始密码");
      return;
    }
    state.user = data.user;
    if (data.user.must_change_password) {
      renderChangePassword(true);
      return;
    }
    renderApp("overview");
  } catch (err) {
    app().className = "login-wrap";
    app().replaceChildren(el("div", { class: "card login-card" }, [
      el("h1", { text: "无法连接面板" }),
      el("p", { class: "sub", text: err.message }),
    ]));
  }
}

boot();
