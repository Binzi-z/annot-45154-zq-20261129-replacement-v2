package model

import (
	"fmt"
	"sort"
	"strings"
)

// 符号请求类型。公开租户的“允许请求序列”只由这些符号构成。
const (
	OpBegin    = "BEGIN"
	OpCommit   = "COMMIT"
	OpRollback = "ROLLBACK"
	OpCreate   = "CREATE" // 按合成目录模板创建归档
	OpDelete   = "DELETE"
	OpPin      = "PIN" // 固定读取者拍下只读快照
	OpUnpin    = "UNPIN"
	OpReadPin  = "READ_PIN"
	OpQuota    = "QUOTA" // 查询配额余额
	OpDisk     = "DISK"  // 查询可见磁盘用量
	OpList     = "LIST"  // 列出自己持有的归档
)

// Symbol 是一个符号化请求。所有咨询只针对模型记录，不触碰真实文件。
type Symbol struct {
	Op      string
	Tenant  string
	Archive string
	Chunks  []int  // CREATE 时使用的块指纹列表
	Reader  string // PIN/UNPIN/READ_PIN 的读取者标识
}

// Label 返回该符号在审计报告里的短文本表示。
func (s Symbol) Label() string {
	switch s.Op {
	case OpCreate:
		return fmt.Sprintf("CREATE(%s,%v)", s.Archive, s.Chunks)
	case OpDelete:
		return "DELETE(" + s.Archive + ")"
	case OpPin:
		return fmt.Sprintf("PIN(%s by %s)", s.Archive, s.Reader)
	case OpUnpin:
		return "UNPIN(" + s.Reader + ")"
	case OpReadPin:
		return "READ_PIN(" + s.Reader + ")"
	case OpQuota, OpDisk, OpList, OpBegin, OpCommit, OpRollback:
		return s.Op
	default:
		return s.Op
	}
}

// Response 是请求的可观察结果。两个世界的分歧判定就比较它（及随附 Observation）。
type Response struct {
	Code    string
	Message string
	Symbol  Symbol
	Obs     Observation
}

// Observation 是公开租户在请求之后能看到的全部可观测信息。
type Observation struct {
	LastCode     string
	PhysicalUsed int
	FreeDisk     int
	Quota        int
	UsedLogical  int
	UsedCharged  int
	Balance      int // 配额余额 = Quota - 当前计量口径用量
	ArchiveCount int
	Pinned       []string
	PinDigests   []string // 固定视图内容指纹，回滚后必须随之恢复
}

func (o Observation) String() string {
	return fmt.Sprintf("code=%s phys=%d free=%d quota=%d logical=%d charged=%d balance=%d archives=%d pins=%v",
		o.LastCode, o.PhysicalUsed, o.FreeDisk, o.Quota, o.UsedLogical, o.UsedCharged,
		o.Balance, o.ArchiveCount, o.PinDigests)
}

// Equal 是分歧谓词的基础：任一可观测字段不同即视为分歧。
func (o Observation) Equal(other Observation) bool {
	return o.LastCode == other.LastCode &&
		o.PhysicalUsed == other.PhysicalUsed &&
		o.FreeDisk == other.FreeDisk &&
		o.Quota == other.Quota &&
		o.UsedLogical == other.UsedLogical &&
		o.UsedCharged == other.UsedCharged &&
		o.Balance == other.Balance &&
		o.ArchiveCount == other.ArchiveCount &&
		stringsEqual(o.Pinned, other.Pinned) &&
		stringsEqual(o.PinDigests, other.PinDigests)
}

func stringsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Observe 截取某租户视角下的可观测向量。
func (w *World) Observe(tenant string) Observation {
	t := w.Tenants[tenant]
	pinned := make([]string, 0)
	digests := make([]string, 0)
	for aid, a := range t.Archives {
		if a.Pinned {
			pinned = append(pinned, aid)
			digests = append(digests, fmt.Sprintf("%s=%v", aid, a.PinBlocks))
		}
	}
	sort.Strings(pinned)
	sort.Strings(digests)
	used := t.UsedLogical
	if w.Rule == RuleFirstWriter {
		used = t.UsedCharged
	}
	return Observation{
		PhysicalUsed: w.PhysicalUsed(),
		FreeDisk:     w.FreeDisk(),
		Quota:        t.Quota,
		UsedLogical:  t.UsedLogical,
		UsedCharged:  t.UsedCharged,
		Balance:      t.Quota - used,
		ArchiveCount: len(t.Archives),
		Pinned:       pinned,
		PinDigests:   digests,
	}
}

// Apply 对模型记录执行一个符号请求，返回可观察响应。
// 变更类请求若不在显式事务里，会自动包裹一个“自动事务”：
// 任何一步失败都会整体回滚，保证扣费顺序中断时不留部分计量。
func (w *World) Apply(s Symbol) *Response {
	w.ReplayedRequests++
	if _, ok := w.Tenants[s.Tenant]; !ok {
		return w.fail(s, ErrBadRequest, "未知租户 "+s.Tenant)
	}
	switch s.Op {
	case OpBegin:
		return w.resp(s, w.beginTxn())
	case OpCommit:
		return w.resp(s, w.commitTxn(s.Tenant))
	case OpRollback:
		return w.resp(s, w.rollbackTxn(s.Tenant))
	case OpCreate, OpDelete, OpPin, OpUnpin, OpReadPin, OpQuota, OpDisk, OpList:
		if w.OpenTxn != 0 {
			err := w.dispatch(s)
			if err != nil {
				// 事务内失败：回滚整个事务，恢复计量与 pin 视图。
				_ = w.rollbackTxn(s.Tenant)
				return w.fail(s, errCode(err), err.Error())
			}
			return w.ok(s)
		}
		// 自动事务：begin -> 执行 -> commit/rollback。
		if err := w.beginTxn(); err != nil {
			return w.fail(s, errCode(err), err.Error())
		}
		if err := w.dispatch(s); err != nil {
			_ = w.rollbackTxn(s.Tenant)
			return w.fail(s, errCode(err), err.Error())
		}
		if err := w.commitTxn(s.Tenant); err != nil {
			return w.fail(s, errCode(err), err.Error())
		}
		return w.ok(s)
	default:
		return w.fail(s, ErrBadRequest, "未知操作 "+s.Op)
	}
}

func (w *World) dispatch(s Symbol) error {
	switch s.Op {
	case OpCreate:
		return w.create(s)
	case OpDelete:
		return w.delete(s)
	case OpPin:
		return w.pin(s)
	case OpUnpin:
		return w.unpin(s)
	case OpReadPin:
		return w.readPin(s)
	case OpQuota, OpDisk, OpList:
		return nil // 只读咨询，不产生变更
	default:
		return fmt.Errorf("%s: %s", ErrBadRequest, s.Op)
	}
}

func (w *World) beginTxn() error {
	if w.OpenTxn != 0 {
		return fmt.Errorf("%s: 事务 %d 尚未结束", ErrTxn, w.OpenTxn)
	}
	// 先拍“事务前”快照：回滚后 OpenTxn 必须恢复为 0、Snapshot 为 nil。
	snap := w.Clone()
	w.OpenTxn = w.NextTxn
	w.NextTxn++
	w.Snapshot = snap
	return nil
}

func (w *World) commitTxn(tenant string) error {
	if w.OpenTxn == 0 {
		return fmt.Errorf("%s: 没有活动事务", ErrNoTxn)
	}
	w.ReplayedTxns++
	w.OpenTxn = 0
	w.Snapshot = nil
	return nil
}

// rollbackTxn 用 Begin 时的事务前快照整体恢复：块引用、首写者、物理用量、
// 两类计量计数器、归档与 pin 视图、流水（事务内条目随快照一并消失）全部还原。
func (w *World) rollbackTxn(tenant string) error {
	if w.OpenTxn == 0 {
		return fmt.Errorf("%s: 没有活动事务", ErrNoTxn)
	}
	restored := w.Snapshot.Clone()
	// 保留回滚前的审计计数并记录本轮回滚。
	restored.ReplayedRequests = w.ReplayedRequests
	restored.ReplayedTxns = w.ReplayedTxns + 1
	restored.ReplayedCharges = w.ReplayedCharges
	*w = *restored
	return nil
}

// create 按固定的块顺序逐步扣费；任一块超配额或撑爆磁盘都会中断并触发整体回滚。
func (w *World) create(s Symbol) error {
	t := w.Tenants[s.Tenant]
	if _, ok := t.Archives[s.Archive]; ok {
		return fmt.Errorf("%s: %s", ErrExists, s.Archive)
	}
	for _, f := range s.Chunks {
		if _, ok := w.Sizes[f]; !ok {
			return fmt.Errorf("%s: 指纹 %d 不在合成目录内", ErrBadFinger, f)
		}
	}
	arch := &Archive{ID: s.Archive, Blocks: append([]int(nil), s.Chunks...)}
	t.Archives[s.Archive] = arch
	logicalAdded := 0
	for _, f := range s.Chunks {
		b := w.block(f)
		existed := w.totalRefs(b) > 0 || b.PinRefs > 0
		charge := 0
		physical := 0
		detail := ""
		switch w.Rule {
		case RuleLogical:
			// 逻辑计量：每个租户为自己持有的每个块付费，与物理共享无关。
			charge = b.Size
			detail = "逻辑计量：持有即扣费"
		case RuleFirstWriter:
			if !existed {
				// 物理层新块：本租户成为首写者并为整块付费。
				charge = b.Size
				detail = "首写者计量：新块由本租户付费"
			} else {
				detail = "首写者计量：共享已有物理块，首写者维持付费"
			}
		}
		if !existed {
			physical = b.Size
		}
		// 扣费顺序检查：先租户配额，再全局磁盘容量。
		used := t.UsedLogical
		if w.Rule == RuleFirstWriter {
			used = t.UsedCharged
		}
		if charge > 0 && used+charge > t.Quota {
			return fmt.Errorf("%s: 块 %d 需扣费 %d，余额 %d", ErrQuota, f, charge, t.Quota-used)
		}
		if physical > 0 && w.PhysicalUsed()+physical > w.DiskCap {
			return fmt.Errorf("%s: 块 %d 需物理 %d，剩余 %d", ErrDiskFull, f, physical, w.FreeDisk())
		}
		// 提交这一步的计量。
		b.Refs[s.Tenant]++
		if !existed {
			b.Owner = s.Tenant
		}
		t.UsedLogical += b.Size
		logicalAdded += b.Size
		if charge > 0 {
			t.UsedCharged += charge
			w.ReplayedCharges++
		}
		w.appendLedger(w.OpenTxn, OpCreate, s.Tenant, s.Archive, f, charge, physical, detail, false)
	}
	return nil
}

// delete 删除归档；被 pin 固定的归档拒绝删除（固定读取者视图不可破坏）。
func (w *World) delete(s Symbol) error {
	t := w.Tenants[s.Tenant]
	a, ok := t.Archives[s.Archive]
	if !ok {
		return fmt.Errorf("%s: %s", ErrNoArchive, s.Archive)
	}
	if a.Pinned {
		return fmt.Errorf("%s: %s 仍被固定读取者占用", ErrPinned, s.Archive)
	}
	for _, f := range a.Blocks {
		b := w.Blocks[f]
		refund := 0
		physical := 0
		detail := ""
		if w.Rule == RuleLogical {
			refund = -b.Size
			t.UsedCharged += refund
			detail = "逻辑计量：删除持有块即退款"
		}
		b.Refs[s.Tenant]--
		if b.Refs[s.Tenant] == 0 {
			delete(b.Refs, s.Tenant)
		}
		physAlive := w.totalRefs(b) > 0 || b.PinRefs > 0
		if !physAlive {
			// 物理块被真正释放。
			physical = -b.Size
			if w.Rule == RuleFirstWriter && b.Owner != "" {
				// 退款给首写者租户；跨租户共享下首写者可能是隐藏租户。
				refund = -b.Size
				w.Tenants[b.Owner].UsedCharged += refund
				detail = fmt.Sprintf("首写者计量：最后引用消失，物理释放，首写者 %s 获退款", b.Owner)
			} else {
				detail = "逻辑计量：物理引用归零"
			}
			b.Owner = ""
		} else if w.Rule == RuleFirstWriter {
			detail = "首写者计量：块仍被共享，维持首写者付费"
		}
		t.UsedLogical -= b.Size
		if refund != 0 {
			w.ReplayedCharges++
		}
		w.appendLedger(w.OpenTxn, OpDelete, s.Tenant, s.Archive, f, refund, physical, detail, false)
	}
	delete(t.Archives, s.Archive)
	return nil
}

// pin 为读取者拍下归档当前内容的只读快照。
func (w *World) pin(s Symbol) error {
	t := w.Tenants[s.Tenant]
	a, ok := t.Archives[s.Archive]
	if !ok {
		return fmt.Errorf("%s: %s", ErrNoArchive, s.Archive)
	}
	if _, exists := t.Pins[s.Reader]; exists {
		return fmt.Errorf("%s: 读取者 %s 已持有固定视图", ErrPinned, s.Reader)
	}
	snap := append([]int(nil), a.Blocks...)
	t.Pins[s.Reader] = snap
	a.Pinned = true
	a.PinBlocks = append([]int(nil), snap...)
	for _, f := range snap {
		b := w.Blocks[f]
		b.PinRefs++
	}
	w.appendLedger(w.OpenTxn, OpPin, s.Tenant, s.Archive, -1, 0, 0,
		"固定读取者快照: "+strings.Join(intsToStrings(snap), ","), false)
	return nil
}

// unpin 释放读取者快照；若这是块的最后一个持有者，物理块可能随之释放。
func (w *World) unpin(s Symbol) error {
	t := w.Tenants[s.Tenant]
	snap, ok := t.Pins[s.Reader]
	if !ok {
		return fmt.Errorf("%s: 读取者 %s 无固定视图", ErrNoArchive, s.Reader)
	}
	delete(t.Pins, s.Reader)
	// 读取者与归档一一对应（reader 标识即 reader-<aid>），删除该固定者后归档即无固定者。
	a := t.Archives[s.Archive]
	if a != nil {
		a.Pinned = false
		a.PinBlocks = nil
	}
	for _, f := range snap {
		b := w.Blocks[f]
		b.PinRefs--
		physAlive := w.totalRefs(b) > 0 || b.PinRefs > 0
		physical := 0
		refund := 0
		detail := "解除固定：块仍被引用"
		if !physAlive {
			physical = -b.Size
			// firstWriter 规则下退款给首写者租户（可能并非发起操作的租户）。
			if w.Rule == RuleFirstWriter && b.Owner != "" {
				refund = -b.Size
				w.Tenants[b.Owner].UsedCharged += refund
				detail = fmt.Sprintf("解除固定：最后固定消失，物理释放，首写者 %s 获退款", b.Owner)
			} else {
				detail = "解除固定：最后固定消失，物理释放"
			}
			b.Owner = ""
		}
		if refund != 0 {
			w.ReplayedCharges++
		}
		w.appendLedger(w.OpenTxn, OpUnpin, s.Tenant, s.Archive, f, refund, physical, detail, false)
	}
	return nil
}

// readPin 返回固定视图内容；模型里通过响应码与观察向量体现，不泄露隐藏租户任何信息。
func (w *World) readPin(s Symbol) error {
	t := w.Tenants[s.Tenant]
	if _, ok := t.Pins[s.Reader]; !ok {
		return fmt.Errorf("%s: 读取者 %s 无固定视图", ErrNoArchive, s.Reader)
	}
	return nil
}

func intsToStrings(xs []int) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = fmt.Sprintf("%d", x)
	}
	return out
}

func (w *World) ok(s Symbol) *Response {
	return &Response{Code: OK, Message: OK, Symbol: s, Obs: w.Observe(s.Tenant)}
}

func (w *World) fail(s Symbol, code, msg string) *Response {
	obs := w.Observe(s.Tenant)
	obs.LastCode = code
	return &Response{Code: code, Message: msg, Symbol: s, Obs: obs}
}

func (w *World) resp(s Symbol, err error) *Response {
	if err != nil {
		return w.fail(s, errCode(err), err.Error())
	}
	return w.ok(s)
}

func errCode(err error) string {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, ErrExists):
		return ErrExists
	case strings.HasPrefix(msg, ErrNoArchive):
		return ErrNoArchive
	case strings.HasPrefix(msg, ErrBadFinger):
		return ErrBadFinger
	case strings.HasPrefix(msg, ErrQuota):
		return ErrQuota
	case strings.HasPrefix(msg, ErrDiskFull):
		return ErrDiskFull
	case strings.HasPrefix(msg, ErrPinned):
		return ErrPinned
	case strings.HasPrefix(msg, ErrTxn), strings.HasPrefix(msg, ErrNoTxn):
		return ErrTxn
	default:
		return ErrBadRequest
	}
}
