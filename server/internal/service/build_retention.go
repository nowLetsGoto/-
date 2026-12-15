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
// 两组规则构成最终口径，**不是并行取并集，而是串联**（见 PlanTenantEviction）：
//   - 平台超期规则 PlanPlatformAgeEviction（B，先执行）：非 test 环境按端各自
//     只留最近 retentionAgeMonths 个月（以该端最新包为锚点），超期即淘汰；
//   - 配额规则 PlanRetention（A，后执行）：每个租户最多保留 retentionMaxVersions 个
//     版本、R2 占用不超过 retentionMaxBytes，额度统计全部环境，
//     但**只淘汰 test 非固定包**。
//
// 为什么 A 不得淘汰非 test 包：非 test（prd / hotfix / pre）是真正对外发布的包，
// 它们的去留只该由 B 的时间窗口说了算。若让配额越权，管理员刚发的正式包
// 可能因为有人往 test 传了一堆包而被挤掉——这是把"省钱"错当成了"业务优先级"。
// 反过来说，这些受保护的包照样真实占着桶，所以仍然计入 66 个 / 9 GiB 的额度。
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
// 以及两条规则都要用的环境与端。其余业务字段（应用名、版本号、项目）
// 不影响"该不该淘汰"，带进来只会让算法与业务模型耦合。
type RetentionCandidate struct {
	ID        string
	Bytes     int64 // R2 上实际占用；0 表示不在 R2，不占预算
	Pinned    bool  // 人工固定：永不淘汰
	CreatedAt time.Time
	// Environment 被两条规则同时使用：PlanPlatformAgeEviction 用它区分
	// "参与超期淘汰的是非 test"，PlanRetention 用它决定"谁能被配额淘汰"
	// （只有 test 包可以）。Platform 只被 PlanPlatformAgeEviction 使用：
	// 它按端给非 test 包各算一条时间窗口。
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

// PlanRetention 计算一个租户里**该由配额规则淘汰哪些包**。
//
// 决策顺序（每一步都不可交换）：
//  1. 「只占额度、不参与竞争」的包直接进保留集——固定包，以及**所有非 test 包**；
//  2. 剩下的（test 且非固定）按"最该保留的排前面"排序：最近被访问过的优先，
//     其次最近上传的优先。用访问时间作首要判据，是因为容量紧张时牺牲
//     "没人下载的旧包"比纯按时间更能保住实际价值；
//  3. 从队首依次保留，直到个数或容量任一约束被撑破；此后剩下的全部淘汰。
//
// 为什么非 test 包也进保留集（受保护）：非 test 包的去留由超期规则
// PlanPlatformAgeEviction 单独管，配额规则若也能删它，就会越过业务优先级——
// 一个还在 4 个月窗口内的 prd / hotfix 包不该因为桶里 test 包太多而被挤掉。
// 但"不被 A 淘汰"不等于"不占 A 的额度"：它们真实占着 R2 的桶，
// 所以照样计入 66 个 / 9 GiB 的统计（和固定包一样"只占额、不竞争"）。
// 推论：受保护包自己就把额度占满时，A 会把可淘汰的 test 包全部清空；
// 若一个 test 包都没有，A 就什么都不做——允许持续超额，只能靠 B 或人工处理。
//
// 为什么按"保留优先级"排序而非"淘汰优先级"：保留是逐个累加的过程，
// 排在前面的必须先拿额度。若按淘汰优先级排（最该淘汰的在前），
// 就会把它们优先保留下来，方向正好相反。
func PlanRetention(candidates []RetentionCandidate) RetentionPlan {
	plan := RetentionPlan{}

	// 固定包与非 test 包不参与竞争，直接保留。
	var evictable []RetentionCandidate
	for _, c := range candidates {
		plan.TotalBytes += c.Bytes
		if c.Pinned || c.Environment != contract.EnvTest {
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

	// 受保护的包（固定 + 非 test）也占额度——它们虽不可淘汰，但空间是实打实的。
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

// PlanTenantEviction 汇总一个租户本轮该淘汰的全部包（先超期，后配额）。
//
// 两步串联，而不是并行取并集，因为两条规则的权限大小不同——**B 的权限大于 A**：
//  1. 先跑平台超期规则 PlanPlatformAgeEviction（B）：非 test 包按端只留最新包
//     往前 4 个月。这一步的权限最大——只要超期，非 test 包也删。
//  2. 把 B 的受害者从候选集里移除后，再对剩余候选跑配额规则 PlanRetention（A）：
//     A 只淘汰 test 非固定包，非 test 包与固定包在 A 里只占额、不竞争。
//
// 为什么必须"先 B 后 A"而不是把两者分别算完拼起来：B 淘汰掉的包马上就要离开桶，
// 它们释放的字节与个数不该再算在 A 的额度里——否则一批已经删掉的超期包
// 会继续占着 A 的名额，逼 A 去删本来留得下的 test 包（"为已经不存在的占用背锅"）。
//
// 为什么结果不再需要按 ID 去重：B 的受害者必带 `!Pinned && env != test`，
// A 的受害者必带 `env == test && !Pinned`，两个集合天然不相交，直接拼接即可。
//
// 两条规则都是纯函数，组合也保持纯函数：调用方（巡检）只拿结果去执行，
// 不需要知道某一项是配额挤掉的还是超期淘汰的。返回顺序：B 的受害者在前。
func PlanTenantEviction(candidates []RetentionCandidate) []RetentionCandidate {
	// 第一步：超期规则（权限更大，先执行）。
	ageEvict := PlanPlatformAgeEviction(candidates)

	// 第二步：把 B 已经淘汰的包从候选集移除（按 ID，保持原顺序），
	// 让它们释放的额度自然退出 A 的统计。
	aged := make(map[string]struct{}, len(ageEvict))
	for _, c := range ageEvict {
		aged[c.ID] = struct{}{}
	}
	survivors := make([]RetentionCandidate, 0, len(candidates))
	for _, c := range candidates {
		if _, gone := aged[c.ID]; gone {
			continue
		}
		survivors = append(survivors, c)
	}

	// 第三步：A 只在剩余候选里淘汰 test 非固定包。
	quotaEvict := PlanRetention(survivors).Evict

	victims := make([]RetentionCandidate, 0, len(ageEvict)+len(quotaEvict))
	victims = append(victims, ageEvict...)
	victims = append(victims, quotaEvict...)
	return victims
}
