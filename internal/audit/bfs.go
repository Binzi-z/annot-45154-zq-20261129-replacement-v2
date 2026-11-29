// Package audit 在两个仅允许隐藏租户不同的初态世界之间做配对 BFS，
// 判定公开租户的允许请求序列能否产生可观察分歧（非干扰属性的有界模型检查）。
package audit

import (
	"fmt"
	"sort"
	"strings"

	"example.invalid/localfixture/internal/model"
)

// DivergenceMask 选择哪些可观察差异计入“分歧”。
type DivergenceMask struct {
	Code     bool // 错误码 / 响应码
	Balance  bool // 配额余额（当前计量口径下）
	Disk     bool // 可见磁盘用量（物理去重后）
	PinView  bool // 已固定读取者视图
	Archives bool // 公开租户自己的归档集合
}

// DefaultMask 覆盖题面要求的可观察分歧：错误码、可见磁盘用量、配额余额、固定视图、归档集合。
func DefaultMask() DivergenceMask {
	return DivergenceMask{Code: true, Balance: true, Disk: true, PinView: true, Archives: true}
}

// MaskForRule 按计量规则收窄可观察面：
// 逻辑规则下租户扣费与全局物理共享无关，公开租户不把全局磁盘视图纳入非干扰判定；
// firstWriter 规则下跨租户共享会改变“谁为块付费”，磁盘/错误码/余额均在观察面内。
func MaskForRule(rule model.Rule) DivergenceMask {
	m := DefaultMask()
	if rule == model.RuleLogical {
		m.Disk = false
	}
	return m
}

// InitialCheck 校验两个初态：公开租户的模型记录必须逐字段相同，
// 差异只允许出现在隐藏租户（以及由其导致的全局物理占用）。
func InitialCheck(wa, wb *model.World, public, hidden string) error {
	oa := wa.Observe(public)
	ob := wb.Observe(public)
	// 初态下公开租户自身的计量必须一致；全局物理字段允许因隐藏租户不同而不同。
	oa.PhysicalUsed, ob.PhysicalUsed = 0, 0
	oa.FreeDisk, ob.FreeDisk = 0, 0
	if !oa.Equal(ob) {
		return fmt.Errorf("初态不合法：公开租户视图不一致\nA: %s\nB: %s", oa, ob)
	}
	if wa.CanonicalKey() == wb.CanonicalKey() {
		return fmt.Errorf("两个初态完全相同，隐藏租户没有差异，审计无意义")
	}
	// 隐藏租户确实不同，但公开租户的归档/计量相同——这是允许的唯一差异面。
	ha, hb := wa.Tenants[hidden], wb.Tenants[hidden]
	if ha.UsedLogical == hb.UsedLogical && sameArchives(ha, hb) {
		return fmt.Errorf("初态不合法：隐藏租户记录也完全相同，未提供有效隐藏差异")
	}
	return nil
}

func sameArchives(a, b *model.Tenant) bool {
	if len(a.Archives) != len(b.Archives) {
		return false
	}
	for id, arch := range a.Archives {
		other, ok := b.Archives[id]
		if !ok || !intsEqual(arch.Blocks, other.Blocks) {
			return false
		}
	}
	return true
}

func intsEqual(a, b []int) bool {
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

// Alphabet 依据合成目录模板构造公开租户的允许符号集合（确定性排序）。
func Alphabet(cfg *model.Config, archiveSlots []string, readers []string) []model.Symbol {
	pub := cfg.PublicTenant()
	var out []model.Symbol
	out = append(out,
		model.Symbol{Op: model.OpBegin, Tenant: pub},
		model.Symbol{Op: model.OpCommit, Tenant: pub},
		model.Symbol{Op: model.OpRollback, Tenant: pub},
		model.Symbol{Op: model.OpQuota, Tenant: pub},
		model.Symbol{Op: model.OpDisk, Tenant: pub},
		model.Symbol{Op: model.OpList, Tenant: pub},
	)
	// 以合成目录模板（含单个指纹的原子模板）作为 CREATE 的指纹来源。
	templates := append([][]int{}, cfg.Chunks...)
	seen := map[string]bool{}
	for f := range cfg.BlockSizes {
		key := fmt.Sprintf("%d", f)
		if !seen[key] {
			templates = append(templates, []int{f})
			seen[key] = true
		}
	}
	for _, aid := range archiveSlots {
		for _, tpl := range templates {
			out = append(out, model.Symbol{Op: model.OpCreate, Tenant: pub, Archive: aid, Chunks: append([]int(nil), tpl...)})
		}
		out = append(out,
			model.Symbol{Op: model.OpDelete, Tenant: pub, Archive: aid},
			model.Symbol{Op: model.OpReadPin, Tenant: pub, Reader: "reader-" + aid},
		)
		for _, r := range readers {
			out = append(out,
				model.Symbol{Op: model.OpPin, Tenant: pub, Archive: aid, Reader: r},
				model.Symbol{Op: model.OpUnpin, Tenant: pub, Archive: aid, Reader: r},
			)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Label() < out[j].Label() })
	return out
}

// Finding 是一次最短分歧发现。
type Finding struct {
	Kind      string // "induced"：请求诱导的分歧；"direct-query"：只读咨询直接泄露
	Sequence  []model.Symbol
	Path      string
	Depth     int
	Mask      DivergenceMask
	RespA     *model.Response
	RespB     *model.Response
	Diffs     []string
	WorldA    *model.World
	WorldB    *model.World
	Explored  int // BFS 实际展开的配对状态数
	MaxDepth  int
	Truncated bool // 达到深度上界仍未发现
}

// baseline 记录初态的全局物理用量差（隐藏租户导致的允许差异）。
// 诱导分歧判定的是“请求之后这个差值是否发生变化”，从而排除平凡的初始泄露。
type baseline struct {
	physDelta int
}

// pairNode 是 BFS 队列节点。
type pairNode struct {
	wa, wb *model.World
	depth  int
	path   []model.Symbol
}

// DirectQueryLeak 在初态克隆上执行只读咨询，按咨询类型只比较其真正返回的字段，
// 返回原始可观察值就不同的符号。
func DirectQueryLeak(wa0, wb0 *model.World, symbols []model.Symbol, tenant string) []*Finding {
	var out []*Finding
	for _, sym := range symbols {
		switch sym.Op {
		case model.OpDisk, model.OpQuota, model.OpList:
		default:
			continue
		}
		ca, cb := wa0.Clone(), wb0.Clone()
		ra := ca.Apply(cloneSym(sym))
		rb := cb.Apply(cloneSym(sym))
		if diffs := compareQuery(sym.Op, ra, rb); len(diffs) > 0 {
			out = append(out, &Finding{
				Kind: "direct-query", Sequence: []model.Symbol{sym}, Depth: 1,
				Path: sym.Label(), RespA: ra, RespB: rb, Diffs: diffs,
				WorldA: ca, WorldB: cb,
			})
		}
	}
	return out
}

// Run 执行配对 BFS。每个配对状态对同一符号各走一步，比较可观察响应。
// 规范化键用于配对去重；磁盘用量按“相对初态差值的变化”判定，返回第一个（即最短）诱导分歧。
func Run(wa0, wb0 *model.World, alphabet []model.Symbol, mask DivergenceMask, maxDepth int) *Finding {
	bl := baseline{physDelta: wb0.PhysicalUsed() - wa0.PhysicalUsed()}
	startKey := wa0.CanonicalKey() + "||" + wb0.CanonicalKey()
	visited := map[string]bool{startKey: true}
	queue := []pairNode{{wa: wa0, wb: wb0}}
	explored := 0
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		explored++
		if cur.depth >= maxDepth {
			continue
		}
		for _, sym := range alphabet {
			ca := cur.wa.Clone()
			cb := cur.wb.Clone()
			ra := ca.Apply(cloneSym(sym))
			rb := cb.Apply(cloneSym(sym))
			if diffs := compareInduced(ra, rb, mask, bl); len(diffs) > 0 {
				path := append(append([]model.Symbol{}, cur.path...), sym)
				return &Finding{
					Kind: "induced", Sequence: path, Depth: len(path), Mask: mask,
					RespA: ra, RespB: rb, Diffs: diffs,
					WorldA: ca, WorldB: cb, Explored: explored, MaxDepth: maxDepth,
					Path: joinLabels(path),
				}
			}
			key := ca.CanonicalKey() + "||" + cb.CanonicalKey()
			if !visited[key] {
				visited[key] = true
				path := append(append([]model.Symbol{}, cur.path...), sym)
				queue = append(queue, pairNode{wa: ca, wb: cb, depth: cur.depth + 1, path: path})
			}
		}
	}
	return &Finding{Kind: "induced", Explored: explored, MaxDepth: maxDepth, Truncated: true, Path: "(有界范围内未发现诱导分歧)"}
}

// compareQuery 只比较某类只读咨询真正返回的字段。
func compareQuery(op string, ra, rb *model.Response) []string {
	var diffs []string
	if ra.Code != rb.Code {
		diffs = append(diffs, fmt.Sprintf("错误码分歧: A=%s B=%s", ra.Code, rb.Code))
	}
	switch op {
	case model.OpDisk:
		if ra.Obs.PhysicalUsed != rb.Obs.PhysicalUsed {
			diffs = append(diffs, fmt.Sprintf("可见磁盘用量分歧: A=%d B=%d", ra.Obs.PhysicalUsed, rb.Obs.PhysicalUsed))
		}
		if ra.Obs.FreeDisk != rb.Obs.FreeDisk {
			diffs = append(diffs, fmt.Sprintf("剩余容量分歧: A=%d B=%d", ra.Obs.FreeDisk, rb.Obs.FreeDisk))
		}
	case model.OpQuota:
		if ra.Obs.Balance != rb.Obs.Balance {
			diffs = append(diffs, fmt.Sprintf("配额余额分歧: A=%d B=%d", ra.Obs.Balance, rb.Obs.Balance))
		}
	case model.OpList:
		if ra.Obs.ArchiveCount != rb.Obs.ArchiveCount {
			diffs = append(diffs, fmt.Sprintf("公开归档数量分歧: A=%d B=%d", ra.Obs.ArchiveCount, rb.Obs.ArchiveCount))
		}
	}
	return diffs
}

// compareInduced 判定请求是否诱导了超出初态允许差异的新分歧。
func compareInduced(ra, rb *model.Response, mask DivergenceMask, bl baseline) []string {
	var diffs []string
	if mask.Code && ra.Code != rb.Code {
		diffs = append(diffs, fmt.Sprintf("错误码分歧: A=%s B=%s", ra.Code, rb.Code))
	}
	if mask.Balance && ra.Obs.Balance != rb.Obs.Balance {
		diffs = append(diffs, fmt.Sprintf("配额余额分歧: A=%d B=%d", ra.Obs.Balance, rb.Obs.Balance))
	}
	// 磁盘：仅当 A/B 物理用量差偏离初态差值时才算诱导分歧（共享边界被请求触发）。
	if mask.Disk && (rb.Obs.PhysicalUsed-ra.Obs.PhysicalUsed) != bl.physDelta {
		diffs = append(diffs, fmt.Sprintf("物理用量增量分歧: A=%d B=%d（初态差值 %d，当前差值 %d）",
			ra.Obs.PhysicalUsed, rb.Obs.PhysicalUsed, bl.physDelta, rb.Obs.PhysicalUsed-ra.Obs.PhysicalUsed))
	}
	if mask.PinView && !stringsEqual(ra.Obs.PinDigests, rb.Obs.PinDigests) {
		diffs = append(diffs, fmt.Sprintf("固定读取者视图分歧: A=%v B=%v", ra.Obs.PinDigests, rb.Obs.PinDigests))
	}
	if mask.Archives && ra.Obs.ArchiveCount != rb.Obs.ArchiveCount {
		diffs = append(diffs, fmt.Sprintf("公开归档数量分歧: A=%d B=%d", ra.Obs.ArchiveCount, rb.Obs.ArchiveCount))
	}
	return diffs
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

func cloneSym(s model.Symbol) model.Symbol {
	return model.Symbol{
		Op: s.Op, Tenant: s.Tenant, Archive: s.Archive, Reader: s.Reader,
		Chunks: append([]int(nil), s.Chunks...),
	}
}

func joinLabels(path []model.Symbol) string {
	parts := make([]string, len(path))
	for i, s := range path {
		parts[i] = s.Label()
	}
	return strings.Join(parts, " -> ")
}
