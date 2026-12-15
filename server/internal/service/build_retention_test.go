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

// TestPlanRetentionKeepsEverythingUnderLimits 验证未超限时一个都不淘汰。
func TestPlanRetentionKeepsEverythingUnderLimits(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "a", Bytes: 100, CreatedAt: at(1), LastAccessedAt: atPtr(2)},
		{ID: "b", Bytes: 200, CreatedAt: at(2), LastAccessedAt: atPtr(3)},
	}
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
	plan := PlanRetention(candidates)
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
	candidates := []RetentionCandidate{
		// 传得最早但常被下载：价值最高，必须保留。
		{ID: "hot-old", Bytes: share, CreatedAt: at(1), LastAccessedAt: atPtr(23)},
		// 传得晚且刚被下载过：次高，也应保留。
		{ID: "warm-new", Bytes: share, CreatedAt: at(10), LastAccessedAt: atPtr(22)},
		// 从未被下载：价值最低，该淘汰。
		{ID: "cold-never", Bytes: share, CreatedAt: at(5), LastAccessedAt: nil},
	}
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
func TestPlanRetentionNeverEvictsPinned(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "pinned-huge", Bytes: retentionMaxBytes + 1, Pinned: true, CreatedAt: at(1), LastAccessedAt: atPtr(2)},
		{ID: "free-small", Bytes: 1, Pinned: false, CreatedAt: at(2), LastAccessedAt: atPtr(3)},
	}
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
	candidates := []RetentionCandidate{
		{ID: "a", Bytes: retentionMaxBytes, Pinned: true, CreatedAt: at(1)},
		{ID: "b", Bytes: retentionMaxBytes, Pinned: true, CreatedAt: at(2)},
	}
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
	plan := PlanRetention(candidates)
	if len(plan.Evict) != 0 {
		t.Fatalf("0 字节不应触发容量淘汰，got=%v", ids(plan.Evict))
	}
}

// day 构造一个跨月的日期，供超期规则的用例使用。
// 超期按"月"算，用 at() 的固定日期铺不开四个月的跨度，因此单独给一个构造器。
func day(year int, month time.Month, date int) time.Time {
	return time.Date(year, month, date, 0, 0, 0, 0, time.UTC)
}

// 非 test 包参与超期淘汰：按端各自以最新包为锚点，往前推 retentionAgeMonths 个月。
func TestPlanPlatformAgeEvictionTrimsByPerPlatformAnchor(t *testing.T) {
	candidates := []RetentionCandidate{
		// 锚点：android 最新的非 test 包（2026-11-26 → cutoff 2026-07-26）。
		{ID: "android-new", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 11, 26)},
		// 窗口外：早于 cutoff，该淘汰。
		{ID: "android-old", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 7, 25)},
		// 窗口内：晚于 cutoff，保留。
		{ID: "android-keep", Environment: contract.EnvHotfix, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 7, 27)},
	}
	evicted := PlanPlatformAgeEviction(candidates)
	assertSameSet(t, "超期淘汰", ids(evicted), []string{"android-old"})
}

// 恰好落在 cutoff 当天的包必须保留：判据是严格早于（Before），
// 边界上多删一个月会让"保留四个月"变成"保留三个月零一天"。
func TestPlanPlatformAgeEvictionKeepsExactCutoff(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "anchor", Environment: contract.EnvPrd, Platform: contract.PlatformIOS, CreatedAt: day(2026, 11, 26)},
		// 恰好等于 2026-11-26 减 4 个月 = 2026-07-26。
		{ID: "on-cutoff", Environment: contract.EnvPrd, Platform: contract.PlatformIOS, CreatedAt: day(2026, 7, 26)},
		{ID: "before-cutoff", Environment: contract.EnvPrd, Platform: contract.PlatformIOS, CreatedAt: day(2026, 7, 25)},
	}
	evicted := PlanPlatformAgeEviction(candidates)
	assertSameSet(t, "边界淘汰", ids(evicted), []string{"before-cutoff"})
}

// test 环境完全不受超期规则约束：再老也不会被这条规则淘汰（它们只受配额约束）。
func TestPlanPlatformAgeEvictionIgnoresTestEnvironment(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "android-new", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 11, 26)},
		{ID: "test-ancient", Environment: contract.EnvTest, Platform: contract.PlatformAndroid, CreatedAt: day(2019, 1, 1)},
		// 只有 test 包的端：连锚点都不存在，更不该有动作。
		{ID: "test-only-end", Environment: contract.EnvTest, Platform: contract.PlatformHarmony, CreatedAt: day(2018, 1, 1)},
	}
	if evicted := PlanPlatformAgeEviction(candidates); len(evicted) != 0 {
		t.Fatalf("test 包不应参与超期淘汰，got=%v", ids(evicted))
	}
}

// 固定包豁免超期淘汰，但仍参与定锚点——锚点描述时间线，不表达"该留谁"。
func TestPlanPlatformAgeEvictionSkipsPinnedButUsesItAsAnchor(t *testing.T) {
	candidates := []RetentionCandidate{
		// 最新包是固定包：它自己不淘汰，但把 cutoff 顶到 2026-07-26。
		{ID: "pinned-new", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			Pinned: true, CreatedAt: day(2026, 11, 26)},
		// 固定且超期：豁免。
		{ID: "pinned-old", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			Pinned: true, CreatedAt: day(2020, 1, 1)},
		// 非固定且超期：淘汰。
		{ID: "free-old", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid,
			CreatedAt: day(2026, 3, 1)},
	}
	evicted := PlanPlatformAgeEviction(candidates)
	assertSameSet(t, "固定包豁免", ids(evicted), []string{"free-old"})
}

// 各端的锚点互不影响：同一个包在 android 可能已超期，在 iOS 还在窗口内。
func TestPlanPlatformAgeEvictionAnchorsAreIndependent(t *testing.T) {
	candidates := []RetentionCandidate{
		// android 一直在发版，锚点被推到 2026-11-26（cutoff 2026-07-26）。
		{ID: "android-new", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 11, 26)},
		{ID: "android-mid", Environment: contract.EnvPrd, Platform: contract.PlatformAndroid, CreatedAt: day(2026, 5, 1)},
		// iOS 停更在 2026-06-01（cutoff 2026-02-01），窗口整体更靠前。
		{ID: "ios-new", Environment: contract.EnvPrd, Platform: contract.PlatformIOS, CreatedAt: day(2026, 6, 1)},
		{ID: "ios-mid", Environment: contract.EnvPrd, Platform: contract.PlatformIOS, CreatedAt: day(2026, 5, 1)},
	}
	evicted := PlanPlatformAgeEviction(candidates)
	// android-mid 超出 android 的窗口，ios-mid 却仍在 iOS 的窗口内。
	assertSameSet(t, "按端独立", ids(evicted), []string{"android-mid"})
}

// 空输入不 panic，也不产生任何决策。
func TestPlanPlatformAgeEvictionEmptyInput(t *testing.T) {
	if evicted := PlanPlatformAgeEviction(nil); len(evicted) != 0 {
		t.Fatalf("空输入不应有淘汰项，got=%v", ids(evicted))
	}
}

// 配额统计全部环境：全是 test 包时照样受 66 个上限约束。
// 这是两套规则的分工边界——超期规则不管 test，配额规则必须管。
func TestPlanRetentionCountsTestEnvironmentToo(t *testing.T) {
	candidates := make([]RetentionCandidate, 68)
	for i := range candidates {
		candidates[i] = RetentionCandidate{
			ID:             fmt.Sprintf("t%02d", i),
			Bytes:          1,
			Environment:    contract.EnvTest,
			Platform:       contract.PlatformAndroid,
			CreatedAt:      at(0).Add(time.Duration(i) * time.Minute),
			LastAccessedAt: atPtr(i),
		}
	}
	plan := PlanRetention(candidates)
	if len(plan.Evict) != 2 {
		t.Fatalf("test 包同样计入配额，应淘汰 2 个，got=%d(%v)", len(plan.Evict), ids(plan.Evict))
	}
	assertSameSet(t, "配额淘汰", ids(plan.Evict), []string{"t00", "t01"})
}

// recentForQuota 造 n 个"刚上传且刚被下载过"的非 test 包，用于把配额压到刚好满额。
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

// 组合函数要同时覆盖配额与超期两条规则的受害者。
func TestPlanTenantEvictionMergesBothRules(t *testing.T) {
	candidates := recentForQuota(retentionMaxVersions - 1)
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

	victims := PlanTenantEviction(candidates)
	assertSameSet(t, "两条规则并集", ids(victims), []string{"quota-victim", "age-victim"})
}

// 同一个包同时被两条规则命中时只能出现一次，否则执行器会对同一对象
// 删两遍、日志也会重复计数。
func TestPlanTenantEvictionDeduplicatesOverlap(t *testing.T) {
	candidates := recentForQuota(retentionMaxVersions)
	// 既超期（2024 年）又因从未下载而被配额淘汰。
	candidates = append(candidates, RetentionCandidate{
		ID: "both", Bytes: 1, Environment: contract.EnvPrd,
		Platform: contract.PlatformAndroid, CreatedAt: day(2024, 1, 1), LastAccessedAt: nil,
	})

	victims := PlanTenantEviction(candidates)
	if len(victims) != 1 {
		t.Fatalf("同一包命中两条规则应只返回一次，got=%d(%v)", len(victims), ids(victims))
	}
	if victims[0].ID != "both" {
		t.Fatalf("应淘汰 both，got=%s", victims[0].ID)
	}
}

// 没有任何候选时组合函数也不该 panic。
func TestPlanTenantEvictionEmptyInput(t *testing.T) {
	if victims := PlanTenantEviction(nil); len(victims) != 0 {
		t.Fatalf("空输入不应有淘汰项，got=%v", ids(victims))
	}
}

// 非 test 的三个环境（hotfix / pre / prd）都在超期规则覆盖范围内：
// 判据是"非 test"，不是"仅 prd"。只覆盖 prd 会让 hotfix / pre 的陈旧包永远占着额度。
func TestPlanPlatformAgeEvictionCoversAllNonTestEnvironments(t *testing.T) {
	const plat = contract.PlatformHarmony
	candidates := []RetentionCandidate{
		// 锚点 2026-11-26 → cutoff 2026-07-26。
		{ID: "anchor", Environment: contract.EnvPrd, Platform: plat, CreatedAt: day(2026, 11, 26)},
		{ID: "hotfix-old", Environment: contract.EnvHotfix, Platform: plat, CreatedAt: day(2026, 7, 1)},
		{ID: "pre-old", Environment: contract.EnvPre, Platform: plat, CreatedAt: day(2026, 7, 1)},
		{ID: "prd-old", Environment: contract.EnvPrd, Platform: plat, CreatedAt: day(2026, 7, 1)},
		{ID: "pre-on-cutoff", Environment: contract.EnvPre, Platform: plat, CreatedAt: day(2026, 7, 26)},
	}
	evicted := PlanPlatformAgeEviction(candidates)
	assertSameSet(t, "非 test 全环境", ids(evicted), []string{"hotfix-old", "pre-old", "prd-old"})
}

// 更新的 test 包不能抬高锚点：锚点只由非 test 包决定。
// 若把 test 包算进锚点，发一个 test 包就会把整端窗口推后，把仍在保留期内的正式包误删。
func TestPlanPlatformAgeEvictionNewerTestPackageDoesNotMoveAnchor(t *testing.T) {
	const plat = contract.PlatformIOS
	candidates := []RetentionCandidate{
		// 唯一非 test 锚点 2026-06-01 → cutoff 2026-02-01，窗口内应全部保留。
		{ID: "prd-anchor", Environment: contract.EnvPrd, Platform: plat, CreatedAt: day(2026, 6, 1)},
		{ID: "prd-keep", Environment: contract.EnvPrd, Platform: plat, CreatedAt: day(2026, 3, 1)},
		// 若误用这个 test 包定锚（2026-12-01 → cutoff 2026-08-01），上面两个都会被误删。
		{ID: "test-newer", Environment: contract.EnvTest, Platform: plat, CreatedAt: day(2026, 12, 1)},
	}
	if evicted := PlanPlatformAgeEviction(candidates); len(evicted) != 0 {
		t.Fatalf("test 包不该参与定锚，got=%v", ids(evicted))
	}
}

// 固定包在组合规则下同样绝对安全：配额规则与超期规则都必须豁免它，
// 即使它是某端唯一候选（同时也是唯一锚点），也不该出现在淘汰名单里。
func TestPlanTenantEvictionKeepsPinnedAcrossBothRules(t *testing.T) {
	candidates := []RetentionCandidate{
		{ID: "pinned-new", Environment: contract.EnvPrd, Platform: contract.PlatformIOS,
			Pinned: true, CreatedAt: day(2026, 11, 26)},
		{ID: "pinned-ancient", Environment: contract.EnvPrd, Platform: contract.PlatformIOS,
			Pinned: true, CreatedAt: day(2019, 1, 1)},
	}
	if victims := PlanTenantEviction(candidates); len(victims) != 0 {
		t.Fatalf("固定包不该被任何规则淘汰，got=%v", ids(victims))
	}
}
