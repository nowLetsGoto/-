//go:build integration

// 职责：验证存储用量统计只认 synced 行——已淘汰的包不得再虚增用量。
// 输入：本机 PostgreSQL 与临时构造的包记录。
// 输出：对总量、参与配额包数、分组明细的回归断言。
// 边界：只操作自己插入的临时记录，用后即删；不改动真实业务数据。
package repository

import (
	"context"
	"testing"

	"dandelion/server/internal/contract"
)

// TestStorageUsageCountsOnlySynced 钉死本次线上故障的回归点。
//
// 故障现象：/storage/usage 报出 16.5GB 占用，其中 86 条 evicted 记录
// 本该占 0 字节，却因旧版 schema 每次启动把 r2_bytes 填回 file_size 而虚增。
// 即使数据被污染成那样，统计也必须只认 synced——否则一次重启就复现。
func TestStorageUsageCountsOnlySynced(t *testing.T) {
	db, skip := openTestDB(t)
	if skip != "" {
		t.Skip(skip)
	}
	ctx := context.Background()

	// tenant_id 可为空（单人模式遗留项目），而用量统计按租户过滤，
	// 因此必须挑一个带租户的项目，否则用例会因取不到 tenantID 而无法断言。
	var projectID, tenantID string
	if err := db.QueryRowContext(ctx,
		`SELECT id::text, tenant_id::text FROM team.projects
		 WHERE tenant_id IS NOT NULL LIMIT 1`).
		Scan(&projectID, &tenantID); err != nil {
		t.Skipf("跳过：没有可用于构造测试的项目 %v", err)
	}

	repo := newBuildRepository(db, PartitionTeam, false)
	before, err := repo.StorageUsageOf(ctx, tenantID)
	if err != nil {
		t.Fatalf("统计基线用量失败: %v", err)
	}

	insert := func(state string, bytes int64) string {
		var id string
		if err := db.QueryRowContext(ctx, `
			INSERT INTO team.builds
				(project_id, environment, platform, app_name, original_file_name, file_size,
				 file_ext, relative_path, r2_key, r2_state, r2_bytes)
			VALUES ($1, 'test', 'android', 'usage-probe', 'probe.apk', $2,
			 'apk', 'test/android/usage-probe.apk', 'usage-test/probe.apk', $3, $4)
			RETURNING id::text`, projectID, bytes, state, bytes).Scan(&id); err != nil {
			t.Fatalf("构造测试包失败: %v", err)
		}
		return id
	}
	// evicted 行故意带上非 0 的 r2_bytes：模拟被旧回填污染过的存量数据。
	syncedID := insert(contract.R2StateSynced, 2048)
	evictedID := insert(contract.R2StateEvicted, 4096)
	defer db.ExecContext(ctx, `DELETE FROM team.builds WHERE id = ANY($1)`,
		[]string{syncedID, evictedID})

	after, err := repo.StorageUsageOf(ctx, tenantID)
	if err != nil {
		t.Fatalf("统计用量失败: %v", err)
	}

	if diff := after.TotalBytes - before.TotalBytes; diff != 2048 {
		t.Fatalf("总占用只应计入 synced 的 2048 字节，实增 %d", diff)
	}
	if diff := after.R2BuildCount - before.R2BuildCount; diff != 1 {
		t.Fatalf("参与配额的包数只应 +1（synced），实增 %d", diff)
	}

	// 分组明细是「该清理哪个项目」的依据，口径必须与总量一致。
	groupBytes := func(u StorageUsage) int64 {
		var sum int64
		for _, g := range u.Groups {
			sum += g.R2Bytes
		}
		return sum
	}
	if diff := groupBytes(after) - groupBytes(before); diff != 2048 {
		t.Fatalf("分组字节只应计入 synced 的 2048 字节，实增 %d", diff)
	}
}
