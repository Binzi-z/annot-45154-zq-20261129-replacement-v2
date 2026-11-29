// audit 是面向安全响应组的离线非干扰审计工具（仅使用 Go 标准库）。
//
// 它在“块指纹合成目录 + 去重计量规则 + 可回滚事务”的模型记录上运行，
// 不读取任何真实文件，判定公开租户的允许请求序列能否让
// 可见磁盘用量、错误码或配额余额在两个仅隐藏租户不同的初态之间分歧。
package main

import (
	"flag"
	"fmt"
	"os"

	"example.invalid/localfixture/internal/model"
	"example.invalid/localfixture/internal/run"
)

func main() {
	mode := flag.String("mode", "demo", "运行模式: demo|bfs|enum|scale")
	rule := flag.String("rule", "firstWriter", "计量规则: firstWriter|logical")
	disk := flag.Int("disk", 8, "全局物理磁盘容量")
	quota := flag.Int("quota", 8, "租户配额")
	depth := flag.Int("depth", 4, "BFS/穷举深度上界")
	partitions := flag.Int("partitions", 4, "规模实例分区数")
	seed := flag.Int("seed", 7, "规模实例确定性注入种子")
	out := flag.String("out", "", "报告输出文件（缺省打印到标准输出）")
	flag.Parse()

	var r model.Rule
	switch *rule {
	case "firstWriter", "":
		r = model.RuleFirstWriter
	case "logical":
		r = model.RuleLogical
	default:
		fmt.Fprintf(os.Stderr, "未知计量规则 %q（可选 firstWriter|logical）\n", *rule)
		os.Exit(2)
	}
	p := run.Params{Rule: r, DiskCap: *disk, Quota: *quota, Depth: *depth, Partitions: *partitions, Seed: *seed}

	var report string
	switch *mode {
	case "demo", "all":
		report = run.All(p)
	case "bfs":
		report = run.BFS(p)
	case "enum":
		report = run.Enum(p)
	case "scale":
		report = run.Scale(p)
	default:
		fmt.Fprintf(os.Stderr, "未知模式 %q（可选 demo|bfs|enum|scale）\n", *mode)
		os.Exit(2)
	}

	if *out != "" {
		if err := os.WriteFile(*out, []byte(report), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "写报告失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("报告已写入 %s\n", *out)
		return
	}
	fmt.Print(report)
}
