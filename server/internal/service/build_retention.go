// build_retention.go · 版本淘汰的决策内核。
//
// 职责：在给定的一组候选包中，算出"该淘汰哪些"。
// 输入：一个租户的全部包（含大小的快照）。
// 输出：待淘汰的包列表，按淘汰优先级排序。
//
// 边界：纯函数——不读数据库、不发网络、不删任何东西。
//
//	调用方负责把结果落到 R2 与数据库；这样算法可以穷尽单测边界，
//	而不必为每个用例搭一套存储环境。
//
// 两组规则构成最终口径（执行时取并集，见 PlanTenantEviction）：
//   - 配额规则 PlanRetention：每个租户最多保留 retentionMaxVersions 个版本、
//     R2 占用不超过 retentionMaxBytes（统计全部环境）；
//   - 平台超期规则 PlanPlatformAgeEviction：非 test 环境按端各自只留最近
//     retentionAgeMonths 个月（以该端最新包为锚点）。
//
// 为什么配额要两条约束并存：只限个数时，300MB 的包会让总量远超预算；
// 只限容量时，一堆 1MB 的小包会撑爆列表与查询。两者互补。
package service

import (
	"sort"
	"time"

	"dandelion/server/internal/contract"
)

const (
	// retentionMaxVersions 是每个租户保留的版本数上限。
	// 与产品口径一致：单个平台管理员（单个租户、单个公司）66 个。
	retentionMaxVersions = 66

	// retentionMaxBytes 是每个租户的 R2 占用预算：9 GiB。
	// 取 9 而非常见的 10，是给免费额度留 1 GiB 余量——
	// 统计与实际之间总有抖动（并发上传、统计延迟），贴边会直接超额。
	retentionMaxBytes int64 = 9 * 1024 * 1024 * 1024

	// retentionAgeMonths 是非 test 环境在 R2 的保留月数。
	// 不是从「现在」算，而是每个端各自以最新一个非 test 包为锚点往前推——
	// 详见 PlanPlatformAgeEviction。
	retentionAgeMonths = 4
)

// RetentionCandidate 是参与淘汰决策的最小信息集。
//
// 只保留决策真正需要的几件事：身份、占多少、什么时候传的、最后一次被下载的时间，
// 以及平台超期规则要用的环境与端。其余业务字段（应用名、版本号、项目）
// 不影响"该不该淘汰"，带进来只会让算法与业务模型耦合。
type RetentionCandidate struct {
	ID        string
	Bytes     int64 // R2 上实际占用；0 表示不在 R2，不占预算
	Pinned    bool  // 人工固定：永不淘汰
	CreatedAt time.Time
	// Environment / Platform 只被 PlanPlatformAgeEviction 使用：
	// 它按端给非 test 包各算一条时间窗口；配额规则不区分这两者。
	Environment string
	Platform    string
	// LastAccessedAt 为 nil 表示从未被下载过。
	// 这类包在容量紧张时优先淘汰——没人用的东西最该让位。
	LastAccessedAt *time.Time
}

// RetentionPlan 是一次决策的结果。
type RetentionPlan struct {
	// Evict 是待淘汰的候选，已按优先级排序（最先淘汰的在前）。
	Evict []RetentionCandidate
	// Keep 是保留的候选，顺序与输入无关，仅供调用方核对。
	Keep []RetentionCandidate
	// TotalBytes 是输入的 R2 总占用（含保留与待淘汰），用于日志与展示。
	TotalBytes int64
}

// PlanRetention 计算一个租户该淘汰哪些包。
//
// 决策顺序（每一步都不可交换）：
//  1. 固定的包直接进保留集——它们不参与任何容量竞争；
//  2. 其余按"最该保留的排前面"排序：最近被访问过的优先，其次最近上传的优先。
//     用访问时间作首要判据，是因为容量紧张时牺牲"没人下载的旧包"
//     比纯按时间更能保住实际价值；
//  3. 从队首依次保留，直到个数或容量任一约束被撑破；此后剩下的全部淘汰。
//
// 为什么按"保留优先级"排序而非"淘汰优先级"：保留是逐个累加的过程，
// 排在前面的必须先拿额度。若按淘汰优先级排（最该淘汰的在前），
// 就会把它们优先保留下来，方向正好相反。
func PlanRetention(candidates []RetentionCandidate) RetentionPlan {
	plan := RetentionPlan{}

	// 固定包不参与竞争，直接保留。
	var evictable []RetentionCandidate
	for _, c := range candidates {
		plan.TotalBytes += c.Bytes
		if c.Pinned {
			plan.Keep = append(plan.Keep, c)
			continue
		}
		evictable = append(evictable, c)
	}

	// 保留优先级：最近访问 → 最近上传。
	// LastAccessedAt 为 nil（从未被下载）价值最低，排在最后。
	sort.SliceStable(evictable, func(i, j int) bool {
		a, b := evictable[i], evictable[j]
		if a.LastAccessedAt == nil || b.LastAccessedAt == nil {
			if a.LastAccessedAt == nil && b.LastAccessedAt == nil {
				return a.CreatedAt.After(b.CreatedAt)
			}
			// 有访问记录的优先于从未访问的。
			return a.LastAccessedAt != nil
		}
		if !a.LastAccessedAt.Equal(*b.LastAccessedAt) {
			return a.LastAccessedAt.After(*b.LastAccessedAt)
		}
		return a.CreatedAt.After(b.CreatedAt)
	})

	// 固定包也占额度——它们虽不可淘汰，但空间是实打实的。
	var keptBytes int64
	for _, c := range plan.Keep {
		keptBytes += c.Bytes
	}
	keptCount := len(plan.Keep)

	// 从最有价值的开始保留，一旦某个包放不下，它和它之后的全部淘汰。
	// 只截断一次而不是逐条判断，是为了保证"价值更高的一定优先于价值更低的"：
	// 否则会出现"留下一个更大的旧包却删掉一个更小的新包"这种反直觉结果。
	for i, c := range evictable {
		if keptCount+1 > retentionMaxVersions || keptBytes+c.Bytes > retentionMaxBytes {
			plan.Evict = append(plan.Evict, evictable[i:]...)
			break
		}
		plan.Keep = append(plan.Keep, c)
		keptCount++
		keptBytes += c.Bytes
	}

	return plan
}

// PlanPlatformAgeEviction 计算「非 test 环境超过保留期」的淘汰项。
//
// 规则：每个端（android / iOS / 鸿蒙）各自以**最新一个非 test 包的创建时间**为锚点，
// 往前推 retentionAgeMonths 个月得到 cutoff；非 test 且早于 cutoff 的包全部淘汰。
//
// 为什么锚点是「该端最新包」而不是当前时间：包按端分批发布，某端若停更半年，
// 用 now 当锚点会把整端历史一次清空；以最新包为锚则任何端至少保住最新那个版本，
// 窗口随该端下一次发布一起向后滚动。
//
// 边界：test 包完全不参与这条规则（它们由配额规则负责）；固定包也不淘汰，
// 但仍参与取锚点——锚点只描述时间线，不表达"该留谁"。
// 纯函数、不读时钟：cutoff 完全由输入数据决定，单测不必注入时间。
func PlanPlatformAgeEviction(candidates []RetentionCandidate) []RetentionCandidate {
	// 第一步：每个端取最新的非 test 包作为时间线锚点。缺该端数据就不产生锚点。
	anchor := make(map[string]time.Time, 3)
	for _, c := range candidates {
		if c.Environment == contract.EnvTest {
			continue
		}
		if c.CreatedAt.After(anchor[c.Platform]) {
			anchor[c.Platform] = c.CreatedAt
		}
	}

	var evicted []RetentionCandidate
	for _, c := range candidates {
		if c.Environment == contract.EnvTest || c.Pinned {
			continue
		}
		newest, ok := anchor[c.Platform]
		if !ok {
			continue
		}
		if c.CreatedAt.Before(newest.AddDate(0, -retentionAgeMonths, 0)) {
			evicted = append(evicted, c)
		}
	}
	return evicted
}

// PlanTenantEviction 汇总一个租户本轮该淘汰的全部包。
//
// 两条规则并行生效，结果取并集、按 ID 去重（同一个包可能同时命中）：
//  1. 配额规则 PlanRetention：统计该租户**所有环境**的包，守住 66 个版本与 9 GiB；
//  2. 平台超期规则 PlanPlatformAgeEviction：非 test 环境按端各自只保留最新包往前 4 个月。
//
// 两条规则都是纯函数，组合也保持纯函数：调用方（巡检）只拿结果去执行，
// 不需要知道某一项是配额挤掉的还是超期淘汰的。
func PlanTenantEviction(candidates []RetentionCandidate) []RetentionCandidate {
	plan := PlanRetention(candidates)
	victims := make([]RetentionCandidate, 0, len(plan.Evict))
	seen := make(map[string]struct{}, len(plan.Evict))
	for _, c := range plan.Evict {
		seen[c.ID] = struct{}{}
		victims = append(victims, c)
	}
	for _, c := range PlanPlatformAgeEviction(candidates) {
		if _, dup := seen[c.ID]; dup {
			continue
		}
		seen[c.ID] = struct{}{}
		victims = append(victims, c)
	}
	return victims
}
