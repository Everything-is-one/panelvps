// Package pkgmgr 让面板能卸载「不是商店装的」软件。
//
// 软件商店只能卸它自己清单里的 12 个软件；用户用 SSH 装的 TigerVNC、
// XFCE 桌面、编译的二进制都不在清单里，面板上是看不到也卸不掉的。
// 这个包直接读 dpkg 的真实包库，补齐那一层。
//
// 三条硬约束，缺一条都不该上线：
//
//  1. 删之前必须能说清「会连带删掉什么」。apt 的依赖是反的——卸 tigervnc
//     会带走 xorg、xfce4 一大串，只看包名根本想不到。所以一律先跑
//     apt-get -s（模拟），把清单摊给用户看。
//  2. 系统必需包一律拒绝。dpkg 的 Priority 已经标了 required/important，
//     再叠一层显式黑名单挡住 ssh / 包管理器 / 内核这类「删了就再也连不上」的。
//  3. 模拟结果里一旦出现必需包，整单拦下。用户想删 A，apt 决定连带删 systemd
//     —— 这种时候不该「尽力而为」，而是一步都不走。
package pkgmgr

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// ErrUnsupported 表示当前平台没有 dpkg/apt。
var ErrUnsupported = errors.New("包管理仅在 Debian/Ubuntu 服务器上可用")

// ErrNotPackaged 表示这个文件不是由系统包安装的（源码编译、/usr/local、脚本）。
var ErrNotPackaged = errors.New("该进程不是由系统包安装的")

// Package 是一个已安装的系统包。
type Package struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Summary  string `json:"summary"`
	SizeKB   int64  `json:"size_kb"`
	Priority string `json:"priority"`
	// Essential 是 dpkg 的硬字段（Essential: yes）。这类包卸载时 apt 自己
	// 都会要求额外确认，面板直接不给入口。
	Essential bool `json:"essential,omitempty"`
	// InstalledAt 是该包首次出现在磁盘上的时间（unix 秒，0 表示日志里查不到）。
	// 它和面板安装时刻一比，就是「你装的」与「镜像自带的」的分界。
	InstalledAt int64 `json:"installed_at,omitempty"`
	// Section 是 dpkg 的软件分类（libs / admin / editors…）。库文件永远不会
	// 被算作「你装的」，见 isLibrarySection。
	Section string `json:"section,omitempty"`
	// Era 表示这个包出现在面板安装时刻之前还是之后：post（面板装好后新增，
	// 即「你装的」）/ pre（镜像自带）/ unknown（日志已轮转，无证据）。
	Era Era `json:"era"`
	// Kind 是「能不能卸」：free（面板后新增的普通软件）/ dep（面板后新增的
	// 自动依赖）/ system（面板之前就在，或命中硬闸）。三档都可卸，硬闸除外。
	Kind Kind `json:"kind"`
	// Removable 是服务端闸门的最终结论：false 表示命中硬闸（Essential、
	// required、当前内核、黑名单、库文件），接口也会拒。Kind 只影响展示。
	Removable bool `json:"removable"`
	// Manual 表示 apt 没有把它标成自动安装。注意它并不等于「用户装的」：
	// 装机时 debootstrap 直接用 dpkg 解包、不走 apt，那些基础包同样没有
	// auto 标记。判定只看 Kind。
	Manual bool `json:"manual"`
	// Protected 非空时禁止卸载，内容是原因。
	Protected string `json:"protected,omitempty"`
	// Running 表示此刻有进程正从这个包的可执行文件跑着。这是列表里唯一
	// 不靠推断的信号：进程在 /proc 里摆着，不存在「谁装的」那种歧义。
	Running bool `json:"running,omitempty"`
}

// PurgePreview 是一次卸载模拟的结果。
type PurgePreview struct {
	Package string `json:"package"`
	// Removes 是「一起会被删掉」的全部包（含自己）。
	Removes []string `json:"removes"`
	// FreedKB 是模拟里报的磁盘释放量。
	FreedKB int64 `json:"freed_kb"`
	// Blocked 非空表示这次卸载被拦下，内容是原因。
	Blocked string `json:"blocked,omitempty"`
	// Protected 是 Removes 里命中的受保护包，用于把拦截理由说具体。
	Protected []string `json:"protected,omitempty"`
}

var pkgRe = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{0,80}$`)

// hardProtected 是「删了就出事」的包，按包名硬挡。
//
// dpkg 的 Priority 只覆盖了一部分（openssh-server 是 optional），但删掉它
// 用户就再也登不上机器了。所以显式列一遍，并且理由要写给人看。
var hardProtected = map[string]string{
	"systemd":           "init 系统",
	"systemd-sysv":      "init 系统",
	"sysvinit-core":     "init 系统",
	"init":              "init 系统",
	"dpkg":              "包管理器",
	"apt":               "包管理器",
	"libc6":             "C 运行库",
	"libc-bin":          "C 运行库",
	"bash":              "登录 shell",
	"coreutils":         "基础命令",
	"util-linux":        "基础命令",
	"openssh-server":    "SSH 登录",
	"openssh-client":    "SSH 客户端",
	"sudo":              "提权",
	"passwd":            "账号管理",
	"login":             "账号管理",
	"ca-certificates":   "证书链",
	"iproute2":          "网络配置",
	"iptables":          "防火墙",
	"nftables":          "防火墙",
	"e2fsprogs":         "文件系统工具",
	"grub-common":       "引导",
	"linux-image-amd64": "内核元包",
	"linux-image-arm64": "内核元包",
	"panelvps":          "面板自身",
}

// installRoot 可被测试替换，避免单测碰到真实 /var/lib。
var installRoot = "/"

// List 返回全部已安装包。q 非空时按包名 / 说明做包含匹配，base 是面板安装
// 时刻（unix 秒，0 表示探不到，此时全部按「面板之前」处理）。
func List(q string, base int64) ([]Package, error) {
	if runtime.GOOS != "linux" {
		return nil, ErrUnsupported
	}
	// Essential 与 Section 放在最后：Summary 里万一带了制表符，也不会把
	// 前面的字段挤歪，而旧格式（没有这两列）照样能解析。
	out, err := exec.Command("dpkg-query", "-W", "-f",
		"${Package}\t${Version}\t${Installed-Size}\t${Priority}\t${Status}\t${binary:Summary}\t${Essential}\t${Section}\n").Output()
	if err != nil {
		return nil, fmt.Errorf("读取 dpkg 包列表失败: %w", err)
	}
	pkgs := parseDpkgList(string(out))
	auto := readAutoInstalled()
	times := installTimes()
	kernel := runningKernel()
	running := runningPackages()

	needle := strings.ToLower(strings.TrimSpace(q))
	var res []Package
	for _, p := range pkgs {
		if needle != "" && !strings.Contains(strings.ToLower(p.Name+" "+p.Summary), needle) {
			continue
		}
		p.InstalledAt = times[p.Name]
		p.Running = running[p.Name]
		res = append(res, applyClass(p, auto[p.Name], kernel, base))
	}
	// 体积降序：想看「谁在吃磁盘」时不用再排一次。
	sort.Slice(res, func(i, j int) bool {
		if res[i].SizeKB != res[j].SizeKB {
			return res[i].SizeKB > res[j].SizeKB
		}
		return res[i].Name < res[j].Name
	})
	return res, nil
}

// parseDpkgList 解析 dpkg-query 的输出。
//
// 只保留「install ok installed」——dpkg 会把已删除但残留配置的包也列出来，
// 那些卸载时会走到 "not installed"，混进列表里让人以为还有东西在占空间。
func parseDpkgList(out string) []Package {
	var res []Package
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 5 {
			continue
		}
		if !strings.Contains(f[4], "install ok installed") {
			continue
		}
		size, _ := strconv.ParseInt(strings.TrimSpace(f[2]), 10, 64)
		summary := ""
		if len(f) > 5 {
			summary = strings.TrimSpace(f[5])
		}
		res = append(res, Package{
			Name:      strings.TrimSpace(f[0]),
			Version:   strings.TrimSpace(f[1]),
			SizeKB:    size,
			Priority:  strings.TrimSpace(f[3]),
			Summary:   summary,
			Essential: len(f) > 6 && strings.TrimSpace(f[6]) == "yes",
			Section:   sectionOf(f),
		})
	}
	return res
}

// sectionOf 取 dpkg-query 输出里的 Section 列，兼容没有这一列的旧格式。
func sectionOf(f []string) string {
	if len(f) > 7 {
		return strings.TrimSpace(f[7])
	}
	return ""
}

// readAutoInstalled 读 apt 的「自动安装」记录。
//
// 文件不存在（没装过任何包的新机）不算错误：全部按手动处理。
func readAutoInstalled() map[string]bool {
	res := map[string]bool{}
	f, err := os.Open(filepath.Join(installRoot, "var/lib/apt/extended_states"))
	if err != nil {
		return res
	}
	defer f.Close()
	name, auto := "", false
	flush := func() {
		if name != "" && auto {
			res[name] = true
		}
		name, auto = "", false
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "Package:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "Package:"))
		case strings.HasPrefix(line, "Auto-Installed:"):
			auto = strings.TrimSpace(strings.TrimPrefix(line, "Auto-Installed:")) == "1"
		}
	}
	flush()
	return res
}

// runningKernel 返回当前内核版本的包名片段（如 6.1.0-31-amd64）。
func runningKernel() string {
	out, err := exec.Command("uname", "-r").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// protectedReason 判断一个包能不能卸。
func protectedReason(p Package, kernel string) string {
	if why, ok := hardProtected[p.Name]; ok {
		return why + "，卸载后服务器可能无法登录或启动"
	}
	// Essential 是 dpkg 自己划的红线：这类包缺失时系统连正常启动都做不到。
	// 它和 Priority 并不重合（bash 是 Essential 但 Priority 只是 required 之外
	// 还有一堆 optional），所以两处都要判。
	if p.Essential {
		return "系统必需包（Essential: yes）"
	}
	switch p.Priority {
	case "required":
		return "系统必需包（Priority: required）"
	case "important":
		return "系统重要包（Priority: important）"
	}
	// 内核包名是 linux-image-<版本>-<架构>，当前正在跑的那个尤其不能删：
	// 删了要重启才发现起不来，而那时已经没法回滚了。
	if strings.HasPrefix(p.Name, "linux-image-") && kernel != "" && strings.Contains(p.Name, kernel) {
		return "当前正在运行的内核（" + kernel + "）"
	}
	if p.Name == "linux-modules-"+kernel {
		return "当前内核的模块包"
	}
	return ""
}

// Preview 跑一次 apt 模拟，返回会被连带删除的包。
//
// 不加 -y：这里只做模拟，任何情况下都不该真的动系统。
func Preview(name string) (*PurgePreview, error) {
	if runtime.GOOS != "linux" {
		return nil, ErrUnsupported
	}
	if err := validName(name); err != nil {
		return nil, err
	}
	// 命中硬闸的（必需的、库、内核、SSH）就别往下走了。注意「面板安装前
	// 就在」不在此列：镜像自带的 VNC 桌面正是用户想卸的东西，照常放行。
	// 放在 apt 模拟之前，省掉几秒钟的 Reading package lists。
	if p, ok := classifyByName(name); ok && !p.Removable {
		return &PurgePreview{Package: name, Blocked: p.Protected + "。已阻止。"}, nil
	}
	out, err := exec.Command("apt-get", "-s", "purge", name).CombinedOutput()
	text := string(out)
	res := parseSimulation(text)
	res.Package = name
	if err != nil && len(res.Removes) == 0 {
		return nil, fmt.Errorf("模拟卸载失败: %s", firstLine(text, err))
	}
	// 包名拼错、或它刚刚已经被卸掉：apt 会安静地回一句 "is not installed,
	// so not removed" 并以 0 退出。放过去的话前端会渲染一个「没有连带影响」
	// 的确认框，用户输完包名才发现什么也没发生。
	if len(res.Removes) == 0 {
		return nil, fmt.Errorf("没有可卸载的内容：%s 可能已经卸载，或包名拼错了", name)
	}
	// 目标包自己就是系统必需包：不用看连带清单，直接拦。
	if prio, ok := dpkgPriority(name); ok {
		if why := protectedReason(Package{Name: name, Priority: prio}, runningKernel()); why != "" {
			res.Blocked = why + "。已阻止。"
			return res, nil
		}
	}
	// 模拟结果里出现受保护包 → 整单拦下。用户要删 A，apt 决定连带删 systemd，
	// 这种时候「尽力而为」就是把机器删成砖。
	kernel := runningKernel()
	var hit []string
	for _, r := range res.Removes {
		if r == name {
			continue
		}
		if why := hardProtected[r]; why != "" {
			hit = append(hit, r+"（"+why+"）")
			continue
		}
		if strings.HasPrefix(r, "linux-image-") && kernel != "" && strings.Contains(r, kernel) {
			hit = append(hit, r+"（当前内核）")
		}
	}
	if len(hit) > 0 {
		res.Protected = hit
		res.Blocked = "会连带删除系统必需包：" + strings.Join(hit, "、") + "。已阻止。"
		return res, nil
	}
	// 黑名单只列了「删了必炸」的那几个，dpkg 自己的优先级还没查。
	// 放宽到「自动依赖也能卸」之后，连带清单更容易扫到别人，所以再按
	// Priority / Essential 过一遍：required、important 出现在清单里，
	// 同样一步都不走。
	if more := priorityHits(res.Removes, name); len(more) > 0 {
		res.Protected = append(res.Protected, more...)
		res.Blocked = "会连带删除系统必需包：" + strings.Join(more, "、") + "。已阻止。"
	}
	return res, nil
}

// priorityHits 在连带清单里找 dpkg 标为 required / important / Essential 的包。
//
// 跳过 target 自己（它已经在上面单独判过），批量问一次 dpkg，
// 免得几十个包挨个 fork 一遍。
func priorityHits(removes []string, target string) []string {
	var names []string
	for _, r := range removes {
		if r != target {
			names = append(names, r)
		}
	}
	if len(names) == 0 {
		return nil
	}
	args := append([]string{"-W", "-f", "${Package}\t${Priority}\t${Essential}\n"}, names...)
	out, _ := exec.Command("dpkg-query", args...).Output() // 有包查不到时会返回非零，已安装的仍然照常输出
	var hits []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) < 3 {
			continue
		}
		name, prio, ess := strings.TrimSpace(f[0]), strings.TrimSpace(f[1]), strings.TrimSpace(f[2])
		switch {
		case ess == "yes":
			hits = append(hits, name+"（Essential）")
		case prio == "required":
			hits = append(hits, name+"（Priority: required）")
		case prio == "important":
			hits = append(hits, name+"（Priority: important）")
		}
	}
	return hits
}

// parseSimulation 解析 apt-get -s 的输出。
//
// 关心的只有两段：删除清单与释放空间。apt 的措辞随版本变（"will be REMOVED"、
// "will be REMOVED and PURGED"），所以匹配前缀而不是整句。
func parseSimulation(out string) *PurgePreview {
	res := &PurgePreview{}
	lines := strings.Split(out, "\n")
	inList := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			inList = false
			continue
		}
		if strings.HasPrefix(line, "The following packages will be REMOVED") {
			inList = true
			continue
		}
		if inList {
			// 续行缩进两个空格；遇到 "0 upgraded, ..." 收尾
			if strings.Contains(line, " upgraded, ") || strings.Contains(line, " to remove") {
				inList = false
				continue
			}
			for _, f := range strings.Fields(line) {
				f = strings.TrimSuffix(f, "*") // * = 同时被 autoremove 标记
				f = strings.TrimSuffix(f, ",")
				if f != "" && !strings.HasPrefix(f, "(") {
					res.Removes = append(res.Removes, f)
				}
			}
			continue
		}
		// After this operation, 123 MB disk space will be freed.
		if strings.Contains(line, "disk space will be freed") {
			res.FreedKB = parseFreedKB(line)
		}
	}
	return res
}

// parseFreedKB 从「After this operation, 1,234 MB disk space will be freed.」取字节量。
func parseFreedKB(line string) int64 {
	fields := strings.Fields(line)
	for i, f := range fields {
		num := strings.ReplaceAll(f, ",", "")
		v, err := strconv.ParseFloat(num, 64)
		if err != nil {
			continue
		}
		if i+1 >= len(fields) {
			return 0
		}
		unit := strings.ToLower(strings.TrimSuffix(fields[i+1], "."))
		switch {
		case strings.HasPrefix(unit, "kb"):
			return int64(v)
		case strings.HasPrefix(unit, "mb"):
			return int64(v * 1024)
		case strings.HasPrefix(unit, "gb"):
			return int64(v * 1024 * 1024)
		case strings.HasPrefix(unit, "b"):
			return int64(v / 1024)
		}
		return 0
	}
	return 0
}

// dpkgPriority 取单个包的 Priority。
func dpkgPriority(name string) (string, bool) {
	out, err := exec.Command("dpkg-query", "-W", "-f", "${Priority}\t${Status}", name).Output()
	if err != nil {
		return "", false
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\t")
	if len(f) != 2 || !strings.Contains(f[1], "install ok installed") {
		return "", false
	}
	return strings.TrimSpace(f[0]), true
}

// Purge 真的卸载。
//
// 顺序是 purge → autoremove：先把这个包和它的配置删干净，再清掉因此变成
// 孤儿的依赖。反过来的话 autoremove 会先跑一遍但什么都不会动（包还在）。
func Purge(ctx context.Context, name string, autoRemove bool, log func(string)) error {
	if runtime.GOOS != "linux" {
		return ErrUnsupported
	}
	if err := validName(name); err != nil {
		return err
	}
	// 与 Preview 同一道闸：接口可以被直接调用，不能指望前端一定灰化过。
	if p, ok := classifyByName(name); ok && !p.Removable {
		return fmt.Errorf("拒绝卸载 %s：%s", name, p.Protected)
	}
	if why, ok := hardProtected[name]; ok {
		return fmt.Errorf("拒绝卸载 %s：%s", name, why)
	}
	if prio, ok := dpkgPriority(name); ok {
		if why := protectedReason(Package{Name: name, Priority: prio}, runningKernel()); why != "" {
			return fmt.Errorf("拒绝卸载 %s：%s", name, why)
		}
	}
	if err := runApt(ctx, log, "-y", "purge", name); err != nil {
		return err
	}
	if autoRemove {
		log("清理不再需要的依赖")
		// 失败不算整体失败：包已经删掉了，孤包留着只是占点空间，
		// 报错反而让人以为卸载没成功。
		if err := runApt(ctx, log, "-y", "autoremove", "--purge"); err != nil {
			log("  自动清理未完成：" + err.Error())
		}
	}
	return nil
}

func runApt(ctx context.Context, log func(string), args ...string) error {
	cmd := exec.CommandContext(ctx, "apt-get", args...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C.UTF-8")
	out, err := cmd.CombinedOutput()
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(line) > 400 {
			line = line[:400] + "…"
		}
		log("  " + line)
	}
	if err != nil {
		return fmt.Errorf("apt-get %s 失败: %s", strings.Join(args, " "), firstLine(string(out), err))
	}
	return nil
}

// runningPackages 返回「此刻有进程从它的可执行文件跑起来」的包名集合。
//
// 用户问「我装的东西在哪」，多数时候问的其实是「我跑着的东西在哪」。
// 这和「谁装的」不同：/proc 里的进程是既成事实，不存在归因歧义。
//
// 一次 dpkg -S 把几百个路径一起问掉，不挨个 fork——按 PID 逐个反查在
// 一个有一百多个进程的机器上要几百毫秒，还只是这一个接口。
func runningPackages() map[string]bool {
	res := map[string]bool{}
	links, _ := filepath.Glob(filepath.Join("/proc", "[0-9]*", "exe"))
	seen := map[string]bool{}
	var paths []string
	for _, l := range links {
		target, err := os.Readlink(l)
		if err != nil {
			continue // 进程已退出、或没有权限（别的用户的进程）
		}
		target = strings.TrimSuffix(target, " (deleted)")
		if !strings.HasPrefix(target, "/") || seen[target] {
			continue
		}
		seen[target] = true
		paths = append(paths, target)
		if len(paths) >= 400 {
			break
		}
	}
	if len(paths) == 0 {
		return res
	}
	out, _ := exec.Command("dpkg", append([]string{"-S"}, paths...)...).Output()
	for _, line := range strings.Split(string(out), "\n") {
		// 输出形如 "nginx: /usr/sbin/nginx"，多归属是 "a, b: /usr/bin/x"。
		idx := strings.Index(line, ": ")
		if idx <= 0 {
			continue
		}
		for _, n := range strings.Split(line[:idx], ",") {
			n = strings.TrimSpace(n)
			if i := strings.LastIndex(n, ":"); i > 0 {
				n = n[:i] // 去掉 :amd64
			}
			if n != "" && pkgRe.MatchString(n) {
				res[n] = true
			}
		}
	}
	return res
}

// Owner 反查某个进程属于哪个包。
//
// 概览里点到 VNC 进程才想起「这玩意能卸吗」——这时手上只有 PID。
// 用 /proc/<pid>/exe 拿到真实路径再问 dpkg，比按进程名猜包名靠谱得多
// （Xtigervnc、Xorg、Xvnc 三个名字背后是两个不同的包）。
func Owner(pid int) (string, error) {
	if runtime.GOOS != "linux" {
		return "", ErrUnsupported
	}
	if pid <= 0 {
		return "", errors.New("PID 非法")
	}
	exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return "", fmt.Errorf("读取进程可执行文件失败: %w", err)
	}
	// 进程被替换过时 readlink 会给出 "/path (deleted)"
	exe = strings.TrimSuffix(exe, " (deleted)")
	return ownerOfPath(exe)
}

func ownerOfPath(path string) (string, error) {
	out, err := exec.Command("dpkg", "-S", path).Output()
	if err != nil {
		return "", ErrNotPackaged
	}
	return parseOwnerLine(string(out))
}

// parseOwnerLine 解析 dpkg -S 的首行。
//
// 输出形如 "xserver-xorg-core: /usr/lib/xorg/Xorg"，多架构包是
// "libfoo:amd64: /usr/lib/..."。按第一个 ": " 切包名，再去掉架构后缀。
func parseOwnerLine(out string) (string, error) {
	line := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	// dpkg -S 找不到归属时把错误也写进 stdout（"dpkg-query: no path found…"），
	// 冒号前缀正好长得像包名，不挡掉就会把它当成包名返回。
	if strings.HasPrefix(line, "dpkg-query:") || strings.HasPrefix(line, "dpkg:") {
		return "", ErrNotPackaged
	}
	idx := strings.Index(line, ": ")
	if idx <= 0 {
		return "", ErrNotPackaged
	}
	name := strings.TrimSpace(line[:idx])
	if i := strings.LastIndex(name, ":"); i > 0 {
		name = name[:i]
	}
	if name == "" || !pkgRe.MatchString(name) {
		return "", ErrNotPackaged
	}
	return name, nil
}

// ProtectedReasonOf 给外部按包名查保护原因（概览进程反查时用）。
func ProtectedReasonOf(name string) (string, bool) {
	if why, ok := hardProtected[name]; ok {
		return why + "，卸载后服务器可能无法登录或启动", true
	}
	if prio, ok := dpkgPriority(name); ok {
		if why := protectedReason(Package{Name: name, Priority: prio}, runningKernel()); why != "" {
			return why, true
		}
	}
	return "", false
}

func validName(name string) error {
	if !pkgRe.MatchString(name) {
		return fmt.Errorf("包名非法: %q", name)
	}
	return nil
}

func firstLine(out string, err error) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 200 {
				line = line[:200] + "…"
			}
			return line
		}
	}
	return err.Error()
}
