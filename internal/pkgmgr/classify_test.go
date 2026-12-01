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

// 「装于 X」只用来摆事实，取的是同一包名最早的一次 install 记录。
func TestInstallTimesEarliest(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "var/log")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `2025-08-19 03:11:12 install vim:amd64 <none> 2:9.0
2025-08-19 03:11:12 install locales:amd64 <none> 2.36
2026-11-22 10:11:12 install vim:amd64 2:9.0 2:9.1
`
	if err := os.WriteFile(filepath.Join(logDir, "dpkg.log"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	old := installRoot
	installRoot = dir
	defer func() { installRoot = old; resetCaches() }()
	resetCaches()

	m := installTimes()
	want := time.Date(2025, 8, 19, 3, 11, 12, 0, time.Local).Unix()
	if m["vim"] != want {
		t.Errorf("vim 应取最早的安装时间 %d，得到 %d", want, m["vim"])
	}
	if m["locales"] != want {
		t.Errorf("locales 安装时间错误: %d", m["locales"])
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

// 分界线的核心：面板安装时刻之前的一切都来自镜像，不是你装的。
func TestEraOf(t *testing.T) {
	base := time.Date(2026, 11, 28, 21, 3, 41, 0, time.Local).Unix()
	cases := []struct {
		name        string
		installedAt int64
		base        int64
		want        Era
	}{
		{"镜像构建 2025-08-10", time.Date(2025, 8, 10, 0, 0, 0, 0, time.Local).Unix(), base, EraPre},
		{"面板前一刻", base - 1, base, EraPre},
		{"面板同一秒", base, base, EraPost},
		{"面板之后装的 vnc", base + 600, base, EraPost},
		{"日志已轮转", 0, base, EraUnknown},
		{"探不到面板时间", base + 600, 0, EraUnknown},
	}
	for _, c := range cases {
		if got := eraOf(c.installedAt, c.base); got != c.want {
			t.Errorf("%s: era=%q，期望 %q", c.name, got, c.want)
		}
	}
}

// 分类先看能不能卸（硬闸），再看是不是面板之后装的。
func TestApplyClass(t *testing.T) {
	base := time.Date(2026, 11, 28, 21, 3, 41, 0, time.Local).Unix()
	pre := time.Date(2025, 8, 10, 0, 0, 0, 0, time.Local).Unix()
	post := base + 3600
	cases := []struct {
		name     string
		pkg      Package
		auto     bool
		wantKind Kind
		wantEra  Era
		wantProt bool
	}{
		// 库文件：不管是谁装的、什么时候来的，都不给卸载入口。
		{"locales", Package{Name: "locales", Priority: "optional", Section: "libs", InstalledAt: pre}, false, KindSystem, EraPre, true},
		{"libssl3", Package{Name: "libssl3", Priority: "optional", Section: "libs", InstalledAt: pre}, false, KindSystem, EraPre, true},

		// 镜像自带的普通软件：算「面板之前」，但仍然可卸——用户要卸的
		// VNC 桌面正是这一类。
		{"vim", Package{Name: "vim", Priority: "optional", Section: "editors", InstalledAt: pre}, false, KindSystem, EraPre, false},
		{"tigervnc", Package{Name: "tigervnc-standalone-server", Priority: "optional", Section: "net", InstalledAt: pre}, false, KindSystem, EraPre, false},
		{"wget", Package{Name: "wget", Priority: "optional", Section: "web", InstalledAt: pre}, false, KindSystem, EraPre, false},
		// 日志轮转掉了：没有证据，同样不算用户的。
		{"cloud-init", Package{Name: "cloud-init", Priority: "optional", Section: "admin"}, false, KindSystem, EraUnknown, false},

		// 面板装好之后新增的，才是「你装的」。
		{"post 普通软件", Package{Name: "htop", Priority: "optional", Section: "utils", InstalledAt: post}, false, KindFree, EraPost, false},
		{"post 自动依赖", Package{Name: "xserver-xorg-core", Priority: "optional", Section: "x11", InstalledAt: post}, true, KindDep, EraPost, false},

		// 硬闸与时间无关。
		{"Essential", Package{Name: "bash", Priority: "required", Essential: true, Section: "shells", InstalledAt: post}, false, KindSystem, EraPost, true},
		{"SSH 服务端", Package{Name: "openssh-server", Priority: "optional", Section: "net", InstalledAt: post}, false, KindSystem, EraPost, true},
		{"当前内核", Package{Name: "linux-image-6.1.0-31-amd64", Priority: "optional", Section: "kernel", InstalledAt: post}, false, KindSystem, EraPost, true},
	}
	for _, c := range cases {
		got := applyClass(c.pkg, c.auto, "6.1.0-31-amd64", base)
		if got.Kind != c.wantKind || got.Era != c.wantEra {
			t.Errorf("%s: kind=%q era=%q，期望 kind=%q era=%q", c.name, got.Kind, got.Era, c.wantKind, c.wantEra)
		}
		if (got.Protected != "") != c.wantProt {
			t.Errorf("%s: protected=%q，期望有值=%v", c.name, got.Protected, c.wantProt)
		}
		if got.Removable == c.wantProt {
			t.Errorf("%s: removable=%v，与 protected 矛盾", c.name, got.Removable)
		}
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

// btime 是主证据，mtime 只是兜底；两种 stat 输出都要解析对。
func TestParseStatOutput(t *testing.T) {
	want := time.Date(2026, 11, 28, 21, 3, 41, 0, time.Local).Unix()
	cases := []struct {
		name string
		out  string
		at   int64
		ok   bool
	}{
		{"ext4 btime", "2026-11-28 21:03:41.123456789 +0800\t1700000000\n", want, true},
		{"btime 不可用退回 mtime", "-\t1700000000\n", 1700000000, true},
		{"路径不存在", "", 0, false},
		{"两列都没有", "-\t-\n", 0, false},
	}
	for _, c := range cases {
		at, ok := parseStatOutput(c.out)
		if ok != c.ok || at != c.at {
			t.Errorf("%s: (%d,%v)，期望 (%d,%v)", c.name, at, ok, c.at, c.ok)
		}
	}
}
