// Package run 把 model/audit/enum/scale 编排为可从命令行调用的审计场景，
// 所有场景只操作合成目录与模型记录，不读取真实文件。
package run

import (
	"fmt"
	"strings"

	"example.invalid/localfixture/internal/audit"
	"example.invalid/localfixture/internal/enum"
	"example.invalid/localfixture/internal/model"
	"example.invalid/localfixture/internal/scale"
)

// Params 是命令行可调的场景参数。
type Params struct {
	Rule       model.Rule
	DiskCap    int
	Quota      int
	Depth      int
	Partitions int
	Seed       int
}

// Defaults 基于 fixture.json 的论域给出默认参数。
func Defaults() Params {
	return Params{Rule: model.RuleFirstWriter, DiskCap: 8, Quota: 8, Depth: 4, Partitions: 4, Seed: 7}
}

// baseConfig 复刻 fixture.json 的论域（2 个合成目录、3 个块、两个租户）。
func baseConfig(p Params) *model.Config {
	return &model.Config{
		Owners:     []string{"public", "private"},
		Chunks:     [][]int{{0, 1}, {1, 2}},
		BlockSizes: []int{2, 3, 5},
		Quota:      p.Quota,
		Rule:       p.Rule,
		DiskCap:    p.DiskCap,
	}
}

// pairWorlds 构造只在隐藏租户上不同的两个初态：A 无隐藏归档，B 隐藏租户持有 [0,1]。
func pairWorlds(p Params) (wa, wb *model.World, cfg *model.Config, err error) {
	cfg = baseConfig(p)
	wa, err = model.BuildWorld("A-无隐藏归档", cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	cb := *cfg
	cb.Hidden = []model.HiddenArchive{{ID: "hidden-h1", Blocks: []int{0, 1}}}
	wb, err = model.BuildWorld("B-隐藏持有[0,1]", &cb)
	if err != nil {
		return nil, nil, nil, err
	}
	return wa, wb, cfg, nil
}

// BFS 运行初态校验、直接泄露检查与配对 BFS，返回完整报告。
func BFS(p Params) string {
	var b strings.Builder
	wa, wb, cfg, err := pairWorlds(p)
	if err != nil {
		return "构造世界失败: " + err.Error()
	}
	fmt.Fprintln(&b, "#### 1. 初态合法性校验（差异只允许在隐藏租户）")
	if err := audit.InitialCheck(wa, wb, cfg.PublicTenant(), cfg.HiddenTenant()); err != nil {
		return "初态校验失败: " + err.Error()
	}
	fmt.Fprintln(&b, "通过：公开租户视图逐字段一致，差异仅存在于隐藏租户归档与全局物理占用。")

	fmt.Fprintln(&b, "\n#### 2. 只读咨询直接泄露检查")
	queries := []model.Symbol{
		{Op: model.OpDisk, Tenant: "public"},
		{Op: model.OpQuota, Tenant: "public"},
		{Op: model.OpList, Tenant: "public"},
	}
	leaks := audit.DirectQueryLeak(wa, wb, queries, "public")
	if len(leaks) == 0 {
		fmt.Fprintln(&b, "未发现直接泄露。")
	}
	for _, l := range leaks {
		fmt.Fprintf(&b, "发现直接泄露: %s -> %v\n", l.Path, l.Diffs)
	}

	fmt.Fprintln(&b, "\n#### 3. 配对 BFS：最短诱导分歧序列")
	alpha := audit.Alphabet(cfg, []string{"a1", "a2"}, []string{"reader-a1", "reader-a2"})
	mask := audit.MaskForRule(p.Rule)
	f := audit.Run(wa, wb, alpha, mask, p.Depth)
	if f.Truncated {
		fmt.Fprintf(&b, "有界范围（深度 %d）内未发现诱导分歧；展开配对状态 %d 个。\n", p.Depth, f.Explored)
		return b.String()
	}
	b.WriteString(audit.RenderFinding(f, "public"))
	return b.String()
}

// Enum 运行小规模穷举并返回覆盖与不变量报告。
func Enum(p Params) string {
	var b strings.Builder
	cfg := baseConfig(p)
	// 缩小论域做完整穷举：2 个块、单归档槽、深度 3。
	cfg.Chunks = [][]int{{0}, {1}}
	cfg.BlockSizes = []int{2, 3}
	cfg.DiskCap = 5
	w, err := model.BuildWorld("枚举世界", cfg)
	if err != nil {
		return "构造枚举世界失败: " + err.Error()
	}
	alpha := audit.Alphabet(cfg, []string{"a1"}, []string{"reader-a1"})
	st := enum.Enumerate(w, alpha, p.Depth)
	fmt.Fprintln(&b, "#### 小规模穷举（共享边界 / 扣费顺序 / 事务原子性 / 分账重放）")
	fmt.Fprintf(&b, "规范化可达状态数: %d\n", st.ReachableStates)
	fmt.Fprintf(&b, "实际执行迁移数  : %d\n", st.Transitions)
	if len(st.Violations) == 0 {
		fmt.Fprintf(&b, "不变量违例      : 0（全部通过）\n")
	} else {
		fmt.Fprintf(&b, "不变量违例      : %d\n", len(st.Violations))
		for _, v := range st.Violations {
			fmt.Fprintf(&b, "  - %s\n", v)
		}
	}
	return b.String()
}

// Scale 运行分区注入与重放，记录实际重放事务数。
func Scale(p Params) string {
	var b strings.Builder
	// 配额按公开工作负载规模设定，保证正式创建不会因配额不足而静默回滚，
	// 让“被回滚事务 vs 已提交事务”的计量对比清晰可复核。
	workloadQuota := p.Partitions*2*3 + p.Quota
	ins := &scale.Instance{
		Partitions: p.Partitions, BlockPerPart: 2, BlockSize: 3,
		Quota: workloadQuota, Rule: p.Rule,
	}
	cfgA, cfgB, reports, err := scale.Build(ins, p.Seed)
	if err != nil {
		return "构造规模实例失败: " + err.Error()
	}
	wa, err := model.BuildWorld("A-规模实例", cfgA)
	if err != nil {
		return err.Error()
	}
	wb, err := model.BuildWorld("B-注入实例", cfgB)
	if err != nil {
		return err.Error()
	}
	fmt.Fprintln(&b, "#### 规模实例：分区注入与重放计数")
	fmt.Fprintf(&b, "分区数=%d 每分区块=2 块大小=3 seed=%d\n", p.Partitions, p.Seed)
	injected := make([]int, 0, len(reports))
	for _, r := range reports {
		injected = append(injected, r.Partition)
	}
	fmt.Fprintf(&b, "注入隐藏修改的分区: %v\n", injected)
	seq := scale.PublicSequence(ins, p.Partitions)
	fmt.Fprintf(&b, "公开请求序列长度: %d（含每分区一个被回滚事务 + 自动事务 + 只读咨询 + 间隔删除）\n", len(seq))
	ra := scale.Replay(wa, seq)
	rb := scale.Replay(wb, seq)
	fmt.Fprintln(&b, "\n-- 世界 A（无注入）--")
	renderScale(&b, ra)
	fmt.Fprintln(&b, "\n-- 世界 B（分区注入）--")
	renderScale(&b, rb)
	fmt.Fprintln(&b, "\n#### 交叉核对")
	fmt.Fprintf(&b, "实际重放事务数 A=%d B=%d（同序列必须相等）\n", ra.ReplayedTxns, rb.ReplayedTxns)
	fmt.Fprintf(&b, "重放请求数     A=%d B=%d\n", ra.ReplayedRequests, rb.ReplayedRequests)
	if ra.ReplayCheck != nil || rb.ReplayCheck != nil {
		fmt.Fprintf(&b, "分账对账: 失败 A=%v B=%v\n", ra.ReplayCheck, rb.ReplayCheck)
	} else {
		fmt.Fprintln(&b, "分账对账: 两世界均重放校验通过")
	}
	return b.String()
}

func renderScale(b *strings.Builder, r scale.ReplayResult) {
	fmt.Fprintf(b, "实际重放事务数: %d\n", r.ReplayedTxns)
	fmt.Fprintf(b, "重放请求数    : %d\n", r.ReplayedRequests)
	fmt.Fprintf(b, "扣费事件数    : %d\n", r.ReplayedCharges)
	fmt.Fprintf(b, "物理磁盘用量  : %d\n", r.PhysicalUsed)
	fmt.Fprintf(b, "公开租户扣费  : %d 余额: %d\n", r.PublicCharged, r.PublicBalance)
	fmt.Fprintf(b, "分账哈希      : %s\n", r.LedgerHash)
}

// All 依次运行全部场景。
func All(p Params) string {
	return BFS(p) + "\n\n" + Enum(p) + "\n\n" + Scale(p) + "\n"
}
