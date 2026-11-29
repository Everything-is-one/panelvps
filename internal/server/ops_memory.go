package server

import (
	"fmt"
	"net/http"
)

// handleMemoryState 返回「能不能清 + 现在什么状况」。
//
// 与磁盘垃圾不同，内存清理是同步且瞬时完成的（有脏页时要等 sync），
// 没有可遍历的目录，也就不需要异步任务与进度轮询。
func (s *Server) handleMemoryState(w http.ResponseWriter, r *http.Request) {
	if s.memClean == nil {
		fail(w, http.StatusServiceUnavailable, codeInternalError, "内存清理模块不可用")
		return
	}
	ok(w, s.memClean.State())
}

// handleMemoryClean 丢弃可回收的页缓存与 slab。
//
// 它不碰任何数据：丢的是内核随时能重建的缓存，没有路径、没有文件，
// 所以不需要白名单。但仍然要 confirm=CLEAN，与日志清理、垃圾清理保持
// 同一套约定——误点一次按钮不会直接触发一次全机 sync。
//
// 请求里的 level 可选：1 页缓存、2 可回收 slab、3 两者（默认）。
func (s *Server) handleMemoryClean(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Level   int    `json:"level"`
		Confirm string `json:"confirm"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.Confirm != "CLEAN" {
		fail(w, http.StatusBadRequest, codeBadRequest, "需要提交 confirm=CLEAN 才能清理")
		return
	}
	if s.memClean == nil {
		fail(w, http.StatusServiceUnavailable, codeInternalError, "内存清理模块不可用")
		return
	}
	res, err := s.memClean.Drop(req.Level)
	if err != nil {
		fail(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	s.audit(r, "memory_clean", fmt.Sprintf("level=%d", res.Level),
		fmt.Sprintf("缓存减少 %s，可用内存 +%s", humanBytes(int64(res.Cached)), humanBytes(int64(res.Freed))))
	ok(w, res)
}
