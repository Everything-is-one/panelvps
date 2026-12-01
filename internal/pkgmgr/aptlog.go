package pkgmgr

// apt 自己的历史记录：/var/log/apt/history.log。
//
// 这是唯一能回答「这个包是不是你点名要的」的数据源。dpkg.log 回答的是另一个
// 问题——「这个包什么时候出现在磁盘上」：一次 apt upgrade 顺手带进来的新包，
// 写的也是一条 install 记录，和用户主动装的一模一样。所以拿安装时间去推
// 「谁装的」，必然把升级带来的包误判成用户装的（libssl3、libsystemd-shared
// 这类库就是这样混进来的）。
//
// history.log 每笔事务长这样：
//
//	Start-Date: 2026-11-22  10:26:01
//	Commandline: apt install tigervnc-standalone-server
//	Install: tigervnc-standalone-server:amd64 (1.12.0+dfsg-8), xserver-xorg-core:amd64 (2:21.1.7-3, automatic)
//	End-Date: 2026-11-22  10:26:15
//
// Install 那一行里，带 ", automatic" 的是被连带装进来的依赖，不带的是这次事务
// 里「被标记为手动」的包——也就是命令行上点名要的那个。这正是我们要的判据。

import (
	"bufio"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// aptHistory 是从 history.log 里提取出的结论。
type aptHistory struct {
	// explicit 是「被命令行点名安装过」的包。
	explicit map[string]bool
	// since 是日志覆盖到的最早时间（unix 秒）。早于它的安装无法归因，
	// 界面要把这件事说出来，而不是默默当成系统包。
	since int64
	// found 表示读到过至少一笔事务。false 说明这台机器没有 apt 记录
	// （容器、极简系统、或日志被清空），此时无法归因，一律按系统包处理。
	found bool
}

var (
	histMu   sync.Mutex
	histVal  *aptHistory
	histRoot string
	histAt   time.Time
)

// currentHistory 返回 apt 安装记录，缓存一分钟。
func currentHistory() *aptHistory {
	histMu.Lock()
	defer histMu.Unlock()
	if histVal != nil && histRoot == installRoot && time.Since(histAt) < time.Minute {
		return histVal
	}
	h := parseAptHistory(aptHistoryFiles())
	histVal, histRoot, histAt = h, installRoot, time.Now()
	return h
}

var aptHistNameRe = regexp.MustCompile(`^history\.log(\.\d+)?(\.gz)?$`)

// aptHistoryFiles 列出 apt 的历史日志，含轮转出来的 .1 / .2.gz。
//
// Debian 默认每月轮转一次、保留 12 份，所以通常能覆盖最近一年。
func aptHistoryFiles() []string {
	paths, _ := filepath.Glob(filepath.Join(installRoot, "var/log/apt/history.log*"))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if aptHistNameRe.MatchString(filepath.Base(p)) {
			out = append(out, p)
		}
	}
	return out
}

// aptEntryRe 匹配 Install: 列表里的一项，形如
//
//	tigervnc-standalone-server:amd64 (1.12.0+dfsg-8, automatic)
//
// 包名与架构分开取，括号里是版本加可选的标记。
var aptEntryRe = regexp.MustCompile(`([a-z0-9][a-z0-9+.-]*)(?::[a-z0-9-]+)? \(([^()]*)\)`)

// parseAptHistory 解析所有历史日志文件。
func parseAptHistory(files []string) *aptHistory {
	h := &aptHistory{explicit: map[string]bool{}}
	for _, path := range files {
		scanAptHistory(path, h)
	}
	return h
}

func scanAptHistory(path string, h *aptHistory) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(f)
		if err != nil {
			return
		}
		defer zr.Close()
		r = zr
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4<<20)

	// 一笔事务的状态：命令行决定这次安装该不该算「用户要的」。
	// Start-Date 之前可能还有别的行，默认按「算」处理——宁可多认。
	scanning := true
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "Start-Date:"):
			// 每笔事务重新开始判断：上一笔的命令行不能带到这一笔上。
			scanning = true
			h.found = true
			if at := parseAptDate(strings.TrimSpace(strings.TrimPrefix(line, "Start-Date:"))); at > 0 {
				if h.since == 0 || at < h.since {
					h.since = at
				}
			}
		case strings.HasPrefix(line, "Commandline:"):
			scanning = !isMaintenanceCmd(strings.TrimPrefix(line, "Commandline:"))
		case strings.HasPrefix(line, "Install:"):
			if !scanning {
				continue
			}
			collectExplicit(strings.TrimPrefix(line, "Install:"), h.explicit)
		case strings.HasPrefix(line, "End-Date:"):
			scanning = true
		}
	}
}

// isMaintenanceCmd 判断这笔事务是不是系统的自动维护，而不是用户动手。
//
// unattended-upgrades 会自己装安全更新，连带进来的新包不该算「你装的」。
// 装系统时的 tasksel 走的是另一个路径（divert 到 install 脚本），一般不会
// 出现在 history.log 里；真出现了也拦不住，这是有意的取舍——多认几个，
// 比漏认用户自己装的好。
func isMaintenanceCmd(cmdline string) bool {
	return strings.Contains(strings.ToLower(cmdline), "unattended-upgrade")
}

// collectExplicit 从 Install 列表里挑出「没被标 automatic」的包。
func collectExplicit(list string, dst map[string]bool) {
	for _, m := range aptEntryRe.FindAllStringSubmatch(list, -1) {
		name, flags := m[1], strings.ToLower(m[2])
		// 括号里是 "版本" 或 "版本, automatic"。后者是连带装进来的依赖。
		if strings.Contains(flags, "automatic") {
			continue
		}
		if pkgRe.MatchString(name) {
			dst[name] = true
		}
	}
}

// parseAptDate 解析 Start-Date 的时间。格式是 "2026-11-22  10:26:01"（日与
// 时之间两个空格），也见过单空格的，两种都认。
func parseAptDate(s string) int64 {
	s = strings.Join(strings.Fields(s), " ")
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.Unix()
		}
	}
	return 0
}
