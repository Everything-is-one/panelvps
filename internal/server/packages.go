package server

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"strings"

	"github.com/Everything-is-one/panelvps/internal/notify"
	"github.com/Everything-is-one/panelvps/internal/pkgmgr"
)

// 包管理接口：把「SSH 手动装的软件」也纳入面板的卸载能力。
//
// 软件商店（/api/v1/store）只认内嵌清单，卸不了 tigervnc 这种清单外的包。
// 这组接口直接面对 dpkg，所以安全判断全在 pkgmgr 里做——handler 只负责
// 把结论原样交给前端，不在这里「顺手放行」。

func pkgSupported() bool { return runtime.GOOS == "linux" }

func (s *Server) handlePackageList(w http.ResponseWriter, r *http.Request) {
	if !pkgSupported() {
		ok(w, map[string]any{"items": []any{}, "supported": false,
			"reason": pkgmgr.ErrUnsupported.Error()})
		return
	}
	// 面板安装时刻是这张表的分界线：之前的一切来自镜像，不是你装的。
	base := pkgmgr.DetectBaseline()
	items, err := pkgmgr.List(r.URL.Query().Get("q"), base.At)
	if err != nil {
		fail(w, http.StatusInternalServerError, codeInternalError, err.Error())
		return
	}
	// 按「面板前 / 面板后 / 禁卸」分开计数——用户要的是「我装的那几个在哪」。
	var totalKB, postKB int64
	counts := map[string]int{"post": 0, "pre": 0, "protected": 0, "running": 0, "dep": 0}
	for _, p := range items {
		totalKB += p.SizeKB
		if p.Era == pkgmgr.EraPost {
			counts["post"]++
			postKB += p.SizeKB
		} else {
			counts["pre"]++
		}
		if !p.Removable {
			counts["protected"]++
		}
		if p.Running {
			counts["running"]++
		}
		if p.Kind == pkgmgr.KindDep {
			counts["dep"]++
		}
	}
	ok(w, map[string]any{
		"items":     items,
		"supported": true,
		"baseline":  base,
		"counts":    counts,
		"total_kb":  totalKB,
		"post_kb":   postKB,
		"count":     len(items),
	})
}

func (s *Server) handlePackagePreview(w http.ResponseWriter, r *http.Request) {
	if !pkgSupported() {
		fail(w, http.StatusNotImplemented, codeBadRequest, pkgmgr.ErrUnsupported.Error())
		return
	}
	prev, err := pkgmgr.Preview(r.PathValue("name"))
	if err != nil {
		fail(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	ok(w, prev)
}

type purgeReq struct {
	// Autoremove 默认 true：卸掉 VNC 桌面后那堆 xorg 依赖留着只是白占磁盘，
	// 而用户的心理预期是「卸干净」。想保守的可以不传 false。
	Autoremove *bool `json:"autoremove"`
}

func (s *Server) handlePackagePurge(w http.ResponseWriter, r *http.Request) {
	if s.jobs == nil {
		fail(w, http.StatusServiceUnavailable, codeInternalError, "任务队列不可用")
		return
	}
	if !pkgSupported() {
		fail(w, http.StatusNotImplemented, codeBadRequest, pkgmgr.ErrUnsupported.Error())
		return
	}
	name := r.PathValue("name")
	var req purgeReq
	_ = decodeJSON(w, r, &req) // 允许空请求体
	autoRemove := req.Autoremove == nil || *req.Autoremove

	// 先模拟一次：模拟阶段就能拦下的（必需包、连带删 systemd），
	// 不要让用户看着进度条跑到一半才失败。
	prev, err := pkgmgr.Preview(name)
	if err != nil {
		fail(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	if prev.Blocked != "" {
		fail(w, http.StatusBadRequest, codeBadRequest, prev.Blocked)
		return
	}

	job, err := s.jobs.Start("purge-"+name, name, func(ctx context.Context, log func(string)) error {
		log("将删除 " + strconv.Itoa(len(prev.Removes)) + " 个包：" + nameList(prev.Removes))
		if err := pkgmgr.Purge(ctx, name, autoRemove, log); err != nil {
			s.notifierSend(notify.Event{Level: "error", Title: "卸载失败: " + name, Detail: err.Error()})
			return err
		}
		s.notifierSend(notify.Event{
			Level: "info", Title: "已卸载: " + name,
			Detail: "删除 " + strconv.Itoa(len(prev.Removes)) + " 个包",
		})
		return nil
	})
	if err != nil {
		fail(w, http.StatusTooManyRequests, codeBadRequest, err.Error())
		return
	}
	s.audit(r, "package_purge", name, strconv.Itoa(len(prev.Removes))+" 个包")
	ok(w, job)
}

// handlePackageOwner 从 PID 反查包名，给概览的进程列表用。
func (s *Server) handlePackageOwner(w http.ResponseWriter, r *http.Request) {
	if !pkgSupported() {
		fail(w, http.StatusNotImplemented, codeBadRequest, pkgmgr.ErrUnsupported.Error())
		return
	}
	pid, err := strconv.Atoi(r.URL.Query().Get("pid"))
	if err != nil || pid <= 0 {
		fail(w, http.StatusBadRequest, codeBadRequest, "PID 非法")
		return
	}
	name, err := pkgmgr.Owner(pid)
	if err != nil {
		if errors.Is(err, pkgmgr.ErrNotPackaged) {
			// 不是系统包（/usr/local、源码编译、bash 脚本）：面板不该假装能卸。
			fail(w, http.StatusNotFound, codeNotFound,
				"该进程不是由系统软件包安装的（可能是源码编译或 /usr/local 下的程序），面板无法代管卸载")
			return
		}
		fail(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	res := map[string]any{"package": name}
	if why, ok := pkgmgr.ProtectedReasonOf(name); ok {
		res["protected"] = why
	}
	ok(w, res)
}

// nameList 把包名拼成一行日志；数量多时只列前 12 个，免得进度框被刷屏。
func nameList(names []string) string {
	if len(names) > 12 {
		return strings.Join(names[:12], ", ") + " 等"
	}
	return strings.Join(names, ", ")
}
