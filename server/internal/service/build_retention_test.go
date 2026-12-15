// build_retention_test.go · 淘汰算法的边界验证。
//
// 职责：锁死"该淘汰谁"的判定，防止后续改动悄悄改变保留口径。
// 输入：构造的候选快照。
// 输出：对保留/淘汰集合与顺序的断言。
//
// 边界：只测纯函数，不碰数据库与存储，因此每个用例都能精确控制
//
//	个数、字节、固定标记与时间，不受环境影响。
package service

import (
	"fmt"
	"testing"
	"time"

	"dandelion/server/internal/contract"
)

// at 构造一个固定时刻，让用例里的时间关系一眼可读。
func at(hour int) time.Time {
	return time.Date(2026, 11, 26, hour, 0, 0, 0, time.UTC)
}

func atPtr(hour int) *time.Time {
	t := at(hour)
	return &t
}

// ids 提取候选 id，便于断言集合内容。
func ids(candidates []RetentionCandidate) []string {
	out := make([]string, len(candidates))
	for i, c := range candidates {
		out[i] = c.ID
	}
	return out
}

// assertSameSet 断言集合内容一致，但忽略顺序。
func assertSameSet(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: 数量不符 got=%v want=%v", label, got, want)
	}
	seen := make(map[string]bool, len(got))
	for _, id := range got {
		seen[id] = true
	}
	for _, id := range want {
		if !seen[id] {
			t.Fatalf("%s: 缺少 %s，got=%v want=%v", label, id, got, want)
		}
	}
}

// assertSameOrder 断言成员与顺序都一致。assertSameSet 只看成员，
// 用于"顺序不影响正确性"的语义断言；需要锁住输出顺序（B 命中在前、
// 清单与输入同序）时必须用它。
func assertSameOrder(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: 数量不符 got=%v want=%v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: 第 %d 项应为 %s，got=%v want=%v", label, i, want[i], got, want)
		}
	}
}

// testEnv 把整组候选标成 test 环境。
//
// 为什么配额规则的用例必须显式标 test：PlanRetention 里「只占额、不竞争」的
// 包是「固定包 ∪ 非 test 包」，空 Environment 也算非 test。若不标 test，
// 候选会全部变成受保护包，用例会退化成"什么都不淘汰"而失去验证意义。
func testEnv(candidates []RetentionCandidate) []RetentionCandidate {
	for i := range candidates {
		candidates[i].Environment = contract.EnvTest
	}
	return candidates
}

// TestPlanRetentionKeepsEverythingUnderLimits 验证未超限时一个都不淘汰。
func TestPlanRetentionKeepsEverythingUnderLimits(t *testing.T) {
	candidates := testEnv([]RetentionCandidate{
		{ID: "a", Bytes: 100, CreatedAt: at(1), LastAccessedAt: atPtr(2)},
		{ID: "b", Bytes: 200, CreatedAt: at(2), LastAccessedAt: atPtr(3)},
	})
	plan := PlanRetention(candidates)
	if len(plan.Evict) != 0 {
		t.Fatalf("未超限不应淘汰，got=%v", ids(plan.Evict))
	}
	assertSameSet(t, "保留", ids(plan.Keep), []string{"a", "b"})
	if plan.TotalBytes != 300 {
		t.Fatalf("总字节应为 300，got=%d", plan.TotalBytes)
	}
}

// TestPlanRetentionTrimsByCount 验证超过个数上限时淘汰最久未访问的。
// 造 68 个包：访问时间按序号递增，于是前 2 个（最久未访问）该被淘汰。
func TestPlanRetentionTrimsByCount(t *testing.T) {
	candidates := make([]RetentionCandidate, 68)
	for i := range candidates {
		candidates[i] = RetentionCandidate{
			ID:             fmt.Sprintf("p%02d", i),
			Bytes:          1,
			CreatedAt:      at(0).Add(time.Duration(i) * time.Minute),
			LastAccessedAt: atPtr(i), // i 越小越久未被访问
		}
	}
	plan := PlanRetention(testEnv(candidates))
	if len(plan.Evict) != 2 {
		t.Fatalf("68 个应淘汰 2 个，got=%d(%v)", len(plan.Evict), ids(plan.Evict))
	}
	if len(plan.Keep) != retentionMaxVersions {
		t.Fatalf("应保留 %d 个，got=%d", retentionMaxVersions, len(plan.Keep))
	}
	assertSameSet(t, "淘汰", ids(plan.Evict), []string{"p00", "p01"})
}

// TestPlanRetentionEvictsNeverAccessedFirst 验证从未被下载的包优先让位。
// 场景：三个包各占预算的 40%，合计 120% 必超；容量只够放两个。
// 常被下载的老包与刚传的新包都有访问记录，未下载的那个该被淘汰。
func TestPlanRetentionEvictsNeverAccessedFirst(t *testing.T) {
	share := retentionMaxBytes * 2 / 5 // 每个占 40%，两个 80% 放得下，三个 120% 超
	candidates := testEnv([]RetentionCandidate{
		// 传得最早但常被下载：价值最高，必须保留。
		{ID: "hot-old", Bytes: share, CreatedAt: at(1), LastAccessedAt: atPtr(23)},
		// 传得晚且刚被下载过：次高，也应保留。
		{ID: "warm-new", Bytes: share, CreatedAt: at(10), LastAccessedAt: atPtr(22)},
		// 从未被下载：价值最低，该淘汰。
		{ID: "cold-never", Bytes: share, CreatedAt: at(5), LastAccessedAt: nil},
	})
	plan := PlanRetention(candidates)
	if len(plan.Evict) != 1 {
		t.Fatalf("容量只够两个，应淘汰 1 个，got=%v", ids(plan.Evict))
	}
	if plan.Evict[0].ID != "cold-never" {
		t.Fatalf("从未下载的包应被淘汰，got=%s", plan.Evict[0].ID)
	}
	assertSameSet(t, "保留", ids(plan.Keep), []string{"hot-old", "warm-new"})
}

// TestPlanRetentionNeverEvictsPinned 验证固定包永不淘汰，即使超额。
// 这里的固定包是 test 环境，因此断言的是"固定"这一条豁免本身：
// 固定优先于"test 可被配额淘汰"，人工判断不能被算法覆盖。
func TestPlanRetentionNeverEvictsPinned(t *testing.T) {
	candidates := testEnv([]RetentionCandidate{
		{ID: "pinned-huge", Bytes: retentionMaxBytes + 1, Pinned: true, CreatedAt: at(1), LastAccessedAt: atPtr(2)},
		{ID: "free-small", Bytes: 1, Pinned: false, CreatedAt: at(2), LastAccessedAt: atPtr(3)},
	})
	plan := PlanRetention(candidates)
	if len(plan.Evict) != 1 {
		t.Fatalf("应淘汰 1 个（非固定），got=%v", ids(plan.Evict))
	}
	if plan.Evict[0].ID != "free-small" {
		t.Fatalf("固定包不应被淘汰，got=%s", plan.Evict[0].ID)
	}
	assertSameSet(t, "保留", ids(plan.Keep), []string{"pinned-huge"})
}

// TestPlanRetentionAllPinnedOverBudgetEvictsNothing 验证全部固定时宁可超额也不删。
// 这是有意为之：固定是人工判断"这个不能删"，算法无权覆盖人的决定。
func TestPlanRetentionAllPinnedOverBudgetEvictsNothing(t *testing.T) {
	candidates := testEnv([]RetentionCandidate{
		{ID: "a", Bytes: retentionMaxBytes, Pinned: true, CreatedAt: at(1)},
		{ID: "b", Bytes: retentionMaxBytes, Pinned: true, CreatedAt: at(2)},
	})
	plan := PlanRetention(candidates)
	if len(plan.Evict) != 0 {
		t.Fatalf("全部固定时不应淘汰，got=%v", ids(plan.Evict))
	}
}

// TestPlanRetentionEmptyInput 验证空输入不 panic。
func TestPlanRetentionEmptyInput(t *testing.T) {
	plan := PlanRetention(nil)
	if len(plan.Evict) != 0 || len(plan.Keep) != 0 || plan.TotalBytes != 0 {
		t.Fatalf("空输入应得空结果，got=%+v", plan)
	}
}

// TestPlanRetentionZeroBytesDoesNotTriggerByteLimit 验证 r2_bytes=0 不占预算。
// 这类包还没同步或已被淘汰，占 0 字节，只受个数约束。
func TestPlanRetentionZeroBytesDoesNotTriggerByteLimit(t *testing.T) {
	candidates := make([]RetentionCandidate, 3)
	for i := range candidates {
		candidates[i] = RetentionCandidate{
			ID: "z" + string(rune('a'+i)), Bytes: 0, CreatedAt: at(i), LastAccessedAt: atPtr(i),
		}
	}
	plan := PlanRetention(testEnv(candidates))
	if len(plan.Evict) != 0 {
		t.Fatalf("0 字节不应触发容量淘汰，got=%v", ids(plan.Evict))
	}
}

// day 构造一个跨月的日期（UTC 零点），供外层窗口与月度规则的用例使用。
// 窗口按自然月算，用 at() 的固定日期铺不开几个月的跨度，因此单独给一个构造器。
func day(year int, month time.Month, date int) time.Time {
	return time.Date(year, month, date, 0, 0, 0, 0, time.UTC)
}

// fixedNow 是组合规则用例的"当前时刻"：与 at() 同一天的正午（UTC）。
//
// 为什么要锚在同一个自然月：外层窗口按「当月 + 前两个月」算，月度两槽又只处理
// 已结束的自然月；用例里的包大多造在 11 月，把 now 也放在 11 月，这些包就都
// 落在窗口内且属于"当月"，用例验证的仍是「配额」这条边界本身。
// 外层窗口与月度规则由各自的用例覆盖。
func fixedNow() time.Time {
	return at(12)
}

// 外层窗口 = 当前自然月 + 往前 2 个自然月（UTC+8）：窗口内保留，窗外淘汰。
func TestPlanOuterWindowEvictionCoversThreeNaturalMonths(t *testing.T) {
	now := fixedNow() // 2026-11-26 → 窗口 = 9 / 10 / 11 三个自然月
	candidates := []RetentionCandidate{
		// 恰好等于 windowStart（2026-09-01 00:00:00 UTC+8）：判据是严格 Before，保留。
		{ID: "sep-01-midnight", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			CreatedAt: time.Date(2026, 9, 1, 0, 0, 0, 0, retentionTimezone)},
		{ID: "sep-01", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 9, 1)},
		{ID: "oct-10", Environment: contract.EnvHotfix, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 10, 10)},
		{ID: "nov-26", Environment: contract.EnvPrd, Platform: contract.PlatformIOS, CreatedAt: day(2026, 11, 26)},
		// 窗口外：8 月整月都在窗口之前。
		{ID: "aug-31", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 8, 31)},
		{ID: "jan", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 1, 1)},
	}
	evicted := PlanOuterWindowEviction(candidates, now)
	assertSameSet(t, "近三个自然月", ids(evicted), []string{"aug-31", "jan"})
}

// 窗口随当前自然月滚动：同一个包这个月还在窗口里，下个月就出窗并淘汰。
// 这条锁死"停更端的旧包也会随时间被回收"，也是不用各端锚点的原因。
func TestPlanOuterWindowEvictionWindowRollsWithCurrentMonth(t *testing.T) {
	pack := RetentionCandidate{
		ID: "aug-15", Environment: contract.EnvPrd, Platform: contract.PlatformIOS,
		CreatedAt: day(2026, 8, 15),
	}
	oct := time.Date(2026, 10, 10, 12, 0, 0, 0, retentionTimezone) // 窗口 8/9/10
	nov := time.Date(2026, 11, 10, 12, 0, 0, 0, retentionTimezone) // 窗口 9/10/11

	if evicted := PlanOuterWindowEviction([]RetentionCandidate{pack}, oct); len(evicted) != 0 {
		t.Fatalf("8 月的包在 10 月应在窗口内（8/9/10），got=%v", ids(evicted))
	}
	if evicted := PlanOuterWindowEviction([]RetentionCandidate{pack}, nov); len(evicted) != 1 {
		t.Fatalf("8 月的包在 11 月应出窗（9/10/11），got=%v", ids(evicted))
	}
}

// 跨年不靠"减 3 个月"的直觉：窗口直接由上一年 11 月算起。
// now=2026-01-10 → 窗口 = 2025-11 / 2025-12 / 2026-01。
func TestPlanOuterWindowEvictionCrossesYearBoundary(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, retentionTimezone)
	candidates := []RetentionCandidate{
		{ID: "oct-31", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			CreatedAt: time.Date(2025, 10, 31, 23, 0, 0, 0, retentionTimezone)},
		{ID: "nov-01", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			CreatedAt: time.Date(2025, 11, 1, 0, 0, 0, 0, retentionTimezone)},
		{ID: "dec-15", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2025, 12, 15)},
		{ID: "jan-10", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 1, 10)},
	}
	evicted := PlanOuterWindowEviction(candidates, now)
	assertSameSet(t, "跨年窗口", ids(evicted), []string{"oct-31"})
}

// 窗口在月初第一秒整体前滚一格：10-31 23:59:59 的窗口是 8/9/10，
// 11-01 00:00:00 就变成 9/10/11——8 月的包恰在这一秒出窗，9 月 1 日零点那个仍留着。
func TestPlanOuterWindowEvictionRollsAtMonthFirstSecond(t *testing.T) {
	pack := func(id string, createdAt time.Time) RetentionCandidate {
		return RetentionCandidate{ID: id, Bytes: 1, Environment: contract.EnvPrd,
			Platform: contract.PlatformAndroid, CreatedAt: createdAt}
	}
	candidates := []RetentionCandidate{
		pack("jul-31", time.Date(2026, time.July, 31, 23, 0, 0, 0, retentionTimezone)),
		pack("aug-15", time.Date(2026, time.August, 15, 12, 0, 0, 0, retentionTimezone)),
		pack("sep-01", time.Date(2026, time.September, 1, 0, 0, 0, 0, retentionTimezone)),
	}
	lastSecondOfOct := time.Date(2026, time.October, 31, 23, 59, 59, 0, retentionTimezone)
	firstSecondOfNov := time.Date(2026, time.November, 1, 0, 0, 0, 0, retentionTimezone)

	assertSameSet(t, "10 月：窗口 8/9/10", ids(PlanOuterWindowEviction(candidates, lastSecondOfOct)),
		[]string{"jul-31"})
	assertSameSet(t, "11 月：窗口 9/10/11", ids(PlanOuterWindowEviction(candidates, firstSecondOfNov)),
		[]string{"jul-31", "aug-15"})
}

// 窗口与平台无关：所有端共用同一条 cutoff，停更端不会因此被豁免。
func TestPlanOuterWindowEvictionIgnoresPlatform(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "android-old", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 6, 1)},
		{ID: "ios-old", Environment: contract.EnvPrd, Platform: contract.PlatformIOS, CreatedAt: day(2026, 6, 1)},
		{ID: "harmony-old", Environment: contract.EnvPrd, Platform: contract.PlatformHarmony, CreatedAt: day(2026, 6, 1)},
		// 同端的新包也在窗口内：它不抬高任何人的 cutoff（窗口由 now 决定）。
		{ID: "harmony-new", Environment: contract.EnvPrd, Platform: contract.PlatformHarmony, CreatedAt: day(2026, 11, 1)},
	}
	evicted := PlanOuterWindowEviction(candidates, fixedNow())
	assertSameSet(t, "全平台同一窗口", ids(evicted), []string{"android-old", "ios-old", "harmony-old"})
}

// test 环境完全不受外层窗口约束：再老也不会被这条规则淘汰（它们只受配额约束）。
func TestPlanOuterWindowEvictionIgnoresTestEnvironment(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "prd-new", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 11, 26)},
		{ID: "test-ancient", Environment: contract.EnvTest, Platform: contract.PlatformAndroid, CreatedAt: day(2019, 1, 1)},
		// 整个端只有 test 包：同样不该有动作。
		{ID: "test-only-end", Environment: contract.EnvTest, Platform: contract.PlatformHarmony, CreatedAt: day(2018, 1, 1)},
	}
	if evicted := PlanOuterWindowEviction(candidates, fixedNow()); len(evicted) != 0 {
		t.Fatalf("test 包不应参与外层窗口淘汰，got=%v", ids(evicted))
	}
}

// 固定包豁免外层窗口：固定是人工判断"这个不能删"，算法无权覆盖。
func TestPlanOuterWindowEvictionSkipsPinned(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "pinned-ancient", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			Pinned: true, CreatedAt: day(2020, 1, 1)},
		{ID: "free-old", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			CreatedAt: day(2026, 3, 1)},
	}
	evicted := PlanOuterWindowEviction(candidates, fixedNow())
	assertSameSet(t, "固定包豁免", ids(evicted), []string{"free-old"})
}

// 非 test 的三个环境（hotfix / pre / prd）都在外层窗口覆盖范围内：
// 判据是"非 test"，不是"仅 prd"。只覆盖 prd 会让 hotfix / pre 的陈旧包永远占着额度。
func TestPlanOuterWindowEvictionCoversAllNonTestEnvironments(t *testing.T) {
	const plat = contract.PlatformHarmony
	candidates := []RetentionCandidate{
		{ID: "hotfix-old", Environment: contract.EnvHotfix, Platform: plat, CreatedAt: day(2026, 7, 1)},
		{ID: "pre-old", Environment: contract.EnvPre, Platform: plat, CreatedAt: day(2026, 7, 1)},
		{ID: "prd-old", Environment: contract.EnvPrd, Platform: plat, CreatedAt: day(2026, 7, 1)},
		// 恰好是 windowStart（2026-09-01 00:00:00 UTC+8）→ 保留。
		{ID: "pre-on-window-start", Environment: contract.EnvPre, Platform: plat,
			CreatedAt: time.Date(2026, 9, 1, 0, 0, 0, 0, retentionTimezone)},
	}
	evicted := PlanOuterWindowEviction(candidates, fixedNow())
	assertSameSet(t, "非 test 全环境", ids(evicted), []string{"hotfix-old", "pre-old", "prd-old"})
}

// 空输入不 panic，也不产生任何决策。
func TestPlanOuterWindowEvictionEmptyInput(t *testing.T) {
	if evicted := PlanOuterWindowEviction(nil, fixedNow()); len(evicted) != 0 {
		t.Fatalf("空输入不应有淘汰项，got=%v", ids(evicted))
	}
}

// 配额统计全部环境，而 test 包是配额规则唯一的淘汰对象：全是 test 包时照样受 66 个上限约束。
// 这是两套规则的分工边界——超期规则不碰 test，test 的收尾只能靠配额规则。
func TestPlanRetentionCountsTestEnvironmentToo(t *testing.T) {
	plan := PlanRetention(testForQuota(retentionMaxVersions + 2))
	if len(plan.Evict) != 2 {
		t.Fatalf("test 包同样计入配额，应淘汰 2 个，got=%d(%v)", len(plan.Evict), ids(plan.Evict))
	}
	assertSameSet(t, "配额淘汰", ids(plan.Evict), []string{"q00", "q01"})
}

// recentForQuota 造 n 个刚上传且刚被下载过的非 test 包。
// 它们不会被配额规则淘汰（非 test 受保护），作用是**把 66 个名额压满**，
// 好让后续加入的 test 包成为配额规则的唯一受害者。
func recentForQuota(n int) []RetentionCandidate {
	out := make([]RetentionCandidate, n)
	for i := range out {
		out[i] = RetentionCandidate{
			ID:          fmt.Sprintf("recent%02d", i),
			Bytes:       1,
			Environment: contract.EnvPrd,
			Platform:    contract.PlatformAndroid,
			CreatedAt:   at(0).Add(time.Duration(i) * time.Minute),
		}
		// 访问时间逐个错开，避免并列时排序不确定导致断言飘。
		accessed := at(0).Add(time.Duration(i+1) * time.Minute)
		out[i].LastAccessedAt = &accessed
	}
	return out
}

// testForQuota 造 n 个 test 候选：访问时间按序号递增（q00 最久未访问），
// 于是超配额时被淘汰的一定是序号最小的那几个。
func testForQuota(n int) []RetentionCandidate {
	out := make([]RetentionCandidate, n)
	for i := range out {
		out[i] = RetentionCandidate{
			ID:             fmt.Sprintf("q%02d", i),
			Bytes:          1,
			Environment:    contract.EnvTest,
			Platform:       contract.PlatformAndroid,
			CreatedAt:      at(0).Add(time.Duration(i) * time.Minute),
			LastAccessedAt: atPtr(i),
		}
	}
	return out
}

// assertEvictedEnv 断言一批淘汰项的"环境归属"：wantTest=true 要求全是 test 包
// （配额规则的边界），wantTest=false 要求一个 test 都没有（超期规则的边界）。
// 这两条边界是本轮口径的核心，任何一处判定被改松都应立刻在这里报红。
func assertEvictedEnv(t *testing.T, label string, evicted []RetentionCandidate, wantTest bool) {
	t.Helper()
	for _, c := range evicted {
		if isTest := c.Environment == contract.EnvTest; isTest != wantTest {
			if wantTest {
				t.Fatalf("%s：出现了非 test 包 %s(env=%s)", label, c.ID, c.Environment)
			}
			t.Fatalf("%s：出现了 test 包 %s", label, c.ID)
		}
	}
}

// keptIDs 把保留集收成 id 集合，便于断言"某个受保护包没被删"。
func keptIDs(plan RetentionPlan) map[string]bool {
	kept := make(map[string]bool, len(plan.Keep))
	for _, c := range plan.Keep {
		kept[c.ID] = true
	}
	return kept
}

// 非 test 包即使落在 3 个月窗口内、甚至在配额排序里排到最末，也不会被配额规则淘汰：
// 窗口内非 test 包的去留只由超期规则管，配额规则不得越权。
func TestPlanRetentionProtectsNonTestInsideWindow(t *testing.T) {
	// 66 个 test + 2 个窗口内非 test = 68 个，超 66 上限。
	// 两个非 test 包从未被下载（配额排序上最该让位），但它们的去留不由配额决定。
	candidates := testForQuota(retentionMaxVersions)
	candidates = append(candidates,
		RetentionCandidate{
			ID: "prd-new", Bytes: 1, Environment: contract.EnvPrd,
			Platform: contract.PlatformAndroid, CreatedAt: day(2026, 11, 26), LastAccessedAt: nil,
		},
		RetentionCandidate{
			ID: "hotfix-new", Bytes: 1, Environment: contract.EnvHotfix,
			Platform: contract.PlatformAndroid, CreatedAt: day(2026, 11, 26), LastAccessedAt: nil,
		},
	)

	plan := PlanRetention(candidates)
	// 68 - 66 = 2 个被淘汰，且都来自 test 集合。
	if len(plan.Evict) != 2 {
		t.Fatalf("应淘汰 2 个，got=%d(%v)", len(plan.Evict), ids(plan.Evict))
	}
	assertSameSet(t, "配额淘汰只能来自 test", ids(plan.Evict), []string{"q00", "q01"})
	assertEvictedEnv(t, "配额淘汰", plan.Evict, true)
	// 两个非 test 包都必须留在保留集里。
	kept := keptIDs(plan)
	for _, id := range []string{"prd-new", "hotfix-new"} {
		if !kept[id] {
			t.Fatalf("窗口内非 test 包 %s 不该被淘汰", id)
		}
	}
}

// 配额只从 test 里淘汰，但非 test 包照样占额度：
// 10 个非 test 占掉 10 个名额 → test 只能留 56 个 → 最久未访问的 4 个 test 被淘汰。
func TestPlanRetentionQuotaCountsProtectedButEvictsOnlyTest(t *testing.T) {
	candidates := recentForQuota(10)
	candidates = append(candidates, testForQuota(60)...)

	plan := PlanRetention(candidates)
	if len(plan.Evict) != 4 {
		t.Fatalf("60 个 test 只能留 56 个，应淘汰 4 个，got=%d(%v)", len(plan.Evict), ids(plan.Evict))
	}
	if len(plan.Keep) != retentionMaxVersions {
		t.Fatalf("应保留 %d 个，got=%d", retentionMaxVersions, len(plan.Keep))
	}
	assertSameSet(t, "淘汰最久未访问的 test", ids(plan.Evict), []string{"q00", "q01", "q02", "q03"})
	// 非 test 包一个都不能在淘汰名单里。
	assertEvictedEnv(t, "配额淘汰", plan.Evict, true)
}

// 字节约束与个数约束共用同一次截断：受保护包先吃掉 6 GiB，剩下的 3 GiB 只够留
// 1 个 2 GiB 的 test 包；到第一个放不下的包就整段淘汰——后面那个 1 GiB 的
// test 包虽然放得下，也一起淘汰（顺序不可跳过，见 PlanRetention 的截断注释）。
func TestPlanRetentionQuotaBytesCountsProtectedButEvictsOnlyTest(t *testing.T) {
	const gib = int64(1 << 30)
	candidates := []RetentionCandidate{
		// 窗口内非 test：受保护，只占额度；访问时间最旧也不参与竞争
		// （若让它参与竞争，第一个被淘汰的就是它）。
		{ID: "prd-protected", Bytes: 6 * gib, Environment: contract.EnvPrd,
			Platform: contract.PlatformAndroid, CreatedAt: day(2026, 11, 26), LastAccessedAt: atPtr(0)},
		// 按访问时间由新到旧：q-hot 先拿额度。
		{ID: "q-hot", Bytes: 2 * gib, Environment: contract.EnvTest, CreatedAt: at(3), LastAccessedAt: atPtr(3)},
		{ID: "q-mid", Bytes: 2 * gib, Environment: contract.EnvTest, CreatedAt: at(2), LastAccessedAt: atPtr(2)},
		{ID: "q-tiny", Bytes: gib, Environment: contract.EnvTest, CreatedAt: at(1), LastAccessedAt: atPtr(1)},
	}

	plan := PlanRetention(candidates)
	// 6 + 2 = 8 GiB 留得下；再加 2 GiB 就超 9 GiB → 从 q-mid 起整段淘汰。
	if len(plan.Evict) != 2 {
		t.Fatalf("字节超限应淘汰 2 个，got=%d(%v)", len(plan.Evict), ids(plan.Evict))
	}
	if plan.Evict[0].ID != "q-mid" || plan.Evict[1].ID != "q-tiny" {
		t.Fatalf("应从第一个放不下的包起整段淘汰，got=%v", ids(plan.Evict))
	}
	assertEvictedEnv(t, "配额淘汰", plan.Evict, true)
	if kept := keptIDs(plan); !kept["prd-protected"] || !kept["q-hot"] {
		t.Fatalf("受保护包与 q-hot 都应保留，got=%v", ids(plan.Keep))
	}
}

// 组合函数要同时覆盖配额与超期两条规则的受害者，且超期命中排在前面。
func TestPlanTenantEvictionMergesBothRules(t *testing.T) {
	candidates := recentForQuota(retentionMaxVersions)
	// 配额受害者：test 包、从未被下载（优先级最低），但超期规则不管它。
	candidates = append(candidates, RetentionCandidate{
		ID: "quota-victim", Bytes: 1, Environment: contract.EnvTest,
		Platform: contract.PlatformAndroid, CreatedAt: at(1), LastAccessedAt: nil,
	})
	// 超期受害者：2024 年的老非 test 包；因访问记录较新，配额上排得进前 66。
	candidates = append(candidates, RetentionCandidate{
		ID: "age-victim", Bytes: 1, Environment: contract.EnvPrd,
		Platform: contract.PlatformAndroid, CreatedAt: day(2024, 1, 1), LastAccessedAt: atPtr(23),
	})

	victims := PlanTenantEviction(candidates, fixedNow())
	assertSameSet(t, "两条规则的受害者", ids(victims), []string{"quota-victim", "age-victim"})
	// 超期规则（B）先执行，结果里排在前面。
	if len(victims) == 0 || victims[0].ID != "age-victim" {
		t.Fatalf("超期命中应排在最前，got=%v", ids(victims))
	}
}

// A 的额度口径是「当前桶内全部候选」：本轮将被外层窗口淘汰的包仍算在 66 个名额里，
// 所以它们不会给 test 腾出位置。
//
// 构造：7 个窗口内非 test + 3 个窗外非 test（B1 受害者）+ 60 个 test = 70 个。
// 全量口径下受保护 10 个 → test 只能留 56 → 淘汰 4 个 test（q00..q03）。
// 旧口径（先移除 B 受害者再算配额）只剩 7 个受保护 → 只会淘汰 1 个 test。
func TestPlanTenantEvictionQuotaCountsOuterWindowVictims(t *testing.T) {
	candidates := recentForQuota(7)
	for i := 1; i <= 3; i++ {
		candidates = append(candidates, RetentionCandidate{
			ID: fmt.Sprintf("expired-%d", i), Bytes: 1, Environment: contract.EnvPrd,
			Platform: contract.PlatformAndroid, CreatedAt: day(2026, 6, i), LastAccessedAt: atPtr(23),
		})
	}
	candidates = append(candidates, testForQuota(60)...)

	// 前提校验（旧口径对照）：先扣掉 B 的受害者再算配额，只会淘汰 1 个 test。
	expired := PlanOuterWindowEviction(candidates, fixedNow())
	if len(expired) != 3 {
		t.Fatalf("前提不成立：应有 3 个包出窗，got=%v", ids(expired))
	}
	if evict := PlanRetention(excludeByID(candidates, expired)).Evict; len(evict) != 1 {
		t.Fatalf("前提不成立：旧口径只会淘汰 1 个 test，got=%v", ids(evict))
	}

	// 现状：B 的受害者照样占名额 → 4 个 test 被淘汰，三段结果里 B 在前。
	victims := PlanTenantEviction(candidates, fixedNow())
	assertSameSet(t, "B 受害者仍占 A 额度", ids(victims), []string{
		"expired-1", "expired-2", "expired-3", "q00", "q01", "q02", "q03",
	})
	if len(victims) != 7 || victims[0].ID != "expired-1" {
		t.Fatalf("出窗的包应排在最前，got=%v", ids(victims))
	}
}

// 同理：月度两槽（B2）清掉的包也仍占着 A 的额度。
//
// 构造：7 个当月非 test + 9 月 3 个非 test（月度规则只留 9-15、9-29 → 掉 9-03）+ 60 个 test = 70 个。
// 全量口径下受保护 10 个 → test 留 56 → 淘汰 4 个 test；
// 旧口径（先移除月度受害者）只剩 9 个受保护 → 只会淘汰 3 个 test。
func TestPlanTenantEvictionQuotaCountsMonthSlotVictims(t *testing.T) {
	candidates := recentForQuota(7)
	for _, d := range []struct {
		id  string
		day int
	}{{"sept-03", 3}, {"sept-15", 15}, {"sept-29", 29}} {
		candidates = append(candidates, RetentionCandidate{
			ID: d.id, Bytes: 1, Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			CreatedAt:      time.Date(2026, 9, d.day, 12, 0, 0, 0, retentionTimezone),
			LastAccessedAt: atPtr(23), // 访问记录较新：在配额排序里排得进前 66
		})
	}
	candidates = append(candidates, testForQuota(60)...)

	// 前提校验：9 月的三个包都在外层窗口内（窗口 = 9/10/11），B1 不碰它们；
	// 月度规则（B2）掉一个，旧口径下 test 只会被淘汰 3 个。
	now := fixedNow()
	if evict := PlanOuterWindowEviction(candidates, now); len(evict) != 0 {
		t.Fatalf("前提不成立：9 月包在窗口内，不该被 B1 命中，got=%v", ids(evict))
	}
	overSlots := PlanMonthlySlotEviction(candidates, now)
	if len(overSlots) != 1 || overSlots[0].ID != "sept-03" {
		t.Fatalf("前提不成立：月度两槽应掉 sept-03，got=%v", ids(overSlots))
	}
	if evict := PlanRetention(excludeByID(candidates, overSlots)).Evict; len(evict) != 3 {
		t.Fatalf("前提不成立：旧口径只会淘汰 3 个 test，got=%v", ids(evict))
	}

	// 现状：B2 的受害者照样占名额 → 4 个 test 被淘汰，月度受害者排在配额受害者之前。
	victims := PlanTenantEviction(candidates, now)
	assertSameSet(t, "B2 受害者仍占 A 额度", ids(victims), []string{
		"sept-03", "q00", "q01", "q02", "q03",
	})
	if len(victims) != 5 || victims[0].ID != "sept-03" {
		t.Fatalf("月度受害者应排在配额受害者之前，got=%v", ids(victims))
	}
}

// 窗外整月的包只由 B1 报一次：B1 的受害者必须先退出候选再交给月度两槽，
// 否则一个整月都在窗外的组会同时产出 B1 与 B2 两份名单——同一个 ID 在结果里出现两次，
// 也破坏"三段不相交、可直接拼接"的前提。
func TestPlanTenantEvictionExpiredMonthNotReportedTwice(t *testing.T) {
	// now = 2026-11-20 → 窗口 = 9 / 10 / 11 三个自然月，7 月整月都在窗外。
	// 7 月这 4 个包若被月度规则看到，会再选出月中(7-15)、月末(7-31) 并额外报 2 个。
	candidates := []RetentionCandidate{
		slotPack("jul-03", contract.PlatformAndroid, time.July, 3, 12),
		slotPack("jul-15", contract.PlatformAndroid, time.July, 15, 12),
		slotPack("jul-20", contract.PlatformAndroid, time.July, 20, 12),
		slotPack("jul-31", contract.PlatformAndroid, time.July, 31, 12),
	}
	now := time.Date(2026, time.November, 20, 12, 0, 0, 0, retentionTimezone)

	// 前提校验：4 个都在窗外，B1 一次全命中。
	assertSameSet(t, "前提", ids(PlanOuterWindowEviction(candidates, now)),
		[]string{"jul-03", "jul-15", "jul-20", "jul-31"})

	victims := PlanTenantEviction(candidates, now)
	// assertSameSet 同时锁住长度与成员：任一 ID 出现两次都会因长度不符而报红。
	assertSameSet(t, "窗外包不重复报出", ids(victims),
		[]string{"jul-03", "jul-15", "jul-20", "jul-31"})
	assertSameOrder(t, "保持输入顺序", ids(victims),
		[]string{"jul-03", "jul-15", "jul-20", "jul-31"})
}

// 未来月的包在组合规则下也必须一个不淘汰：外层窗口不删（它们在 windowStart 之后），
// 月度两槽跳过（那两个目标还没到），配额只淘汰 test。三条规则都不该碰它们。
// 没有这条时，"B2 的未来月豁免"只在单条规则层面被锁，组合里退化也无人发现。
func TestPlanTenantEvictionKeepsFutureMonthPacks(t *testing.T) {
	now := time.Date(2026, time.November, 20, 12, 0, 0, 0, retentionTimezone)
	// 12 月 4 个包：若月度规则不跳未来月，这里会被抽掉 2 个。
	future := []RetentionCandidate{
		slotPack("dec-03", contract.PlatformAndroid, time.December, 3, 12),
		slotPack("dec-15", contract.PlatformAndroid, time.December, 15, 12),
		slotPack("dec-28", contract.PlatformAndroid, time.December, 28, 12),
		slotPack("dec-30", contract.PlatformAndroid, time.December, 30, 12),
	}
	// 前提：外层窗口不命中未来月（windowStart = 2026-09-01，未来月都在它之后）。
	if evict := PlanOuterWindowEviction(future, now); len(evict) != 0 {
		t.Fatalf("前提不成立：外层窗口不该命中未来月，got=%v", ids(evict))
	}
	if victims := PlanTenantEviction(future, now); len(victims) != 0 {
		t.Fatalf("未来月的包不该被任何规则淘汰，got=%v", ids(victims))
	}
}

// excludeByID 在"没有受害者"时原样返回入参（省一次全量拷贝），于是 B1 之后的
// 候选仍是调用方那份切片本身。这条用例锁住"规则只读候选"：任何一条规则将来若改成
// 就地排序或就地删除，调用方的候选快照就会被悄悄改掉。
func TestPlanTenantEvictionDoesNotMutateInput(t *testing.T) {
	// 用 10 月的包：now = 2026-11-20 时它们都在窗口内（B1 无命中，走"别名"那条路径），
	// 而 10 月已经走完，月度两槽会命中。
	candidates := []RetentionCandidate{
		slotPack("oct-03", contract.PlatformAndroid, time.October, 3, 12),
		slotPack("oct-15", contract.PlatformAndroid, time.October, 15, 12),
		slotPack("oct-20", contract.PlatformAndroid, time.October, 20, 12),
		slotPack("oct-31", contract.PlatformAndroid, time.October, 31, 12),
	}
	now := time.Date(2026, time.November, 20, 12, 0, 0, 0, retentionTimezone)
	if evict := PlanOuterWindowEviction(candidates, now); len(evict) != 0 {
		t.Fatalf("前提不成立：外层窗口不该命中，got=%v", ids(evict))
	}
	before := ids(candidates)

	victims := PlanTenantEviction(candidates, now)
	if len(victims) == 0 {
		t.Fatalf("前提不成立：月度两槽应命中")
	}
	after := ids(candidates)
	if len(before) != len(after) {
		t.Fatalf("入参长度被改：before=%v after=%v", before, after)
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("入参顺序被改：before=%v after=%v", before, after)
		}
	}
}

// 受保护包把额度占满时，A 会把所有可淘汰的 test 包清空（这是配额的下限，不是越权）。
func TestPlanTenantEvictionProtectedFillQuotaEvictsAllTest(t *testing.T) {
	// 66 个非 test 已占满名额，且都在 3 个月窗口内（B 不动它们）；再来 3 个 test 包。
	candidates := append(recentForQuota(retentionMaxVersions), testForQuota(3)...)

	// 3 个 test 一个都留不下，全部由 A 淘汰。
	victims := PlanTenantEviction(candidates, fixedNow())
	assertSameSet(t, "受保护包占满时 test 全淘汰", ids(victims), []string{"q00", "q01", "q02"})
	assertEvictedEnv(t, "配额淘汰", victims, true)
}

// 受保护包超额且一个 test 都没有时，两条规则都不产生淘汰——
// 允许持续超额，只能靠 B（等窗口滚动）或人工处理。这条锁死"不许误删正式包"。
func TestPlanTenantEvictionProtectedOverQuotaWithoutTestEvictsNothing(t *testing.T) {
	// 70 个非 test 全在窗口内：B 无命中；没有 test 包：A 无对象可淘汰。
	candidates := recentForQuota(retentionMaxVersions + 4)
	if victims := PlanTenantEviction(candidates, fixedNow()); len(victims) != 0 {
		t.Fatalf("没有可淘汰的 test 包时不该有任何淘汰，got=%v", ids(victims))
	}
}

// 两条规则的受害者集合天然不相交：B 只碰「非 test 且非固定」，A 只碰「test 且非固定」。
// 所以拼接结果里不会出现重复项，也不该有 test 落进 B、非 test 落进 A。
func TestPlanTenantEvictionRulesDoNotOverlap(t *testing.T) {
	candidates := recentForQuota(retentionMaxVersions)
	candidates = append(candidates,
		// 超期老非 test：B 命中。
		RetentionCandidate{ID: "age-old", Bytes: 1, Environment: contract.EnvPrd,
			Platform: contract.PlatformAndroid, CreatedAt: day(2024, 1, 1), LastAccessedAt: atPtr(23)},
		// 从未下载的 test：A 命中（66 个非 test 已占满名额）。
		RetentionCandidate{ID: "test-old", Bytes: 1, Environment: contract.EnvTest,
			Platform: contract.PlatformAndroid, CreatedAt: at(1), LastAccessedAt: nil},
	)

	// 各自的边界：B 的结果里没有 test 包，A 的结果里没有非 test 包。
	assertEvictedEnv(t, "外层窗口淘汰", PlanOuterWindowEviction(candidates, fixedNow()), false)
	assertEvictedEnv(t, "配额淘汰", PlanRetention(candidates).Evict, true)

	// assertSameSet 同时锁死长度与成员，因此"同一包出现两次"会让另一成员缺失而立刻报红。
	victims := PlanTenantEviction(candidates, fixedNow())
	assertSameSet(t, "各淘汰一个、无重复", ids(victims), []string{"age-old", "test-old"})
}

// 没有任何候选时组合函数也不该 panic。
func TestPlanTenantEvictionEmptyInput(t *testing.T) {
	if victims := PlanTenantEviction(nil, fixedNow()); len(victims) != 0 {
		t.Fatalf("空输入不应有淘汰项，got=%v", ids(victims))
	}
}

// 固定包在组合规则下同样绝对安全：配额规则、外层窗口、月度两槽都必须豁免它，
// 哪怕它是唯一候选（既在窗外、又没有同月同伴），也不该出现在淘汰名单里。
func TestPlanTenantEvictionKeepsPinnedAcrossBothRules(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "pinned-new", Environment: contract.EnvPrd, Platform: contract.PlatformIOS,
			Pinned: true, CreatedAt: day(2026, 11, 26)},
		{ID: "pinned-ancient", Environment: contract.EnvPrd, Platform: contract.PlatformIOS,
			Pinned: true, CreatedAt: day(2019, 1, 1)},
	}
	if victims := PlanTenantEviction(candidates, fixedNow()); len(victims) != 0 {
		t.Fatalf("固定包不该被任何规则淘汰，got=%v", ids(victims))
	}
}
