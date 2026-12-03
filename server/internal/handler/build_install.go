// 职责：提供 iOS 在线安装清单的 HTTP 响应，并在成功后记一次安装尝试。
// 输入：包 ID 与独立分享凭证；输出：禁止缓存的 XML plist，失败沿用统一 JSON 错误。
// 边界：不解析 IPA、不生成 URL、不接收登录令牌替代分享凭证；
//
//	清单是 iOS 直达 CDN 前唯一经过本站的请求，因此计数放在这里。
package handler

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
)

func (h *BuildHandler) SharedIOSManifest(w http.ResponseWriter, r *http.Request) error {
	shareHeaders(w)
	id := chi.URLParam(r, "id")
	body, mode, err := h.svc.SharedIOSManifest(r.Context(), id, shareToken(r))
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", `inline; filename="manifest.plist"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		return err
	}
	// 写成功才计数：iOS 拿到清单后才会去 CDN 下载，清单失败不应算安装尝试。
	h.svc.RecordDownload(id, mode)
	return nil
}
