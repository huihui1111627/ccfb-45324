# 渲染农场虚拟机内存超分管理器（memfarm）

用 Go 模拟一台超分宿主机上几十台虚拟机的物理页、客户机页表与访问行为，
实现并对比两套内存策略：

- **managed（托管）**：气球回收 + 空闲抽样 + KSM 同内容合并 + 大页拆分决策 + 零双换
- **baseline（基线）**：什么都不做，内存紧张时光靠宿主机换页（CLOCK 选受害者）

同一固定种子、同一套访问负载下双模式重放，逐台校验内容不变量，并统计
换页量、扫描开销、各档虚拟机停顿时间。附带实时 Web 控制台。

## 快速开始

```bash
# 跑自测（16 个测试，覆盖 7 项需求 + 内容不变量 + 确定性）
go test ./...

# 命令行双模式对比
go run ./cmd/memfarm -mode compare

# 单模式 + JSON 报告
go run ./cmd/memfarm -mode managed -out report.json

# 启动 Web 控制台
go run ./cmd/webserver -addr :8080
# 浏览器打开 http://localhost:8080，用“步进/连续播放”推进模拟
```

## 目录结构

```
internal/sim/        模拟引擎（无外部依赖，单线程确定性事件驱动）
  config.go          成本模型、水位线、KSM/气球/抽样参数、VM 档位
  rng.go             PCG 确定性随机数（负载流与策略流分离）
  types.go           页表项 PTE、物理帧 Frame、交换槽、vCPU、VM、引擎
  event.go           离散事件堆
  engine.go          事件循环、步进、按 vCPU 的停顿记账
  disk.go            有界并发带宽磁盘 + 拥塞惩罚模型
  memory.go          访问路径、缺页/换入/COW/气球故障/客户机换盘
  reclaim.go         水位线回收、气球、强换、零双换、冷度估计
  idle.go            访问位抽样与空闲 EWMA
  ksm.go             KSM 扫描（预算上限+抖动冷却）、大页拆分决策
  admission.go       新 VM 准入判断（需求7）
  workload.go        固定种子赶片夜晚负载（四阶段）
  stats.go snapshot.go runner.go   统计、网页快照、双模式重放
internal/web/        HTTP API
cmd/memfarm/         命令行
cmd/webserver/       Web 服务
web/static/          前端页面（原生 HTML/CSS/JS）
```

## 七项需求到实现的映射

1. **只停顿碰页的那个 vCPU**：停顿挂在 `VCPU.ReadyAt` 上（`engine.go` 的 `stall`），
   事件循环遇到未就绪 vCPU 只重排它自己的事件；同 VM 其他 vCPU 事件照常 dispatch。
   测试：`TestReq1_PerVCPUStall`。

2. **合并抖动 + 扫描 CPU 上限**：`ksm.go` 每周期 `KsmCPU` 超过 `KsmBudget` 立即停扫；
   合并后被改写的页记入 `VM.Churn`，冷却期内 `scanEligible` 直接跳过。
   测试：`TestReq2_KsmBudgetCap`、`TestReq2_ChurnCooldown`。

3. **先气球后强换**：`reclaim.go` 的 `DispatchReclaim` 先 `phaseBalloon` 请客户机
   交空闲页，宽限期 `BalloonDeadline` 内交不够才 `phaseHostSwap` 强换。
   测试：`TestReq3_BalloonBeforeSwap`。

4. **抽样估闲、不信自报**：`idle.go` 周期性查真实访问位 `Touched`，维护每页空闲 EWMA；
   报告里专门给出“客户机自报在用、抽样却很冷”的页数。帧间隙阶段（PhaseFrame）
   访问骤降，冷页一个抽样窗口内空闲分即上升。测试：`TestReq4_IdleSampling`。

5. **零双换**：`GuestSwapOut` 发现页已在主机交换区时，托管模式直接做交换槽→客户机槽
   的元数据交接（深拷贝，零磁盘 I/O）；基线模式则先主机读回再写客户机盘，双 I/O 分别记账。
   测试：`TestReq5_ZeroDoubleIO`、`TestReq5_BaselineDoesDoubleIO`。

6. **大页拆分依据可见**：`considerSplit` 量化“可共享份数 + 组热度”，达到 `SplitGain`
   才拆，否则保留并把依据写入 `SplitBasis`，网页“大页决策”页可逐条查看。
   测试：`TestReq6_HugeSplitBasis`、`TestReq6_HugeSplitGainSufficient`。

7. **准入按真实可腾量判断**：`EvaluateAdmission` 汇总空闲帧 + 气球可收 + 强换可达
   （受交换区余量约束）+ KSM 预计省帧；放不下时返回明确缺口页数和卡点列表。
   测试：`TestReq7_*`。

## 自测不变量与对比口径

- **内容不变量**：引擎记录每个 (VM, VPN) 最后一次写入的内容（写入内容只由
  种子+VM+VPN+持久写序号决定，与 tick 无关）。任何读路径（驻留/主机换入/客户机换入/
  共享/COW）读到的字节必须等于最后写入值，否则 panic；运行结束再做全量终检。
- **同负载双模式**：负载随机数只由 (seed, vmID, vcpuID) 派生，与策略和事件时序无关，
  保证两种模式重放同一套访问序列，差异只来自宿主机策略。
- **统计输出**：主机换出/换入量、KSM 扫描页数与 CPU tick、磁盘读写时间、零双换/双 I/O
  次数，以及三档 VM 各自的磁盘类停顿（换入+客户机 I/O+等帧）与管理类停顿（气球+COW）、
  单 vCPU 峰值停顿。

## 关键模拟模型

- **时间**：离散 tick + 事件堆，单线程执行，无 wall-clock 不确定性。
- **磁盘**：32 条并行通道，队列越深单位 I/O 越慢（拥塞惩罚上限 4 倍），
  体现几十台 VM 抢一块盘的 I/O 雪崩。
- **I/O 时序安全**：所有异步 I/O 提交时锁定帧（Writeback）、内容随请求快照携带、
  交换槽占用到完成才释放，杜绝排队期间帧/槽复用导致的内容串扰。
- **成本层级**：气球（本地还空闲页，最便宜）< 客户机本地虚盘 I/O < 宿主机共享盘换入（最贵）。
