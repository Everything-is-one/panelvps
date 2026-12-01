package pkgmgr

// 「谁装的」这件事的分层。
//
// v0.4.15 之前只有 Manual 一个开关，而它是错的：Manual 来自
// /var/lib/apt/extended_states，装机时 debootstrap 用 dpkg 直接解包基础系统、
// 不经过 apt，于是 bash / coreutils / perl-base 这些包在该文件里根本没有记录，
// 全被判成「手动安装」。真机上 apt-mark showmanual 常态输出 100+ 个包，同一个
// 原因——它表示「不会被 autoremove 删掉」，不是「用户装的」。
//
// 所以这里换一个判据：安装时间。/var/log/dpkg.log 每条 install 记录都带时间戳，
// 装机时那几百个基础包会集中在一两分钟内，之后用户装的东西天然隔开。
// 基线（Baseline）就是那个「装机时段」的结束点。

import (
	"bufio"
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kind 是一个包在「谁装的」问题上的分类。
type Kind string

const (
	// KindApp 用户自己在装机之后装的，默认唯一可卸载的一类。
	KindApp Kind = "app"
	// KindSystem 系统自带或系统必需：装机时就在，一律不给卸。
	KindSystem Kind = "system"
	// KindDep 作为别人的依赖被自动装进来的，跟着主包走，不单独卸。
	KindDep Kind = "dep"
)

// Baseline 是「系统装好的时刻」的推断结果。
//
// At 为 0 表示判不出来（日志被 logrotate 清掉、容器里没有日志、或与系统
// 创建时间对不上）。这时所有包都按系统包处理——宁可少一个可卸的包，
// 也不让一个可能删坏系统的操作漏过去。
type Baseline struct {
	At    int64  `json:"at"`
	Basis string `json:"basis"` // dpkg-log | unknown
	Note  string `json:"note"`  // 直接给前端显示的一句话，不用它自己拼
}

// 基线判定参数。
const (
	// clusterGap 第一簇内相邻两条记录的允许间隔。装机时 apt/dpkg 是连续跑的，
	// 两条之间不会隔上五分钟；隔开了就是另一件事（用户后来装的）。
	clusterGap = 300
	// minCluster 一簇至少要有这么多条记录才算「装机时段」。正常 Debian 装机
	// 有几百条 install，只剩十几条说明日志被清过，这时把第一簇当装机时刻
	// 会把用户后来批量安装的包误判成系统包。
	minCluster = 50
	// birthTolerance 基线允许落后系统创建时间多久。超过说明日志不覆盖装机时刻。
	birthTolerance = 14 * 24 * 3600
)

var (
	baseMu   sync.Mutex
	baseVal  Baseline
	baseRoot string
	baseAt   time.Time
	// basePinned 为 true 表示这个基线来自数据库（算过一次就固化），
	// 不再因为日志轮转或时间流逝重算。
	basePinned bool
)

// CurrentBaseline 返回装机基线。未设置时自己检测一次，结果缓存一分钟。
func CurrentBaseline() Baseline {
	baseMu.Lock()
	defer baseMu.Unlock()
	if basePinned && baseVal.At > 0 {
		return baseVal
	}
	if baseRoot == installRoot && baseVal.Basis != "" && time.Since(baseAt) < time.Minute {
		return baseVal
	}
	b := detectBaseline()
	baseVal, baseRoot, baseAt = b, installRoot, time.Now()
	return b
}

// SetBaseline 注入一个外部算好的基线（服务端从 settings 表读出来时用）。
//
// At 大于 0 的基线会被固化：它是装机那一刻的事实，不会因为日志被清理而改变。
func SetBaseline(b Baseline) {
	baseMu.Lock()
	defer baseMu.Unlock()
	baseVal, baseRoot, baseAt = b, installRoot, time.Now()
	basePinned = b.At > 0
}

// detectBaseline 从 dpkg.log 推断装机时段。
func detectBaseline() Baseline {
	times := installTimes()
	if len(times) == 0 {
		return Baseline{Basis: "unknown", Note: "读不到安装日志（/var/log/dpkg.log 不存在或已被清理），无法区分系统包与后装的软件"}
	}
	vals := make([]int64, 0, len(times))
	for _, t := range times {
		vals = append(vals, t)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })

	end, n := vals[0], 1
	for i := 1; i < len(vals); i++ {
		if vals[i]-end > clusterGap {
			break
		}
		end = vals[i]
		n++
	}
	if n < minCluster {
		return Baseline{Basis: "unknown",
			Note: "安装日志只剩 " + strconv.Itoa(len(vals)) + " 条记录，不足以判断装机时刻"}
	}
	// 交叉验证：日志最早的一簇若离系统创建时间太远，说明这段日志并不覆盖
	// 装机时刻（机器装了很久，日志只留下最近几个月），不能当基线用。
	if birth := systemBirth(); birth > 0 {
		if end < birth-clusterGap || end > birth+birthTolerance {
			return Baseline{Basis: "unknown", Note: "安装日志的起始时间与系统创建时间对不上，判定不可信"}
		}
	}
	return BaselineAt(end)
}

// BaselineAt 用已知时刻构造基线。从 settings 表恢复持久化值时也走这里，
// 保证「刚算出来的」和「几个月后读回来的」文案完全一致。
func BaselineAt(at int64) Baseline {
	return Baseline{
		At:    at,
		Basis: "dpkg-log",
		Note: "装机时段截至 " + time.Unix(at, 0).Format("2006-01-02 15:04") +
			"，之后安装的才算「自己装的」",
	}
}

var (
	timesMu   sync.Mutex
	timesVal  map[string]int64
	timesRoot string
	timesAt   time.Time
)

// installTimes 返回「包名 → 首次安装时间（unix 秒）」。
//
// 取的是 install 记录而不是最后一次，所以后续 apt upgrade 不会把系统包的时间
// 往后推（升级记的是 upgrade，卸载重装才是 install）。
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

// systemBirth 取系统创建时间，用来验证基线是否可信。
//
// machine-id 是 systemd 首次启动生成的，装机之后不再改动；hostname 同理。
// 优先用 birth time（%W），文件系统不支持时退回 ctime（%Z）。
func systemBirth() int64 {
	var best int64
	for _, rel := range []string{"etc/machine-id", "etc/hostname"} {
		p := filepath.Join(installRoot, rel)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		out, err := exec.Command("stat", "-c", "%W %Z", p).Output()
		if err != nil {
			continue
		}
		f := strings.Fields(string(out))
		if len(f) < 2 {
			continue
		}
		var t int64
		if birth, err := strconv.ParseInt(f[0], 10, 64); err == nil && birth > 0 {
			t = birth
		} else if ctime, err := strconv.ParseInt(f[1], 10, 64); err == nil {
			t = ctime
		}
		if t > 0 && (best == 0 || t < best) {
			best = t
		}
	}
	return best
}

// applyClass 给一个包定性。kernel 是当前内核版本，用于识别「正在跑的内核」。
func applyClass(p Package, auto bool, kernel string, base Baseline) Package {
	p.Manual = !auto

	// 硬性不可卸：Essential / required / important / 黑名单 / 当前内核。
	if why := protectedReason(p, kernel); why != "" {
		p.Kind = KindSystem
		p.Protected = why
		return p
	}
	// 判不出装机时刻：一律按系统包处理（保守）。
	// 这时候 UI 会显示「安装时间不可考」，用户知道该去 SSH。
	if base.At <= 0 {
		p.Kind = KindSystem
		p.Protected = "无法判定安装时间，按系统包处理"
		return p
	}
	// 没有安装记录（早于日志覆盖范围）或早于基线：装机时就在。
	if p.InstalledAt <= 0 || p.InstalledAt <= base.At {
		p.Kind = KindSystem
		p.Protected = "系统自带（装机时安装）"
		return p
	}
	// 之后的自动安装：是某个主包带进来的依赖，跟着主包走。
	if auto {
		p.Kind = KindDep
		p.Protected = "自动依赖，随主包一起清理"
		return p
	}
	p.Kind = KindApp
	return p
}

// classifyByName 按包名查分类，供 Preview / Purge 做最后一道闸。
//
// 前端已经把系统包灰化了，但 API 是独立入口：直接 POST 一个包名过来，
// 不能因为「界面上没有按钮」就放行。所以服务端在真正动手前还要自己判一次。
func classifyByName(name string) (Package, bool) {
	out, err := exec.Command("dpkg-query", "-W", "-f",
		"${Priority}\t${Status}\t${Essential}", name).Output()
	if err != nil {
		return Package{}, false
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\t")
	if len(f) < 3 || !strings.Contains(f[1], "install ok installed") {
		return Package{}, false
	}
	p := Package{
		Name:        name,
		Priority:    strings.TrimSpace(f[0]),
		Essential:   strings.TrimSpace(f[2]) == "yes",
		InstalledAt: installTimes()[name],
	}
	return applyClass(p, readAutoInstalled()[name], runningKernel(), CurrentBaseline()), true
}
