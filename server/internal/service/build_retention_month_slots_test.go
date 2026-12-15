// build_retention_month_slots_test.go · 月度两槽规则的边界验证。
//
// 职责：锁死「已结束自然月只留月中/月末两个代表包」的判定，
// 以及三处最容易写错的边界——并列取更晚、月末槽取自剩余包、当月不定稿。
// 输入：构造的候选快照 + 显式的 now（不依赖系统时钟）。
// 输出：对淘汰集合的断言。
//
// 边界：只测纯函数，不碰数据库与存储。
package service

import (
	"fmt"
	"testing"
	"time"

	"dandelion/server/internal/contract"
)

// slotPack 造一个落在 UTC+8 某月某日某时的非 test 包。
// 固定 2026 年：用例只关心"同月内谁离月中/月末更近"，跨年没有意义。
func slotPack(id, platform string, month time.Month, day, hour int) RetentionCandidate {
	return RetentionCandidate{
		ID:          id,
		Bytes:       1,
		Environment: contract.EnvPrd,
		Platform:    platform,
		CreatedAt:   time.Date(2026, month, day, hour, 0, 0, 0, retentionTimezone),
	}
}

// afterMonth 造一个"该月已经走完"的当前时刻（次月 10 日正午，UTC+8），
// 让该月成为"已结束的自然月"、可被定稿。
func afterMonth(month time.Month) time.Time {
	return time.Date(2026, month+1, 10, 12, 0, 0, 0, retentionTimezone)
}

// 同端同月 5 个包：只留月中（离 7-15 12:00 最近）与月末（离 7-31 23:59:59 最近）各一个。
func TestPlanMonthlySlotEvictionKeepsMidAndEndSlots(t *testing.T) {
	candidates := []RetentionCandidate{
		slotPack("jul-03", contract.PlatformAndroid, time.July, 3, 12),
		slotPack("jul-14", contract.PlatformAndroid, time.July, 14, 12),
		slotPack("jul-16", contract.PlatformAndroid, time.July, 16, 12),
		slotPack("jul-28", contract.PlatformAndroid, time.July, 28, 12),
		slotPack("jul-31", contract.PlatformAndroid, time.July, 31, 12),
	}
	victims := PlanMonthlySlotEviction(candidates, afterMonth(time.July))
	// 月中槽 7-16（与 7-14 等距，见下一条用例）、月末槽 7-31。
	assertSameSet(t, "只留月中与月末", ids(victims), []string{"jul-03", "jul-14", "jul-28"})
}

// 距离并列时取 created_at 更晚的：7-14 与 7-16 对月中目标（7-15 12:00）等距，留 7-16。
func TestPlanMonthlySlotEvictionTieTakesLaterUpload(t *testing.T) {
	candidates := []RetentionCandidate{
		slotPack("jul-14", contract.PlatformAndroid, time.July, 14, 12),
		slotPack("jul-16", contract.PlatformAndroid, time.July, 16, 12),
		slotPack("jul-20", contract.PlatformAndroid, time.July, 20, 12),
	}
	victims := PlanMonthlySlotEviction(candidates, afterMonth(time.July))
	// 若并列取了更早的 7-14，被淘汰的就会是 7-16。
	// 月末槽在剩余包里取 → 7-20（离 7-31 23:59:59 最近）。
	assertSameSet(t, "并列取更晚", ids(victims), []string{"jul-14"})
}

// 距离与上传时间都并列时按 ID 字典序小者优先：判据必须确定，
// 否则同一批输入每次巡检可能选出不同的槽位包，今天删 A 明天删 B。
func TestPlanMonthlySlotEvictionIDBreaksTie(t *testing.T) {
	// 三个包 created_at 完全相同（7-31 12:00），对两个目标都严格等距。
	same := time.Date(2026, time.July, 31, 12, 0, 0, 0, retentionTimezone)
	pack := func(id string) RetentionCandidate {
		return RetentionCandidate{
			ID: id, Bytes: 1, Environment: contract.EnvPrd,
			Platform: contract.PlatformAndroid, CreatedAt: same,
		}
	}
	// 输入顺序刻意打乱：若判据退化成"切片下标更小者赢"，结果就会随输入顺序漂。
	candidates := []RetentionCandidate{pack("b"), pack("c"), pack("a")}

	// 月中槽 = a（ID 最小），月末槽 = 剩余里 ID 最小的 b → 淘汰 c。
	assertSameSet(t, "ID 字典序决出槽位", ids(PlanMonthlySlotEviction(candidates, afterMonth(time.July))), []string{"c"})
}

// 先月中、后月末：两个槽位必须是两个不同的包。
//
// 构造：7-26 同时是"离月中最近"与"离月末最近"的包（另外两个包在月初，对两个目标都最远）。
// 若两槽各自独立地在全组里取最近，7-26 会一人占两槽，这个月就只剩一个版本可回滚。
func TestPlanMonthlySlotEvictionEndSlotComesFromRemaining(t *testing.T) {
	candidates := []RetentionCandidate{
		slotPack("jul-01", contract.PlatformAndroid, time.July, 1, 0),
		slotPack("jul-02", contract.PlatformAndroid, time.July, 2, 0),
		slotPack("jul-26", contract.PlatformAndroid, time.July, 26, 0),
	}
	victims := PlanMonthlySlotEviction(candidates, afterMonth(time.July))
	// 月中 = 7-26；月末从剩余 {7-01, 7-02} 里取 → 7-02；只淘汰 7-01。
	assertSameSet(t, "月末槽取自剩余包", ids(victims), []string{"jul-01"})
}

// 组内 1 个或 2 个包：本来就不超过两个槽位，一个都不淘汰。
func TestPlanMonthlySlotEvictionKeepsSmallGroups(t *testing.T) {
	for _, n := range []int{1, 2} {
		candidates := make([]RetentionCandidate, n)
		for i := range candidates {
			candidates[i] = slotPack(fmt.Sprintf("jul-%02d", i+1), contract.PlatformAndroid, time.July, i+1, 12)
		}
		if victims := PlanMonthlySlotEviction(candidates, afterMonth(time.July)); len(victims) != 0 {
			t.Fatalf("%d 个包不应淘汰，got=%v", n, ids(victims))
		}
	}
}

// 分组键是「平台 × 自然月」：不同端、不同月各算各的槽位，互不挤占。
func TestPlanMonthlySlotEvictionGroupsByPlatformAndMonth(t *testing.T) {
	candidates := []RetentionCandidate{
		// android 7 月：4 个 → 留 7-16（月中）、7-31（月末）。
		slotPack("a-jul-03", contract.PlatformAndroid, time.July, 3, 12),
		slotPack("a-jul-14", contract.PlatformAndroid, time.July, 14, 12),
		slotPack("a-jul-16", contract.PlatformAndroid, time.July, 16, 12),
		slotPack("a-jul-31", contract.PlatformAndroid, time.July, 31, 12),
		// iOS 7 月：3 个 → 留 7-14、7-31。
		slotPack("i-jul-03", contract.PlatformIOS, time.July, 3, 12),
		slotPack("i-jul-14", contract.PlatformIOS, time.July, 14, 12),
		slotPack("i-jul-31", contract.PlatformIOS, time.July, 31, 12),
		// android 8 月：4 个 → 留 8-16、8-30。
		slotPack("a-aug-03", contract.PlatformAndroid, time.August, 3, 12),
		slotPack("a-aug-14", contract.PlatformAndroid, time.August, 14, 12),
		slotPack("a-aug-16", contract.PlatformAndroid, time.August, 16, 12),
		slotPack("a-aug-30", contract.PlatformAndroid, time.August, 30, 12),
	}
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, retentionTimezone)
	victims := PlanMonthlySlotEviction(candidates, now)
	assertSameSet(t, "按端按月独立", ids(victims), []string{
		"a-jul-03", "a-jul-14",
		"i-jul-03",
		"a-aug-03", "a-aug-14",
	})
}

// 当前月整月不处理：月中/月末两个目标在月内还没成立，此刻删包会误伤刚传上来的版本。
// 11 月及更早的组照常定稿。
func TestPlanMonthlySlotEvictionSkipsCurrentMonth(t *testing.T) {
	now := time.Date(2026, time.December, 15, 12, 0, 0, 0, retentionTimezone)
	candidates := []RetentionCandidate{
		// 12 月 = now 所在月：4 个包一个都不淘汰。
		slotPack("dec-03", contract.PlatformAndroid, time.December, 3, 12),
		slotPack("dec-14", contract.PlatformAndroid, time.December, 14, 12),
		slotPack("dec-16", contract.PlatformAndroid, time.December, 16, 12),
		slotPack("dec-30", contract.PlatformAndroid, time.December, 30, 12),
		// 11 月已结束：正常定稿 → 掉 11-03 与 11-14。
		slotPack("nov-03", contract.PlatformAndroid, time.November, 3, 12),
		slotPack("nov-14", contract.PlatformAndroid, time.November, 14, 12),
		slotPack("nov-16", contract.PlatformAndroid, time.November, 16, 12),
		slotPack("nov-30", contract.PlatformAndroid, time.November, 30, 12),
	}
	victims := PlanMonthlySlotEviction(candidates, now)
	// 集合精确相等：12 月一个都不能出现在淘汰名单里。
	assertSameSet(t, "当月不定稿", ids(victims), []string{"nov-03", "nov-14"})
}

// 未来的自然月同样不算「已结束」：`created_at` 落在 now 之后的月份时，
// 月中/月末两个目标压根还没到，拿它定稿会把最新传上来的包判成多余的。
//
// 触发场景：`created_at` 由数据库 now() 生成，判断当月用的是应用进程的 time.Now()；
// 两台机器时钟有偏差（DB 快一点、或跨月那一刻），就会有一批包落在"未来月"。
func TestPlanMonthlySlotEvictionSkipsFutureMonth(t *testing.T) {
	now := time.Date(2026, time.November, 20, 12, 0, 0, 0, retentionTimezone)
	future := make([]RetentionCandidate, 0, 8)
	for _, m := range []struct {
		year  int
		month time.Month
	}{{2026, time.December}, {2027, time.January}} {
		future = append(future,
			RetentionCandidate{ID: fmt.Sprintf("%d-%d-03", m.year, m.month), Bytes: 1,
				Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
				CreatedAt: time.Date(m.year, m.month, 3, 12, 0, 0, 0, retentionTimezone)},
			RetentionCandidate{ID: fmt.Sprintf("%d-%d-15", m.year, m.month), Bytes: 1,
				Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
				CreatedAt: time.Date(m.year, m.month, 15, 12, 0, 0, 0, retentionTimezone)},
			RetentionCandidate{ID: fmt.Sprintf("%d-%d-28", m.year, m.month), Bytes: 1,
				Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
				CreatedAt: time.Date(m.year, m.month, 28, 12, 0, 0, 0, retentionTimezone)},
			RetentionCandidate{ID: fmt.Sprintf("%d-%d-30", m.year, m.month), Bytes: 1,
				Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
				CreatedAt: time.Date(m.year, m.month, 30, 12, 0, 0, 0, retentionTimezone)},
		)
	}
	if victims := PlanMonthlySlotEviction(future, now); len(victims) != 0 {
		t.Fatalf("未来月份不应被定稿，got=%v", ids(victims))
	}
}

// now 恰好是月初第一秒（8-01 00:00:00）：7 月已经走完、照常定稿，
// 8 月才刚开始、整月不处理。少算一秒会把 7 月漏成"未结束"，
// 多算一秒则会把 8 月当成已结束而误删刚上传的包。
func TestPlanMonthlySlotEvictionNowAtMonthStart(t *testing.T) {
	now := time.Date(2026, time.August, 1, 0, 0, 0, 0, retentionTimezone)
	candidates := []RetentionCandidate{
		// 7 月：4 个 → 留 7-15（月中）、7-31（月末）。
		slotPack("jul-03", contract.PlatformAndroid, time.July, 3, 12),
		slotPack("jul-15", contract.PlatformAndroid, time.July, 15, 12),
		slotPack("jul-20", contract.PlatformAndroid, time.July, 20, 12),
		slotPack("jul-31", contract.PlatformAndroid, time.July, 31, 12),
		// 8 月 = now 所在月：4 个也必须一个不动。
		slotPack("aug-03", contract.PlatformAndroid, time.August, 3, 12),
		slotPack("aug-15", contract.PlatformAndroid, time.August, 15, 12),
		slotPack("aug-20", contract.PlatformAndroid, time.August, 20, 12),
		slotPack("aug-31", contract.PlatformAndroid, time.August, 31, 12),
	}
	victims := PlanMonthlySlotEviction(candidates, now)
	assertSameSet(t, "月初零点：上月定稿、本月不动", ids(victims), []string{"jul-03", "jul-20"})
}

// 月初第一秒与月末最后一秒归各自的月份：两者只差 1 秒、在 UTC 下同属 7 月，
// 但按 UTC+8 划分一个属 7 月、一个属 8 月。
func TestPlanMonthlySlotEvictionMonthEdgePacksBelongToOwnerMonth(t *testing.T) {
	lastSecondOfJuly := RetentionCandidate{
		ID: "jul-31-2359", Bytes: 1, Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
		CreatedAt: time.Date(2026, time.July, 31, 23, 59, 59, 0, retentionTimezone),
	}
	firstSecondOfAug := RetentionCandidate{
		ID: "aug-01-0000", Bytes: 1, Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
		CreatedAt: time.Date(2026, time.August, 1, 0, 0, 0, 0, retentionTimezone),
	}
	// 7 月共 3 个：月中 7-15、月末 7-31 23:59:59（正是月末目标）→ 掉 7-28。
	// 8 月只有 1 个（aug-01-0000）：组内 ≤2 → 无事发生。
	// 若按 UTC 分组，aug-01-0000 会落进 7 月（组内 4 个）而被淘汰。
	candidates := []RetentionCandidate{
		slotPack("jul-15", contract.PlatformAndroid, time.July, 15, 12),
		slotPack("jul-28", contract.PlatformAndroid, time.July, 28, 12),
		lastSecondOfJuly,
		firstSecondOfAug,
	}
	now := time.Date(2026, time.September, 10, 12, 0, 0, 0, retentionTimezone)
	assertSameSet(t, "月界归属", ids(PlanMonthlySlotEviction(candidates, now)), []string{"jul-28"})
}

// test 包与固定包都不参与月度规则：既不被淘汰，也不占掉两个槽位里的名额。
func TestPlanMonthlySlotEvictionIgnoresTestAndPinned(t *testing.T) {
	candidates := []RetentionCandidate{
		slotPack("jul-03", contract.PlatformAndroid, time.July, 3, 12),
		slotPack("jul-14", contract.PlatformAndroid, time.July, 14, 12),
		slotPack("jul-16", contract.PlatformAndroid, time.July, 16, 12),
		slotPack("jul-28", contract.PlatformAndroid, time.July, 28, 12),
	}
	// 固定的 7-15 12:00：若固定包参与选槽，它会正中月中目标，把两个真代表包挤掉。
	pinnedMid := slotPack("jul-15-pinned", contract.PlatformAndroid, time.July, 15, 12)
	pinnedMid.Pinned = true
	// test 的 7-31 12:00：同上，它本会拿下月末槽（不过它归配额规则管）。
	testEnd := slotPack("jul-31-test", contract.PlatformAndroid, time.July, 31, 12)
	testEnd.Environment = contract.EnvTest
	candidates = append(candidates, pinnedMid, testEnd)

	// 三个固定老包同月同端：若误把固定包算进分组，这里会被判"超两槽"而淘汰一个。
	for _, d := range []int{3, 14, 28} {
		old := slotPack(fmt.Sprintf("pinned-may-%02d", d), contract.PlatformIOS, time.May, d, 12)
		old.Pinned = true
		candidates = append(candidates, old)
	}

	victims := PlanMonthlySlotEviction(candidates, afterMonth(time.July))
	// 4 个自由包自己定稿：月中 7-16、月末 7-28 → 掉 7-03 与 7-14。
	assertSameSet(t, "test 与固定包不参与", ids(victims), []string{"jul-03", "jul-14"})
}

// 自然月按 UTC+8 划分：UTC 6-30 18:00 在东八区已是 7-01 02:00，应归 7 月。
func TestPlanMonthlySlotEvictionMonthBoundaryUsesUTC8(t *testing.T) {
	candidates := []RetentionCandidate{
		// 写成 UTC，展示"UTC 还在 6 月、东八区已是 7 月"的那条边界。
		{
			ID: "jul-01-from-june", Bytes: 1, Environment: contract.EnvPrd,
			Platform:  contract.PlatformAndroid,
			CreatedAt: time.Date(2026, time.June, 30, 18, 0, 0, 0, time.UTC),
		},
		slotPack("jul-15", contract.PlatformAndroid, time.July, 15, 12),
		slotPack("jul-20", contract.PlatformAndroid, time.July, 20, 12),
		slotPack("jul-31", contract.PlatformAndroid, time.July, 31, 12),
	}
	victims := PlanMonthlySlotEviction(candidates, afterMonth(time.July))
	// 四个包同属 7 月 → 月中 7-15（正中目标）、月末 7-31 → 掉 jul-01-from-june 与 jul-20。
	// 若按 UTC 分组，那个越界包会单独落进 6 月（组内 1 个，无事发生），只掉 jul-20。
	assertSameSet(t, "UTC+8 月界", ids(victims), []string{"jul-01-from-june", "jul-20"})
}

// 输出顺序与输入一致：清单与候选集同序，日志与人工核对都少一次排序。
// ID 刻意起成"既非字典序也非时间序"，好让任何重排都暴露出来。
func TestPlanMonthlySlotEvictionPreservesInputOrder(t *testing.T) {
	candidates := []RetentionCandidate{
		slotPack("c-end", contract.PlatformAndroid, time.July, 31, 12),
		slotPack("z-drop-early", contract.PlatformAndroid, time.July, 3, 12),
		slotPack("a-drop-late", contract.PlatformAndroid, time.July, 20, 12),
		slotPack("b-mid", contract.PlatformAndroid, time.July, 15, 12),
	}
	// 月中槽 = b-mid（正中目标）、月末槽 = c-end → 掉 z-drop-early 与 a-drop-late，
	// 输出顺序沿用它们在输入里的先后（不是字典序，也不是时间序）。
	victims := PlanMonthlySlotEviction(candidates, afterMonth(time.July))
	assertSameOrder(t, "输出与输入同序", ids(victims), []string{"z-drop-early", "a-drop-late"})
}

// 空输入不 panic，也不产生任何决策。
func TestPlanMonthlySlotEvictionEmptyInput(t *testing.T) {
	if victims := PlanMonthlySlotEviction(nil, afterMonth(time.July)); len(victims) != 0 {
		t.Fatalf("空输入不应有淘汰项，got=%v", ids(victims))
	}
}
