package audit

import (
	"fmt"
	"strings"

	"example.invalid/localfixture/internal/model"
)

// LedgerReport 是一个世界在分歧点的可验证分账结果。
type LedgerReport struct {
	WorldName     string
	Replay        *model.ReplayView
	ReplayErr     error
	PhysicalUsed  int
	TenantCharged map[string]int
	TenantLogical map[string]int
	TenantBalance map[string]int
	LedgerHash    string
	Entries       []*model.LedgerEntry // 仅非 bootstrap、未作废的请求流水
}

// BuildLedger 在分歧点对世界执行分账重放并收集报告。
func BuildLedger(w *model.World, public string) *LedgerReport {
	rv, err := w.Replay()
	r := &LedgerReport{
		WorldName:     w.Name,
		Replay:        rv,
		ReplayErr:     err,
		PhysicalUsed:  w.PhysicalUsed(),
		TenantCharged: map[string]int{},
		TenantLogical: map[string]int{},
		TenantBalance: map[string]int{},
		LedgerHash:    w.LedgerHash(),
	}
	for id, t := range w.Tenants {
		r.TenantCharged[id] = t.UsedCharged
		r.TenantLogical[id] = t.UsedLogical
		used := t.UsedLogical
		if w.Rule == model.RuleFirstWriter {
			used = t.UsedCharged
		}
		r.TenantBalance[id] = t.Quota - used
	}
	for _, e := range w.Ledger {
		if !e.Voided && !e.Bootstrap {
			r.Entries = append(r.Entries, e)
		}
	}
	return r
}

// RenderFinding 生成可人工复核的中文审计报告文本。
func RenderFinding(f *Finding, public string) string {
	var b strings.Builder
	fmt.Fprintln(&b, "================ 安全审计报告（非干扰有界模型检查） ================")
	fmt.Fprintf(&b, "分歧类型: %s\n", f.Kind)
	fmt.Fprintf(&b, "最短符号序列（深度 %d）: %s\n", f.Depth, f.Path)
	fmt.Fprintf(&b, "BFS 实际展开配对状态数: %d，深度上界: %d\n", f.Explored, f.MaxDepth)
	fmt.Fprintln(&b, "可观察分歧:")
	for _, d := range f.Diffs {
		fmt.Fprintf(&b, "  - %s\n", d)
	}
	fmt.Fprintf(&b, "末步响应 A: code=%s\n", f.RespA.Code)
	fmt.Fprintf(&b, "末步响应 B: code=%s\n", f.RespB.Code)
	ra, rb := BuildLedger(f.WorldA, public), BuildLedger(f.WorldB, public)
	renderLedger(&b, "A", ra)
	renderLedger(&b, "B", rb)
	fmt.Fprintln(&b, "交叉核对:")
	fmt.Fprintf(&b, "  分账哈希 A = %s\n", ra.LedgerHash)
	fmt.Fprintf(&b, "  分账哈希 B = %s\n", rb.LedgerHash)
	if ra.LedgerHash == rb.LedgerHash {
		fmt.Fprintln(&b, "  哈希相同：两世界请求流水逐条一致，可观察面未分歧。")
	} else {
		fmt.Fprintln(&b, "  哈希不同：同一符号序列在两世界产生了不同的计量流水（共享/首写者归属差异），")
		fmt.Fprintln(&b, "           这本身就是跨租户状态经分账外发可被区分的证据。")
	}
	fmt.Fprintf(&b, "  公开租户余额 A=%d B=%d；物理用量 A=%d B=%d\n",
		ra.TenantBalance[public], rb.TenantBalance[public], ra.PhysicalUsed, rb.PhysicalUsed)
	return b.String()
}

func renderLedger(b *strings.Builder, label string, r *LedgerReport) {
	fmt.Fprintf(b, "---------------- 分账 %s（世界 %s）----------------\n", label, r.WorldName)
	if r.ReplayErr != nil {
		fmt.Fprintf(b, "  重放对账失败: %v\n", r.ReplayErr)
		return
	}
	fmt.Fprintf(b, "  重放校验: 通过（重放流水 %d 条，覆盖事务 %d 个，bootstrap 基准 %d 条）\n",
		r.Replay.Steps, r.Replay.Txns, r.Replay.BootstrapSteps)
	fmt.Fprintf(b, "  物理磁盘用量: %d\n", r.PhysicalUsed)
	for id := range r.TenantCharged {
		fmt.Fprintf(b, "  租户 %-8s 逻辑=%-3d 扣费=%-3d 余额=%-3d\n",
			id, r.TenantLogical[id], r.TenantCharged[id], r.TenantBalance[id])
	}
	if len(r.Entries) == 0 {
		fmt.Fprintln(b, "  请求流水: （无）")
		return
	}
	fmt.Fprintln(b, "  请求流水（未作废，可逐条重放）:")
	for _, e := range r.Entries {
		fmt.Fprintf(b, "    seq=%-2d txn=%-2d %-9s tenant=%-7s arch=%-4s finger=%-2s charge=%-3d physical=%-3d %s\n",
			e.Seq, e.Txn, e.Op, e.Tenant, dash(e.Archive), finger(e.Finger), e.Charge, e.Physical, e.Detail)
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func finger(f int) string {
	if f < 0 {
		return "-"
	}
	return fmt.Sprintf("%d", f)
}
