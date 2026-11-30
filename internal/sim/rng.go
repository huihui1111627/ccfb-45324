package sim

// PCG32 —— 确定性伪随机数发生器。
// 模拟里所有随机决策都走 PCG，绝不使用全局 math/rand，
// 这样相同种子下 managed / baseline 两次运行的访问序列与调度完全一致。
type PCG struct {
	state uint64
	inc   uint64
}

func NewPCG(seed uint64) *PCG {
	p := &PCG{inc: (seed << 1) | 1}
	p.Uint32()
	p.state += seed
	p.Uint32()
	return p
}

// Child 派生子序列（不同用途使用独立流，避免策略差异改变负载随机数顺序）。
func (p *PCG) Child(salt uint64) *PCG {
	return NewPCG(p.state*6364136223846793005 + salt*1442695040888963407)
}

func (p *PCG) Uint32() uint32 {
	old := p.state
	p.state = old*6364136223846793005 + p.inc
	xs := uint32(((old >> 18) ^ old) >> 27)
	rot := uint32(old >> 59)
	return (xs >> rot) | (xs << ((-rot) & 31))
}

func (p *PCG) Intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(p.Uint32() % uint32(n))
}

// Range 返回 [lo, hi] 区间整数。
func (p *PCG) Range(lo, hi int) int {
	if hi <= lo {
		return lo
	}
	return lo + p.Intn(hi-lo+1)
}

func (p *PCG) Float() float64 {
	return float64(p.Uint32()) / float64(1<<32)
}

// Fill 用随机字节填充（写入负载生成页内容用）。
func (p *PCG) Fill(b []byte) {
	for len(b) >= 4 {
		v := p.Uint32()
		b[0] = byte(v)
		b[1] = byte(v >> 8)
		b[2] = byte(v >> 16)
		b[3] = byte(v >> 24)
		b = b[4:]
	}
	if len(b) > 0 {
		v := p.Uint32()
		for i := range b {
			b[i] = byte(v >> (8 * i))
		}
	}
}
