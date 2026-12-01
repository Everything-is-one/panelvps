package pkgmgr

// 「谁装的」这件事的分层。
//
// 走过的弯路记在这里，免得下次又绕回去：
//
// v0.4.15 用 Manual = !auto（读 /var/lib/apt/extended_states）判「用户装的」。
// 错在装机时 debootstrap 用 dpkg 直接解包基础系统、不走 apt，那些包在该文件里
// 根本没有记录，于是 bash / coreutils / perl-base 全被判成「手动安装」——
// 真机上 apt-mark showmanual 常态输出 100+ 个包也是这个原因：它表示「不会被
// autoremove 删掉」，不是「用户装的」。
//
// v0.4.16 换成安装时间：拿 /var/log/dpkg.log 里首个 install 簇当「装机时段」，
// 之后装的算用户装的。这个更糟——它把「包什么时候出现在磁盘上」当成了
// 「谁要的」。一次 apt upgrade 顺手带进来的新包（libssl3、libsystemd-shared、
// libgnutls30 这类库）写的也是 install 记录，和用户主动装的一模一样；而且
// 装机分几个阶段，簇尾常常落在装机中途，后面那半天装的东西全被认成用户的。
//
// 现在的判据只认一个事实：apt 的历史记录里，有没有一笔事务把你这个包
// 「点名」装上。见 aptlog.go。
//
// 默认方向也随之反转：**没有确凿证据就是系统包**。误判成系统包只是少一个
// 可卸的入口；误判成用户装的，代价是一台起不来的机器。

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

// Kind 是一个包在「谁装的」问题上的分类。
type Kind string

const (
	// KindApp 有证据表明是用户主动安装的，默认唯一可卸载的一类。
	KindApp Kind = "app"
	// KindSystem 系统自带、系统必需，或无法归因：一律不给卸。
	KindSystem Kind = "system"
	// KindDep 作为别人的依赖被自动装进来的，跟着主包走，不单独卸。
	KindDep Kind = "dep"
)

// Origin 说明「我装的」这一类是怎么判出来的，给界面展示依据用。
type Origin struct {
	// Known 为 false 表示读不到 apt 记录，此时所有包都按系统包处理。
	Known bool `json:"known"`
	// Basis 是判据来源：apt-history | unknown。
	Basis string `json:"basis"`
	// Since 是 apt 记录覆盖到的最早时间；早于它的安装无法归因。
	Since int64 `json:"since,omitempty"`
	// Explicit 是被点名安装过的包数量，用于界面上的「依据」说明。
	Explicit int `json:"explicit"`
	// Note 是直接给前端显示的一句话，前端不用自己拼。
	Note string `json:"note"`
}

// CurrentOrigin 返回当前机器的归因依据。
func CurrentOrigin() Origin {
	h := currentHistory()
	if h == nil || !h.found {
		return Origin{
			Basis: "unknown",
			Note:  "读不到 apt 的安装记录（/var/log/apt/history.log 不存在或已清空）",
		}
	}
	note := "依据 apt 安装记录：只把「记录里被点名安装、且不是库文件」的包算作你装的"
	if h.since > 0 {
		note += "；记录覆盖自 " + time.Unix(h.since, 0).Format("2006-01-02") +
			" 起，更早安装的包无法归因"
	}
	return Origin{
		Known:    true,
		Basis:    "apt-history",
		Since:    h.since,
		Explicit: len(h.explicit),
		Note:     note,
	}
}

// isLibrarySection 判断这个包是不是库文件。
//
// 库在概念上就不可能是「你装的软件」：它一定是被某个程序依赖着才存在。
// 即使某人真的 `apt install libssl3`，面板也不该给他一个卸载按钮。
func isLibrarySection(section string) bool {
	s := strings.ToLower(strings.TrimSpace(section))
	return s == "libs" || s == "oldlibs" || s == "libdevel"
}

// applyClass 给一个包定性。kernel 是当前内核版本，用于识别「正在跑的内核」。
func applyClass(p Package, auto bool, kernel string, h *aptHistory) Package {
	p.Manual = !auto

	// 硬性不可卸：Essential / required / important / 黑名单 / 当前内核。
	// 这一层与「谁装的」无关，任何情况下都先拦。
	if why := protectedReason(p, kernel); why != "" {
		p.Kind = KindSystem
		p.Protected = why
		return p
	}
	// 没有 apt 记录就没有任何归因依据。全部按系统包处理，界面会说明原因。
	if h == nil || !h.found {
		p.Kind = KindSystem
		p.Protected = "无法判定安装来源（这台机器没有 apt 安装记录）"
		return p
	}
	if h.explicit[p.Name] {
		// 点名装过一个库文件，仍不给卸载入口：它一定是被谁依赖着的。
		if isLibrarySection(p.Section) {
			p.Kind = KindSystem
			p.Protected = "库文件（" + p.Section + "），不提供卸载入口"
			return p
		}
		p.Kind = KindApp
		return p
	}
	if auto {
		p.Kind = KindDep
		p.Protected = "自动依赖，随主包一起清理"
		return p
	}
	p.Kind = KindSystem
	// 早于日志覆盖范围的包连「有没有被点名」都查不到，理由要说准，
	// 别让用户以为面板查过了。
	if h.since > 0 && p.InstalledAt > 0 && p.InstalledAt < h.since {
		p.Protected = "安装于 " + time.Unix(p.InstalledAt, 0).Format("2006-01-02") +
			"，早于 apt 记录覆盖范围，无法归因"
		return p
	}
	p.Protected = "系统自带（apt 记录里没有你主动安装的请求）"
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
	return applyClass(p, readAutoInstalled()[name], runningKernel(), currentHistory()), true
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
// 时间说明包什么时候落到磁盘上，说明不了是谁要的。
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
