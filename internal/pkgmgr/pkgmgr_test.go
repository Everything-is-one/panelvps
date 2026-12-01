package pkgmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dpkg-query 的输出里混着「已删但残留配置」的包，它们不该出现在卸载列表里：
// 用户点卸载只会得到一句 "Package is not installed"。
func TestParseDpkgListFiltersNotInstalled(t *testing.T) {
	out := strings.Join([]string{
		"tigervnc-standalone-server\t1.12.0+dfsg-8\t4820\toptional\tinstall ok installed\tVirtual network computing server software",
		"nginx\t1.22.1-9\t1800\toptional\tdeinstall ok config-files\tSmall, powerful, scalable web/proxy server",
		"libc6\t2.36-9+deb12u4\t13000\trequired\tinstall ok installed\tGNU C Library",
		"",
	}, "\n")

	pkgs := parseDpkgList(out)
	if len(pkgs) != 2 {
		t.Fatalf("应只保留 2 个已安装包，实际 %d", len(pkgs))
	}
	if pkgs[0].Name != "tigervnc-standalone-server" {
		t.Fatalf("包名解析错误: %q", pkgs[0].Name)
	}
	if pkgs[0].SizeKB != 4820 {
		t.Fatalf("Installed-Size 解析错误: %d", pkgs[0].SizeKB)
	}
	if pkgs[0].Summary != "Virtual network computing server software" {
		t.Fatalf("说明解析错误: %q", pkgs[0].Summary)
	}
	if pkgs[1].Priority != "required" {
		t.Fatalf("Priority 解析错误: %q", pkgs[1].Priority)
	}
}

// 有些包的 binary:Summary 是空的，dpkg-query 就只输出 5 个字段。
// 以前用 strings.Split 后直接取 f[5] 会越界 panic。
func TestParseDpkgListToleratesMissingSummary(t *testing.T) {
	pkgs := parseDpkgList("foo\t1.0\t12\telective\tinstall ok installed\n")
	if len(pkgs) != 1 || pkgs[0].Summary != "" {
		t.Fatalf("缺 Summary 时应留空而不是崩: %+v", pkgs)
	}
}

func TestReadAutoInstalled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "var/lib/apt/extended_states")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Join([]string{
		"Package: libc6",
		"Architecture: amd64",
		"Auto-Installed: 1",
		"",
		"Package: tigervnc-standalone-server",
		"Architecture: amd64",
		"Auto-Installed: 0",
		"",
		"Package: xserver-xorg-core",
		"Architecture: amd64",
		"Auto-Installed: 1",
		"",
	}, "\n")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	old := installRoot
	installRoot = dir
	defer func() { installRoot = old }()

	got := readAutoInstalled()
	if !got["libc6"] || !got["xserver-xorg-core"] {
		t.Fatalf("自动安装的包没识别出来: %v", got)
	}
	if got["tigervnc-standalone-server"] {
		t.Fatal("手动安装的包被误判成自动安装")
	}
}

// 文件不存在时不能报错：新装系统上根本没有 extended_states。
func TestReadAutoInstalledMissingFile(t *testing.T) {
	old := installRoot
	installRoot = t.TempDir()
	defer func() { installRoot = old }()
	if got := readAutoInstalled(); len(got) != 0 {
		t.Fatalf("文件不存在时应返回空集合: %v", got)
	}
}

func TestProtectedReason(t *testing.T) {
	cases := []struct {
		pkg    Package
		kernel string
		want   string
	}{
		{Package{Name: "systemd", Priority: "important"}, "6.1.0-31-amd64", "init 系统"},
		{Package{Name: "openssh-server", Priority: "optional"}, "", "SSH 登录"},
		{Package{Name: "libfoo", Priority: "required"}, "", "Priority: required"},
		{Package{Name: "bar", Priority: "important"}, "", "Priority: important"},
		{Package{Name: "linux-image-6.1.0-31-amd64", Priority: "optional"}, "6.1.0-31-amd64", "当前正在运行的内核"},
		{Package{Name: "linux-image-6.1.0-28-amd64", Priority: "optional"}, "6.1.0-31-amd64", ""},
		{Package{Name: "tigervnc-standalone-server", Priority: "optional"}, "6.1.0-31-amd64", ""},
		{Package{Name: "nginx", Priority: "optional"}, "", ""},
	}
	for _, c := range cases {
		got := protectedReason(c.pkg, c.kernel)
		if c.want == "" {
			if got != "" {
				t.Errorf("%s 不该被保护，却给出 %q", c.pkg.Name, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s 的保护理由应含 %q，实际 %q", c.pkg.Name, c.want, got)
		}
	}
}

// apt-get -s 的真实输出片段（Debian 12）。
func TestParseSimulationPurge(t *testing.T) {
	out := `NOTE: This is only a simulation!
      apt-get needs root privileges for real execution.
Reading package lists...
Building dependency tree...
Reading state information...
The following packages will be REMOVED:
  tigervnc-standalone-server* xserver-xorg-core* xfce4*
0 upgraded, 0 newly installed, 3 to remove and 0 not upgraded.
After this operation, 1,234 MB disk space will be freed.
`
	res := parseSimulation(out)
	want := []string{"tigervnc-standalone-server", "xserver-xorg-core", "xfce4"}
	if len(res.Removes) != len(want) {
		t.Fatalf("删除清单数量不对: %v", res.Removes)
	}
	for i, w := range want {
		if res.Removes[i] != w {
			t.Errorf("第 %d 项应为 %s，实际 %s", i, w, res.Removes[i])
		}
	}
	if res.FreedKB != 1234*1024 {
		t.Fatalf("释放空间解析错误: %d KB", res.FreedKB)
	}
}

// 老版本 apt 的措辞是 "will be REMOVED and PURGED"，且清单会折行。
func TestParseSimulationWrapped(t *testing.T) {
	out := `The following packages will be REMOVED and PURGED:
  imagemagick imagemagick-6-common libmagickcore-6.q16-6
  libmagickwand-6.q16-6
0 upgraded, 0 newly installed, 4 to remove and 0 not upgraded.
After this operation, 8,192 kB disk space will be freed.
`
	res := parseSimulation(out)
	if len(res.Removes) != 4 {
		t.Fatalf("折行清单应解析出 4 个包: %v", res.Removes)
	}
	if res.Removes[3] != "libmagickwand-6.q16-6" {
		t.Fatalf("第二行解析错误: %v", res.Removes)
	}
	if res.FreedKB != 8192 {
		t.Fatalf("kB 单位解析错误: %d", res.FreedKB)
	}
}

// 没有可删的包时（包名写错、或已卸载），清单为空且不该 panic。
func TestParseSimulationNoRemoval(t *testing.T) {
	out := `Reading package lists...
Building dependency tree...
Package 'nosuchpkg' is not installed, so not removed
0 upgraded, 0 newly installed, 0 to remove and 0 not upgraded.
`
	res := parseSimulation(out)
	if len(res.Removes) != 0 {
		t.Fatalf("不该解析出删除项: %v", res.Removes)
	}
	if res.FreedKB != 0 {
		t.Fatalf("不该解析出释放空间: %d", res.FreedKB)
	}
}

func TestParseFreedKB(t *testing.T) {
	cases := map[string]int64{
		"After this operation, 8,192 kB disk space will be freed.": 8192,
		"After this operation, 1,234 MB disk space will be freed.": 1234 * 1024,
		"After this operation, 2.5 GB disk space will be freed.":   2560 * 1024,
		"After this operation, 1024 B disk space will be freed.":   1,
		"After this operation, 0 B disk space will be freed.":      0,
	}
	for line, want := range cases {
		if got := parseFreedKB(line); got != want {
			t.Errorf("%q => %d，期望 %d", line, got, want)
		}
	}
}

func TestParseOwnerLine(t *testing.T) {
	cases := map[string]string{
		"xserver-xorg-core: /usr/lib/xorg/Xorg":          "xserver-xorg-core",
		"libfoo:amd64: /usr/lib/x86_64-linux-gnu/lib.so": "libfoo",
		"tigervnc-standalone-server: /usr/bin/Xtigervnc": "tigervnc-standalone-server",
	}
	for in, want := range cases {
		got, err := parseOwnerLine(in)
		if err != nil || got != want {
			t.Errorf("%q => %q, %v；期望 %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "dpkg-query: no path found matching pattern /usr/local/bin/xray"} {
		if _, err := parseOwnerLine(bad); err == nil {
			t.Errorf("%q 应判为不属于任何包", bad)
		}
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"nginx", "tigervnc-standalone-server", "libc6", "g++"} {
		if err := validName(ok); err != nil {
			t.Errorf("%s 应合法: %v", ok, err)
		}
	}
	// 防注入：包名只允许 apt 认得的字符，不给 "-o APT::..." 这类参数留缝。
	for _, bad := range []string{"", "-o", "nginx; rm -rf /", "../etc", "a b", "NGINX"} {
		if err := validName(bad); err == nil {
			t.Errorf("%q 应判为非法包名", bad)
		}
	}
}
