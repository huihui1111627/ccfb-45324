package sim

import "sort"

// SplitBasis 记录一次大页拆分/保留决策（需求6，网页可查依据）。
type SplitBasis struct {
	Tick       int64   `json:"tick"`
	VM         string  `json:"vm"`
	HugeID     int     `json:"hugeId"`
	Base       int     `json:"base"`
	Action     string  `json:"action"`     // split / keep
	SharedWith int     `json:"sharedWith"` // 全机同哈希候选数
	HotScore   float64 `json:"hotScore"`
	Reason     string  `json:"reason"`
}

type ksmLoc struct{ vm, vpn int }

// onKsmTick 一个 KSM 扫描周期。
// 需求2 的两条硬约束：
//  1. 每周期扫描处理器时间有预算上限 KsmBudget，超了立刻停，下个周期继续；
//  2. 合并后很快被改写的页进入冷却，不再浪费扫描时间。
func (e *Engine) onKsmTick() {
	if e.Mode != PolicyManaged {
		return
	}
	e.KsmCPU = 0
	// 一次扫描建立全机哈希索引，后续合并与大页拆分决策都只查索引，
	// 避免每个候选页再做一次全机遍历（否则复杂度退化成平方级）。
	byHash := map[uint64][]ksmLoc{}
	for _, vm := range e.VMs {
		cursor := e.KsmCursor[vm.ID]
		n := len(vm.PTEs)
		quota := n/4 + 1
		for i := 0; i < quota; i++ {
			if e.KsmCPU >= e.Cfg.KsmBudget {
				e.Decisionf("KSM 达到处理器预算上限 %d ticks，本周期扫描 %d 页后停止（需求2）",
					e.Cfg.KsmBudget, e.HostStat.KsmPagesScanned)
				e.mergeFromIndex(byHash)
				return
			}
			vpn := cursor % n
			cursor++
			pte := vm.PTEs[vpn]
			if !e.scanEligible(vm, vpn, pte) {
				continue
			}
			e.KsmCPU += e.Cfg.Cost.KsmPerPage
			e.HostStat.KsmCPUTicks += e.Cfg.Cost.KsmPerPage
			e.HostStat.KsmPagesScanned++
			fr := e.Frames[pte.Frame]
			h := fr.Hash
			if h == 0 {
				h = hashContent(fr.content)
				fr.Hash = h
				pte.Hash = h
			}
			// 零页不参与合并：零内容是“还没写过”的占位，合并它会让首次写
			// 无谓触发 COW，纯属浪费
			if h == hashContent(e.zeroPage()) {
				continue
			}
			byHash[h] = append(byHash[h], ksmLoc{vm.ID, vpn})
		}
		e.KsmCursor[vm.ID] = cursor
	}
	e.mergeFromIndex(byHash)
}

// mergeFromIndex 依据哈希索引执行合并。
func (e *Engine) mergeFromIndex(byHash map[uint64][]ksmLoc) {
	hashes := make([]uint64, 0, len(byHash))
	for h := range byHash {
		hashes = append(hashes, h)
	}
	sort.Slice(hashes, func(i, j int) bool { return hashes[i] < hashes[j] })
	for _, h := range hashes {
		locs := byHash[h]
		if len(locs) < 2 {
			continue
		}
		first := locs[0]
		owner := e.vm(first.vm)
		targetFrame := owner.PTEs[first.vpn].Frame
		for _, l := range locs[1:] {
			cand := e.vm(l.vm)
			e.mergePages(owner, first.vpn, cand, l.vpn, targetFrame, h, byHash)
		}
	}
}

// scanEligible 判断一页是否值得花扫描时间。
func (e *Engine) scanEligible(vm *VM, vpn int, pte *PTE) bool {
	if pte.State != PSPresent || pte.Writeback {
		return false
	}
	fr := e.Frames[pte.Frame]
	if fr.Refs > 1 {
		return false // 已经是共享帧
	}
	// 抖动冷却：合并后被改过、且冷却期未过 → 跳过（需求2）
	if vm.Churn[vpn] > 0 && pte.LastTouch > e.Now-e.Cfg.KsmChurnCooldown {
		return false
	}
	if vm.Churn[vpn] > 0 {
		vm.Churn[vpn] = 0
	}
	return true
}

// mergePages 把 cand 的页合并到 owner 的帧（逐字节比较确认后才合）。
func (e *Engine) mergePages(owner *VM, ownerVPN int, cand *VM, candVPN int, targetFrame int, h uint64, byHash map[uint64][]ksmLoc) {
	candPTE := cand.PTEs[candVPN]
	if candPTE.State != PSPresent || candPTE.Writeback {
		return
	}
	// 哈希相同还要逐字节确认，避免哈希碰撞误合并破坏内容不变量
	if string(e.Frames[targetFrame].content) != string(e.Frames[candPTE.Frame].content) {
		return
	}
	// 大页处理（需求6）：候选页若在未拆分大页组里，先过拆分决策
	if candPTE.Huge != nil && !candPTE.Huge.Split {
		if !e.considerSplit(cand, candPTE.Huge, h, byHash) {
			return // 依据不足，保留大页不拆
		}
	}
	oldFrame := candPTE.Frame
	candPTE.Frame = targetFrame
	candPTE.State = PSPresent
	candPTE.Hash = h
	candPTE.MergeTick = e.Now
	e.Frames[targetFrame].Refs++
	e.Frames[targetFrame].Owner = -1 // 多属主共享帧
	of := e.Frames[oldFrame]
	of.Free = true
	of.content = nil
	of.Refs = 0
	of.Owner = -1
	e.freeFrames = append(e.freeFrames, oldFrame)
	cand.Stats.Merges++
	e.HostStat.KsmMerges++
}

// considerSplit 大页拆分决策，返回是否允许拆分该大页组。
// 依据（全部记录到 SplitBasis 供网页展示）：
//   - 组内基页在全机哈希索引中的同内容候选数（预计合并收益）
//   - 组的热度（抽样空闲分反推）：热组拆分后翻译开销上升更不划算
//   - 阈值 SplitGain：预计共享份数 ≥ 阈值才拆
func (e *Engine) considerSplit(vm *VM, g *HugeGroup, triggerHash uint64, byHash map[uint64][]ksmLoc) bool {
	e.HostStat.SplitDecisions++
	sharedWith := 0
	hot := 0.0
	present := 0
	for i := 0; i < g.Size; i++ {
		pte := vm.PTEs[g.Base+i]
		if pte.State != PSPresent {
			continue
		}
		present++
		hot += 1 - vm.IdleEWMA[g.Base+i]
		// 同哈希的其他位置（排除本大页组内部）
		for _, l := range byHash[pte.Hash] {
			if l.vm == vm.ID && l.vpn >= g.Base && l.vpn < g.Base+g.Size {
				continue
			}
			sharedWith++
		}
	}
	hotScore := 0.0
	if present > 0 {
		hotScore = hot / float64(present)
	}
	action := "keep"
	reason := "预计共享份数低于拆分阈值，保留大页省翻译开销"
	allow := false
	if sharedWith >= e.Cfg.SplitGain {
		action = "split"
		reason = "预计可共享份数达到阈值，拆分为基页后执行合并"
		allow = true
	}
	if !allow && hotScore > 0.8 {
		reason = "热组且共享收益不足，强拆会显著增加地址翻译开销"
	}
	basis := SplitBasis{
		Tick: e.Now, VM: vm.Name, HugeID: g.ID, Base: g.Base, Action: action,
		SharedWith: sharedWith, HotScore: hotScore, Reason: reason,
	}
	e.splitLog = append(e.splitLog, basis)
	if allow {
		e.splitHuge(vm, g, basis)
	}
	return allow
}

func (e *Engine) splitHuge(vm *VM, g *HugeGroup, basis SplitBasis) {
	g.Split = true
	g.SplitTick = e.Now
	g.SplitReason = basis.Reason
	g.SplitGain = basis.SharedWith
	g.SplitHot = basis.HotScore
	vm.Stats.HugeSplits++
	for i := 0; i < g.Size; i++ {
		pte := vm.PTEs[g.Base+i]
		if pte.State == PSPresent {
			fr := e.Frames[pte.Frame]
			fr.Huge = false
			fr.HugeID = 0
		}
	}
	e.Decisionf("拆分大页 vm=%s huge=%d base=%d：候选共享 %d 份，热度 %.2f（%s）",
		vm.Name, g.ID, g.Base, basis.SharedWith, basis.HotScore, basis.Reason)
}
