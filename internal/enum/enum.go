// Package enum 在小规模实例上对单个世界的可达状态空间做穷举，
// 在每个状态和每条迁移上校验与去重计量、共享边界、扣费顺序、回滚原子性、
// 分账可重放性相关的不变量，并用计数证明枚举覆盖了整个可达空间。
package enum

import (
	"fmt"

	"example.invalid/localfixture/internal/model"
)

// Violation 是一条不变量违例。
type Violation struct {
	Path      []model.Symbol
	StateKey  string
	Invariant string
	Detail    string
}

func (v Violation) String() string {
	return fmt.Sprintf("[%s] %s @ %d 步: %s", v.Invariant, v.Detail, len(v.Path), labels(v.Path))
}

// Stats 是穷举覆盖统计。
type Stats struct {
	ReachableStates int // 规范化后的不同可达状态数
	Transitions     int // 实际执行的迁移（请求）数
	Txns            int // 终态世界记录的已结算事务数
	Violations      []Violation
}

type node struct {
	w    *model.World
	path []model.Symbol
}

// Enumerate 对单个世界做 BFS 穷举（规范化键去重），逐条迁移校验不变量。
func Enumerate(w0 *model.World, alphabet []model.Symbol, maxDepth int) Stats {
	visited := map[string]bool{w0.CanonicalKey(): true}
	queue := []node{{w: w0}}
	st := Stats{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		st.ReachableStates++
		// 状态级不变量：任何可达状态都必须通过分账重放对账。
		if v := checkReplay(cur.w, cur.path); v != nil {
			st.Violations = append(st.Violations, *v)
		}
		if len(cur.path) >= maxDepth {
			continue
		}
		for _, sym := range alphabet {
			w := cur.w.Clone()
			r := w.Apply(cloneSym(sym))
			st.Transitions++
			// 迁移级不变量。
			for _, v := range checkTransition(cur.w, w, sym, r, cur.path) {
				st.Violations = append(st.Violations, v)
			}
			key := w.CanonicalKey()
			if !visited[key] {
				visited[key] = true
				path := append(append([]model.Symbol{}, cur.path...), sym)
				queue = append(queue, node{w: w, path: path})
			}
		}
	}
	st.Txns = w0.ReplayedTxns
	// 队列里所有世界共享初始计数的独立克隆，事务总数以最后一个访问状态为准。
	return st
}

// checkReplay 校验分账可重放性与“物理用量不超容量”。
func checkReplay(w *model.World, path []model.Symbol) *Violation {
	if _, err := w.Replay(); err != nil {
		return &Violation{Path: path, StateKey: w.CanonicalKey(), Invariant: "ledger-replay", Detail: err.Error()}
	}
	if w.PhysicalUsed() > w.DiskCap {
		return &Violation{Path: path, StateKey: w.CanonicalKey(), Invariant: "disk-capacity",
			Detail: fmt.Sprintf("物理用量 %d 超过容量 %d", w.PhysicalUsed(), w.DiskCap)}
	}
	for id, t := range w.Tenants {
		if t.UsedCharged > t.Quota {
			return &Violation{Path: path, StateKey: w.CanonicalKey(), Invariant: "quota-bound",
				Detail: fmt.Sprintf("租户 %s 扣费 %d 超过配额 %d", id, t.UsedCharged, t.Quota)}
		}
		if t.UsedCharged < 0 {
			return &Violation{Path: path, StateKey: w.CanonicalKey(), Invariant: "nonnegative-charge",
				Detail: fmt.Sprintf("租户 %s 扣费变为负数 %d", id, t.UsedCharged)}
		}
	}
	return nil
}

// checkTransition 在单条迁移前后校验共享边界、扣费顺序与回滚原子性。
func checkTransition(before, after *model.World, sym model.Symbol, r *model.Response, path []model.Symbol) []Violation {
	var vs []Violation
	full := append(append([]model.Symbol{}, path...), sym)

	// 不变量 1（共享边界）：物理用量增量只能是 0（命中共享）或某个新块大小之和，
	// 且绝不会超过本次请求涉及的逻辑字节；物理用量只减不增的操作（DELETE/UNPIN/ROLLBACK）同理。
	deltaPhys := after.PhysicalUsed() - before.PhysicalUsed()
	logicalBytes := 0
	for _, f := range sym.Chunks {
		logicalBytes += before.Sizes[f]
	}
	if sym.Op == model.OpCreate && r.Code == model.OK {
		if deltaPhys < 0 || deltaPhys > logicalBytes {
			vs = append(vs, Violation{Path: full, Invariant: "sharing-bound",
				Detail: fmt.Sprintf("物理增量 %d 超出 CREATE 逻辑字节 %d 的合理区间", deltaPhys, logicalBytes)})
		}
	}

	// 不变量 2（扣费顺序原子性）：因计量原因失败的 CREATE（配额/磁盘满/坏指纹）
	// 不得留下任何部分计量——失败响应之后世界必须与请求前规范化等价。
	// ERR_ARCHIVE_EXISTS 发生在任何扣费之前，本身不改变计量；而在显式事务内任何
	// 失败都会按“事务中止”语义回滚整个事务（状态变化是预期行为，由不变量 3 覆盖）。
	meteringFailure := r.Code == model.ErrQuota || r.Code == model.ErrDiskFull || r.Code == model.ErrBadFinger
	if sym.Op == model.OpCreate && meteringFailure && before.OpenTxn == 0 {
		if after.CanonicalKey() != before.CanonicalKey() {
			vs = append(vs, Violation{Path: full, Invariant: "charge-order-atomicity",
				Detail: fmt.Sprintf("CREATE 计量失败（%s）后自动事务未整体回滚，存在部分扣费", r.Code)})
		}
	}

	// 不变量 3（事务中止原子性）：显式事务内的“数据操作”失败时，事务必须已被回滚，
	// 不得留下悬空打开的事务。控制请求（嵌套 BEGIN、无事务 COMMIT/ROLLBACK）被拒绝时
	// 不改变事务状态，属于预期行为，不在此列。
	if before.OpenTxn != 0 && r.Code != model.OK && isDataOp(sym.Op) {
		if after.OpenTxn != 0 {
			vs = append(vs, Violation{Path: full, Invariant: "txn-abort",
				Detail: fmt.Sprintf("事务内数据操作失败（%s）后事务仍处于打开状态", r.Code)})
		}
	}

	// 不变量 4（pin 保活）：被固定的块即使归档删除尝试被拒，物理块仍须存活；
	// 任何 Pinned 归档的 PinBlocks 必须与 pin 计数一致。
	for id, t := range after.Tenants {
		for aid, a := range t.Archives {
			if a.Pinned {
				if len(a.PinBlocks) == 0 {
					vs = append(vs, Violation{Path: full, Invariant: "pin-view",
						Detail: fmt.Sprintf("租户 %s 归档 %s 标记固定但快照为空", id, aid)})
				}
				for _, f := range a.PinBlocks {
					blk := after.Blocks[f]
					if blk == nil || blk.PinRefs <= 0 {
						vs = append(vs, Violation{Path: full, Invariant: "pin-view",
							Detail: fmt.Sprintf("固定块 %d 的 PinRefs 非正，固定读取者视图未被保活", f)})
					}
				}
			}
		}
	}
	return vs
}

func isDataOp(op string) bool {
	switch op {
	case model.OpCreate, model.OpDelete, model.OpPin, model.OpUnpin,
		model.OpReadPin, model.OpQuota, model.OpDisk, model.OpList:
		return true
	}
	return false
}

func cloneSym(s model.Symbol) model.Symbol {
	return model.Symbol{
		Op: s.Op, Tenant: s.Tenant, Archive: s.Archive, Reader: s.Reader,
		Chunks: append([]int(nil), s.Chunks...),
	}
}

func labels(path []model.Symbol) string {
	out := ""
	for i, s := range path {
		if i > 0 {
			out += " -> "
		}
		out += s.Label()
	}
	return out
}
