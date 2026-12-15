// build_resync_test.go · 「能否重推」这条规则的单测。
//
// 职责：锁定只有 evicted 才允许重推、同一包不会被重复受理、进度能推进到终态，
// 以及对象离开 R2 后旧终态必须被忘掉（否则重推入口等于失效）。
// 输入：构造的 Build（只填 r2State）与包 id。
// 输出：对 checkResyncable 与 resyncTracker 的断言。
// 边界：纯内存测试，不连库、不碰文件、不需要对象存储。
//
// 为什么值得单测：这条规则决定「什么时候会往 R2 传一次 119MB」。
// 判错方向有两个后果——放行 pending 会让后台镜像与人工重推互相覆盖状态；
// 拒绝 evicted 会让这个功能彻底失效。而它只是一个 switch，
// 有测试就能一眼看清允许哪些状态，不必去读上层那几十行装配代码。
package service

import (
	"fmt"
	"testing"

	"dandelion/server/internal/contract"
)

func TestCheckResyncable(t *testing.T) {
	cases := []struct {
		name    string
		r2State string
		wantErr bool
	}{
		{"已淘汰可重推", contract.R2StateEvicted, false},
		{"已同步幂等放行（上传流程会再判一次）", contract.R2StateSynced, false},
		{"尚未同步应拒绝", contract.R2StatePending, true},
		{"同步失败应拒绝（后台镜像负责重试）", contract.R2StateFailed, true},
		{"未知状态应拒绝（失败关闭）", "some-new-state", true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkResyncable(contract.Build{R2State: c.r2State})
			if c.wantErr && err == nil {
				t.Fatalf("r2State=%q 应被拒绝", c.r2State)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("r2State=%q 应放行，got err=%v", c.r2State, err)
			}
		})
	}
}

// TestResyncTracker 验证同一个包不会被重复受理，且进度能正确推进到终态。
//
// 后台上传一跑就是几十秒到几分钟；若重复点击能再起一个 goroutine，
// 同一对象会被传两遍，还可能两次回写状态互相覆盖。
func TestResyncTracker(t *testing.T) {
	var tracker resyncTracker // 零值必须可用：BuildService 的其它测试用结构体字面量构造。

	if got := tracker.progress("a").State; got != contract.SyncStateIdle {
		t.Fatalf("未开始时应为 idle，got=%s", got)
	}
	if !tracker.tryAdd("a", 100) {
		t.Fatal("首次占用应成功")
	}
	if tracker.tryAdd("a", 100) {
		t.Fatal("同一包重复点击应被拒绝")
	}
	if !tracker.tryAdd("b", 200) {
		t.Fatal("不同包应能同时上传")
	}

	tracker.setBytes("a", 40)
	if got := tracker.progress("a").Bytes; got != 40 {
		t.Fatalf("进度字节应为 40，got=%d", got)
	}

	tracker.done("a", nil)
	p := tracker.progress("a")
	if p.State != contract.SyncStateSucceeded || p.Bytes != p.Total {
		t.Fatalf("成功后应满格，got state=%s bytes=%d total=%d", p.State, p.Bytes, p.Total)
	}

	tracker.done("b", fmt.Errorf("上传失败"))
	if got := tracker.progress("b").State; got != contract.SyncStateFailed {
		t.Fatalf("失败应为 failed，got=%s", got)
	}
}

// TestResyncTrackerForget 验证「对象离开 R2 后上一轮终态必须作废」。
//
// 这个断言锁的是整条问题的根因：终态 succeeded 若留在 tracker 里，
// 卡片会继续画「同步到 R2 完成」的绿条并挡住按钮，
// 进度接口也会继续把这份陈旧结果当成「刚刚同步过」汇报出去。
func TestResyncTrackerForget(t *testing.T) {
	var tracker resyncTracker // 零值必须可用，与生产构造方式一致。

	if !tracker.tryAdd("x", 100) {
		t.Fatal("首次占用应成功")
	}
	tracker.done("x", nil)
	if got := tracker.progress("x").State; got != contract.SyncStateSucceeded {
		t.Fatalf("上传完成后应为 succeeded，got=%s", got)
	}

	tracker.forget("x")
	if got := tracker.progress("x").State; got != contract.SyncStateIdle {
		t.Fatalf("忘记后应回到 idle，got=%s", got)
	}
	// 旧终态不再挡住重推：这是「删掉对象后还能再传一次」的关键一步。
	if !tracker.tryAdd("x", 100) {
		t.Fatal("forget 之后同一包应能重新受理")
	}

	// 幂等：清理一个从未记录过的 id（或重复清理）不该 panic，也不该影响别的条目。
	if !tracker.tryAdd("y", 300) {
		t.Fatal("不同包应能同时上传")
	}
	tracker.forget("y")
	tracker.forget("y")
	tracker.forget("never-seen")
	if got := tracker.progress("y").State; got != contract.SyncStateIdle {
		t.Fatalf("重复 forget 后应仍为 idle，got=%s", got)
	}
	if got := tracker.progress("x").State; got != contract.SyncStateRunning {
		t.Fatalf("清理别的 id 不应影响正在跑的条目，got=%s", got)
	}
}

// TestResyncTrackerRetryAfterTerminal 验证终态不挡重试，覆盖回 running 且从头计字节。
//
// 为什么必须钉住：tryAdd 返回 false 时 SyncToR2 直接当作「已受理」返回成功。
// 若 succeeded / failed 也算占用，用户失败后立刻重试会被假受理——
// 界面提示成功、桶里仍没有对象，要等 10 分钟 TTL 过期才能真正再传一次。
// 同时要确认放行终态没有把去重放松：真的在跑时重复点击仍须拒绝，别的条目也不受牵连。
func TestResyncTrackerRetryAfterTerminal(t *testing.T) {
	var tracker resyncTracker // 零值必须可用，与生产构造方式一致。

	// succeeded 终态可被一次新任务覆盖。
	if !tracker.tryAdd("a", 100) {
		t.Fatal("首次占用应成功")
	}
	tracker.setBytes("a", 100)
	tracker.done("a", nil)
	if got := tracker.progress("a").State; got != contract.SyncStateSucceeded {
		t.Fatalf("上传完成后应为 succeeded，got=%s", got)
	}
	if !tracker.tryAdd("a", 100) {
		t.Fatal("succeeded 终态不应挡住重推")
	}
	restarted := tracker.progress("a")
	if restarted.State != contract.SyncStateRunning || restarted.Bytes != 0 {
		t.Fatalf("重试应回到 running 且 bytes 归零，got state=%s bytes=%d",
			restarted.State, restarted.Bytes)
	}

	// failed 终态同理：失败后立刻重试是最常见的场景。
	if !tracker.tryAdd("b", 200) {
		t.Fatal("不同包应能同时上传")
	}
	tracker.setBytes("b", 50)
	tracker.done("b", fmt.Errorf("上传失败"))
	if got := tracker.progress("b").State; got != contract.SyncStateFailed {
		t.Fatalf("失败应为 failed，got=%s", got)
	}
	if !tracker.tryAdd("b", 200) {
		t.Fatal("failed 终态不应挡住重试")
	}
	retried := tracker.progress("b")
	if retried.State != contract.SyncStateRunning || retried.Bytes != 0 || retried.Error != "" {
		t.Fatalf("重试应回到 running、bytes 归零、错误清空，got state=%s bytes=%d err=%q",
			retried.State, retried.Bytes, retried.Error)
	}

	// 去重本身没有放松：真的有任务在跑时，重复点击必须被拒绝。
	if tracker.tryAdd("b", 200) {
		t.Fatal("running 期间重复点击仍应被拒绝")
	}
	// 覆盖终态只作用于该 id，别的条目（这里 a 也在跑）不受影响。
	if got := tracker.progress("a").State; got != contract.SyncStateRunning {
		t.Fatalf("重试 b 不应影响 a 的进度，got=%s", got)
	}
}
