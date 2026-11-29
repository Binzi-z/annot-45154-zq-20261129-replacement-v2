package audit

import (
	"testing"

	"example.invalid/localfixture/internal/model"
)

func pairWorlds(t *testing.T, rule model.Rule, diskCap int, hiddenB []model.HiddenArchive) (*model.World, *model.World) {
	t.Helper()
	ca := &model.Config{
		Owners: []string{"public", "private"}, Chunks: [][]int{{0, 1}, {1, 2}},
		BlockSizes: []int{2, 3, 5}, Quota: 8, Rule: rule, DiskCap: diskCap,
	}
	cb := *ca
	cb.Hidden = hiddenB
	wa, err := model.BuildWorld("A", ca)
	if err != nil {
		t.Fatal(err)
	}
	wb, err := model.BuildWorld("B", &cb)
	if err != nil {
		t.Fatal(err)
	}
	return wa, wb
}

func TestInitialCheckAcceptsOnlyHiddenDifference(t *testing.T) {
	wa, wb := pairWorlds(t, model.RuleFirstWriter, 10,
		[]model.HiddenArchive{{ID: "h1", Blocks: []int{0, 1}}})
	if err := InitialCheck(wa, wb, "public", "private"); err != nil {
		t.Fatalf("合法初态被拒绝：%v", err)
	}
}

func TestDirectQueryLeakFindsDiskDisclosure(t *testing.T) {
	wa, wb := pairWorlds(t, model.RuleFirstWriter, 10,
		[]model.HiddenArchive{{ID: "h1", Blocks: []int{0, 1}}})
	leaks := DirectQueryLeak(wa, wb, []model.Symbol{
		{Op: model.OpDisk, Tenant: "public"},
		{Op: model.OpQuota, Tenant: "public"},
		{Op: model.OpList, Tenant: "public"},
	}, "public")
	if len(leaks) != 1 || leaks[0].Sequence[0].Op != model.OpDisk {
		t.Fatalf("仅 DISK 应直接泄露，得到 %d 条：%v", len(leaks), leaks)
	}
}

func TestBFSFindsDiskFullCodeDivergence(t *testing.T) {
	// 磁盘容量 8：B 世界隐藏初态占 5（块0+块1），公开写“新”块2(5) 时
	// A 世界 0+5=8 成功，B 世界 5+5=10 超容量 → 错误码分歧。
	// 用仅错误码掩码定位：共享块引起的物理增量分歧单独由下一个用例覆盖。
	wa, wb := pairWorlds(t, model.RuleFirstWriter, 8,
		[]model.HiddenArchive{{ID: "h1", Blocks: []int{0, 1}}})
	mask := DivergenceMask{Code: true}
	f := Run(wa, wb, alphabetFor(t, 8, []string{"a1"}), mask, 4)
	if f.Truncated {
		t.Fatalf("应发现磁盘满错误码分歧，实际探索 %d 个配对状态未发现", f.Explored)
	}
	if f.RespA.Code != model.OK || f.RespB.Code != model.ErrDiskFull {
		t.Fatalf("期望 A=OK B=%s，得到 A=%s B=%s", model.ErrDiskFull, f.RespA.Code, f.RespB.Code)
	}
	if f.Depth != 1 {
		t.Fatalf("磁盘满场景最短分歧深度应为 1，得到 %d：%s", f.Depth, f.Path)
	}
}

func TestBFSFindsSharingBoundaryPhysicalDivergence(t *testing.T) {
	// firstWriter、磁盘充足：B 世界隐藏租户已首写块0/1。公开 CREATE([0]) 时
	// A 世界物理 +2（新块），B 世界物理 +0（共享），初态物理差值被改变——共享边界。
	wa, wb := pairWorlds(t, model.RuleFirstWriter, 100,
		[]model.HiddenArchive{{ID: "h1", Blocks: []int{0, 1}}})
	f := Run(wa, wb, alphabetFor(t, 100, []string{"a1"}), DefaultMask(), 4)
	if f.Truncated {
		t.Fatalf("应发现共享边界诱导分歧")
	}
	if f.Depth != 1 {
		t.Fatalf("共享边界最短分歧深度应为 1，得到 %d：%s", f.Depth, f.Path)
	}
	if f.RespA.Code != model.OK || f.RespB.Code != model.OK {
		t.Fatalf("两个世界响应码都应为 OK，得到 A=%s B=%s", f.RespA.Code, f.RespB.Code)
	}
}

func TestBFSNoInducedDivergenceUnderLogicalRuleWithHeadroom(t *testing.T) {
	// 逻辑规则 + 充足磁盘：隐藏差异不应诱导错误码/余额分歧；
	// 逻辑规则下全局物理视图不在公开租户的非干扰观察面（MaskForRule 已收窄）。
	wa, wb := pairWorlds(t, model.RuleLogical, 100,
		[]model.HiddenArchive{{ID: "h1", Blocks: []int{0, 1}}})
	f := Run(wa, wb, alphabetFor(t, 100, []string{"a1"}), MaskForRule(model.RuleLogical), 4)
	if !f.Truncated {
		t.Fatalf("逻辑规则+充足磁盘下不应出现诱导分歧，却在深度 %d 发现：%s\n%v", f.Depth, f.Path, f.Diffs)
	}
}

func TestBFSFindsSharingBoundarySequence(t *testing.T) {
	// firstWriter、配额 8：B 世界隐藏租户已首写块0/1。公开建 [0,1] 时 B 不扣费、A 扣 5，
	// 但余额不同会立刻暴露；进一步追加块2 时 A 因余额不足失败、B 成功——共享边界的扣费顺序效应。
	wa, wb := pairWorlds(t, model.RuleFirstWriter, 100,
		[]model.HiddenArchive{{ID: "h1", Blocks: []int{0, 1}}})
	alpha := alphabetFor(t, 100, []string{"a1", "a2"})
	f := Run(wa, wb, alpha, DefaultMask(), 4)
	if f.Truncated {
		t.Fatalf("应发现共享边界诱导分歧")
	}
	// 第一步 CREATE([0,1]) 即产生余额分歧（A 扣 5、B 扣 0），这就是最短序列。
	if f.Depth != 1 || f.RespA.Obs.Balance == f.RespB.Obs.Balance {
		t.Fatalf("最短分歧应在第 1 步体现为余额差：depth=%d diffs=%v", f.Depth, f.Diffs)
	}
	// 分歧点的两条分账都必须可独立重放校验通过，并各自带稳定哈希。
	la, lb := BuildLedger(f.WorldA, "public"), BuildLedger(f.WorldB, "public")
	if la.ReplayErr != nil || lb.ReplayErr != nil {
		t.Fatalf("分歧点分账重放失败：A=%v B=%v", la.ReplayErr, lb.ReplayErr)
	}
	if la.LedgerHash == "" || lb.LedgerHash == "" || la.LedgerHash == lb.LedgerHash {
		t.Fatalf("两条分账哈希应非空且因计量流水不同而不同：A=%s B=%s", la.LedgerHash, lb.LedgerHash)
	}
	// 同一最短序列在两世界结算的事务数必须相等。
	if la.Replay.Txns != lb.Replay.Txns {
		t.Fatalf("两世界重放事务数应相等：A=%d B=%d", la.Replay.Txns, lb.Replay.Txns)
	}
}

// alphabetFor 按测试场景配置构造确定性字母表。
func alphabetFor(t *testing.T, diskCap int, slots []string) []model.Symbol {
	t.Helper()
	cfg := waConfig()
	cfg.DiskCap = diskCap
	readers := make([]string, len(slots))
	for i, s := range slots {
		readers[i] = "reader-" + s
	}
	return Alphabet(cfg, slots, readers)
}

func waConfig() *model.Config {
	return &model.Config{
		Owners: []string{"public", "private"}, Chunks: [][]int{{0, 1}, {1, 2}},
		BlockSizes: []int{2, 3, 5}, Quota: 8, Rule: model.RuleFirstWriter, DiskCap: 10,
	}
}
