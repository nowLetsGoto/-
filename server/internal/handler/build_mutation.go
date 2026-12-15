// 职责：解码应用包编辑请求、执行删除并追加成功审计。
// 输入：登录请求、包 ID 与 JSON；输出：统一响应外壳。
// 边界：字段与权限规则由 service 处理，不写 SQL、不操作文件、不信任项目查询参数。
package handler

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"dandelion/server/internal/authctx"
	"dandelion/server/internal/contract"
)

func (h *BuildHandler) Update(w http.ResponseWriter, r *http.Request) error {
	var in contract.BuildUpdateInput
	if err := DecodeJSON(w, r, &in, "appName/version/buildNumber/environment/changelog"); err != nil {
		return err
	}
	id := chi.URLParam(r, "id")
	AttachLogFields(r, "id="+id)
	identity := authctx.From(r.Context())
	build, err := h.svc.Update(r.Context(), id, in, identity)
	if err != nil {
		return err
	}
	h.audit.Record(r.Context(), identity, "build.updated", "build", id,
		map[string]any{"appName": build.AppName, "version": build.Version, "buildNumber": build.BuildNumber,
			"environment": build.Environment, "platform": build.Platform}, ClientIP(r))
	return OK(w, build)
}

// Delete 处理两种删除语义，由 query 参数 deleteLocal 区分：
//
//   - 缺省（deleteLocal=false）：只清理对象存储副本，记录与本机文件保留；
//   - deleteLocal=true：彻底删除本机文件与版本记录。
//
// 为什么把语义交给一个布尔参数而不是拆成两个端点：两者是同一个「删除」动作的两个
// 强度档位，路由与权限（build.delete）完全一致，拆成两个端点会让前端多一处
// 路径常量与权限校验，而差异只在提交时的一个勾选。
//
// 审计动作按档位分开记：事后追查时"清空对象存储副本"与"彻底删除"的后果
// 差别很大，混成一个动作名就看不出当时到底删到了什么程度。
func (h *BuildHandler) Delete(w http.ResponseWriter, r *http.Request) error {
	id := chi.URLParam(r, "id")
	AttachLogFields(r, "id="+id)
	identity := authctx.From(r.Context())

	// 缺省 false：不带参数的老客户端保持「只清对象存储」这个更安全的语义。
	deleteLocal := false
	if value := r.URL.Query().Get("deleteLocal"); value != "" {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return BadRequest("deleteLocal 必须是布尔值")
		}
		deleteLocal = parsed
	}

	build, err := h.svc.Delete(r.Context(), id, identity, deleteLocal)
	if err != nil {
		return err
	}
	action := "build.r2_cleared"
	if deleteLocal {
		action = "build.deleted"
	}
	h.audit.Record(r.Context(), identity, action, "build", id,
		map[string]any{"appName": build.AppName, "version": build.Version, "buildNumber": build.BuildNumber,
			"environment": build.Environment, "platform": build.Platform}, ClientIP(r))
	return OK(w, nil)
}
