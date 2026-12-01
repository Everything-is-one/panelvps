package pkgmgr

// 「面板装进这台机器」的时刻，是这张表唯一可靠的时间分界。
//
// 前面三版判据（apt 手动标记、首个安装簇、history.log 点名）都想从「包的安装
// 记录」里读出「谁装的」，全部失败在同一个点上：镜像构建脚本和真人敲的 apt
// 命令在日志里长得一模一样。但换个参照物就有了确定答案——**面板自己什么时候
// 落地的**。面板落地之前磁盘上的一切，都来自镜像，不是你装的；这个时刻由
// 文件系统记录，不需要推断。
//
// 探针挑的是「安装时创建、之后不再重写」的东西，按稳定性排：
//
//	数据目录   mkdir -p 建的，升级不动它，btime 一直是首次安装
//	配置文件   install.sh 只在缺失时写入，升级不覆盖
//	服务单元   升级会重装（install 会 unlink 后重建），btime 会前移
//	程序文件   每次升级都被替换，只能作最后兜底
//
// 取最早的那个：越早越接近第一次安装。

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Baseline 是面板安装时刻。
type Baseline struct {
	// At 是 unix 秒；0 表示一个探针都读不到。
	At int64 `json:"at"`
	// Source 是取到的那个探针，界面上要写出来让人能核对。
	Source string `json:"source"`
}

type baselineProbe struct {
	path  string
	label string
}

func baselineProbes() []baselineProbe {
	probes := []baselineProbe{
		{"/opt/panelvps/data", "数据目录"},
		{"/opt/panelvps/conf/panel.yaml", "配置文件"},
		{"/etc/systemd/system/panelvps.service", "服务单元"},
		{"/opt/panelvps/bin/panelvps", "程序文件"},
	}
	// 装在别的前缀下时（install.sh 的 PREFIX 可改），用程序自身位置补探针。
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		probes = append(probes,
			baselineProbe{filepath.Dir(exe), "程序目录"},
			baselineProbe{exe, "程序文件"},
		)
	}
	return probes
}

var (
	baseMu   sync.Mutex
	baseVal  Baseline
	baseAt   time.Time
	baseDone bool
)

// DetectBaseline 找出面板落地的时刻。探针的 btime 不会变，结果缓存十分钟
// ——每次刷新包列表都 fork 六个 stat 没有意义。
func DetectBaseline() Baseline {
	baseMu.Lock()
	defer baseMu.Unlock()
	if baseDone && time.Since(baseAt) < 10*time.Minute {
		return baseVal
	}
	var best Baseline
	now := time.Now().Unix()
	for _, p := range baselineProbes() {
		at, ok := fileTime(p.path)
		if !ok || at <= 0 || at > now+60 {
			continue
		}
		if best.At == 0 || at < best.At {
			best = Baseline{At: at, Source: p.label}
		}
	}
	baseVal, baseAt, baseDone = best, time.Now(), true
	return best
}

// fileTime 取文件的创建时间；文件系统不提供 btime 时退回 mtime。
func fileTime(path string) (int64, bool) {
	// %w = birth time（不可用时输出 "-"），%Y = mtime 的 unix 秒。
	out, err := exec.Command("stat", "-c", "%w\t%Y", path).Output()
	if err != nil {
		return 0, false
	}
	return parseStatOutput(string(out))
}

// parseStatOutput 解析 `stat -c "%w\t%Y"` 的两列输出。
func parseStatOutput(out string) (int64, bool) {
	f := strings.Split(strings.TrimRight(out, "\n"), "\t")
	if len(f) < 2 {
		return 0, false
	}
	if bt := strings.TrimSpace(f[0]); bt != "" && bt != "-" {
		// 形如 2026-11-28 21:03:41.123456789 +0800：前 19 个字节就是本地时间，
		// 小数秒和时区对「哪一天之前」没有影响。
		if len(bt) >= 19 {
			if t, err := time.ParseInLocation("2006-01-02 15:04:05", bt[:19], time.Local); err == nil {
				return t.Unix(), true
			}
		}
	}
	// btime 不可用（tmpfs、老文件系统、部分网络盘）：mtime 至少是个上界。
	if ts, err := strconv.ParseInt(strings.TrimSpace(f[1]), 10, 64); err == nil && ts > 0 {
		return ts, true
	}
	return 0, false
}
