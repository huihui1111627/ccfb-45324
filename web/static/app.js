// 内存超分管理器 Web 控制台前端（原生 JS，无外部依赖）
const $ = (s) => document.querySelector(s);
const $$ = (s) => [...document.querySelectorAll(s)];
let snapshot = null;
let playing = false;
let timer = null;

async function getJSON(url) {
  const r = await fetch(url);
  return r.json();
}
async function postJSON(url) {
  const r = await fetch(url, { method: "POST" });
  return r.json();
}

// ---- Tab 切换 ----
$$(".tabs button").forEach((b) =>
  b.addEventListener("click", () => {
    $$(".tabs button").forEach((x) => x.classList.remove("active"));
    $$(".tab").forEach((x) => x.classList.remove("active"));
    b.classList.add("active");
    $("#tab-" + b.dataset.tab).classList.add("active");
  })
);

// ---- 步进 / 播放 ----
$("#btn-step").onclick = () => step(+$("#step-size").value);
$("#btn-play").onclick = () => {
  playing = true;
  timer = setInterval(() => step(+$("#step-size").value), 400);
};
$("#btn-stop").onclick = () => {
  playing = false;
  clearInterval(timer);
};
async function step(ticks) {
  await postJSON(`/api/step?ticks=${ticks}`);
  await refresh();
}

// ---- 主刷新 ----
async function refresh() {
  snapshot = await getJSON("/api/snapshot");
  renderHeader();
  renderHostCards();
  renderFrameGrid();
  renderHostStat();
  renderVMTable();
  renderShared();
  renderIdle();
  renderSplits();
  renderHuges();
  renderLogs();
}

function renderHeader() {
  $("#tick").textContent = snapshot.tick;
  $("#tick-total").textContent = snapshot.ticksTotal;
  const badge = $("#mode-badge");
  badge.textContent = snapshot.mode;
  badge.className = "badge " + snapshot.mode;
}

function pct(a, b) { return b ? ((100 * a) / b).toFixed(1) + "%" : "0%"; }

function renderHostCards() {
  const s = snapshot;
  const usedPct = pct(s.usedFrames, s.hostFrames);
  const swapPct = pct(s.swapUsed, s.swapTotal);
  const cards = [
    ["物理帧总数", s.hostFrames, `空闲 ${s.freeFrames}（警戒线 ${s.warnFree}）`],
    ["已用物理帧", s.usedFrames, usedPct],
    ["多机共享帧", s.sharedFrames, `KSM 合并节省`],
    ["写回中帧", s.writeback, "异步 I/O 在途"],
    ["交换区占用", `${s.swapUsed}/${s.swapTotal}`, swapPct],
    ["磁盘队列", s.diskPending, "未完成 I/O 请求"],
  ];
  $("#host-cards").innerHTML = cards
    .map(([k, v, sub]) => `<div class="card"><div class="k">${k}</div>
      <div class="v">${v}</div><div class="sub">${sub}</div></div>`)
    .join("");
}

function renderFrameGrid() {
  const cls = (f) => {
    if (f.free) return "free";
    if (f.writeback) return "wb";
    if (f.shared) return "shared";
    return "busy";
  };
  $("#frame-grid").innerHTML = snapshot.frames
    .map((f) => `<div class="cell ${cls(f)}" title="帧${f.frame} 属主VM${f.owner} 引用${f.refs}"></div>`)
    .join("");
}

function renderHostStat() {
  const h = snapshot.hostStat;
  const rows = [
    ["主机换出页数", h.hostSwapOuts], ["主机换入页数", h.hostSwapIns],
    ["KSM 扫描页数", h.ksmPagesScanned], ["KSM 扫描 CPU (tick)", h.ksmCPUTicks],
    ["KSM 合并次数", h.ksmMerges], ["气球累计回收", h.balloonInflated],
    ["回收轮次", h.reclaimRuns], ["空闲抽样次数", h.idleSamples],
    ["零双换避免次数", h.doubleIOAvoided], ["基线双 I/O 次数", h.baselineDoubleIO],
    ["大页拆分决策", h.splitDecisions],
    ["磁盘读累计 tick", h.diskReadTicks], ["磁盘写累计 tick", h.diskWriteTicks],
  ];
  $("#host-stat-table").innerHTML =
    "<thead><tr><th>指标</th><th>值</th></tr></thead><tbody>" +
    rows.map(([k, v]) => `<tr><td>${k}</td><td>${v}</td></tr>`).join("") +
    "</tbody>";
}

function renderVMTable() {
  const tb = $("#vm-table tbody");
  tb.innerHTML = snapshot.vms
    .map(
      (v) => `<tr>
      <td>${v.name}</td><td>${v.tier}</td><td>${v.vcpus}</td>
      <td>${v.bookedPages}</td><td>${v.residentPages}</td><td>${v.sharedPages}</td>
      <td>${v.swappedPages}</td><td>${v.balloonPages}</td><td>${v.guestSwapPages}</td>
      <td>${v.hugeSplit}/${v.hugeTotal}</td>
      <td><button data-vm="${v.id}" class="vm-detail">查看页表</button></td></tr>`
    )
    .join("");
  $$(".vm-detail").forEach((b) =>
    b.addEventListener("click", () => showVMDetail(+b.dataset.vm))
  );
}

async function showVMDetail(id) {
  const vm = snapshot.vms.find((v) => v.id === id);
  $("#vm-detail-title").textContent = `${vm.name} 页表（账面 ${vm.bookedPages} 页）`;
  $("#vm-detail").classList.remove("hidden");
  const pages = await getJSON(`/api/vm/${id}?limit=${vm.bookedPages}`);
  $("#pte-grid").innerHTML = pages
    .map(
      (p) => `<div class="pte ${p.state}" title="VPN${p.vpn} 状态=${p.state}
        帧=${p.frame} 空闲分=${p.idle.toFixed(2)} 大页=${p.hugeId}${p.hugeSplit ? "(拆)" : ""}">${p.vpn}</div>`
    )
    .join("");
  $("#vm-detail").scrollIntoView({ behavior: "smooth" });
}

function renderShared() {
  $("#shared-table tbody").innerHTML = snapshot.sharedGroups
    .map(
      (g) => `<tr><td>${g.frame}</td><td>${g.refs}</td><td>${g.hash.toString(16)}</td>
        <td>${g.owners.join(", ")}</td></tr>`
    )
    .join("");
}

function renderIdle() {
  $("#idle-table tbody").innerHTML = snapshot.idleReports
    .map(
      (r) => `<tr><td>${r.name}</td><td>${r.sampledPages}</td><td>${r.coldPages}</td>
        <td>${r.guestFreeReported}</td><td class="no">${r.selfBusyButCold}</td>
        <td>${r.meanIdle.toFixed(3)}</td></tr>`
    )
    .join("");
}

function renderSplits() {
  $("#split-table tbody").innerHTML = snapshot.splitBasis
    .slice()
    .reverse()
    .map(
      (b) => `<tr><td>${b.tick}</td><td>${b.vm}</td><td>${b.hugeId}</td><td>${b.base}</td>
        <td class="${b.action === "split" ? "ok" : ""}">${b.action}</td>
        <td>${b.sharedWith}</td><td>${b.hotScore.toFixed(2)}</td><td>${b.reason}</td></tr>`
    )
    .join("");
}

function renderHuges() {
  $("#huge-table tbody").innerHTML = snapshot.huges
    .map(
      (h) => `<tr><td>${h.id}</td><td>${h.vm}</td><td>${h.base}</td><td>${h.size}</td>
        <td class="${h.split ? "no" : "ok"}">${h.split ? "已拆分" : "完整大页"}</td>
        <td>${h.splitTick}</td><td>${h.reason || ""}</td></tr>`
    )
    .join("");
}

function renderLogs() {
  $("#log-list").innerHTML = snapshot.logs
    .slice()
    .reverse()
    .map((l) => `<div class="log-line ${l.level}"><span class="t">${l.tick}</span>${l.message}</div>`)
    .join("");
}

// ---- 准入（需求7）----
$("#btn-admit").onclick = async () => {
  const tier = $("#admit-tier").value;
  const r = await fetch("/api/admit", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ tier }),
  });
  const data = await r.json();
  const p = data.plan;
  const lines = [];
  lines.push(`申请档位：${tier}，账面申请 ${p.requestedPages} 页`);
  lines.push(`当前空闲物理帧：${p.freeNow}`);
  lines.push(`气球可再收回（抽样冷页）：${p.balloonable}`);
  lines.push(`强换可腾出（受交换区余量约束）：${p.swappable}（交换区剩余 ${p.swapRoomLeft}）`);
  lines.push(`KSM 预计合并省帧：${p.sharedSavings}`);
  lines.push(`真正能腾出总量：${p.reclaimable}`);
  if (p.admitted) {
    lines.push(`\n✅ 准入通过，已创建 VM（id=${data.vmId}）`);
  } else {
    lines.push(`\n❌ 放不下，缺口 ${p.shortfall} 页`);
    lines.push("卡在哪：");
    p.blockers.forEach((b) => lines.push("  · " + b));
  }
  $("#admit-result").textContent = lines.join("\n");
};

refresh();
