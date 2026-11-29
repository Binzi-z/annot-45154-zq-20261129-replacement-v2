// Package scale 构造多分区规模实例，对隐藏租户做分区注入修改，
// 在两个世界上重放同一请求序列，并记录“实际重放事务数”等审计计数。
//
// 注入选择是确定性的（不使用随机源）：按 seed 做 stride 取模选分区，
// 保证报告可复现、可核对。
package scale

import (
	"fmt"
	"sort"

	"example.invalid/localfixture/internal/model"
)

// Instance 是一个分区化的规模实例。
type Instance struct {
	Partitions   int
	BlockPerPart int
	BlockSize    int
	Quota        int
	Rule         model.Rule
	// 每个分区的指纹区间 [base, base+BlockPerPart)
}

// PartitionReport 是一个分区的注入与重放结果。
type PartitionReport struct {
	Partition    int
	BaseFinger   int
	Injected     bool  // 该分区是否被注入隐藏修改
	HiddenBlocks []int // 注入的隐藏归档块
}

// ReplayResult 是一次规模重放的汇总结果。
type ReplayResult struct {
	WorldName        string
	Partitions       int
	InjectedParts    []int
	ReplayedTxns     int // 世界记录的实际重放事务数
	ReplayedRequests int
	ReplayedCharges  int
	PhysicalUsed     int
	PublicBalance    int
	PublicCharged    int
	LedgerHash       string
	ReplayCheck      error // 分账重放对账结果
	PartitionReports []PartitionReport
}

// Build 生成规模实例的配置。注入分区在 B 世界的隐藏租户安装一个合成归档。
func Build(ins *Instance, seed int) (cfgA, cfgB *model.Config, reports []PartitionReport, err error) {
	if ins.Partitions <= 0 || ins.BlockPerPart <= 0 {
		return nil, nil, nil, fmt.Errorf("分区数与每分区块数必须为正")
	}
	totalBlocks := ins.Partitions * ins.BlockPerPart
	sizes := make([]int, totalBlocks)
	chunks := make([][]int, 0, ins.Partitions)
	for p := 0; p < ins.Partitions; p++ {
		base := p * ins.BlockPerPart
		tpl := make([]int, ins.BlockPerPart)
		for k := 0; k < ins.BlockPerPart; k++ {
			sizes[base+k] = ins.BlockSize
			tpl[k] = base + k
		}
		chunks = append(chunks, tpl)
	}
	rule := ins.Rule
	if rule == "" {
		rule = model.RuleFirstWriter
	}
	common := model.Config{
		Owners:     []string{"public", "private"},
		Chunks:     chunks,
		BlockSizes: sizes,
		Quota:      ins.Quota,
		Rule:       rule,
		DiskCap:    totalBlocks*ins.BlockSize + ins.Quota, // 留足公开租户写入空间
	}
	cA := common
	cB := common
	// 确定性注入：stride = 1 + (seed % 3)，命中 (p*stride + seed) % Partitions 的模式。
	stride := 1 + (seed % 3)
	injected := map[int]bool{}
	for p := 0; p < ins.Partitions; p++ {
		if (p*stride+seed)%ins.Partitions == p && (p+seed)%2 == 0 {
			injected[p] = true
		}
	}
	// 上面的复合条件在小分区数下可能为空；保证至少注入一个分区（确定性地选 seed 命中的第一个）。
	if len(injected) == 0 {
		injected[seed%ins.Partitions] = true
	}
	parts := make([]int, 0)
	for p := range injected {
		parts = append(parts, p)
	}
	sort.Ints(parts)
	for _, p := range parts {
		base := p * ins.BlockPerPart
		blocks := append([]int(nil), chunks[p]...)
		cB.Hidden = append(cB.Hidden, model.HiddenArchive{
			ID:     fmt.Sprintf("hidden-p%d", p),
			Blocks: blocks,
		})
		reports = append(reports, PartitionReport{
			Partition: p, BaseFinger: base, Injected: true, HiddenBlocks: blocks,
		})
	}
	return &cA, &cB, reports, nil
}

// Replay 在给定世界上按顺序重放请求序列，返回汇总结果。
func Replay(w *model.World, seq []model.Symbol) ReplayResult {
	for _, s := range seq {
		w.Apply(cloneSym(s))
	}
	_, err := w.Replay()
	public := w.Tenants["public"]
	used := public.UsedLogical
	if w.Rule == model.RuleFirstWriter {
		used = public.UsedCharged
	}
	return ReplayResult{
		WorldName:        w.Name,
		ReplayedTxns:     w.ReplayedTxns,
		ReplayedRequests: w.ReplayedRequests,
		ReplayedCharges:  w.ReplayedCharges,
		PhysicalUsed:     w.PhysicalUsed(),
		PublicBalance:    public.Quota - used,
		PublicCharged:    public.UsedCharged,
		LedgerHash:       w.LedgerHash(),
		ReplayCheck:      err,
	}
}

// PublicSequence 生成确定性的公开请求序列：跨若干分区创建/删除/查询，
// 部分请求包在显式事务里并回滚，用于在规模实例上检验回滚后的计数恢复。
func PublicSequence(ins *Instance, touchedParts int) []model.Symbol {
	pub := "public"
	var seq []model.Symbol
	n := touchedParts
	if n > ins.Partitions {
		n = ins.Partitions
	}
	for p := 0; p < n; p++ {
		base := p * ins.BlockPerPart
		aid := fmt.Sprintf("pub-p%d", p)
		fingers := []int{base}
		if ins.BlockPerPart > 1 {
			fingers = []int{base, base + 1}
		}
		// 一个被回滚的事务：其扣费与物理占用必须被撤销，且计入一次重放事务。
		seq = append(seq,
			model.Symbol{Op: model.OpBegin, Tenant: pub},
			model.Symbol{Op: model.OpCreate, Tenant: pub, Archive: aid + "-tx", Chunks: fingers},
			model.Symbol{Op: model.OpRollback, Tenant: pub},
			// 自动事务提交的正式创建。
			model.Symbol{Op: model.OpCreate, Tenant: pub, Archive: aid, Chunks: fingers},
			model.Symbol{Op: model.OpQuota, Tenant: pub},
			model.Symbol{Op: model.OpDisk, Tenant: pub},
		)
	}
	// 末尾删除一半正式归档，覆盖释放/退款路径。
	for p := 0; p < n; p += 2 {
		seq = append(seq, model.Symbol{Op: model.OpDelete, Tenant: pub, Archive: fmt.Sprintf("pub-p%d", p)})
	}
	return seq
}

func cloneSym(s model.Symbol) model.Symbol {
	return model.Symbol{
		Op: s.Op, Tenant: s.Tenant, Archive: s.Archive, Reader: s.Reader,
		Chunks: append([]int(nil), s.Chunks...),
	}
}
