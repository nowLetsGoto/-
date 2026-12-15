// build_retention_month_slots.go · 「平台 × 已结束自然月」的两槽保留规则。
//
// 职责：让每个端在每个**已经走完的自然月**里，最多只剩两个代表包（月中一个、月末一个）。
// 输入：走完外层窗口的剩余候选，以及当前时刻（用于判断哪个月还没结束）。
// 输出：本规则要淘汰的候选，顺序与输入一致。
//
// 边界：纯函数——不读时钟（now 由调用方传入，单测不必改系统时间）、不读数据库、
// 不删任何东西。两类包完全不参与本规则：
//   - test 包：它们归配额规则（PlanRetention）管，混进来只会让槽位统计失真；
//   - 固定包：人工判定的"这个不能删"既不能被淘汰，也就不该占掉一个槽位——
//     否则一个被固定的包会白吃掉该月两个名额中的一个，另一个真代表包反倒被挤掉。
//     固定包仍然像以前一样只占配额额度。
//
// 为什么需要这条规则：外层窗口（PlanOuterWindowEviction）保证"最近三个自然月之外的
// 包不会留着"，却保不住"最近每个自然月都还有东西可回滚"——某端若在一个月里
// 连发 30 个版本，那个月会把同窗口内另外两个月的位置全部挤满。
// 按自然月各留两个代表包，等于给"最近这几个月"补上每月的最低保留量。
//
// 已知后果（有意为之，不做特殊处理）：被本规则淘汰的包若被管理员手动「同步到 R2」
// 推回，只要它仍不是该月槽位包、且该月已经结束，下一轮巡检（每 2 小时）会再次把它
// 清出去；想长期留住只能固定它。当月（及之后的）包不受此限——下月定稿前都能留住。
package service

import (
	"time"

	"dandelion/server/internal/contract"
)

// retentionTimezone 是划分自然月所用的时区：UTC+8。
//
// 为什么不直接用机器本地时区：部署环境可能是 UTC 容器，那样"月份"会整体偏 8 小时，
// 每月最后一晚传的包会被算进下个月，换台机器就换一套结果。
// 为什么不用 time.LoadLocation("Asia/Shanghai")：它依赖运行环境的 tzdata，
// 精简镜像里常常缺失，会在启动路径上抛错；UTC+8 没有夏令时，
// 固定偏移与 Asia/Shanghai 逐秒等价。
var retentionTimezone = time.FixedZone("UTC+8", 8*3600)

// monthStartOf 给出某年某月在 UTC+8 下的起点（1 日 00:00:00）。
//
// 外层窗口（build_retention.go）与月度两槽都要"这个时刻属于哪个自然月、这个月从哪算起"。
// 月边界只有一种算法，抽在这里由两条规则共用——各写一份迟早会在夏令时/时区上差一天。
func monthStartOf(year int, month time.Month) time.Time {
	return time.Date(year, month, 1, 0, 0, 0, 0, retentionTimezone)
}

// startOfMonth 把时刻归到它所在自然月的起点（UTC+8）。
func startOfMonth(t time.Time) time.Time {
	local := t.In(retentionTimezone)
	return monthStartOf(local.Year(), local.Month())
}

// monthSlotCount 是每个「平台 × 已结束自然月」在 R2 里保留的包数：月中一个、月末一个。
const monthSlotCount = 2

// monthGroupKey 标识一个「平台 × 自然月」分组。
//
// 用年月整数而不是 time.Time 做键：time.Time 的相等性取决于时区指针，
// 换个 Location 实例就会把同一个月拆成两组；年月是纯值，没有这种隐患。
type monthGroupKey struct {
	platform string
	year     int
	month    time.Month
}

// PlanMonthlySlotEviction 计算「已结束自然月里超出两个槽位」的淘汰项。
//
// 规则：非 test、非固定包按「平台 × 自然月（created_at 在 UTC+8 下的年月）」分组，
// 组内多于两个时只留两个槽位包，其余进入淘汰；两个以内全部保留。
// **当月及未来月整月不处理**——见下方注释里"未结束的自然月不定稿"的说明。
//
// 槽位怎么选（见 pickMonthSlots）：
//   - 月中槽：与当月 15 日 12:00:00（UTC+8）绝对时间差最小的包；
//   - 月末槽：在**剩余包**里与当月最后一天 23:59:59（UTC+8）绝对时间差最小的包。
//
// 为什么未结束的自然月不定稿：月中/月末这两个目标在月内还没成立（月末甚至还没到），
// 此刻选出来的"槽位包"只是"目前为止最接近的"，下一条上传就能把它顶掉。
// 拿一个还没成形的标准去删包，会把刚传上来的版本误判成"多余的"。
// 未来月（created_at 由数据库 now() 生成，与进程时钟有偏差、或正跨月那一刻就会出现）
// 更是连目标都还没到，一律跳过——否则被抽掉的恰好是其中最新的包。
// 等这些月份真正走完即可——巡检每 2 小时一轮，下一轮就自动定稿，无需额外调度。
// 外层窗口（PlanOuterWindowEviction）按「当月 + 前两个月」另算，与这条豁免互不影响：
// 它只淘汰窗口之外的更早月份，既不会碰当月，也不会碰未来月。
func PlanMonthlySlotEviction(candidates []RetentionCandidate, now time.Time) []RetentionCandidate {
	currentMonth := startOfMonth(now)

	groups := make(map[monthGroupKey][]RetentionCandidate, len(candidates))
	for _, c := range candidates {
		if c.Environment == contract.EnvTest || c.Pinned {
			continue
		}
		monthStart := startOfMonth(c.CreatedAt)
		if !monthStart.Before(currentMonth) {
			// 未结束的自然月不定稿：当月与未来月都跳过（原因见函数注释）。
			continue
		}
		key := monthGroupKey{platform: c.Platform, year: monthStart.Year(), month: monthStart.Month()}
		groups[key] = append(groups[key], c)
	}

	// 逐组定稿：先把受害者收进 ID 集合，最后回到输入顺序输出。
	victimIDs := make(map[string]struct{})
	for key, group := range groups {
		if len(group) <= monthSlotCount {
			continue // 一个、两个包本来就够代表这个月，不做任何淘汰
		}
		mid, end := pickMonthSlots(group, key.year, key.month)
		for _, c := range group {
			if c.ID == mid.ID || c.ID == end.ID {
				continue
			}
			victimIDs[c.ID] = struct{}{}
		}
	}
	if len(victimIDs) == 0 {
		return nil
	}

	// 按输入顺序输出：清单与原候选集同序，日志与人工核对都少一次排序。
	victims := make([]RetentionCandidate, 0, len(victimIDs))
	for _, c := range candidates {
		if _, dropped := victimIDs[c.ID]; dropped {
			victims = append(victims, c)
		}
	}
	return victims
}

// pickMonthSlots 选出一个组里要保留的两个槽位包，返回它们本身（必是两个不同的包）。
//
// 顺序不可交换：先选月中，再从**剩余包**里选月末。若两个槽位各自独立地在全组里取最近，
// 当整月的包都挤在月中（或月末）附近时，同一个包会同时命中两个目标，
// 这个月就只剩一个版本可回滚了。
func pickMonthSlots(group []RetentionCandidate, year int, month time.Month) (mid, end RetentionCandidate) {
	midTarget, endTarget := monthSlotTargets(year, month)

	midIdx := nearestTo(midTarget, group)
	mid = group[midIdx]

	// 把月中槽刨掉后再选月末槽。拼一个新切片而不是就地删改：
	// 调用方的分组还要用来枚举幸存者。
	rest := make([]RetentionCandidate, 0, len(group)-1)
	rest = append(rest, group[:midIdx]...)
	rest = append(rest, group[midIdx+1:]...)
	end = rest[nearestTo(endTarget, rest)]
	return mid, end
}

// monthSlotTargets 给出一个自然月里两个槽位的时间目标：
// 月中 = 当月 15 日 12:00:00（UTC+8），月末 = 当月最后一天 23:59:59（UTC+8）。
//
// 为什么锚在这两个点：它们是日历上"月中/月末"的自然代表，不随月份长短漂移，
// 看日志一眼能对上；相比"保留最新的两个"（月初发的稳定版会被月末连发的小版本挤掉），
// 或"按半月分桶各取最新"（桶边界得跟着 28/31 天走），两个固定锚点最直观。
func monthSlotTargets(year int, month time.Month) (mid, end time.Time) {
	monthStart := monthStartOf(year, month)
	mid = time.Date(year, month, 15, 12, 0, 0, 0, retentionTimezone)
	// 月末用「下月 1 日 00:00:00 减 1 秒」表达，自动适配 28/29/30/31 天的月份；
	// 直接写 31 日会被 time.Date 规范化成 3 月 3 日（跨月）或 2 月 28 日（丢一天）。
	return mid, monthStart.AddDate(0, 1, 0).Add(-time.Second)
}

// nearestTo 返回 candidates 中与 target 绝对时间差最小的候选的下标。
//
// 并列时取 created_at 更晚的：同一时刻两侧都有包，晚的那个才是"这段时间之后还在发的"
// ——与"宁可留新的"一致。仍并列则取 ID 字典序更小者。
// 三条判据全是确定性的——巡检每 2 小时重跑一次，若选出来的包会来回跳，
// 就会今天删 A 明天删 B，把整个月的代表性都丢掉。
func nearestTo(target time.Time, candidates []RetentionCandidate) int {
	best := 0
	for i := 1; i < len(candidates); i++ {
		if closerTo(target, candidates[i], candidates[best]) {
			best = i
		}
	}
	return best
}

// closerTo 判断 a 是否比 b 更适合当槽位包：绝对时间差更小 → 上传更晚 → ID 更小。
// 用 d.Abs() 取绝对值：包可能晚于目标（月中目标之后上传），差值会是负数。
func closerTo(target time.Time, a, b RetentionCandidate) bool {
	gapA := a.CreatedAt.Sub(target).Abs()
	gapB := b.CreatedAt.Sub(target).Abs()
	if gapA != gapB {
		return gapA < gapB
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID < b.ID
}
