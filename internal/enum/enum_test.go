package enum

import (
	"testing"

	"example.invalid/localfixture/internal/audit"
	"example.invalid/localfixture/internal/model"
)

func smallWorld(t *testing.T) *model.World {
	t.Helper()
	cfg := &model.Config{
		Owners: []string{"public", "private"}, Chunks: [][]int{{0}, {1}},
		BlockSizes: []int{2, 3}, Quota: 6, Rule: model.RuleFirstWriter, DiskCap: 5,
	}
	w, err := model.BuildWorld("enum", cfg)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestEnumerationFindsNoInvariantViolations(t *testing.T) {
	w := smallWorld(t)
	cfg := &model.Config{
		Owners: []string{"public", "private"}, Chunks: [][]int{{0}, {1}},
		BlockSizes: []int{2, 3}, Quota: 6, DiskCap: 5,
	}
	alpha := audit.Alphabet(cfg, []string{"a1"}, []string{"reader-a1"})
	st := Enumerate(w, alpha, 3)
	if len(st.Violations) != 0 {
		for _, v := range st.Violations {
			t.Errorf("不变量违例: %s", v)
		}
	}
	if st.ReachableStates < 2 {
		t.Fatalf("穷举应覆盖多个可达状态，实际 %d", st.ReachableStates)
	}
	if st.Transitions == 0 {
		t.Fatal("穷举应实际执行迁移")
	}
	t.Logf("枚举覆盖: 可达状态=%d 迁移=%d 违例=%d", st.ReachableStates, st.Transitions, len(st.Violations))
}

func TestEnumerationUnderLogicalRuleAlsoClean(t *testing.T) {
	cfg := &model.Config{
		Owners: []string{"public", "private"}, Chunks: [][]int{{0}, {1}},
		BlockSizes: []int{2, 3}, Quota: 6, Rule: model.RuleLogical, DiskCap: 5,
	}
	w, err := model.BuildWorld("enum-logical", cfg)
	if err != nil {
		t.Fatal(err)
	}
	alpha := audit.Alphabet(cfg, []string{"a1"}, []string{"reader-a1"})
	st := Enumerate(w, alpha, 3)
	for _, v := range st.Violations {
		t.Errorf("逻辑规则下不应有违例: %s", v)
	}
}
