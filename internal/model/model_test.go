package model

import "testing"

func testConfig(rule Rule, diskCap int, hidden ...HiddenArchive) *Config {
	return &Config{
		Owners:     []string{"public", "private"},
		Chunks:     [][]int{{0, 1}, {1, 2}},
		BlockSizes: []int{2, 3, 5},
		Quota:      8,
		Rule:       rule,
		DiskCap:    diskCap,
		Hidden:     hidden,
	}
}

func mkWorld(t *testing.T, name string, c *Config) *World {
	t.Helper()
	w, err := BuildWorld(name, c)
	if err != nil {
		t.Fatalf("BuildWorld(%s): %v", name, err)
	}
	return w
}

func pub(s Symbol) Symbol { s.Tenant = "public"; return s }

func TestBootstrapHiddenPhysicalButEqualPublicView(t *testing.T) {
	wa := mkWorld(t, "A", testConfig(RuleFirstWriter, 10))
	wb := mkWorld(t, "B", testConfig(RuleFirstWriter, 10, HiddenArchive{ID: "h1", Blocks: []int{0, 1}}))
	if wa.PhysicalUsed() != 0 {
		t.Fatalf("空世界物理用量应为 0，得到 %d", wa.PhysicalUsed())
	}
	if wb.PhysicalUsed() != 5 { // 块0(2)+块1(3)
		t.Fatalf("隐藏初态物理用量应为 5，得到 %d", wb.PhysicalUsed())
	}
	oa, ob := wa.Observe("public"), wb.Observe("public")
	oa.PhysicalUsed, oa.FreeDisk, ob.PhysicalUsed, ob.FreeDisk = 0, 0, 0, 0 // 全局字段之外，公开租户自身视图应一致
	if !oa.Equal(ob) {
		t.Fatalf("公开租户自身视图初态应一致：%v vs %v", oa, ob)
	}
}

func TestFirstWriterSharingChargesOnce(t *testing.T) {
	wb := mkWorld(t, "B", testConfig(RuleFirstWriter, 10, HiddenArchive{ID: "h1", Blocks: []int{0, 1}}))
	before := wb.Observe("public")
	r := wb.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{1, 2}}))
	if r.Code != OK {
		t.Fatalf("CREATE 应成功：%s %s", r.Code, r.Message)
	}
	// 块1 已被隐藏租户首写，公开租户共享不扣费；块2 是新块，公开租户付费 5。
	pubT := wb.Tenants["public"]
	if pubT.UsedCharged != 5 {
		t.Fatalf("首写者规则下公开租户应只扣 5，得到 %d", pubT.UsedCharged)
	}
	if pubT.UsedLogical != 8 { // 逻辑口径仍是 3+5
		t.Fatalf("逻辑用量应为 8，得到 %d", pubT.UsedLogical)
	}
	if wb.PhysicalUsed() != 10 { // 0,1,2 全部落盘
		t.Fatalf("物理用量应为 10，得到 %d", wb.PhysicalUsed())
	}
	if r.Obs.Balance != before.Quota-5 {
		t.Fatalf("配额余额应为 %d，得到 %d", before.Quota-5, r.Obs.Balance)
	}
	rv, err := wb.Replay()
	if err != nil {
		t.Fatalf("分账重放对账失败：%v", err)
	}
	if rv.Txns != 1 || rv.BootstrapSteps != 2 {
		t.Fatalf("重放事务数=%d bootstrap 条数=%d，期望 1/2", rv.Txns, rv.BootstrapSteps)
	}
}

func TestLogicalRuleChargesPerTenant(t *testing.T) {
	wb := mkWorld(t, "B", testConfig(RuleLogical, 10, HiddenArchive{ID: "h1", Blocks: []int{0, 1}}))
	r := wb.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{1, 2}}))
	if r.Code != OK {
		t.Fatalf("CREATE 应成功：%s", r.Code)
	}
	pubT := wb.Tenants["public"]
	if pubT.UsedCharged != 8 { // 逻辑规则下共享不减免
		t.Fatalf("逻辑规则下公开租户应扣 8，得到 %d", pubT.UsedCharged)
	}
	if wb.PhysicalUsed() != 10 {
		t.Fatalf("物理用量仍应去重为 10，得到 %d", wb.PhysicalUsed())
	}
}

func TestQuotaFailureRollsBackAllMetering(t *testing.T) {
	w := mkWorld(t, "A", testConfig(RuleFirstWriter, 10))
	snap := w.Clone()
	r := w.Apply(pub(Symbol{Op: OpCreate, Archive: "big", Chunks: []int{0, 1, 2}})) // 2+3+5=10 > 配额 8
	if r.Code != ErrQuota {
		t.Fatalf("期望 %s，得到 %s（%s）", ErrQuota, r.Code, r.Message)
	}
	if w.CanonicalKey() != snap.CanonicalKey() {
		t.Fatalf("配额失败后自动事务应整体回滚，状态与请求前不一致")
	}
	if w.ReplayedTxns != 1 {
		t.Fatalf("回滚也应结算一个事务，得到 %d", w.ReplayedTxns)
	}
}

func TestDiskFullDivergesAcrossWorlds(t *testing.T) {
	// 磁盘容量 6：隐藏世界已占 5，公开租户再写块2(5) 必满；空世界则放得下。
	wa := mkWorld(t, "A", testConfig(RuleFirstWriter, 6))
	wb := mkWorld(t, "B", testConfig(RuleFirstWriter, 6, HiddenArchive{ID: "h1", Blocks: []int{0, 1}}))
	ra := wa.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{2}}))
	rb := wb.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{2}}))
	if ra.Code != OK || rb.Code != ErrDiskFull {
		t.Fatalf("期望 A=OK B=%s，得到 A=%s B=%s", ErrDiskFull, ra.Code, rb.Code)
	}
}

func TestExplicitRollbackRestoresPinViewAndMetering(t *testing.T) {
	w := mkWorld(t, "A", testConfig(RuleFirstWriter, 10))
	w.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{0, 1}}))
	w.Apply(pub(Symbol{Op: OpPin, Archive: "a1", Reader: "r1"}))
	snap := w.Clone()
	if w.Apply(pub(Symbol{Op: OpBegin})).Code != OK {
		t.Fatal("BEGIN 失败")
	}
	if r := w.Apply(pub(Symbol{Op: OpUnpin, Archive: "a1", Reader: "r1"})); r.Code != OK {
		t.Fatalf("UNPIN 失败：%s", r.Code)
	}
	if r := w.Apply(pub(Symbol{Op: OpDelete, Archive: "a1"})); r.Code != OK {
		t.Fatalf("解除固定后删除应成功：%s", r.Code)
	}
	if r := w.Apply(pub(Symbol{Op: OpRollback})); r.Code != OK {
		t.Fatalf("ROLLBACK 失败：%s", r.Code)
	}
	if w.CanonicalKey() != snap.CanonicalKey() {
		t.Fatalf("回滚后计量与固定读取者视图必须恢复到 BEGIN 时状态")
	}
	a := w.Tenants["public"].Archives["a1"]
	if a == nil || !a.Pinned || len(a.PinBlocks) != 2 {
		t.Fatalf("固定视图未恢复：%+v", a)
	}
}

func TestDeletePinnedRejected(t *testing.T) {
	w := mkWorld(t, "A", testConfig(RuleFirstWriter, 10))
	w.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{0}}))
	w.Apply(pub(Symbol{Op: OpPin, Archive: "a1", Reader: "r1"}))
	r := w.Apply(pub(Symbol{Op: OpDelete, Archive: "a1"}))
	if r.Code != ErrPinned {
		t.Fatalf("固定归档删除应被拒绝，得到 %s", r.Code)
	}
}

func TestDeleteReleasesPhysicalAndRefundsFirstWriter(t *testing.T) {
	wb := mkWorld(t, "B", testConfig(RuleFirstWriter, 10, HiddenArchive{ID: "h1", Blocks: []int{1}}))
	wb.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{1, 2}}))
	// 公开租户是块2的首写者；删除归档后块2 物理释放并退款 5，块1 仍由隐藏租户持有。
	r := wb.Apply(pub(Symbol{Op: OpDelete, Archive: "a1"}))
	if r.Code != OK {
		t.Fatalf("DELETE 失败：%s", r.Code)
	}
	pubT := wb.Tenants["public"]
	if pubT.UsedCharged != 0 || pubT.UsedLogical != 0 {
		t.Fatalf("删除后公开租户计量应归零，得到 charged=%d logical=%d", pubT.UsedCharged, pubT.UsedLogical)
	}
	if wb.PhysicalUsed() != 3 { // 只剩隐藏租户的块1
		t.Fatalf("物理用量应剩 3，得到 %d", wb.PhysicalUsed())
	}
	if _, err := wb.Replay(); err != nil {
		t.Fatalf("分账重放对账失败：%v", err)
	}
}

func TestReplayRejectsTamperedMetering(t *testing.T) {
	w := mkWorld(t, "A", testConfig(RuleFirstWriter, 10))
	w.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{0}}))
	w.Tenants["public"].UsedCharged += 1 // 人为篡改模型记录
	if _, err := w.Replay(); err == nil {
		t.Fatal("篡改计量后重放对账应当失败")
	}
}

func TestCanonicalKeyStableUnderClone(t *testing.T) {
	w := mkWorld(t, "B", testConfig(RuleFirstWriter, 10, HiddenArchive{ID: "h1", Blocks: []int{0, 1}}))
	w.Apply(pub(Symbol{Op: OpCreate, Archive: "a1", Chunks: []int{2}}))
	if w.CanonicalKey() != w.Clone().CanonicalKey() {
		t.Fatal("深拷贝的规范化键必须一致")
	}
}
