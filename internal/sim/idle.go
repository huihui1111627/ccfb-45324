package sim

import "sort"

// onSampleTick 周期性抽样：不看虚拟机自报数字，直接查访问位 Touched，
// 用 EWMA 维护每页“空闲分”。渲染完一帧工作集骤降时，热页在一个抽样周期
// 内就不再被碰，空闲分迅速上升——回收决策据此而不是自报数。
func (e *Engine) onSampleTick() {
	if e.Mode != PolicyManaged {
		return
	}
	e.HostStat.IdleSamples++
	const samplePerVM = 64
	for _, vm := range e.VMs {
		cursor := e.IdleCursor[vm.ID]
		n := len(vm.PTEs)
		for i := 0; i < samplePerVM; i++ {
			vpn := cursor % n
			cursor++
			pte := vm.PTEs[vpn]
			vm.SampleSeen[vpn]++
			touched := pte.Touched
			if touched {
				vm.SampleHits[vpn]++
			}
			// 本轮观测：被碰 → busy=0；没碰 → busy=1
			busy := 1.0
			if touched {
				busy = 0
			}
			// idleEWMA 越高越闲
			vm.IdleEWMA[vpn] = (1-e.Cfg.IdleEWMA)*vm.IdleEWMA[vpn] + e.Cfg.IdleEWMA*busy
			pte.Touched = false // 清访问位，等下一窗口重新积累
		}
		e.IdleCursor[vm.ID] = cursor
	}
}

// IdleReport 一台 VM 的抽样空闲报告（供网页与准入判断）。
type IdleReport struct {
	VMID              int     `json:"vmId"`
	Name              string  `json:"name"`
	SampledPages      int     `json:"sampledPages"`
	ColdPages         int     `json:"coldPages"`         // 空闲分超阈值的驻留页数
	GuestFreeReported int     `json:"guestFreeReported"` // 客户机自报（对照用）
	MeanIdle          float64 `json:"meanIdle"`
	// 自报与实测不一致的页：客户机说在用，抽样说很闲（需求4 的核心证据）
	SelfBusyButCold int `json:"selfBusyButCold"`
}

// BuildIdleReports 汇总当前抽样视图。
func (e *Engine) BuildIdleReports() []IdleReport {
	out := make([]IdleReport, 0, len(e.VMs))
	for _, vm := range e.VMs {
		r := IdleReport{VMID: vm.ID, Name: vm.Name, GuestFreeReported: len(vm.GuestFree)}
		var sum float64
		guestFree := map[int]bool{}
		for _, vpn := range vm.GuestFree {
			guestFree[vpn] = true
		}
		for vpn, pte := range vm.PTEs {
			if vm.SampleSeen[vpn] == 0 {
				continue
			}
			r.SampledPages++
			sum += vm.IdleEWMA[vpn]
			if pte.State == PSPresent && vm.IdleEWMA[vpn] >= 1-e.Cfg.IdleColdThresh {
				r.ColdPages++
				if !guestFree[vpn] {
					r.SelfBusyButCold++
				}
			}
		}
		if r.SampledPages > 0 {
			r.MeanIdle = sum / float64(r.SampledPages)
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VMID < out[j].VMID })
	return out
}

// coldResidentPages 返回一台 VM 按冷度排序的驻留私有页（回收/准入共用）。
func (e *Engine) coldResidentPages(vm *VM) []int {
	type kv struct {
		vpn  int
		cold float64
	}
	var rows []kv
	for vpn, pte := range vm.PTEs {
		if pte.State != PSPresent || pte.Writeback {
			continue
		}
		if e.Frames[pte.Frame].Refs > 1 {
			continue
		}
		rows = append(rows, kv{vpn, e.coldness(vm, vpn)})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].cold > rows[j].cold })
	out := make([]int, len(rows))
	for i, r := range rows {
		out[i] = r.vpn
	}
	return out
}
