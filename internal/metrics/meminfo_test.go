package metrics

import "testing"

// 单位换算统一按 kB → 字节，测试里也用 kB 写，读起来和真实文件一致。
const kb = 1024

// 口径与 free(1) 对齐：已用 = 总量 - MemAvailable，可回收 = 可用 - 空闲。
// 用户拿 SSH 里的 free -h 对照时，第一个数必须完全一致。
func TestParseMemInfoMatchesFreeUsed(t *testing.T) {
	raw := `MemTotal:        2048000 kB
MemFree:          200000 kB
MemAvailable:     900000 kB
Buffers:           50000 kB
Cached:           700000 kB
SReclaimable:      40000 kB
Shmem:             20000 kB
SwapTotal:        524288 kB
SwapFree:         262144 kB
`
	m := parseMemInfo(raw)

	if want := uint64(2048000) * kb; m.Total != want {
		t.Fatalf("Total = %d, want %d", m.Total, want)
	}
	// 已用 = 总量 - MemAvailable = 2048000 - 900000 = 1148000
	if want := uint64(1148000) * kb; m.Used != want {
		t.Fatalf("Used = %d, want %d（free 的 used）", m.Used, want)
	}
	// 可回收 = 可用 - 空闲 = 900000 - 200000 = 700000
	if want := uint64(700000) * kb; m.Cache != want {
		t.Fatalf("Cache = %d, want %d（可用 - 空闲）", m.Cache, want)
	}
	// buff/cache 合计 = 50000 + 700000 + 40000，与 free 的 buff/cache 列一致
	if want := uint64(790000) * kb; m.CacheAll != want {
		t.Fatalf("CacheAll = %d, want %d", m.CacheAll, want)
	}
	// 冷缓存 = 合计 - 可回收 = 90000，已经含在已用里
	if want := uint64(90000) * kb; m.Cold != want {
		t.Fatalf("Cold = %d, want %d", m.Cold, want)
	}
	if want := uint64(200000) * kb; m.Free != want {
		t.Fatalf("Free = %d, want %d（MemFree）", m.Free, want)
	}
	if want := uint64(900000) * kb; m.Avail != want {
		t.Fatalf("Avail = %d, want %d", m.Avail, want)
	}
	if m.Used+m.Cache+m.Free != m.Total {
		t.Fatalf("三档之和 %d != 总量 %d", m.Used+m.Cache+m.Free, m.Total)
	}
	if m.SwapUsed != uint64(262144)*kb {
		t.Fatalf("SwapUsed = %d, want %d", m.SwapUsed, uint64(262144)*kb)
	}
}

// 3.14 之前的内核没有 MemAvailable，用「空闲 + 缓存」当可用量，
// 三档仍要凑得齐、且不出现负的已用。
func TestParseMemInfoWithoutAvailable(t *testing.T) {
	raw := `MemTotal:        1000000 kB
MemFree:          100000 kB
Buffers:           50000 kB
Cached:           400000 kB
`
	m := parseMemInfo(raw)

	// 可用 = 100000 + 50000 + 400000 = 550000
	if want := uint64(550000) * kb; m.Avail != want {
		t.Fatalf("Avail = %d, want %d", m.Avail, want)
	}
	if want := uint64(450000) * kb; m.Used != want {
		t.Fatalf("Used = %d, want %d", m.Used, want)
	}
	if want := uint64(450000) * kb; m.Cache != want {
		t.Fatalf("Cache = %d, want %d", m.Cache, want)
	}
	if m.Cold != 0 {
		t.Fatalf("Cold = %d, want 0（缓存全被算成可用）", m.Cold)
	}
	if m.Used+m.Cache+m.Free != m.Total {
		t.Fatalf("三档之和 %d != 总量 %d", m.Used+m.Cache+m.Free, m.Total)
	}
}

// 没有 MemFree 的精简 meminfo（部分容器镜像会删掉这一行）：
// 以可用量为锚，缓存最多占满可用量，不能算出负数。
func TestParseMemInfoClampsCache(t *testing.T) {
	raw := `MemTotal:        1000000 kB
MemAvailable:     100000 kB
Cached:           800000 kB
Buffers:           50000 kB
`
	m := parseMemInfo(raw)

	if want := uint64(900000) * kb; m.Used != want {
		t.Fatalf("Used = %d, want %d", m.Used, want)
	}
	if want := uint64(100000) * kb; m.Cache != want {
		t.Fatalf("Cache = %d, want %d（夹到可用量）", m.Cache, want)
	}
	if m.Free != 0 {
		t.Fatalf("Free = %d, want 0", m.Free)
	}
	if m.Cold != 0 {
		t.Fatalf("Cold = %d, want 0（没有 MemFree 时无从区分冷热）", m.Cold)
	}
}

// tmpfs 挂得多时 Shmem 可能比 Cached 还大：不能算出负的缓存，
// 也不能把「已经被算成可用」的 tmpfs 硬塞进构成里。
func TestParseMemInfoShmemLargerThanCached(t *testing.T) {
	raw := `MemTotal:        1000000 kB
MemAvailable:     800000 kB
Cached:           100000 kB
Buffers:               0 kB
Shmem:            300000 kB
`
	m := parseMemInfo(raw)
	if want := uint64(100000) * kb; m.Cache != want {
		t.Fatalf("Cache = %d, want %d", m.Cache, want)
	}
	if want := uint64(200000) * kb; m.Used != want {
		t.Fatalf("Used = %d, want %d", m.Used, want)
	}
	if m.CacheAll > m.Total {
		t.Fatalf("CacheAll = %d 超过总量", m.CacheAll)
	}
	p := m.parts()
	// 冷缓存为 0（缓存全被算成可用），tmpfs 就不该出现在已用的构成里
	if p.Shmem != 0 {
		t.Fatalf("Shmem = %d, want 0（这部分 tmpfs 已被算成可用）", p.Shmem)
	}
	if sum := p.Anon + p.Shmem + p.Kernel + p.Cold + p.Other; sum != m.Used {
		t.Fatalf("构成之和 %d != 已用 %d", sum, m.Used)
	}
}

// 冷缓存不能超过已用：缓存再多，已用里最多也就这么多。
func TestParseMemInfoColdClampedToUsed(t *testing.T) {
	raw := `MemTotal:        1000000 kB
MemFree:          900000 kB
Cached:           800000 kB
Buffers:           50000 kB
SReclaimable:      60000 kB
Shmem:                 0 kB
`
	m := parseMemInfo(raw)
	// 老内核路径：可用 = 900000 + 50000 + 400000... 这里只有 Cached 800000
	// 可用 = 900000 + 50000 + 800000 = 1750000，夹到总量 1000000 → 已用 0
	if m.Used != 0 {
		t.Fatalf("Used = %d, want 0（可用量超过总量，夹到总量）", m.Used)
	}
	if m.Cold != 0 {
		t.Fatalf("Cold = %d, want 0", m.Cold)
	}
	if m.Used+m.Cache+m.Free != m.Total {
		t.Fatalf("三档之和 %d != 总量 %d", m.Used+m.Cache+m.Free, m.Total)
	}
}

// 构造成分能对上账：匿名 + tmpfs + 内核 + 冷缓存 + 余项 = 已用。
func TestParseMemInfoParts(t *testing.T) {
	raw := `MemTotal:        1000000 kB
MemFree:          100000 kB
MemAvailable:     700000 kB
Buffers:           20000 kB
Cached:           640000 kB
SReclaimable:      30000 kB
Shmem:             20000 kB
AnonPages:        150000 kB
SUnreclaim:        20000 kB
KernelStack:        2000 kB
PageTables:         8000 kB
Percpu:             3000 kB
VmallocUsed:        4000 kB
`
	m := parseMemInfo(raw)
	p := m.parts()

	// 已用 = 1000000 - 700000 = 300000
	if want := uint64(300000) * kb; m.Used != want {
		t.Fatalf("Used = %d, want %d", m.Used, want)
	}
	// 可回收 = 700000 - 100000 = 600000；合计 = 690000；冷缓存 = 90000
	if want := uint64(600000) * kb; m.Cache != want {
		t.Fatalf("Cache = %d, want %d", m.Cache, want)
	}
	if want := uint64(90000) * kb; m.Cold != want {
		t.Fatalf("Cold = %d, want %d", m.Cold, want)
	}
	if want := uint64(150000) * kb; p.Anon != want {
		t.Fatalf("Anon = %d, want %d", p.Anon, want)
	}
	if want := uint64(20000) * kb; p.Shmem != want {
		t.Fatalf("Shmem = %d, want %d", p.Shmem, want)
	}
	// 20000 + 2000 + 8000 + 3000 + 4000（slab + 内核栈 + 页表 + percpu + vmalloc）
	if want := uint64(37000) * kb; p.Kernel != want {
		t.Fatalf("Kernel = %d, want %d", p.Kernel, want)
	}
	// 冷缓存里扣掉 tmpfs：90000 - 20000 = 70000
	if want := uint64(70000) * kb; p.Cold != want {
		t.Fatalf("Cold = %d, want %d", p.Cold, want)
	}
	// 300000 - 150000 - 20000 - 37000 - 70000
	if want := uint64(23000) * kb; p.Other != want {
		t.Fatalf("Other = %d, want %d", p.Other, want)
	}
	if sum := p.Anon + p.Shmem + p.Kernel + p.Cold + p.Other; sum != m.Used {
		t.Fatalf("构成之和 %d != 已用 %d", sum, m.Used)
	}
}

// 现场数据（960MB 的 KVM 小机器），free -m 报：
//
//	used 291  free 327  buff/cache 493  available 668
//
// 面板的已用必须与 free 的 used 完全一致；其中约 151MB 是「冷缓存」——
// 缓存里内核按 min(缓存/2, 水位) 认为不一定收得回的那块。它单列在浮层里，
// 用户看到「已用比 htop 高」时能一眼找到差额，不必去查不存在的泄漏。
func TestParseMemInfoLiveSmallVM(t *testing.T) {
	raw := `MemTotal:         983500 kB
MemFree:          334848 kB
MemAvailable:     684556 kB
Buffers:            1200 kB
Cached:           446500 kB
SReclaimable:      57506 kB
Shmem:              2020 kB
AnonPages:         56568 kB
SUnreclaim:        22572 kB
KernelStack:        1524 kB
PageTables:         1224 kB
SwapTotal:       1047552 kB
SwapFree:        1047552 kB
`
	m := parseMemInfo(raw)

	// 983500 - 684556 = 298944 kB ≈ 291 MiB，与 free -m 的 used 一致
	if got, want := m.Used/kb/1024, uint64(291); got != want {
		t.Fatalf("Used = %d MB, want %d MB（free -m：used 291）", got, want)
	}
	// 可用 - 空闲 = 684556 - 334848 = 349708 kB ≈ 341 MiB
	if got, want := m.Cache/kb/1024, uint64(341); got != want {
		t.Fatalf("Cache = %d MB, want %d MB", got, want)
	}
	// 合计 = 1200 + 446500 + 57506 = 505206 kB ≈ 493 MiB，与 free 的 buff/cache 一致
	if got, want := m.CacheAll/kb/1024, uint64(493); got != want {
		t.Fatalf("CacheAll = %d MB, want %d MB（free -m：buff/cache 493）", got, want)
	}
	// 冷缓存 = 505206 - 349708 = 155498 kB ≈ 151 MiB
	if got, want := m.Cold/kb/1024, uint64(151); got != want {
		t.Fatalf("Cold = %d MB, want %d MB", got, want)
	}
	if m.Used+m.Cache+m.Free != m.Total {
		t.Fatalf("三档之和 %d != 总量 %d", m.Used+m.Cache+m.Free, m.Total)
	}
	// 回归护栏：htop 口径的 138MB 不该再出现，panel 与 free 保持一致
	if got := m.Used / kb / 1024; got < 285 || got > 298 {
		t.Fatalf("Used = %d MB，已偏离 free 的 291MB", got)
	}

	p := m.parts()
	if got, want := p.Anon/kb/1024, uint64(55); got != want {
		t.Fatalf("Anon = %d MB, want %d MB（AnonPages）", got, want)
	}
	if sum := p.Anon + p.Shmem + p.Kernel + p.Cold + p.Other; sum != m.Used {
		t.Fatalf("构成之和 %d != 已用 %d", sum, m.Used)
	}
	if m.SwapUsed != 0 {
		t.Fatalf("SwapUsed = %d, want 0", m.SwapUsed)
	}
}

// meminfo 多行分别采样，抖动时成分之和可能超过已用，必须按比例压回去，
// 否则前端会出现「各分项加起来比总数还大」的假数据。
func TestParseMemInfoPartsClamped(t *testing.T) {
	raw := `MemTotal:        1000000 kB
MemFree:          900000 kB
MemAvailable:     950000 kB
Cached:                0 kB
AnonPages:        200000 kB
Shmem:            100000 kB
SUnreclaim:        50000 kB
`
	m := parseMemInfo(raw)
	p := m.parts()

	if sum := p.Anon + p.Shmem + p.Kernel + p.Cold + p.Other; sum > m.Used {
		t.Fatalf("构成之和 %d 超过已用 %d", sum, m.Used)
	}
	if p.Other != 0 {
		t.Fatalf("压回之后不该还有余项，得到 %d", p.Other)
	}
	if !(p.Anon > p.Kernel) {
		t.Fatalf("比例没保住：anon=%d kernel=%d", p.Anon, p.Kernel)
	}
}

func TestMemFreeOf(t *testing.T) {
	cases := []struct{ total, used, cache, want uint64 }{
		{100, 40, 30, 30},
		{100, 100, 0, 0},
		{100, 90, 20, 0}, // 缓存把剩余吃超了
		{0, 0, 0, 0},
	}
	for _, c := range cases {
		if got := memFreeOf(c.total, c.used, c.cache); got != c.want {
			t.Fatalf("memFreeOf(%d,%d,%d) = %d, want %d", c.total, c.used, c.cache, got, c.want)
		}
	}
}
