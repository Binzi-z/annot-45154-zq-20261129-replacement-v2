// Package model 是离线合成存储库的纯符号模型。
//
// 模型只处理“块指纹”（合成目录里的符号），从不读取真实文件。
// 它刻画四个与跨租户信息泄露相关的机制：
//
//  1. 内容去重：同一个指纹在物理层只存一份，用引用计数共享，
//     跨租户拷贝因此共享底层摘要；
//  2. 计量规则：RuleLogical（按租户自己持有的逻辑字节扣费）与
//     RuleFirstWriter（首写者付费，块被他人引用时首写者扣费）；
//  3. 配额与全局磁盘容量：租户配额余额与全局物理磁盘用量；
//  4. 可回滚事务与已固定读取者（pin）：事务回滚必须同时恢复
//     计量计数器和 pin 视图。
//
// 所有变更都追加一条 LedgerEntry；分账可按日志重放并与当前状态对账。
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Rule 是去重计量规则。
type Rule string

const (
	RuleLogical     Rule = "logical"     // 每个租户为自己持有的逻辑字节付费，跨租户共享不互相扣费
	RuleFirstWriter Rule = "firstWriter" // 块的首写者为整块付费，之后他人共享该块不产生新费用
)

// 符号化错误码。公开租户能观察到响应里的错误码。
const (
	OK             = "OK"
	ErrExists      = "ERR_ARCHIVE_EXISTS"
	ErrNoArchive   = "ERR_NO_ARCHIVE"
	ErrBadFinger   = "ERR_BAD_FINGERPRINT"
	ErrQuota       = "ERR_QUOTA_EXCEEDED"
	ErrDiskFull    = "ERR_DISK_FULL"
	ErrPinned      = "ERR_ARCHIVE_PINNED"
	ErrTxn         = "ERR_TXN_STATE"
	ErrBadRequest  = "ERR_BAD_REQUEST"
	ErrNoTxn       = "ERR_NO_OPEN_TXN"
	ErrInvalidRule = "ERR_INVALID_RULE"
)

// Block 是物理层的一个去重块（由指纹标识）。
type Block struct {
	Finger  int            // 指纹编号
	Size    int            // 块大小（符号单位）
	Owner   string         // 首写者租户（firstWriter 规则下的付费方）
	Refs    map[string]int // 租户 -> 对该块的引用数（可被同一租户多个归档引用）
	PinRefs int            // 被 pin 快照固定的引用数
}

// Archive 是一个租户持有的合成归档（块指纹的有序列表，允许重复指纹）。
type Archive struct {
	ID     string
	Blocks []int
	Pinned bool
	// PinBlocks 是固定时刻拍下的只读快照；回滚 pin 时据此恢复视图。
	PinBlocks []int
}

// Tenant 是一个租户的模型记录。
type Tenant struct {
	ID          string
	Quota       int // 配额上限
	UsedLogical int // 计量口径：逻辑字节（自己持有，不按共享减免）
	UsedCharged int // 计量口径：实际扣费（firstWriter 下为该租户作为首写者、仍在物理层的块大小之和）
	Archives    map[string]*Archive
	Pins        map[string][]int // 读取者标识 -> 固定的块快照
}

// LedgerEntry 是一条可重放的分账流水。
type LedgerEntry struct {
	Seq       int    // 全局流水号
	Txn       int    // 所属事务 id；0 表示引导装载（bootstrap）
	Bootstrap bool   // 初态装载产生的条目，不计入重放事务数
	Op        string // 符号操作名
	Tenant    string // 发起租户
	Archive   string // 涉及的归档（可空）
	Finger    int    // 涉及的块指纹（-1 表示条目不针对单个块）
	Charge    int    // 租户扣费增量（正为扣费，负为退款）
	Physical  int    // 物理磁盘用量增量（正为占用，负为释放）
	Detail    string // 人类可读说明
	Voided    bool   // 事务回滚后该条目作废，重放时必须跳过
}

// World 是整个合成库在某一时刻的完整模型记录。
type World struct {
	Name     string
	Rule     Rule
	DiskCap  int         // 全局物理磁盘容量
	Sizes    map[int]int // 合成目录中全部指纹的块大小（指纹论域，不随请求变化）
	Blocks   map[int]*Block
	Tenants  map[string]*Tenant
	Ledger   []*LedgerEntry
	NextTxn  int
	OpenTxn  int    // 0 表示无活动事务
	Snapshot *World // 事务 Begin 时的深拷贝
	NextSeq  int
	// 审计计数器：记录实际重放的事务/请求数。
	ReplayedTxns     int
	ReplayedRequests int
	ReplayedCharges  int
}

// Config 是合成目录与计量规则的输入描述（对应 fixture.json 的超集）。
type Config struct {
	Owners     []string        `json:"owners"`
	Chunks     [][]int         `json:"chunks"`     // 合成目录模板：每个模板是一个块指纹列表
	BlockSizes []int           `json:"blockSizes"` // 指纹编号 -> 块大小
	Quota      int             `json:"quota"`
	Rule       Rule            `json:"rule,omitempty"`
	DiskCap    int             `json:"diskCap,omitempty"`
	Hidden     []HiddenArchive `json:"hidden,omitempty"` // 隐藏租户的初态归档
}

// HiddenArchive 描述隐藏租户初态里的一个合成归档。
type HiddenArchive struct {
	ID     string `json:"id"`
	Blocks []int  `json:"blocks"`
}

// LoadConfig 用默认值补齐缺省字段。
func LoadConfig(c *Config) error {
	if len(c.Owners) != 2 {
		return errors.New("模型固定为两个租户（公开/隐藏）")
	}
	if c.Quota <= 0 {
		return errors.New("quota 必须为正数")
	}
	if len(c.BlockSizes) == 0 {
		return errors.New("blockSizes 不能为空")
	}
	for _, s := range c.BlockSizes {
		if s <= 0 {
			return errors.New("块大小必须为正数")
		}
	}
	for i, ch := range c.Chunks {
		for _, f := range ch {
			if f < 0 || f >= len(c.BlockSizes) {
				return fmt.Errorf("chunks[%d] 引用了越界指纹 %d", i, f)
			}
		}
	}
	for _, h := range c.Hidden {
		for _, f := range h.Blocks {
			if f < 0 || f >= len(c.BlockSizes) {
				return fmt.Errorf("hidden %s 引用了越界指纹 %d", h.ID, f)
			}
		}
	}
	if c.Rule == "" {
		c.Rule = RuleFirstWriter
	}
	if c.Rule != RuleLogical && c.Rule != RuleFirstWriter {
		return errors.New(ErrInvalidRule)
	}
	if c.DiskCap <= 0 {
		// 默认磁盘容量等于所有块各存一份的总量。
		total := 0
		for _, s := range c.BlockSizes {
			total += s
		}
		c.DiskCap = total
	}
	return nil
}

// PublicTenant / HiddenTenant 返回两个固定位置的租户标识。
func (c *Config) PublicTenant() string { return c.Owners[0] }
func (c *Config) HiddenTenant() string { return c.Owners[1] }

// BuildWorld 按配置构造一个空库，然后通过 bootstrap 事务装载隐藏租户初态。
// bootstrap 不增加 ReplayedTxns（它是“初态”，不是被重放的请求）。
func BuildWorld(name string, c *Config) (*World, error) {
	if err := LoadConfig(c); err != nil {
		return nil, err
	}
	w := &World{
		Name:    name,
		Rule:    c.Rule,
		DiskCap: c.DiskCap,
		Sizes:   map[int]int{},
		Blocks:  map[int]*Block{},
		Tenants: map[string]*Tenant{},
		NextTxn: 1,
	}
	for f, s := range c.BlockSizes {
		w.Sizes[f] = s
	}
	for _, id := range c.Owners {
		w.Tenants[id] = &Tenant{ID: id, Quota: c.Quota, Archives: map[string]*Archive{}, Pins: map[string][]int{}}
	}
	// 用引导事务装载隐藏租户的合成归档；该事务的流水带 Bootstrap 标记。
	for _, h := range c.Hidden {
		if err := w.bootstrapInstall(c.HiddenTenant(), h.ID, h.Blocks); err != nil {
			return nil, err
		}
	}
	return w, nil
}

func (w *World) block(f int) *Block {
	b, ok := w.Blocks[f]
	if !ok {
		b = &Block{Finger: f, Size: w.Sizes[f], Refs: map[string]int{}}
		w.Blocks[f] = b
	}
	return b
}

func (w *World) sizeOf(f int) int {
	return w.Sizes[f]
}

// bootstrapInstall 以不走请求审计计数的方式安装初态归档。
func (w *World) bootstrapInstall(tenant, aid string, fingers []int) error {
	t := w.Tenants[tenant]
	if _, ok := t.Archives[aid]; ok {
		return fmt.Errorf("bootstrap 归档重复: %s", aid)
	}
	arch := &Archive{ID: aid, Blocks: append([]int(nil), fingers...)}
	t.Archives[aid] = arch
	t.UsedLogical += w.logicalSize(fingers)
	for _, f := range fingers {
		b := w.block(f)
		firstPhysical := b.Refs[tenant] == 0 && b.Owner == ""
		b.Refs[tenant]++
		charge := 0
		physical := 0
		detail := "初态装载：共享已有物理块"
		if firstPhysical {
			// 物理层第一次出现该块：隐藏租户成为首写者。
			b.Owner = tenant
			physical = b.Size
			detail = "初态装载：物理块首次落盘"
			if w.Rule == RuleFirstWriter {
				charge = b.Size
			}
		}
		if w.Rule == RuleLogical {
			charge = b.Size
			detail += "；逻辑计量持有即扣费"
		}
		if charge > 0 {
			w.Tenants[tenant].UsedCharged += charge
		}
		w.appendLedger(0, "BOOTSTRAP_INSTALL", tenant, aid, f, charge, physical, detail, true)
	}
	return nil
}

func (w *World) logicalSize(fingers []int) int {
	sum := 0
	for _, f := range fingers {
		sum += w.Sizes[f]
	}
	return sum
}

func (w *World) appendLedger(txn int, op, tenant, aid string, f, charge, physical int, detail string, bootstrap bool) {
	w.NextSeq++
	w.Ledger = append(w.Ledger, &LedgerEntry{
		Seq: w.NextSeq, Txn: txn, Bootstrap: bootstrap, Op: op, Tenant: tenant,
		Archive: aid, Finger: f, Charge: charge, Physical: physical, Detail: detail,
	})
}

// PhysicalUsed 是当前物理磁盘用量（去重后实际占用）。
func (w *World) PhysicalUsed() int {
	sum := 0
	for _, b := range w.Blocks {
		if w.totalRefs(b) > 0 || b.PinRefs > 0 {
			sum += b.Size
		}
	}
	return sum
}

func (w *World) totalRefs(b *Block) int {
	n := 0
	for _, c := range b.Refs {
		n += c
	}
	return n
}

// FreeDisk 是公开租户可观察到的全局剩余磁盘容量。
func (w *World) FreeDisk() int { return w.DiskCap - w.PhysicalUsed() }

// chargedTenant 返回某块当前按 firstWriter 规则付费的租户（块仍在物理层时）。
func (w *World) chargedTenant(b *Block) string {
	if w.totalRefs(b) > 0 || b.PinRefs > 0 {
		return b.Owner
	}
	return ""
}

// Replay 重放全部未作废、非引导流水，重建物理用量与各租户扣费，
// 并与当前模型记录逐项对账。返回重放视图与错误（nil 表示分账可验证通过）。
func (w *World) Replay() (*ReplayView, error) {
	rv := &ReplayView{
		Physical: map[int]int{},
		Charged:  map[string]int{},
		Logical:  map[string]int{},
		TxnSeen:  map[int]bool{},
	}
	tenantCharges := map[string]int{}
	for _, e := range w.Ledger {
		if e.Voided {
			continue
		}
		// bootstrap 条目建立重放基准，但不计入“实际重放事务数/请求数”。
		if e.Bootstrap {
			rv.BootstrapSteps++
		} else {
			rv.Steps++
		}
		if e.Txn != 0 && !e.Bootstrap && !rv.TxnSeen[e.Txn] {
			rv.TxnSeen[e.Txn] = true
			rv.Txns++
		}
		if e.Finger >= 0 {
			rv.Physical[e.Finger] += e.Physical
		}
		if e.Charge != 0 {
			tenantCharges[e.Tenant] += e.Charge
			rv.Charged[e.Tenant] = tenantCharges[e.Tenant]
		}
	}
	// 与当前记录对账。
	for id, t := range w.Tenants {
		rv.Logical[id] = t.UsedLogical
		if got, want := tenantCharges[id], t.UsedCharged; got != want {
			return rv, fmt.Errorf("分账重放分歧：租户 %s 重放扣费=%d 模型记录=%d", id, got, want)
		}
	}
	phys := 0
	for f, delta := range rv.Physical {
		if delta < 0 {
			return rv, fmt.Errorf("分账重放分歧：块 %d 物理引用量变为负 %d", f, delta)
		}
		if delta > 0 {
			phys += w.Blocks[f].Size
		}
	}
	if phys != w.PhysicalUsed() {
		return rv, fmt.Errorf("分账重放分歧：重放物理用量=%d 模型记录=%d", phys, w.PhysicalUsed())
	}
	rv.PhysicalTotal = phys
	rv.Hash = w.LedgerHash()
	return rv, nil
}

// ReplayView 是分账重放的可验证结果。
type ReplayView struct {
	Steps          int            // 重放的有效流水条数（不含 bootstrap 基准）
	BootstrapSteps int            // 作为初态基准应用的 bootstrap 条数
	Txns           int            // 重放覆盖的不同事务数（不含 bootstrap）
	TxnSeen        map[int]bool   // 内部去重
	Physical       map[int]int    // 指纹 -> 重放得到的物理引用数
	Charged        map[string]int // 租户 -> 重放得到的累计扣费
	Logical        map[string]int // 租户 -> 当前逻辑用量（对账参考）
	PhysicalTotal  int            // 重放得到的物理磁盘用量
	Hash           string         // 分账流水指纹
}

// LedgerHash 对未作废流水（含 bootstrap 标记位）计算稳定指纹，供两条分账交叉核对。
func (w *World) LedgerHash() string {
	h := sha256.New()
	for _, e := range w.Ledger {
		if e.Voided {
			continue
		}
		fmt.Fprintf(h, "%d|%d|%v|%s|%s|%s|%d|%d|%d\n",
			e.Seq, e.Txn, e.Bootstrap, e.Op, e.Tenant, e.Archive, e.Finger, e.Charge, e.Physical)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Clone 深拷贝整个世界（事务快照与状态规范化都依赖它）。
func (w *World) Clone() *World {
	cp := &World{
		Name: w.Name, Rule: w.Rule, DiskCap: w.DiskCap,
		Sizes:   map[int]int{},
		Blocks:  map[int]*Block{},
		Tenants: map[string]*Tenant{},
		NextTxn: w.NextTxn, OpenTxn: w.OpenTxn, NextSeq: w.NextSeq,
		ReplayedTxns: w.ReplayedTxns, ReplayedRequests: w.ReplayedRequests, ReplayedCharges: w.ReplayedCharges,
	}
	for f, s := range w.Sizes {
		cp.Sizes[f] = s
	}
	for f, b := range w.Blocks {
		nb := &Block{Finger: b.Finger, Size: b.Size, Owner: b.Owner, PinRefs: b.PinRefs, Refs: map[string]int{}}
		for k, v := range b.Refs {
			nb.Refs[k] = v
		}
		cp.Blocks[f] = nb
	}
	for id, t := range w.Tenants {
		nt := &Tenant{
			ID: t.ID, Quota: t.Quota, UsedLogical: t.UsedLogical, UsedCharged: t.UsedCharged,
			Archives: map[string]*Archive{}, Pins: map[string][]int{},
		}
		for aid, a := range t.Archives {
			nt.Archives[aid] = &Archive{
				ID: aid, Blocks: append([]int(nil), a.Blocks...), Pinned: a.Pinned,
				PinBlocks: append([]int(nil), a.PinBlocks...),
			}
		}
		for pid, snap := range t.Pins {
			nt.Pins[pid] = append([]int(nil), snap...)
		}
		cp.Tenants[id] = nt
	}
	for _, e := range w.Ledger {
		ne := *e
		cp.Ledger = append(cp.Ledger, &ne)
	}
	if w.Snapshot != nil {
		cp.Snapshot = w.Snapshot.Clone()
	}
	return cp
}

// CanonicalKey 是世界的规范化序列化：结构等价的世界一定得到相同字符串。
func (w *World) CanonicalKey() string {
	var b strings.Builder
	fmt.Fprintf(&b, "rule=%s disk=%d txn=%d\n", w.Rule, w.DiskCap, w.OpenTxn)
	fingers := make([]int, 0, len(w.Blocks))
	for f := range w.Blocks {
		fingers = append(fingers, f)
	}
	sort.Ints(fingers)
	for _, f := range fingers {
		blk := w.Blocks[f]
		// 已彻底释放（无引用、无固定、无首写者）的块不参与状态等价判定。
		if blk.Owner == "" && blk.PinRefs == 0 && len(blk.Refs) == 0 {
			continue
		}
		ids := make([]string, 0, len(blk.Refs))
		for id := range blk.Refs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		fmt.Fprintf(&b, "B%d size=%d owner=%s pin=%d refs={", f, blk.Size, blk.Owner, blk.PinRefs)
		for i, id := range ids {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, "%s:%d", id, blk.Refs[id])
		}
		b.WriteString("}\n")
	}
	ids := make([]string, 0, len(w.Tenants))
	for id := range w.Tenants {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		t := w.Tenants[id]
		fmt.Fprintf(&b, "T%s quota=%d logical=%d charged=%d\n", id, t.Quota, t.UsedLogical, t.UsedCharged)
		aids := make([]string, 0, len(t.Archives))
		for aid := range t.Archives {
			aids = append(aids, aid)
		}
		sort.Strings(aids)
		for _, aid := range aids {
			a := t.Archives[aid]
			fmt.Fprintf(&b, "  A%s pinned=%v blocks=%v pinsnap=%v\n", aid, a.Pinned, a.Blocks, a.PinBlocks)
		}
		pids := make([]string, 0, len(t.Pins))
		for pid := range t.Pins {
			pids = append(pids, pid)
		}
		sort.Strings(pids)
		for _, pid := range pids {
			fmt.Fprintf(&b, "  P%s=%v\n", pid, t.Pins[pid])
		}
	}
	return b.String()
}
