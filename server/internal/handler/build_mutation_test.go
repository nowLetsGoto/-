// build_mutation_test.go · 删除接口参数解析的边界验证。
//
// 职责：钉住 deleteLocal 的解析规则——缺省 false、合法布尔透传、非法值 400。
// 输入：构造的 HTTP 请求（只覆盖不需要 service 的路径）。
// 输出：对返回错误的断言。
// 边界：不连库、不碰文件、不需要对象存储；非法值在调用 service 之前就被拒，
// 因此可以用零值 handler 单测，不必装配整套依赖。
package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestBuildDeleteRejectsInvalidDeleteLocal 验证非法 deleteLocal 必须落到 400。
//
// 为什么不能让 ParseBool 的失败透传成 500：这是用户从旧客户端或手写脚本拼错参数，
// 不是服务端故障；返回 400 才能让调用方看出「参数写错了」而不是「系统挂了」。
func TestBuildDeleteRejectsInvalidDeleteLocal(t *testing.T) {
	cases := []string{"abc", "yes", "2", "truee"}
	for _, raw := range cases {
		t.Run("deleteLocal="+raw, func(t *testing.T) {
			h := &BuildHandler{}
			req := httptest.NewRequest(http.MethodDelete, "/api/v1/builds/some-id?deleteLocal="+raw, nil)
			err := h.Delete(httptest.NewRecorder(), req)

			var appErr *AppError
			if !errors.As(err, &appErr) {
				t.Fatalf("应返回 AppError(400)，got=%v", err)
			}
			if appErr.Status != http.StatusBadRequest {
				t.Fatalf("状态码应为 400，got=%d", appErr.Status)
			}
			if appErr.Message == "" {
				t.Fatal("400 必须带中文原因，不能只有状态码")
			}
		})
	}
}
