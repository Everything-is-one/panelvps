package pkgmgr

// 「哪些能卸」这件事的分层。
//
// 这里曾经想回答的是另一个问题——「哪些是你装的」。为它绕了三次弯路，都记在
// 下面，免得下次又绕回去：
//
// v0.4.15 拿 apt 的手动标记判「用户装的」（/var/lib/apt/extended_states 里
// Auto-Installed: 0）。错在 debootstrap 用 dpkg 直接解包基础系统、不走 apt，
// 那些包在该文件里根本没有记录，于是 bash / coreutils / perl-base 全被算成
// 「手动安装」——apt-mark showmanual 在一台干净的机器上常态输出 100 多个包，
// 也是这个原因：它表示「不会被 autoremove 删掉」，不是「用户装的」。
//
// v0.4.16 换成安装时间：拿 /var/log/dpkg.log 里首个 install 簇当「装机时段」。
// 这个更糟——它把「包什么时候出现在磁盘上」当成了「谁要的」。一次 apt upgrade
// 顺手带进来的新包（libssl3、libsystemd-shared 这类库）写的也是 install 记录，
// 和用户主动装的一模一样；而且装机分几个阶段，簇尾常常落在装机中途。
//
// v0.4.17 换成 apt 自己的历史记录 /var/log/apt/history.log：Install: 那一行里
// 不带 ", automatic" 的，就是这笔事务里被命令行点名的包。判据在单机上没错，
// 错在**「被点名的」不等于「你点的名」**。VPS 镜像构建时 apt 就是这么跑的
// （fai / debootstrap / pkgsel），记录随镜像一起带到新机器上，命令行和你自己
// 敲的一模一样：
//
//	Commandline: apt-get -y install intel-microcode locales vim wget cloud-init ...
//
// 于是一台「只装了 xray 和 vnc」的机器，列表里冒出四百多个「你装的」包。
// 日志里没有任何字段能区分「镜像构建脚本」和「真人」——这不是判据没调好，
// 是这个数据源根本不支持这个问题。
//
// 所以 v0.4.18 起面板不再猜归属，只回答两个答得出来的问题：
//
//	1. 这个包能不能卸——结构上的事实：它承担系统职能吗、是不是库。
//	2. 它什么时候来的——dpkg 日志里的首次安装时间，摆出来让人自己看。
//
// 「我装了什么」交给软件商店的「已安装」：那是清单交叉比对，不靠推断。

import (
	"bufio"
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Kind 是一个包在「能不能卸」问题上的分类。
type Kind string

const (
	// KindFree 不承担系统职能的普通软件，可以单独卸掉。
	KindFree Kind = "free"
	// KindDep 被 apt 标记为自动安装的依赖。可以卸，但通常随主包一起清理，
	// 单独删它一般没有意义——真删了，apt 会连带删掉依赖它的软件，预览里看得到。
	KindDep Kind = "dep"
	// KindSystem 系统组件：Essential / required / important / 硬黑名单 / 当前
	// 内核 / 库文件。一律不给卸载入口。
	KindSystem Kind = "system"
)

// isLibrarySection 判断这个包是不是库文件。
//
// 库在概念上就不可能是「能单独卸的软件」：它一定是被某个程序依赖着才存在。
// 即使某人真的 `apt install libssl3`，面板也不该给他一个卸载按钮——
// 卸掉之后某个程序会安静地起不来，而不是报错。
func isLibrarySection(section string) bool {
	s := strings.ToLower(strings.TrimSpace(section))
	return s == "libs" || s == "oldlibs" || s == "libdevel"
}

// applyClass 给一个包定性。kernel 是当前内核版本，用于识别「正在跑的内核」。
func applyClass(p Package, auto bool, kernel string) Package {
	p.Manual = !auto

	// 硬性不可卸：Essential / required / important / 黑名单 / 当前内核。
	if why := protectedReason(p, kernel); why != "" {
		p.Kind = KindSystem
		p.Protected = why
		return p
	}
	if isLibrarySection(p.Section) {
		p.Kind = KindSystem
		p.Protected = "库文件（" + p.Section + "），由依赖它的程序带进来，不单独卸载"
		return p
	}
	if auto {
		p.Kind = KindDep
		return p
	}
	p.Kind = KindFree
	return p
}

// classifyByName 按包名查分类，供 Preview / Purge 做最后一道闸。
//
// 前端已经把系统包灰化了，但 API 是独立入口：直接 POST 一个包名过来，
// 不能因为「界面上没有按钮」就放行。所以服务端在真正动手前还要自己判一次。
func classifyByName(name string) (Package, bool) {
	out, err := exec.Command("dpkg-query", "-W", "-f",
		"${Priority}\t${Status}\t${Essential}\t${Section}", name).Output()
	if err != nil {
		return Package{}, false
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\t")
	if len(f) < 4 || !strings.Contains(f[1], "install ok installed") {
		return Package{}, false
	}
	p := Package{
		Name:        name,
		Priority:    strings.TrimSpace(f[0]),
		Essential:   strings.TrimSpace(f[2]) == "yes",
		Section:     strings.TrimSpace(f[3]),
		InstalledAt: installTimes()[name],
	}
	return applyClass(p, readAutoInstalled()[name], runningKernel()), true
}

var (
	timesMu   sync.Mutex
	timesVal  map[string]int64
	timesRoot string
	timesAt   time.Time
)

// installTimes 返回「包名 → 首次安装时间（unix 秒）」。
//
// 只用于界面上的「装于 X」——让人能自己核对时间线。它**不参与**判定：
// 时间说明包什么时候落到磁盘上，说明不了是谁要的。但它本身是个事实，
// 而且很有用：一台机器上四百个包挤在同一天，那天的含义不言自明。
func installTimes() map[string]int64 {
	timesMu.Lock()
	defer timesMu.Unlock()
	if timesVal != nil && timesRoot == installRoot && time.Since(timesAt) < time.Minute {
		return timesVal
	}
	m := map[string]int64{}
	for _, path := range dpkgLogFiles() {
		scanDpkgLog(path, func(at int64, name string) {
			if old, ok := m[name]; !ok || at < old {
				m[name] = at
			}
		})
	}
	timesVal, timesRoot, timesAt = m, installRoot, time.Now()
	return m
}

var dpkgLogNameRe = regexp.MustCompile(`^dpkg\.log(\.\d+)?(\.gz)?$`)

// dpkgLogFiles 列出 dpkg 的日志文件，含轮转出来的 .1 / .2.gz。
func dpkgLogFiles() []string {
	paths, _ := filepath.Glob(filepath.Join(installRoot, "var/log/dpkg.log*"))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if dpkgLogNameRe.MatchString(filepath.Base(p)) {
			out = append(out, p)
		}
	}
	return out
}

func scanDpkgLog(path string, fn func(at int64, name string)) {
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
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		if at, name, ok := parseDpkgInstallLine(sc.Text()); ok {
			fn(at, name)
		}
	}
}

// 形如：2026-11-22 10:11:12 install libc6:amd64 <none> 2.36-9+deb12u4
var dpkgInstallRe = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}) install (\S+)`)

func parseDpkgInstallLine(line string) (int64, string, bool) {
	m := dpkgInstallRe.FindStringSubmatch(line)
	if m == nil {
		return 0, "", false
	}
	// dpkg.log 写的是本地时间，按本地时区解析才能和「现在」比较。
	t, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], time.Local)
	if err != nil {
		return 0, "", false
	}
	name := m[2]
	if i := strings.Index(name, ":"); i > 0 {
		name = name[:i] // 去掉 :amd64 这类架构后缀
	}
	if !pkgRe.MatchString(name) {
		return 0, "", false
	}
	return t.Unix(), name, true
}
