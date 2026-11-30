package server

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Everything-is-one/panelvps/internal/version"
	"github.com/Everything-is-one/panelvps/web"
)

func newStaticServer(t *testing.T) *Server {
	t.Helper()
	sub, err := fs.Sub(web.FS, "static")
	if err != nil {
		t.Fatalf("子文件系统: %v", err)
	}
	return &Server{static: sub}
}

// 首页要把版本号带进脚本地址，且不允许缓存，否则升级后界面仍是旧的。
func TestStaticIndexVersioned(t *testing.T) {
	s := newStaticServer(t)
	rec := httptest.NewRecorder()
	s.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	body := rec.Body.String()
	want := "/app.js?v=" + version.Version
	if !strings.Contains(body, want) {
		t.Fatalf("首页未注入版本号，期望包含 %q", want)
	}
	if !strings.Contains(body, "/app.css?v="+version.Version) {
		t.Fatalf("样式表未注入版本号")
	}
}

// 首页注入的 pv-base 绝对不能是 "/"。
//
// 前端是 pvURL(path) = PV_BASE + path，pv-base 为 "/" 时会拼出 "//api/v1/..."，
// 浏览器把 "//" 开头当成协议相对 URL，主机名变成 "api"，所有接口打空。
// v0.4.0–v0.4.12 在 access_path 为空（默认值）时正好注入 "/"，线上表现为
// 面板打开后一直转圈、控制台请求全打到 http://api/…。这个用例锁住它。
func TestStaticIndexPVBaseNeverSlash(t *testing.T) {
	cases := []struct {
		name     string
		access   string
		wantMeta string
	}{
		{"无后缀", "", `content=""`},
		{"有后缀", "panel", `content="/panel"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStaticServer(t)
			s.setAccessPath(tc.access)

			rec := httptest.NewRecorder()
			s.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d", rec.Code)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `name="pv-base"`) {
				t.Fatal("首页缺少 pv-base")
			}
			if !strings.Contains(body, tc.wantMeta) {
				t.Fatalf("pv-base 期望 %s，实际页面为:\n%s", tc.wantMeta, body)
			}
			// 兜底断言：任何以 "/" 结尾的取值都会让前端拼出 "//"。
			if strings.Contains(body, `content="/"`) {
				t.Fatal(`pv-base 不能是 "/"，会让前端拼出协议相对 URL "//api/..."`)
			}
		})
	}
}

// 脚本走回源校验：带 ETag，命中时返回 304。
func TestStaticAssetETag(t *testing.T) {
	s := newStaticServer(t)
	rec := httptest.NewRecorder()
	s.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/app.js?v="+version.Version, nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Fatalf("Cache-Control = %q", cc)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("缺少 ETag")
	}

	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	req.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	s.handleStatic(rec2, req)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("命中 ETag 时应返回 304，实际 %d", rec2.Code)
	}
}
