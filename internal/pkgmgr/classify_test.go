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

// 分类只看「能不能卸」，不看「谁装的」——后者在日志里查不出来，
// 见 classify.go 顶部的三段弯路。
func TestApplyClass(t *testing.T) {
	cases := []struct {
		name     string
		pkg      Package
		auto     bool
		wantKind Kind
		wantProt bool
	}{
		// 库文件：不管是谁装的，都不给卸载入口。
		{"locales", Package{Name: "locales", Priority: "optional", Section: "libs"}, false, KindSystem, true},
		{"libssl3", Package{Name: "libssl3", Priority: "optional", Section: "libs"}, false, KindSystem, true},
		{"libsystemd-shared", Package{Name: "libsystemd-shared", Priority: "optional", Section: "libs"}, false, KindSystem, true},
		{"libgnutls30", Package{Name: "libgnutls30", Priority: "optional", Section: "libs"}, false, KindSystem, true},

		// 普通软件：可卸。vim 是镜像自带的，但它确实能被卸掉，
		// 面板说「这是系统组件」才是撒谎。
		{"vim", Package{Name: "vim", Priority: "optional", Section: "editors"}, false, KindFree, false},
		{"tigervnc", Package{Name: "tigervnc-standalone-server", Priority: "optional", Section: "net"}, false, KindFree, false},
		{"wget", Package{Name: "wget", Priority: "optional", Section: "web"}, false, KindFree, false},

		// 自动依赖：可卸，但界面上要标出来——它多半跟着主包走。
		{"xserver-xorg-core", Package{Name: "xserver-xorg-core", Priority: "optional", Section: "x11"}, true, KindDep, false},

		// 硬闸与分类无关。
		{"Essential", Package{Name: "bash", Priority: "required", Essential: true, Section: "shells"}, false, KindSystem, true},
		{"SSH 服务端", Package{Name: "openssh-server", Priority: "optional", Section: "net"}, false, KindSystem, true},
		{"当前内核", Package{Name: "linux-image-6.1.0-31-amd64", Priority: "optional", Section: "kernel"}, false, KindSystem, true},
	}
	for _, c := range cases {
		got := applyClass(c.pkg, c.auto, "6.1.0-31-amd64")
		if got.Kind != c.wantKind {
			t.Errorf("%s: kind=%q，期望 %q（%s）", c.name, got.Kind, c.wantKind, got.Protected)
		}
		if (got.Protected != "") != c.wantProt {
			t.Errorf("%s: protected=%q，期望有值=%v", c.name, got.Protected, c.wantProt)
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
