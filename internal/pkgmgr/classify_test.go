package pkgmgr

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// resetCaches 清掉包级缓存：单测会反复替换 installRoot，缓存不跟着变会串。
func resetCaches() {
	baseMu.Lock()
	baseVal, baseRoot, basePinned = Baseline{}, "", false
	baseAt = time.Time{}
	baseMu.Unlock()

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
		// upgrade 不能算「装过」：否则 apt upgrade 一次，全机包的时间都被推到今天，
		// 基线判定就废了。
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

// 装机时几百个包集中在一两分钟，用户三天后装的东西要能被分开。
func TestDetectBaselineSplitsInstallSession(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "var/log")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)
	var lines []string
	for i := 0; i < 60; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		lines = append(lines, ts.Format("2006-01-02 15:04:05")+
			" install base-pkg-"+strconv.Itoa(i)+":amd64 <none> 1.0")
	}
	late := base.Add(72 * time.Hour)
	lines = append(lines, late.Format("2006-01-02 15:04:05")+
		" install tigervnc-standalone-server:amd64 <none> 1.12.0")
	if err := os.WriteFile(filepath.Join(logDir, "dpkg.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	old := installRoot
	installRoot = dir
	defer func() { installRoot = old; resetCaches() }()
	resetCaches()

	b := detectBaseline()
	want := base.Add(59 * time.Second).Unix()
	if b.At != want {
		t.Fatalf("基线应停在装机时段末尾 %d，得到 %d（%s）", want, b.At, b.Note)
	}
	if b.Basis != "dpkg-log" {
		t.Fatalf("依据应为 dpkg-log，得到 %q", b.Basis)
	}
}

// 日志只剩十几条（被 logrotate 清过）时不能硬把第一簇当装机时刻，
// 否则用户后来批量装的包会被误判成系统包。
func TestDetectBaselineRejectsShortLog(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "var/log")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		"2026-11-25 09:00:00 install nginx:amd64 <none> 1.22.1",
		"2026-11-25 09:00:03 install nginx-common:amd64 <none> 1.22.1",
	}
	if err := os.WriteFile(filepath.Join(logDir, "dpkg.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	old := installRoot
	installRoot = dir
	defer func() { installRoot = old; resetCaches() }()
	resetCaches()

	if b := detectBaseline(); b.At != 0 || b.Basis != "unknown" {
		t.Fatalf("记录太少时应判为 unknown，得到 %+v", b)
	}
}

func TestDetectBaselineNoLog(t *testing.T) {
	old := installRoot
	installRoot = t.TempDir()
	defer func() { installRoot = old; resetCaches() }()
	resetCaches()

	b := detectBaseline()
	if b.At != 0 || b.Basis != "unknown" || b.Note == "" {
		t.Fatalf("没有日志时应给出 unknown 与说明，得到 %+v", b)
	}
}

// 分类是这一版的核心：装完系统就在的、和后来自己装的，必须分开。
func TestApplyClass(t *testing.T) {
	base := BaselineAt(1_700_000_000) // 装机基线
	cases := []struct {
		name     string
		pkg      Package
		auto     bool
		wantKind Kind
		wantProt bool
	}{
		{"装机时就在的包", Package{Name: "vim-tiny", Priority: "optional", InstalledAt: 1_699_999_000}, false, KindSystem, true},
		{"没有安装记录", Package{Name: "nano", Priority: "optional", InstalledAt: 0}, false, KindSystem, true},
		{"后装且手动", Package{Name: "tigervnc-standalone-server", Priority: "optional", InstalledAt: 1_700_086_400}, false, KindApp, false},
		{"后装但自动", Package{Name: "xserver-xorg-core", Priority: "optional", InstalledAt: 1_700_086_400}, true, KindDep, true},
		// 后装不等于能卸：Essential 与 Priority 仍然是硬闸。
		{"后装但 Essential", Package{Name: "bash", Priority: "required", Essential: true, InstalledAt: 1_700_086_400}, false, KindSystem, true},
		{"后装但 required", Package{Name: "libfoo", Priority: "required", InstalledAt: 1_700_086_400}, false, KindSystem, true},
		{"SSH 服务端", Package{Name: "openssh-server", Priority: "optional", InstalledAt: 1_700_086_400}, false, KindSystem, true},
	}
	for _, c := range cases {
		got := applyClass(c.pkg, c.auto, "6.1.0-31-amd64", base)
		if got.Kind != c.wantKind {
			t.Errorf("%s: kind=%q，期望 %q", c.name, got.Kind, c.wantKind)
		}
		if (got.Protected != "") != c.wantProt {
			t.Errorf("%s: protected=%q，期望有值=%v", c.name, got.Protected, c.wantProt)
		}
	}
}

// 判不出基线时一律按系统包处理——宁可不给卸，也不能误删。
func TestApplyClassWithoutBaseline(t *testing.T) {
	got := applyClass(Package{Name: "tigervnc-standalone-server", Priority: "optional", InstalledAt: 1_700_086_400},
		false, "", Baseline{Basis: "unknown"})
	if got.Kind != KindSystem || got.Protected == "" {
		t.Fatalf("没有基线时应归到系统包，得到 %+v", got)
	}
}

func TestProtectedReasonEssential(t *testing.T) {
	got := protectedReason(Package{Name: "some-essential-pkg", Priority: "optional", Essential: true}, "")
	if !strings.Contains(got, "Essential") {
		t.Fatalf("Essential 包应给出理由，得到 %q", got)
	}
}

func TestParseDpkgListEssential(t *testing.T) {
	// dpkg 对非 Essential 包在这一列输出空串（不是 "no"），两种都要认。
	out := "bash\t5.2.15\t1800\trequired\tinstall ok installed\tshell\tyes\n" +
		"tigervnc\t1.12\t4820\toptional\tinstall ok installed\tvnc\t\n"
	pkgs := parseDpkgList(out)
	if len(pkgs) != 2 {
		t.Fatalf("应解析 2 个包，得到 %d", len(pkgs))
	}
	if !pkgs[0].Essential {
		t.Fatalf("bash 的 Essential 没解析出来: %+v", pkgs[0])
	}
	if pkgs[1].Essential {
		t.Fatalf("tigervnc 不该是 Essential: %+v", pkgs[1])
	}
}
