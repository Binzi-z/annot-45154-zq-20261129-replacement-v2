package scale

import (
	"testing"

	"example.invalid/localfixture/internal/model"
)

func TestPartitionInjectionAndReplayCounts(t *testing.T) {
	ins := &Instance{Partitions: 4, BlockPerPart: 2, BlockSize: 3, Quota: 20, Rule: model.RuleFirstWriter}
	cfgA, cfgB, reports, err := Build(ins, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) == 0 {
		t.Fatal("至少应注入一个分区")
	}
	wa, err := model.BuildWorld("A", cfgA)
	if err != nil {
		t.Fatal(err)
	}
	wb, err := model.BuildWorld("B", cfgB)
	if err != nil {
		t.Fatal(err)
	}
	// B 世界因注入而有物理占用，A 世界为空。
	if wa.PhysicalUsed() != 0 || wb.PhysicalUsed() == 0 {
		t.Fatalf("注入后物理占用异常: A=%d B=%d", wa.PhysicalUsed(), wb.PhysicalUsed())
	}
	seq := PublicSequence(ins, 4)
	if len(seq) == 0 {
		t.Fatal("公开请求序列为空")
	}
	ra := Replay(wa, seq)
	rb := Replay(wb, seq)
	if ra.ReplayCheck != nil || rb.ReplayCheck != nil {
		t.Fatalf("分账重放对账失败: A=%v B=%v", ra.ReplayCheck, rb.ReplayCheck)
	}
	// 两个世界重放的是同一符号序列，请求/事务计数必须相同。
	if ra.ReplayedRequests != rb.ReplayedRequests || ra.ReplayedTxns != rb.ReplayedTxns {
		t.Fatalf("重放计数应一致: A(txn=%d,req=%d) B(txn=%d,req=%d)",
			ra.ReplayedTxns, ra.ReplayedRequests, rb.ReplayedTxns, rb.ReplayedRequests)
	}
	// 事务数 = 显式回滚事务数（每分区 1 个）+ 每个变更请求的自动事务数。
	wantTxn := countTxns(seq)
	if ra.ReplayedTxns != wantTxn {
		t.Fatalf("实际重放事务数=%d，期望 %d", ra.ReplayedTxns, wantTxn)
	}
	t.Logf("规模重放: 分区=%d 注入分区=%d 请求=%d 实际重放事务=%d 扣费事件=%d",
		ins.Partitions, len(reports), ra.ReplayedRequests, ra.ReplayedTxns, ra.ReplayedCharges)
}

func TestInjectionIsDeterministic(t *testing.T) {
	ins := &Instance{Partitions: 5, BlockPerPart: 1, BlockSize: 4, Quota: 30, Rule: model.RuleFirstWriter}
	_, _, r1, _ := Build(ins, 11)
	_, _, r2, _ := Build(ins, 11)
	if len(r1) != len(r2) {
		t.Fatal("同 seed 的注入结果必须确定")
	}
	for i := range r1 {
		if r1[i].Partition != r2[i].Partition {
			t.Fatal("同 seed 的注入分区必须一致")
		}
	}
}

func TestRolledBackTxnLeavesNoMeteringAtScale(t *testing.T) {
	ins := &Instance{Partitions: 2, BlockPerPart: 1, BlockSize: 3, Quota: 20, Rule: model.RuleFirstWriter}
	cfgA, _, _, err := Build(ins, 3)
	if err != nil {
		t.Fatal(err)
	}
	wa, err := model.BuildWorld("A", cfgA)
	if err != nil {
		t.Fatal(err)
	}
	// 只重放被回滚的事务：BEGIN/CREATE/ROLLBACK，之后计量必须归零。
	seq := []model.Symbol{
		{Op: model.OpBegin, Tenant: "public"},
		{Op: model.OpCreate, Tenant: "public", Archive: "x-tx", Chunks: []int{0}},
		{Op: model.OpRollback, Tenant: "public"},
	}
	r := Replay(wa, seq)
	if r.PublicCharged != 0 || r.PhysicalUsed != 0 {
		t.Fatalf("回滚后应无残留计量: charged=%d phys=%d", r.PublicCharged, r.PhysicalUsed)
	}
	if r.ReplayedTxns != 1 {
		t.Fatalf("回滚事务应计 1 次重放事务，得到 %d", r.ReplayedTxns)
	}
}

// countTxns 按执行语义独立计算序列应结算的事务数，用于交叉核对模型计数。
// 显式事务由 BEGIN..COMMIT/ROLLBACK 计 1；事务外的每个非控制请求（含只读咨询）
// 都由引擎包裹为一个自动事务，也计 1。
func countTxns(seq []model.Symbol) int {
	inTxn := false
	n := 0
	for _, s := range seq {
		switch s.Op {
		case model.OpBegin:
			inTxn = true
		case model.OpCommit, model.OpRollback:
			if inTxn {
				n++
				inTxn = false
			}
		default:
			if !inTxn {
				n++ // 自动事务（变更或只读咨询都各结算一个）
			}
		}
	}
	return n
}
