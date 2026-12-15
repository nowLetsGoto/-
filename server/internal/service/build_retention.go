// build_retention.go · 版本淘汰的决策内核。
//
// 职责：在给定的一组候选包中，算出"该淘汰哪些"。
// 输入：一个租户的全部包（含大小的快照）与当前时刻。
// 输出：待淘汰的包列表（外层窗口 → 月度两槽 → 配额，同组内保持输入顺序）。
//
// 边界：纯函数——不读数据库、不发网络、不删任何东西。
//
//	调用方负责把结果落到 R2 与数据库；这样算法可以穷尽单测边界，
//	而不必为每个用例搭一套存储环境。
//
// 三组规则构成最终口径（见 PlanTenantEviction）：
//   - 外层窗口 PlanOuterWindowEviction（B1）：非 test 环境超出「当前自然月 + 往前 2 个
//     自然月」即淘汰——窗口按当前日期所在月滚动，UTC+8，全平台同一条 cutoff；
//   - 月度两槽规则 PlanMonthlySlotEviction（B2，实现见 build_retention_month_slots.go）：
//     每个「平台 × 已结束自然月」只留月中、月末两个代表包，多出来的淘汰；
//   - 配额规则 PlanRetention（A）：每个租户最多保留 retentionMaxVersions 个版本、
//     R2 占用不超过 retentionMaxBytes，额度统计**当前桶内全部候选**（所有环境、
//     全部体积），但**只淘汰 test 非固定包**。
//
// 为什么 A 不得淘汰非 test 包：非 test（prd / hotfix / pre）是真正对外发布的包，
// 它们的去留只该由 B 的时间与槽位规则说了算。若让配额越权，管理员刚发的正式包
// 可能因为有人往 test 传了一堆包而被挤掉——这是把"省钱"错当成了"业务优先级"。
// 反过来说，这些受保护的包照样真实占着桶，所以仍然计入 66 个 / 9 GiB 的额度。
//
// 为什么 A 的额度必须把 B 本轮将要淘汰的包也算进去：配额回答的是"这个桶现在有多满"，
// 而那些包此刻确实还在桶里占着地方。让 A 去猜"B 删完之后剩多大"，等于让两条规则
// 互相引用对方的结论；各自在同一份快照上独立判定、结果取并集，规约简单且可预测。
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

	// retentionAgeMonths 是外层窗口包含的自然月个数：3（当月 + 往前 2 个月）。
	// 不是"从现在往回数 90 天"，而是按自然月算——详见 PlanOuterWindowEviction。
	// 为什么是 3 而不是更长：月度两槽规则（build_retention_month_slots.go）已经
	// 保证了最近每个自然月都留有代表包，外层窗口只需兜住"最多三个月"这条硬边界；
	// 再放宽只是白占 R2 额度。
	retentionAgeMonths = 3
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
	// Environment 被三条规则同时使用：B 组（外层窗口 / 月度两槽）用它区分
	// "参与 B 的是非 test"，PlanRetention 用它决定"谁能被配额淘汰"
	// （只有 test 包可以）。Platform 只被 PlanMonthlySlotEviction 使用：
	// 它按「平台 × 自然月」分别给两个槽位。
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
// 为什么非 test 包也进保留集（受保护）：非 test 包的去留由 B 组规则
// （PlanOuterWindowEviction / PlanMonthlySlotEviction）单独管，配额规则若也能删它，
// 就会越过业务优先级——
// 一个还在保留窗口内的 prd / hotfix 包不该因为桶里 test 包太多而被挤掉。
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

// PlanOuterWindowEviction 计算「非 test 环境超出外层窗口」的淘汰项。
//
// 规则：窗口 = 当前自然月 + 往前 (retentionAgeMonths-1) 个自然月，即近 3 个自然月
// （按 UTC+8 划分）。windowStart 取当月 1 日 00:00:00 再往前推 2 个月；
// 非 test 且 created_at 严格早于 windowStart 的包全部淘汰。
//
// 为什么按「当前日期所在月」而不是各端最新包当锚点：口径就是按自然月算的——
// 窗口要回答的是"最近三个自然月发过的包还在不在"，与谁最近发过版无关。
// 以最新包为锚会让停更端的时间线永久冻结（那个端的老包永远不会出窗），
// 空间收不回来；按自然月滚动才真正让历史包逐月出窗，想留的用固定包兜底。
//
// 边界：test 包完全不参与（它们归配额规则管）；固定包豁免；恰好等于 windowStart
// 的包保留（严格 Before）。所有平台共用同一条 cutoff——窗口描述时间，不描述谁在发版。
// 纯函数：now 由调用方传入，单测不必改系统时间。
func PlanOuterWindowEviction(candidates []RetentionCandidate, now time.Time) []RetentionCandidate {
	windowStart := startOfMonth(now).AddDate(0, -(retentionAgeMonths - 1), 0)

	var evicted []RetentionCandidate
	for _, c := range candidates {
		if c.Environment == contract.EnvTest || c.Pinned {
			continue
		}
		if c.CreatedAt.Before(windowStart) {
			evicted = append(evicted, c)
		}
	}
	return evicted
}

// excludeByID 返回 candidates 里去掉 victims（按 ID）之后的子集，保持原顺序。
//
// 只有 B 组需要它：B1（外层窗口）的受害者要先移出候选再交给 B2（月度两槽）。
// 整月都在窗外的组已被 B1 全数淘汰，若还让 B2 看到，同一个月会再产出一份月度名单——
// 同一个 ID 在结果里出现两次，也破坏"三段不相交、可直接拼接"的前提。
// 抽成函数是因为"按 ID 过滤并保持顺序"若在调用处手写，很容易一处忘了保序、一处忘了去重。
func excludeByID(candidates, victims []RetentionCandidate) []RetentionCandidate {
	if len(victims) == 0 {
		return candidates // 没有受害者时原样返回，省一次全量拷贝
	}
	gone := make(map[string]struct{}, len(victims))
	for _, v := range victims {
		gone[v.ID] = struct{}{}
	}
	// 容量按入参上限预分配：victims 是 candidates 的子集只是调用方的约定，
	// 这里不拿它当不变式（写 -len(victims) 会变成负数容量而 panic）。
	alive := make([]RetentionCandidate, 0, len(candidates))
	for _, c := range candidates {
		if _, dropped := gone[c.ID]; dropped {
			continue
		}
		alive = append(alive, c)
	}
	return alive
}

// PlanTenantEviction 汇总一个租户本轮该淘汰的全部包
// （外层窗口 → 月度两槽 → 配额，三段并列相加）。
//
// 三条规则各管一段、互不授权，都在同一份候选快照上独立判定：
//  1. 外层窗口 PlanOuterWindowEviction（B1）：非 test 包落在近 retentionAgeMonths
//     个自然月之外即淘汰。权限最大——只要出窗，非 test 包也删。
//  2. 月度两槽 PlanMonthlySlotEviction（B2）：在 B1 的剩余候选里，每个「平台 ×
//     已结束自然月」只留月中、月末两个代表包（当月不定稿，见该函数注释）。
//  3. 配额 PlanRetention（A）：只淘汰 test 非固定包，非 test 包与固定包只占额、不竞争。
//
// 为什么 A 始终拿**原始全量候选**算额度，而不是 B 淘汰完的剩余：
// A 的额度口径是"当前桶内全部候选（所有环境、全部体积）"——本轮将要被 B 删掉的包
// 此刻仍然在桶里占着地方，配额问的是"桶现在有多满"，不是"B 跑完会剩多大"。
// 两条规则因此是两套独立视图：B 删它的，不影响 A 的统计口径。代价是某轮里
// A 可能因为几个即将消失的超期包而多淘汰一个 test 包——下一轮巡检就会收敛。
//
// B 内部仍是两步：B1 的受害者先退出候选再交给 B2（`excludeByID`）——
// 这是 B 自己的事（槽位不该被将走的包占住），与 A 的额度口径无关。
//
// 为什么结果不需要按 ID 去重：三段受害者天然不相交——B1 与 B2 只碰
// `env != test && !Pinned`（且 B2 的候选已减掉 B1 的受害者），A 只碰
// `env == test && !Pinned`。直接拼接即可。
//
// 三条规则都是纯函数，组合也保持纯函数：调用方（巡检）只拿结果去执行，
// 不需要知道某一项是哪条规则判掉的。返回顺序：B1 → B2 → A。
// now 被 B1 与 B2 共用（同一个时刻，两条规则的"当前自然月"必然一致）。
func PlanTenantEviction(candidates []RetentionCandidate, now time.Time) []RetentionCandidate {
	// 第一步：外层窗口（权限最大）。
	expired := PlanOuterWindowEviction(candidates, now)

	// 第二步：月度两槽。出窗的包先移出候选——它们下轮就走，不该占住某个月的槽位。
	inWindow := excludeByID(candidates, expired)
	overSlots := PlanMonthlySlotEviction(inWindow, now)

	// 第三步：配额。始终基于原始全量候选（含将被 B 删掉的包），见函数注释。
	quotaEvict := PlanRetention(candidates).Evict

	victims := make([]RetentionCandidate, 0, len(expired)+len(overSlots)+len(quotaEvict))
	victims = append(victims, expired...)
	victims = append(victims, overSlots...)
	victims = append(victims, quotaEvict...)
	return victims
}
