// build_r2.go · 安装包镜像到 Cloudflare R2 的旁路逻辑。
//
// 职责：把本机 uploads 下的包异步镜像到 R2，并在成功后回写 r2_key；
//
//	下载时若已有 r2_key 就签发直链，没有则先走本机、同时补传。
//
// 输入：BuildService 持有的 storage.R2 客户端与 Paths。
// 输出：R2 对象与数据库 r2_key 列。
// 边界：磁盘始终是权威副本——R2 任何失败都只记日志，绝不影响上传成功或下载可用性。
//
//	不阻塞请求链路：同步在独立 goroutine 中完成，失败留给下次下载重试。
//	该公司未配置 R2（s.r2.Get(tenantID) == nil）时全部方法直接返回，下载走本机磁盘。
//
// 每个方法都在入口取一次客户端快照（r2 := s.r2.Get()）后全程复用：
// 配置可在运行时替换，重复 Get 会让一次操作在切换瞬间换到另一套凭据。
package service

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"time"

	"dandelion/server/internal/contract"
	"dandelion/server/internal/storage"
)

// r2SignedURLTTL 是下载直链有效期。包体积大、家宽慢，给足 30 分钟
// 以防用户在浏览器里暂停后又恢复；同时不至于让链接长期外泄可用。
const r2SignedURLTTL = 30 * time.Minute

// r2SyncTimeout 限制单次上传时长，避免卡住的连接长期占用 goroutine。
const r2SyncTimeout = 30 * time.Minute

// r2PrewarmTimeout 限制小包预热时长。预热只读 256KB，正常远低于此值；
// 给 30 秒余量足以应对跨境冷启动的回源握手。
const r2PrewarmTimeout = 30 * time.Second

// r2PrewarmBytes 是普通包预热时读取的字节数。取 256KB 与 Range 读取的块大小一致：
// 足够触发 Cloudflare 完整回源并建立缓存，又不为预热传输整个包。
const r2PrewarmBytes = 256 * 1024

// r2FullPrewarmTimeout 是 iOS 全量预热的兜底上限。
// iOS 按 Range 分段下载，只预热头部对后续块帮助有限；62MB 包实测约 30 秒，
// 给 10 分钟足以覆盖慢速链路，又不让 goroutine 永久挂住。
const r2FullPrewarmTimeout = 10 * time.Minute

// R2SignedURL 为已镜像的文件签发下载直链；未启用或未镜像时返回空串。
// 调用方据此决定 302 跳转还是本地流式。
func (s *BuildService) R2SignedURL(ctx context.Context, ref contract.FileRef) string {
	r2 := s.r2.Get(ref.TenantID)
	if r2 == nil || ref.R2Key == "" {
		return ""
	}
	url, err := r2.DownloadURL(ctx, ref.R2Key, r2SignedURLTTL)
	if err != nil {
		// 生成下载地址失败不该让下载失败：记日志并回落到本机流式。
		log.Printf("R2 生成下载地址失败 key=%s err=%v", ref.R2Key, err)
		return ""
	}
	return url
}

// SharedDirectURL 为分享页返回可直接使用的 CDN 直链。
//
// 只在对象确实已同步且配置了公开域名时返回：公开直链不会过期，适合放进详情 DTO。
// 私有桶的签名链接有 TTL，塞进页面会在用户停留久后失效，那种情况仍走
// /public/builds/{id}/file 在点击瞬间签发。
func (s *BuildService) SharedDirectURL(b contract.Build) string {
	r2 := s.r2.Get(b.TenantID)
	if r2 == nil || !r2.IsPublicCDN() || b.R2State != contract.R2StateSynced || b.R2Key == "" {
		return ""
	}
	url, err := r2.PublicURL(b.R2Key)
	if err != nil {
		log.Printf("R2 生成分享直链失败 key=%s err=%v", b.R2Key, err)
		return ""
	}
	return url
}

// syncToR2 把单个包镜像到 R2 并回写 r2_key。同步执行，由调用方决定是否异步。
//
// 幂等判据是 r2_state 而非 r2_key：淘汰只把状态改成 evicted 并保留 key
// （供重推复用），若仍以 key 是否存在来判断「已同步」，
// 被淘汰的包会永久跳过同步——点「同步到 R2」也推不上去。
func (s *BuildService) syncToR2(build contract.Build, mode contract.SessionMode) {
	r2 := s.r2.Get(build.TenantID)
	if r2 == nil || build.R2State == contract.R2StateSynced {
		return
	}
	abs, err := s.paths.SafeResolve(build.RelativePath)
	if err != nil {
		log.Printf("R2 同步跳过：路径不合法 id=%s rel=%s err=%v", build.ID, build.RelativePath, err)
		return
	}
	file, err := os.Open(abs)
	if err != nil {
		log.Printf("R2 同步跳过：打开文件失败 id=%s path=%s err=%v", build.ID, abs, err)
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		log.Printf("R2 同步跳过：读取文件信息失败 id=%s err=%v", build.ID, err)
		return
	}
	// 淘汰会保留原 r2_key：它可能带 {租户}/{项目}/direct/ 前缀，是归属线索。
	// 重推必须复用这个 key；只有从未同步过的普通上传才按文件名生成新 key。
	key := build.R2Key
	if key == "" {
		key = r2.Key(path.Base(build.RelativePath))
	}
	contentType, _ := s.contentTypeOf(build.Platform)

	ctx, cancel := context.WithTimeout(context.Background(), r2SyncTimeout)
	defer cancel()

	if err := r2.Put(ctx, key, file, info.Size(), contentType, build.OriginalFileName); err != nil {
		log.Printf("R2 同步失败 id=%s key=%s err=%v", build.ID, key, err)
		return
	}
	if err := s.repos.For(mode).MarkR2Synced(ctx, build.ID, key, info.Size()); err != nil {
		// 对象已上传但回写失败：下次下载会再传一次（Put 覆盖，无害）。
		log.Printf("R2 同步成功但回写状态失败 id=%s key=%s err=%v", build.ID, key, err)
		return
	}
	log.Printf("R2 同步完成 id=%s key=%s", build.ID, key)
	// 镜像完成即预热 CDN：把首个下载者的回源等待转移到此处。
	s.prewarmCDNAsync(build.TenantID, key, build.Platform, info.Size())
}

// syncToR2Async 在后台镜像，不阻塞当前请求。
//
// 入口只拦一件事：evicted 的包不许被自动补传（见下）。「是否已同步」的幂等判据
// 仍只在 syncToR2 内部一处，两处各写一遍必然有一天只改一边；
// 多起一个立即返回的 goroutine 代价可忽略。
func (s *BuildService) syncToR2Async(build contract.Build, mode contract.SessionMode) {
	// 为什么 evicted 必须在这里拦住：本函数由下载（ResolveFile / ResolveSharedFile）
	// 与上传完成后的兜底自动触发。evicted 是「人工清理」或「配额/超期淘汰」的终态，
	// 只允许管理员显式点「同步到 R2」恢复（那条路在 build_resync.go 里独立实现，
	// 不受此处影响）。若放行，用户刚清空对象存储副本、或巡检刚淘汰掉超期包，
	// 任何一次下载就会把它偷偷推回桶里——重占配额，也让「清理」看起来毫无效果。
	// 自动补传只服务从未成功上传过的 pending / failed 包，它们缺的是第一次上传。
	if build.R2State == contract.R2StateEvicted {
		return
	}
	if !s.r2.Enabled(build.TenantID) {
		return
	}
	go s.syncToR2(build, mode)
}

// contentTypeOf 取平台的 MIME 类型；未知平台回落到二进制流，不影响上传。
func (s *BuildService) contentTypeOf(platform string) (string, error) {
	return storage.ContentType(platform)
}

// prewarmCDNAsync 在后台预热 Cloudflare 边缘缓存，让首个下载者不必等待回源。
//
// 普通包只读前 256KB：足够让 Cloudflare 建立对象缓存条目，又不为预热传输整个包。
// iOS 例外：itms-services 会按 Range 分段拉取 IPA，只热头部对后续块帮助有限，
// 因此按对象大小整包预热。字节从 R2 到 CDN 不产生出口费，代价只是后台带宽。
//
// 失败仅记日志——预热是纯加速旁路，绝不影响发布结果。
//
// 注意：不使用调用方的 ctx。Create 的请求上下文在响应返回后即被取消，
// 而预热要在那之后继续跑，故用独立的后台上下文与超时。
func (s *BuildService) prewarmCDNAsync(tenantID, key, platform string, size int64) {
	r2 := s.r2.Get(tenantID)
	if r2 == nil || key == "" {
		return
	}
	url, err := r2.PublicURL(key)
	if err != nil {
		// 未配公开域名时没有 CDN 可预热（下载走 S3 或本机），直接跳过。
		return
	}

	full := platform == contract.PlatformIOS && size > 0
	go func() {
		timeout := r2PrewarmTimeout
		if full {
			timeout = r2FullPrewarmTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return
		}
		if !full {
			req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", r2PrewarmBytes-1))
		}

		resp, err := prewarmClient.Do(req)
		if err != nil {
			log.Printf("CDN 预热失败 key=%s err=%v", key, err)
			return
		}
		defer resp.Body.Close()

		// 全量预热按对象大小封顶，避免异常响应把磁盘/内存写爆；
		// 普通预热只读 256KB。
		limit := int64(r2PrewarmBytes)
		if full {
			limit = size
		}
		written, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, limit))
		log.Printf("CDN 预热完成 key=%s status=%d cache=%s bytes=%d", key, resp.StatusCode, resp.Header.Get("cf-cache-status"), written)
	}()
}

// prewarmClient 复用连接池，避免每次预热都重建 TLS 握手。
var prewarmClient = storage.HTTPClientForRange()
