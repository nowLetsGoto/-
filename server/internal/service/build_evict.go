// build_evict.go · 淘汰的执行器。
//
// 职责：把淘汰决策（PlanTenantEviction）落到 R2 与数据库——删对象、标记状态、留痕。
// 输入：一个租户的 id。
// 输出：本次淘汰的条数；失败逐条记日志，不中断整批。
// 边界：只删 R2 对象，不删数据库记录——历史版本、下载次数、分享记录全部保留，
//
//	用户仍能看到"曾有过这个版本"，只是文件不再占用对象存储。
//
// 与彻底删除（BuildService.Delete 且 deleteLocal=true）的区别：
// 淘汰只回收对象存储空间；彻底删除才会抹掉记录与本机文件。
// 人工「仅清理对象存储」也走这里的单对象路径，保证两处安全闸与状态落点一致。
package service

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"dandelion/server/internal/contract"
	"dandelion/server/internal/repository"
	"dandelion/server/internal/storage"
)

// EvictTenant 对单个租户执行一次淘汰，返回实际淘汰的条数。
//
// 流程刻意分成"算" "删" "标" 三步，且顺序不可交换：
//  1. 用纯函数算出该淘汰谁（外层窗口 → 月度两槽 → 配额，三段并列判定，
//     可单测、无副作用；now 是窗口与自然月的基准）；
//  2. 逐个删 R2 对象——只有删除成功的才进入第 3 步，
//     否则标记了却删不掉，会留下"数据库说没有、桶里还在"的幽灵对象；
//  3. 把删除成功的批量标记为已淘汰。
//
// 单条删除失败只跳过该条：一个对象删不掉不该让其余包继续占着空间。
func (s *BuildService) EvictTenant(ctx context.Context, mode contract.SessionMode, tenantID string) (int, error) {
	r2 := s.r2.Get(tenantID)
	if r2 == nil || tenantID == "" {
		return 0, nil
	}
	repo := s.repos.For(mode)
	rows, err := repo.ListRetentionCandidates(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}

	// 快照转成算法输入；顺带建 id → 行 的索引，供删除时取 r2_key。
	byID := make(map[string]repository.RetentionRow, len(rows))
	candidates := make([]RetentionCandidate, 0, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
		candidates = append(candidates, RetentionCandidate{
			ID:             row.ID,
			Bytes:          row.R2Bytes,
			Pinned:         row.PinKind != "",
			CreatedAt:      row.CreatedAt,
			Environment:    row.Environment,
			Platform:       row.Platform,
			LastAccessedAt: row.LastAccessedAt,
		})
	}

	// 决策只依赖这份快照与当前时刻：now 由调度轮次取一次，让外层窗口与月度规则的
	// "当前自然月"来自同一个瞬间，不会一条规则已跨月、另一条还在上月。
	now := time.Now()
	victims := PlanTenantEviction(candidates, now)
	if len(victims) == 0 {
		return 0, nil
	}

	// 逐个删对象：删之前必须确认本机有副本，否则包会彻底消失（安全闸在 helper 里）。
	evicted := make([]string, 0, len(victims))
	for _, candidate := range victims {
		row := byID[candidate.ID]
		if err := s.deleteR2ObjectWithLocalCopy(ctx, mode, r2, row); err != nil {
			log.Printf("淘汰跳过 id=%s key=%s err=%v", row.ID, row.R2Key, err)
			continue
		}
		evicted = append(evicted, row.ID)
	}
	if len(evicted) == 0 {
		return 0, nil
	}

	if err := s.markEvicted(ctx, mode, evicted); err != nil {
		// 对象已删但标记失败：下一次巡检会因 r2_bytes 仍大于 0 而重试删除，
		// 而 DeleteObject 对不存在的对象视为成功，因此可自愈。
		return 0, err
	}
	log.Printf("淘汰完成 tenant=%s 释放 %d 个对象，共 %.1f MB",
		tenantID, len(evicted), float64(bytesOf(victims))/(1024*1024))
	return len(evicted), nil
}

// markEvicted 是「对象离开 R2」的唯一收尾动作：数据库标记与进度清理必须同时发生。
//
// 为什么抽成助手而不是让调用方各自 MarkEvicted：这两件事一旦分家就会出错——
// 只改数据库不清进度，卡片会停留在上一轮的「同步到 R2 完成」，按钮被
// justSynced 挡住，重推入口等于失效；进度接口还会把这份陈旧结果当成
// 「刚刚同步过」汇报出去。把两者绑在同一个函数里，
// 新增第三条「清对象」路径时也不可能只做一半。
//
// 两个调用方都在这里汇合：容量淘汰（EvictTenant）与人工「只清对象存储」。
func (s *BuildService) markEvicted(ctx context.Context, mode contract.SessionMode, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := s.repos.For(mode).MarkEvicted(ctx, ids); err != nil {
		return err
	}
	for _, id := range ids {
		s.resyncs.forget(id)
	}
	return nil
}

// deleteR2ObjectWithLocalCopy 删除一个包的 R2 对象，删之前必须确认本机有等价副本。
//
// 安全闸：R2 对象一旦删除就不可恢复。若本机也没有副本，这个包将既无法下载、
// 也无处重建，而数据库里还留着一条指向空文件的记录。因此缺副本时先把它拉回本机，
// 拉不回来就返回错误并保留 R2 对象——宁可让它继续占着 R2 空间，
// 也不能让它变成永久丢失的数据。
//
// 两个调用方共用这套语义：容量淘汰（失败跳过本条、继续下一轮）与人工清理
// （失败要把原因如实返回给用户），避免两处各写一遍而逐渐漂移。
func (s *BuildService) deleteR2ObjectWithLocalCopy(ctx context.Context, mode contract.SessionMode, r2 *storage.R2, row repository.RetentionRow) error {
	if !s.ensureLocalCopy(ctx, mode, row) {
		return &contract.ValidationError{Message: "本机缺少可用副本且拉回失败，已保留对象存储中的文件"}
	}
	if err := r2.DeleteObject(ctx, row.R2Key); err != nil {
		return fmt.Errorf("删除对象存储中的文件失败: %w", err)
	}
	return nil
}

// bytesOf 汇总待淘汰对象的字节数，仅用于日志。
func bytesOf(candidates []RetentionCandidate) int64 {
	var total int64
	for _, c := range candidates {
		total += c.Bytes
	}
	return total
}

// ensureLocalCopy 确认包在本机有副本；没有则尝试拉回，返回是否可安全删除 R2 对象。
//
// 这是删除 R2 对象前的安全闸（容量淘汰与人工清理共用）。判据是
// 「文件确实存在且大小相符」，而不是看 local_state：状态可能因为上次中途崩溃
// 而停在 pulling，也可能因手工清理磁盘而与事实不符。
// 只有真正 stat 到文件，才敢删掉 R2 那份唯一的远程副本。
//
// 拉回失败返回 false，调用方据此跳过本轮淘汰：那个包会继续占着 R2 空间，
// 但这远好过把它变成一份谁也拿不到的数据。
func (s *BuildService) ensureLocalCopy(ctx context.Context, mode contract.SessionMode, row repository.RetentionRow) bool {
	abs, err := s.paths.SafeResolve(row.RelativePath)
	if err != nil {
		log.Printf("删对象跳过：落盘路径不合法 id=%s rel=%s", row.ID, row.RelativePath)
		return false
	}
	if info, statErr := os.Stat(abs); statErr == nil && info.Size() == row.FileSize {
		return true // 已有合格副本，可以直接删 R2
	}

	log.Printf("删对象前需先留底 id=%s（本机无合格副本，开始拉回）", row.ID)
	s.PullLocal(ctx, mode, row.ID)

	// 拉回是否成功要看文件，不看状态：PullLocal 内部已把失败写进 local_state，
	// 这里再查一次数据库只会多一次往返，且仍不如 stat 直接。
	if info, statErr := os.Stat(abs); statErr == nil && info.Size() == row.FileSize {
		return true
	}
	log.Printf("删对象跳过：留底未完成，保留 R2 对象 id=%s（下一轮重试）", row.ID)
	return false
}
