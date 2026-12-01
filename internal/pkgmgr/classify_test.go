package pkgmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// resetCaches 清掉包级缓存：单测会反复替换 installRoot，缓存不跟着变会串。
func resetCaches() {
	histMu.Lock()
	histVal, histRoot = nil, ""
	histAt = time.Time{}
	histMu.Unlock()

	timesMu.Lock()
	timesVal, timesRoot = nil, ""
	timesAt = time.Time{}
	timesMu.Unlock()
}

func TestParseDpkgInstallLine(t *testing.T) {
	cases := []struct {
		line string
		name string
		ok   bool
	}{
		{"2026-11-22 10:11:12 install libc6:amd64 <none> 2.36-9+deb12u4", "libc6", true},
		{"2026-11-22 10:11:12 install tigervnc-standalone-server:amd64 <none> 1.12.0", "tigervnc-standalone-server", true},
		{"2026-11-25 09:00:00 upgrade libc6:amd64 2.36-9 2.36-10", "", false},
		{"2026-11-25 09:00:00 status installed libc6:amd64 2.36-9", "", false},
		{"", "", false},
		{"随便一行", "", false},
	}
	for _, c := range cases {
		at, name, ok := parseDpkgInstallLine(c.line)
		if ok != c.ok || name != c.name {
			t.Errorf("%q => (%q,%v)，期望 (%q,%v)", c.line, name, ok, c.name, c.ok)
		}
		if ok && at <= 0 {
			t.Errorf("%q 解析出的时间戳非法: %d", c.line, at)
		}
	}
}

// 这一版的核心：只认 apt 记录里「被点名安装」的包。
func TestParseAptHistoryExplicit(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "var/log/apt")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `Start-Date: 2025-08-10  05:14:02
Commandline: apt-get install --no-install-recommends locales libssl3
Install: locales:amd64 (2.36-9+deb12u10), libssl3:amd64 (3.0.16-1~deb12u1)
End-Date: 2025-08-10  05:18:30

Start-Date: 2026-11-22  10:26:01
Commandline: apt install tigervnc-standalone-server
Install: tigervnc-standalone-server:amd64 (1.12.0+dfsg-8), xserver-xorg-core:amd64 (2:21.1.7-3, automatic), libgnutls30:amd64 (3.7.9-2+deb12u4, automatic)
End-Date: 2026-11-22  10:26:15

Start-Date: 2026-11-25  06:12:00
Commandline: /usr/bin/unattended-upgrade
Install: libsystemd-shared:amd64 (252.36-1~deb12u1)
End-Date: 2026-11-25  06:12:40
`
	if err := os.WriteFile(filepath.Join(logDir, "history.log"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	old := installRoot
	installRoot = dir
	defer func() { installRoot = old; resetCaches() }()
	resetCaches()

	h := currentHistory()
	if !h.found {
		t.Fatal("应当读到 apt 记录")
	}
	for _, want := range []string{"locales", "libssl3", "tigervnc-standalone-server"} {
		if !h.explicit[want] {
			t.Errorf("%s 应被判为被点名安装（%v）", want, h.explicit)
		}
	}
	// 带 automatic 标记的是依赖，不算用户要的。
	for _, no := range []string{"xserver-xorg-core", "libgnutls30"} {
		if h.explicit[no] {
			t.Errorf("%s 是自动依赖，不该算被点名安装", no)
		}
	}
	// 无人值守升级装进来的新包同样不算——这正是 libsystemd-shared 混进
	// 「我装的」的那条路径。
	if h.explicit["libsystemd-shared"] {
		t.Error("unattended-upgrade 装的包不该算用户装的")
	}
	if want := time.Date(2025, 8, 10, 5, 14, 2, 0, time.Local).Unix(); h.since != want {
		t.Errorf("记录起点应为 %d，得到 %d", want, h.since)
	}
}

// 日志被 logrotate 清空时不能瞎猜。
func TestParseAptHistoryMissing(t *testing.T) {
	old := installRoot
	installRoot = t.TempDir()
	defer func() { installRoot = old; resetCaches() }()
	resetCaches()

	h := currentHistory()
	if h.found {
		t.Fatal("没有日志时 found 应为 false")
	}
	if o := CurrentOrigin(); o.Known || o.Basis != "unknown" || o.Note == "" {
		t.Fatalf("应给出 unknown 与说明，得到 %+v", o)
	}
}

// 真实 history.log 的一行长这样（来自一台装了 mdadm 的机器）。
// 不带 automatic 的是用户点名的，带的是被连带装进来的；顺带还有一种
// 写成 "automatic " 带尾空格的，两种都要认。
func TestCollectExplicitRealWorldLine(t *testing.T) {
	list := " libnspr4-dev:amd64 (2:4.12-2, automatic), liboauth-dev:amd64 (1.0.1-1)," +
		" python-pylibacl:i386 (0.5.0-3, automatic ), mdadm:amd64 (4.2-5)"
	dst := map[string]bool{}
	collectExplicit(list, dst)
	if !dst["liboauth-dev"] || !dst["mdadm"] {
		t.Errorf("被点名的两个没识别出来: %v", dst)
	}
	if dst["libnspr4-dev"] || dst["python-pylibacl"] {
		t.Errorf("自动依赖被误认为点名安装: %v", dst)
	}
}

func TestParseAptDate(t *testing.T) {
	cases := map[string]int64{
		"2026-11-22  10:26:01": time.Date(2026, 11, 22, 10, 26, 1, 0, time.Local).Unix(),
		"2026-11-22 10:26:01":  time.Date(2026, 11, 22, 10, 26, 1, 0, time.Local).Unix(),
		"2026-11-22  10:26":    time.Date(2026, 11, 22, 10, 26, 0, 0, time.Local).Unix(),
		"胡说八道":                 0,
	}
	for in, want := range cases {
		if got := parseAptDate(in); got != want {
			t.Errorf("%q => %d，期望 %d", in, got, want)
		}
	}
}

func TestIsLibrarySection(t *testing.T) {
	for _, s := range []string{"libs", "Libs", "oldlibs", "libdevel"} {
		if !isLibrarySection(s) {
			t.Errorf("%q 应判为库", s)
		}
	}
	for _, s := range []string{"editors", "admin", "net", ""} {
		if isLibrarySection(s) {
			t.Errorf("%q 不该判为库", s)
		}
	}
}

// 分类是这一版的核心：没有确凿证据就是系统包。
func TestApplyClass(t *testing.T) {
	h := &aptHistory{
		found:    true,
		since:    time.Date(2025, 8, 10, 5, 14, 0, 0, time.Local).Unix(),
		explicit: map[string]bool{"tigervnc-standalone-server": true, "xfce4": true},
	}
	cases := []struct {
		name     string
		pkg      Package
		auto     bool
		wantKind Kind
		wantProt bool
	}{
		// 截图里那五个，一个都不许再出现。
		{"locales（库文件）", Package{Name: "locales", Priority: "optional", Section: "libs"}, false, KindSystem, true},
		{"libssl3（库文件）", Package{Name: "libssl3", Priority: "optional", Section: "libs"}, false, KindSystem, true},
		{"libsystemd-shared（库文件）", Package{Name: "libsystemd-shared", Priority: "optional", Section: "libs"}, false, KindSystem, true},
		{"libgnutls30（库文件）", Package{Name: "libgnutls30", Priority: "optional", Section: "libs"}, false, KindSystem, true},
		{"vim（apt 记录里没点名）", Package{Name: "vim", Priority: "optional", Section: "editors"}, false, KindSystem, true},

		// 真正被点名装过的才有入口。
		{"tigervnc（点名装过）", Package{Name: "tigervnc-standalone-server", Priority: "optional", Section: "net"}, false, KindApp, false},
		{"xfce4（点名装过）", Package{Name: "xfce4", Priority: "optional", Section: "x11"}, false, KindApp, false},
		// 点名装的是库，仍不给入口。
		{"点名装过的库", Package{Name: "libssl3", Priority: "optional", Section: "libs"}, false, KindSystem, true},
		// 连带的依赖跟着主包走。
		{"自动依赖", Package{Name: "xserver-xorg-core", Priority: "optional", Section: "x11"}, true, KindDep, true},

		// 硬闸与「谁装的」无关。
		{"Essential", Package{Name: "bash", Priority: "required", Essential: true, Section: "shells"}, false, KindSystem, true},
		{"SSH 服务端", Package{Name: "openssh-server", Priority: "optional", Section: "net"}, false, KindSystem, true},
	}
	for _, c := range cases {
		got := applyClass(c.pkg, c.auto, "6.1.0-31-amd64", h)
		if got.Kind != c.wantKind {
			t.Errorf("%s: kind=%q，期望 %q（%s）", c.name, got.Kind, c.wantKind, got.Protected)
		}
		if (got.Protected != "") != c.wantProt {
			t.Errorf("%s: protected=%q，期望有值=%v", c.name, got.Protected, c.wantProt)
		}
	}
}

// 没有 apt 记录就没有依据：全部按系统包处理，宁可不给卸。
func TestApplyClassWithoutHistory(t *testing.T) {
	got := applyClass(Package{Name: "tigervnc-standalone-server", Priority: "optional", Section: "net"},
		false, "", &aptHistory{})
	if got.Kind != KindSystem || got.Protected == "" {
		t.Fatalf("没有 apt 记录时应归到系统包，得到 %+v", got)
	}
}

// 早于日志覆盖范围的包要说清「查不到」，不能说成「系统自带」。
func TestApplyClassBeforeCoverage(t *testing.T) {
	h := &aptHistory{
		found: true,
		since: time.Date(2026, 1, 5, 0, 0, 0, 0, time.Local).Unix(),
	}
	p := Package{
		Name:        "tigervnc-standalone-server",
		Priority:    "optional",
		Section:     "net",
		InstalledAt: time.Date(2025, 8, 19, 0, 0, 0, 0, time.Local).Unix(),
	}
	got := applyClass(p, false, "", h)
	if got.Kind != KindSystem || !strings.Contains(got.Protected, "早于 apt 记录覆盖范围") {
		t.Fatalf("应说明早于覆盖范围，得到 %+v", got)
	}
}

func TestProtectedReasonEssential(t *testing.T) {
	got := protectedReason(Package{Name: "some-essential-pkg", Priority: "optional", Essential: true}, "")
	if !strings.Contains(got, "Essential") {
		t.Fatalf("Essential 包应给出理由，得到 %q", got)
	}
}

func TestParseDpkgListEssentialAndSection(t *testing.T) {
	// dpkg 对非 Essential 包在这一列输出空串（不是 "no"），两种都要认。
	out := "bash\t5.2.15\t1800\trequired\tinstall ok installed\tshell\tyes\tshells\n" +
		"tigervnc\t1.12\t4820\toptional\tinstall ok installed\tvnc\t\tnet\n"
	pkgs := parseDpkgList(out)
	if len(pkgs) != 2 {
		t.Fatalf("应解析 2 个包，得到 %d", len(pkgs))
	}
	if !pkgs[0].Essential || pkgs[0].Section != "shells" {
		t.Fatalf("bash 的 Essential/Section 没解析出来: %+v", pkgs[0])
	}
	if pkgs[1].Essential || pkgs[1].Section != "net" {
		t.Fatalf("tigervnc 解析错误: %+v", pkgs[1])
	}
}

// 旧格式（没有 Essential / Section 列）不能把 Section 窜到别的字段上。
func TestParseDpkgListLegacy(t *testing.T) {
	out := "vim\t2:9.0\t4200\toptional\tinstall ok installed\tVi IMproved\n"
	pkgs := parseDpkgList(out)
	if len(pkgs) != 1 || pkgs[0].Section != "" || pkgs[0].Essential {
		t.Fatalf("旧格式解析错误: %+v", pkgs)
	}
}
