package pkgmgr

// 「哪些是我装的」这个问题的最终答案，以及前面绕过的四段弯路。
//
// 判据的顺序是：先看硬结构（删了会炸吗），再看时间（面板装进这台机器之前
// 还是之后）。时间分界由 baseline.go 从文件系统的 btime 取，是事实不是推断。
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
// v0.4.18 干脆放弃归因，只摆「可卸载性 + 装于哪天」——结果一台只装了 xray 和
// vnc 的机器上，「可独立卸载」里躺着 67 个系统工具（vim、tcpdump、cloud-init、
// os-prober、wget…）。它们确实能被单独卸掉，但**没有一个是用户装的**。
//
// v0.4.19 起多一个参照物：**面板自己是什么时候装进来的**。面板落地之前磁盘上
// 的一切都来自镜像，不管你当时在不在场。这个时刻写在各安装产物的 btime 里，
// 由文件系统记录，不需要从 apt 日志里猜。于是三档：
//
//	post     面板装好之后新增的包——这才是「你装的」
//	pre      面板装好之前就在的包——镜像自带，不是你装的
//	unknown  日志已轮转、查不到首次安装时间——同样不算你的（没有证据就没有）
//
// 「能不能卸」和「是不是你的」在这版彻底分开：pre 的包（比如镜像自带的
// TigerVNC 桌面）仍然给卸载入口，用户当初要的就是卸掉它——只是必须让他看清
// 这个包在面板之前就存在。禁卸只由硬闸决定：Essential / required / important /
// 当前内核 / 硬黑名单 / 库文件。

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
	// KindFree 面板装好之后新增的普通软件。
	KindFree Kind = "free"
	// KindDep 面板装好之后由 apt 作为依赖带进来的包。可以卸，但通常随主包清理。
	KindDep Kind = "dep"
	// KindSystem 面板安装前就在的系统组件，或命中硬闸的包。
	KindSystem Kind = "system"
)

// Era 是一个包相对于面板安装时刻的位置。
type Era string

const (
	// EraPost 面板装好之后才出现的包。
	EraPost Era = "post"
	// EraPre 面板装好之前就在磁盘上的包：镜像构建的产物。
	EraPre Era = "pre"
	// EraUnknown 日志里查不到首次安装时间（已轮转），按「不是你的」处理。
	EraUnknown Era = "unknown"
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

// eraOf 判断包出现在基线之前还是之后。base 为 0（探不到面板安装时间）时
// 一律 unknown：没有证据，就不算用户装的。
func eraOf(installedAt, base int64) Era {
	if installedAt <= 0 || base <= 0 {
		return EraUnknown
	}
	if installedAt < base {
		return EraPre
	}
	return EraPost
}

// applyClass 给一个包定性。kernel 是当前内核版本，base 是面板安装时刻。
func applyClass(p Package, auto bool, kernel string, base int64) Package {
	p.Manual = !auto
	p.Era = eraOf(p.InstalledAt, base)

	// 硬性不可卸：Essential / required / important / 黑名单 / 当前内核。
	// 这一档和时间无关——面板之后装的内核照样不能从跑着的系统里删掉。
	if why := protectedReason(p, kernel); why != "" {
		p.Kind = KindSystem
		p.Protected = why
		p.Removable = false
		return p
	}
	if isLibrarySection(p.Section) {
		p.Kind = KindSystem
		p.Protected = "库文件（" + p.Section + "），由依赖它的程序带进来，不单独卸载"
		p.Removable = false
		return p
	}
	// 面板安装前就在的包：不是你装的，但仍然是「能卸的」——镜像自带的
	// TigerVNC、XFCE 正是用户要卸的东西。界面上降级处理，闸门放行。
	if p.Era != EraPost {
		p.Kind = KindSystem
		p.Removable = true
		return p
	}
	p.Removable = true
	if auto {
		p.Kind = KindDep
		return p
	}
	p.Kind = KindFree
	return p
}

// classifyByName 按包名查分类，供 Preview / Purge 做最后一道闸。
//
// 前端已经把硬闸的包灰化了，但 API 是独立入口：直接 POST 一个包名过来，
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
	return applyClass(p, readAutoInstalled()[name], runningKernel(), DetectBaseline().At), true
}

var (
	timesMu   sync.Mutex
	timesVal  map[string]int64
	timesRoot string
	timesAt   time.Time
)

// installTimes 返回「包名 → 首次安装时间（unix 秒）」。
//
// 这个时间现在参与判定：和面板安装时刻一比，就能分出「面板之后你装的」
// 和「镜像自带的」。取每个包最早的那笔 install 记录——后来升级留下的
// install/upgrade 记录不能把它的出生时间往后挪。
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
