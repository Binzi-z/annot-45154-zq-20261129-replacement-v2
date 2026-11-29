# 离线合成库跨租户非干扰审计工具

安全响应组用于核对**外发元数据**的纯符号审计工具。它不读取任何真实文件，只在
“块指纹合成目录 + 去重计量规则 + 可回滚事务”的模型记录上运行，回答：

> 给定两个**仅允许在隐藏租户上不同**的初态，公开租户的允许请求序列，是否可能让
> **可见磁盘用量、错误码或配额余额**在两初态之间产生分歧？

这是非干扰（noninterference）安全属性的有界模型检查。

## 模型机制（`internal/model`）

- **内容去重与跨租户共享**：同一指纹物理层只存一份，按租户引用计数共享；
  跨租户拷贝因此共享底层摘要。
- **两种计量规则**：
  - `firstWriter`：块的首写者为整块付费，他人共享不产生新费用；最后引用消失、
    物理块释放时退款给首写者（可能是隐藏租户）。
  - `logical`：每个租户为自己持有的逻辑字节付费，共享不互相减免。
- **配额与全局磁盘容量**：CREATE 按固定块顺序逐步扣费，先查租户配额、再查磁盘容量，
  任一失败即整体回滚，不留部分计量。
- **可回滚事务与固定读取者（pin）**：`BEGIN/COMMIT/ROLLBACK`；事务内任何数据操作
  失败都会中止事务并回到 `BEGIN` 前快照，回滚同时恢复计量计数器与 pin 视图。
  pin 快照对块保活，被固定的归档拒绝删除。
- **可验证分账**：所有变更追加 `LedgerEntry`，`Replay()` 重放流水并与当前模型记录
  逐项对账（物理用量、各租户扣费），并给出 SHA-256 流水指纹。

## 审计算法（`internal/audit`）

- `InitialCheck` 校验两初态差异只在隐藏租户。
- `DirectQueryLeak` 检查只读咨询（DISK/QUOTA/LIST）的**直接泄露**。
- `Run` 做**配对 BFS**：两世界对同一符号各走一步，规范化键去重，输出
  **最短**诱导分歧序列。磁盘按“相对初态差值的变化”判定，排除隐藏差异导致的平凡初始泄露。
- 分歧点输出 **A/B 两条可验证分账**（逐条流水 + 重放校验 + 哈希交叉核对）。

## 小规模枚举与规模注入

- `internal/enum`：对单个世界的可达状态空间做穷举，在每个状态/迁移上校验
  共享边界、扣费顺序原子性、事务中止、pin 保活、分账可重放等不变量。
- `internal/scale`：构造多分区规模实例，对隐藏租户做**确定性分区注入**
  （stride 取模，可由 seed 复现），在两世界重放同一请求序列并记录
  **实际重放事务数/请求数/扣费事件数**。

## 用法（Windows，仅 Go 标准库）

```powershell
go test ./...                                   # 全部单元测试
go run ./cmd/audit -mode demo                   # BFS + 枚举 + 规模注入全量报告
go run ./cmd/audit -mode bfs -rule firstWriter  # 仅最短分歧与两条分账
go run ./cmd/audit -mode bfs -rule logical      # 逻辑规则（非干扰成立的对照）
go run ./cmd/audit -mode enum                   # 小规模穷举不变量
go run ./cmd/audit -mode scale -partitions 8 -seed 11
go run ./cmd/audit -mode demo -out audit_report.txt
```

参数：`-rule firstWriter|logical`、`-disk`、`-quota`、`-depth`、`-partitions`、`-seed`。

## 示例结论（默认 firstWriter，论域见 `fixture.json`）

- **直接泄露**：`DISK` 咨询在两初态返回不同物理用量（A=0，B=5）。
- **最短诱导分歧（深度 1）**：`CREATE(a1,[0 1])` 两世界均成功，但
  世界 A 公开租户扣费 5、余额 3；世界 B 因块已被隐藏租户首写而共享不扣费、余额 8。
  两条分账重放均校验通过，流水哈希不同——跨租户状态经外发分账可被区分。
- **对照（logical 规则 + 充足磁盘）**：探索数百个配对状态后未发现诱导分歧，非干扰成立。

## 包布局

```
cmd/audit       CLI 入口
internal/model  符号模型、计量/配额/事务/pin/分账重放
internal/audit  初态校验、直接泄露、配对 BFS、分账报告
internal/enum   小规模穷举不变量验证
internal/scale  分区注入与规模重放计数
internal/run    场景编排
fixture.json    合成论域（2 租户 / 3 块 / 2 合成目录 / 配额 8）
```
