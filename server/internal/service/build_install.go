// 职责：为已授权的 iOS 包生成 Apple OTA 安装清单。
// 输入：包 ID、独立分享凭证及原始 IPA；输出：包含最终 HTTPS 直链的 XML plist。
// 边界：先校验分享再读文件；签名有效性与设备安装资格由 iOS 判断；不改包、不写库。
//
//	唯一的网络动作是生成清单前对直链做一次 Range 预检：iOS OTA 要求
//	software-package 是可分段读取的最终地址，不能是 302 中转。
package service

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"howett.net/plist"

	"dandelion/server/internal/contract"
	"dandelion/server/internal/parser"
	"dandelion/server/internal/storage"
)

const (
	// iosRangeProbeTimeout 限制预检时长：清单请求是用户可感知的同步操作，
	// 直链不可达时宁可快速回落，也不要让 Safari 一直转圈。
	iosRangeProbeTimeout = 6 * time.Second
	// iosRangeProbeBytes 只读 2 字节。目的不是下载，而是确认服务端支持 206。
	iosRangeProbeBytes = 2
)

// iosRangeClient 复用连接池，并禁止跟随重定向。
//
// 预检必须验证“这个 URL 本身”返回 206；如果它先 302 再 206，
// 说明 iOS 拿到的仍是跳转地址，预检就失去意义。
var iosRangeClient = func() *http.Client {
	client := storage.HTTPClientForRange()
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client
}()

type iosManifest struct {
	Items []iosManifestItem `plist:"items"`
}

type iosManifestItem struct {
	Assets   []iosManifestAsset `plist:"assets"`
	Metadata iosManifestMeta    `plist:"metadata"`
}

type iosManifestAsset struct {
	Kind string `plist:"kind"`
	URL  string `plist:"url"`
}

type iosManifestMeta struct {
	BundleIdentifier string `plist:"bundle-identifier"`
	BundleVersion    string `plist:"bundle-version"`
	Kind             string `plist:"kind"`
	Title            string `plist:"title"`
}

// SharedIOSManifest 与详情、IPA 下载共用分享校验，清单不能绕过撤销或跨包限制。
//
// 返回 mode 是为了让 handler 在清单成功下发后记一次安装尝试；
// iOS 直达 CDN 后不再经过文件接口，计数只能落在清单这一层。
func (s *BuildService) SharedIOSManifest(
	ctx context.Context, id, token string,
) ([]byte, contract.SessionMode, error) {
	build, mode, err := s.sharedBuild(ctx, id, token)
	if err != nil {
		return nil, "", err
	}
	body, err := s.iosManifest(ctx, build)
	return body, mode, err
}

// iosManifest 只接收已经授权的包；安装元数据取文件事实，避免可编辑的展示字段影响安装。
func (s *BuildService) iosManifest(ctx context.Context, build contract.Build) ([]byte, error) {
	if build.Platform != contract.PlatformIOS || build.FileExt != "ipa" {
		return nil, &contract.ValidationError{Message: "在线安装清单仅支持 iOS IPA"}
	}
	if build.IOSInstallURL == "" || !strings.HasPrefix(build.DownloadFileURL, "https://") {
		return nil, &contract.ValidationError{Message: "iOS 在线安装需要将 PUBLIC_BASE_URL 配置为手机可信的 HTTPS 地址"}
	}
	ref, err := s.resolveBuildFile(build)
	if err != nil {
		return nil, err
	}
	meta, err := s.parseIOSMeta(ctx, build, ref)
	if err != nil || strings.TrimSpace(meta.PackageID) == "" || strings.TrimSpace(meta.BuildNumber) == "" {
		return nil, &contract.ValidationError{Message: "IPA 中缺少有效的 Bundle ID 或构建号，请检查原始安装包后重新上传"}
	}
	title := meta.AppName
	if strings.TrimSpace(title) == "" {
		title = build.AppName
	}
	return plist.Marshal(iosManifest{Items: []iosManifestItem{{
		Assets: []iosManifestAsset{{Kind: "software-package", URL: s.iosPackageURL(ctx, build, ref)}},
		Metadata: iosManifestMeta{
			BundleIdentifier: meta.PackageID, BundleVersion: meta.BuildNumber,
			Kind: "software", Title: title,
		},
	}}}, plist.XMLFormat)
}

// parseIOSMeta 读取 IPA 内的 Bundle ID 与构建号。
//
// 优先读本机副本；直传包在后台留底完成前本地还没有文件，此时直接按 Range
// 从 R2 读 manifest 所需字节，避免用户刚发布就点安装却得到 404。
// 远端读取失败仍交给上层转成可读的 IPA 校验错误。
func (s *BuildService) parseIOSMeta(
	ctx context.Context, build contract.Build, ref contract.FileRef,
) (contract.ParsedMeta, error) {
	file, err := os.Open(ref.AbsPath)
	if err == nil {
		defer file.Close()
		return parser.Parse(file, ref.Size, contract.PlatformIOS)
	}
	if ref.R2Key == "" {
		return contract.ParsedMeta{}, contract.NotFound(contract.ResourceBuild)
	}
	direct := s.R2SignedURL(ctx, ref)
	if direct == "" {
		return contract.ParsedMeta{}, contract.NotFound(contract.ResourceBuild)
	}
	// 只读 manifest 范围，不把整包拉回本机；解析器需要 ReaderAt，RangeReader 正好匹配。
	return parser.Parse(
		storage.NewHTTPRangeReader(direct, storage.HTTPClientForRange()),
		ref.Size, contract.PlatformIOS,
	)
}

// iosPackageURL 返回 iOS OTA 的最终直链。
//
// Android 浏览器能跟着 302 到 CDN，但 iOS 的 installd 对重定向支持不稳定，
// 经常退化成反复重试或慢速回源。因此这里优先给 CDN/签名直链，而不是
// /public/builds/{id}/file 这个会 302 的接口地址。
//
// 本机副本没有 R2 对象时保留旧的 API 地址：那条路径直接 200 流式，
// 不涉及重定向；有 R2 对象时先用 2 字节 Range 预检，确认可分段读取再交给 iOS。
func (s *BuildService) iosPackageURL(ctx context.Context, build contract.Build, ref contract.FileRef) string {
	direct := s.R2SignedURL(ctx, ref)
	if direct == "" {
		return build.DownloadFileURL
	}
	if err := probeRange(ctx, direct); err != nil {
		// 不阻断安装：预检失败时回落到旧接口，至少保留一次尝试机会。
		// 只记录对象名，不记录带签名的完整 URL。
		log.Printf("iOS 直链 Range 预检失败，回落本站文件接口 id=%s key=%s err=%v", build.ID, ref.R2Key, err)
		return build.DownloadFileURL
	}
	return direct
}

// probeRange 确认 URL 支持 Range 且返回 206。
//
// iOS OTA 会按块下载 IPA；若服务端忽略 Range 返回 200，安装器可能反复重试。
// 这里只读固定 2 字节，不把整包拉进内存。
func probeRange(ctx context.Context, rawURL string) error {
	ctx, cancel := context.WithTimeout(ctx, iosRangeProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("构造 Range 请求失败: %w", err)
	}
	req.Header.Set("Range", "bytes=0-1")

	resp, err := iosRangeClient.Do(req)
	if err != nil {
		return fmt.Errorf("Range 请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("Range 预检期望 206，实际 %d", resp.StatusCode)
	}
	if resp.Header.Get("Content-Range") == "" {
		return fmt.Errorf("Range 预检缺少 Content-Range")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, iosRangeProbeBytes))
	return nil
}
