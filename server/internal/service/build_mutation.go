// 职责：编排应用包编辑与删除，校验展示字段，删除提交后清理文件。
// 输入：可信身份、包 ID 与最终表单值；输出：更新后的包或被删包的审计信息。
// 边界：按真实项目授权；不修改安装文件与存储路径，文件清理失败只记日志。
package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"unicode/utf8"

	"dandelion/server/internal/contract"
	"dandelion/server/internal/repository"
)

func normalizeBuildUpdate(in contract.BuildUpdateInput) (contract.BuildUpdateInput, error) {
	in.AppName = strings.TrimSpace(in.AppName)
	in.Version = strings.TrimSpace(in.Version)
	in.BuildNumber = strings.TrimSpace(in.BuildNumber)
	in.Changelog = strings.TrimSpace(in.Changelog)
	if in.AppName == "" || in.Version == "" {
		return in, &contract.ValidationError{Message: "请填写应用名称与版本号"}
	}
	if !contract.IsValidEnvironment(in.Environment) {
		return in, &contract.ValidationError{Message: "环境参数不合法"}
	}
	for _, field := range []struct {
		label string
		value string
		max   int
	}{
		{"应用名称", in.AppName, contract.MaxAppNameLen},
		{"版本号", in.Version, contract.MaxVersionLen},
		{"构建号", in.BuildNumber, contract.MaxBuildNumberLen},
		{"更新说明", in.Changelog, contract.MaxChangelogLen},
	} {
		if utf8.RuneCountInString(field.value) > field.max {
			return in, &contract.ValidationError{Message: fmt.Sprintf("%s超过 %d 个字符", field.label, field.max)}
		}
	}
	return in, nil
}

func (s *BuildService) Update(ctx context.Context, id string, in contract.BuildUpdateInput, identity contract.Identity) (contract.Build, error) {
	_, project, err := s.buildInScope(ctx, id, identity, "build.write")
	if err != nil {
		return contract.Build{}, err
	}
	in, err = normalizeBuildUpdate(in)
	if err != nil {
		return contract.Build{}, err
	}
	build, err := s.repos.For(identity.Mode).Update(ctx, id, project.ID, identity.UserID, in)
	if err != nil {
		return contract.Build{}, err
	}
	items := []contract.Build{build}
	if err := s.fillShareURLs(ctx, items, identity.Mode); err != nil {
		return contract.Build{}, err
	}
	return items[0], nil
}

// Delete 删除一个包；deleteLocal 决定是「只清对象存储」还是「彻底删除」。
//
//   - deleteLocal=false（默认）：只删 R2 对象，并把状态置为 evicted。数据库记录、
//     分享授权与本机文件全部保留——卡片还在、显示「同步到 R2」按钮，下载回落本机流式，
//     之后可随时人工重推。
//   - deleteLocal=true（二次确认里勾选）：彻底删除——数据库行（分享授权级联）、
//     本机文件与 R2 对象一并清理，下载页与已有分享链接随之失效。
//
// 为什么默认不再彻底删除：本机始终是权威副本，误删的代价远大于多占一点本机磁盘；
// 要真正抹掉数据必须显式勾选，这是「二次确认」应有的语义。
func (s *BuildService) Delete(ctx context.Context, id string, identity contract.Identity, deleteLocal bool) (contract.Build, error) {
	build, project, err := s.buildInScope(ctx, id, identity, "build.delete")
	if err != nil {
		return contract.Build{}, err
	}
	if !deleteLocal {
		return s.clearR2Object(ctx, identity.Mode, build)
	}
	relativePath, err := s.repos.For(identity.Mode).Delete(ctx, id, project.ID, identity.UserID)
	if err != nil {
		return contract.Build{}, err
	}
	// 关联分享授权已随 DELETE 级联移除，这里只清理字节。
	s.removeBuildBytes(ctx, build.TenantID, id, relativePath, build.R2Key)
	return build, nil
}

// clearR2Object 只清理 R2 对象：保留记录与本机文件，状态落到 evicted（可重新同步）。
//
// 与淘汰共用 deleteR2ObjectWithLocalCopy：同样先过「本机有等大副本」的安全闸，
// 本机副本缺失且拉不回时拒绝清理，避免出现「R2 删了、本机也没有」的不可恢复状态。
// 单条删对象是秒级操作，直接同步完成，不进后台队列。
func (s *BuildService) clearR2Object(ctx context.Context, mode contract.SessionMode, build contract.Build) (contract.Build, error) {
	// r2_key 为空也视为"桶里没有"：synced 的行本应带 key，出现空值说明数据已不一致，
	// 此时删对象会打到一个空 key 上，不如直接告诉用户无处可清。
	if build.R2State != contract.R2StateSynced || build.R2Key == "" {
		return contract.Build{}, &contract.ValidationError{Message: "该版本当前不在对象存储中，无需清理"}
	}
	r2 := s.r2.Get(build.TenantID)
	if r2 == nil {
		return contract.Build{}, &contract.ValidationError{Message: "未配置对象存储，无需清理"}
	}
	row := repository.RetentionRow{
		ID:           build.ID,
		TenantID:     build.TenantID,
		R2Key:        build.R2Key,
		RelativePath: build.RelativePath,
		FileSize:     build.FileSize,
	}
	if err := s.deleteR2ObjectWithLocalCopy(ctx, mode, r2, row); err != nil {
		return contract.Build{}, err
	}
	if err := s.repos.For(mode).MarkEvicted(ctx, []string{build.ID}); err != nil {
		return contract.Build{}, err
	}
	// 返回带新状态的副本供调用方/审计使用；列表刷新后以数据库为准。
	build.R2State = contract.R2StateEvicted
	return build, nil
}

// removeBuildBytes 清理一个包在本机与 R2 上的字节，两份都可缺失。
//
// 独立成方法是为了让 Delete 与后续的淘汰执行器共用同一套清理语义，
// 避免两处各写一遍"删文件 + 删对象"而逐渐漂移。
func (s *BuildService) removeBuildBytes(ctx context.Context, tenantID, id, relativePath, r2Key string) {
	if abs, err := s.paths.SafeResolve(relativePath); err != nil {
		log.Printf("清理包字节：路径校验失败 id=%s err=%v", id, err)
	} else if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("清理包字节：删除本地文件失败 id=%s err=%v", id, err)
	}
	r2 := s.r2.Get(tenantID)
	if r2Key == "" || r2 == nil {
		return
	}
	if err := r2.DeleteObject(ctx, r2Key); err != nil {
		log.Printf("清理包字节：删除 R2 对象失败 id=%s key=%s err=%v", id, r2Key, err)
	}
}
