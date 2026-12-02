// Package metrics 从 /proc 直接读取系统指标，不依赖 cgo 与第三方库。
//
// 之所以不用 gopsutil：这里只需要 6 个数字，自己读 /proc 更省内存，
// 也避免在低内存机器上多引一层依赖。非 Linux 平台返回零值并标记 Unsupported。
package metrics

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Snapshot 是一次采样结果。所有容量单位为字节。
type Snapshot struct {
	CPUPct    float64 `json:"cpu_pct"`
	MemTotal  uint64  `json:"mem_total"`
	MemUsed   uint64  `json:"mem_used"`
	SwapTotal uint64  `json:"swap_total"`
	SwapUsed  uint64  `json:"swap_used"`
	DiskTotal uint64  `json:"disk_total"`
	DiskUsed  uint64  `json:"disk_used"`
	// CPUReady 表示 CPUPct 是「算出来的」而不是「还没采到」。
	//
	// 占用率靠两次 /proc/stat 的差值，第一次采样只能取基线。之前前端拿
	// `cpu_pct` 的真假值判断有无数据，结果空闲机器上算出的 0%（真的 0）
	// 也被当成「没数据」画成一条杠——空闲不是故障。现在把「有没有读数」
	// 单独用一个字段表达，0% 就老实显示 0.0%。
	CPUReady   bool    `json:"cpu_ready"`
	Load1      float64 `json:"load1"`
	Load5      float64 `json:"load5"`
	Load15     float64 `json:"load15"`
	UptimeSec  uint64  `json:"uptime_sec"`
	Supported  bool    `json:"supported"`
	PanelRSS   uint64  `json:"panel_rss"`
	Goroutines int     `json:"goroutines"`
	// MemCache 是「可回收」的页缓存：被内核算进 MemAvail、内存紧张时
	// 随时能丢掉的那部分。
	//
	// 宿主机口径取 MemAvailable - MemFree；cgroup 口径取
	// memory.stat 的 file 减 shmem。三档满足 已用 + 可回收 + 空闲 = 总量。
	MemCache uint64 `json:"mem_cache"`
	// MemCacheAll 是 free(1) 的 buff/cache 列：Buffers + Cached +
	// SReclaimable，含没有 swap 时收不回来的 tmpfs。
	//
	// 它和 MemCache 的差额就是 MemParts.Cold——内核认为「不一定收得回来」
	// 的那块缓存，free 把它算在 used 里，面板也照此处理。
	// cgroup 口径没有这个区分，容器里为 0，前端据此不显示合计。
	MemCacheAll uint64 `json:"mem_cache_all,omitempty"`
	// MemFree 是真正闲置的页，直接取 meminfo 的 MemFree，与 free(1) 的
	// free 列一致。三档满足 已用 + 可回收 + 空闲 = 总量。
	MemFree uint64 `json:"mem_free"`
	// MemAvail 是内核估的「还能分给新进程多少」，即 meminfo 的 MemAvailable。
	//
	// 已用就是「总量 - MemAvail」，与 free(1) 的 used 列完全同口径——
	// 这是面板最常被拿来对照的数，口径一致比「精确到字节」更重要。
	//
	// 代价要说明白：MemAvailable 会从缓存里扣掉 min(页缓存/2, 水位) 当作
	// 「不一定收得回来」，于是缓存多的机器上 used 会偏高。那部分在浮层里
	// 单列为「页缓存（未计入可用）」，能一眼看出差额去哪了，不必猜泄漏。
	//
	// cgroup 口径没有对应的统计项，容器里为 0，前端据此隐藏这行说明。
	MemAvail uint64 `json:"mem_available,omitempty"`
	// Container 表示内存与 CPU 数据来自 cgroup 限额而非宿主机 /proc。
	// LXC 默认不挂 lxcfs 时，/proc 报的是宿主机数据，必须用 cgroup 纠正。
	Container bool `json:"container"`
	// MemParts 把 MemUsed 拆成能对上账的几块。
	//
	// 存在的理由：概览写「实际 313 MB」，用户往下看前 5 名进程只有 133 MB，
	// 第一反应是统计错了。其实差额是另外几十个小进程 + 内核 slab / 页表 /
	// 内核栈 + tmpfs，这些都不该出现在「进程排行」里，但必须能看到去处，
	// 否则这个数永远像凭空冒出来的。
	MemParts *MemParts `json:"mem_parts,omitempty"`
}

// MemParts 是「已用」的构成，各项之和等于 MemUsed。
//
// 「已用」与 free(1) 的 used 同口径（总量 - MemAvailable）：它既包括进程
// 与内核真正占着的页，也包括页缓存里内核认为不一定收得回的那一块
// （Cold）。后者单列出来，是为了让「已用比 htop 高」有处可查。
type MemParts struct {
	// Anon 进程匿名页：堆、栈、Go heap、mmap(MAP_ANON)。所有进程加总，不只前 5。
	Anon uint64 `json:"anon"`
	// Shmem tmpfs 与共享内存里收不回来的那部分（有 swap 时可能已被算进可用，
	// 这里只取落在已用里的量）。
	Shmem uint64 `json:"shmem"`
	// Kernel 不可回收的内核内存：slab（SUnreclaim）、内核栈、页表、per-cpu
	// 分配器、vmalloc 区。这几项都是内核自己占着的，页缓存一回收也不会还回来。
	Kernel uint64 `json:"kernel"`
	// Cold 页缓存里内核没算进可用的那块：MemCacheAll - MemCache。
	// 数据还是缓存，只是内核按 min(缓存/2, 水位) 认为不一定收得回来，
	// free 的 used 把它算成占用，面板保持一致。不含 tmpfs（已在 Shmem）。
	Cold uint64 `json:"cold,omitempty"`
	// Other 余项：`KReclaimable` 里非 slab 的部分、驱动与固件预留等
	// 没被 meminfo 单列的分配。实测在 960MB 的机器上约 50MB，属正常范围。
	Other uint64 `json:"other"`
}

// Collector 维护上一次的 CPU 计数，用于计算占用率。
type Collector struct {
	mu       sync.Mutex
	lastIdle uint64
	lastAll  uint64
	primed   bool
	// lastPct 是最近一次算出来的占用率，havePct 说明它是否可信。
	// 两次采样落在同一个时钟节拍里（间隔极短、机器全闲）时 dAll 可能是 0，
	// 这时沿用上一次的数，而不是把卡片打回「没数据」。
	lastPct float64
	havePct bool

	// cgroup 口径的 CPU 累计时间（容器里才用）
	cgPrimed bool
	cgLastU  uint64
	cgLastT  time.Time
	cgLastPc float64
	cgHave   bool
}

// cpuWarmup 是首次采样的最小观察窗口。
//
// 面板刚起来时第一屏就要有数字：只读一次 /proc/stat 拿不到差值，所以这里
// 主动等一小会儿再读第二次，把真实的差值算出来。100ms 足以跨过若干个时钟
// 节拍（HZ=100 时每 10ms 一个 tick），代价只在进程启动时付一次。
const cpuWarmup = 100 * time.Millisecond

// New 创建采集器，并立刻预热一次 CPU 采样。
//
// 为什么要预热：占用率是两次 /proc/stat 的差值，只读一次只能拿到基线，
// 面板第一屏就会是一格「—」。这里在启动时先读一次、等 cpuWarmup、再读
// 一次，把真实差值算出来；代价是进程启动慢 100ms，换来第一屏就有数。
func New() *Collector {
	c := &Collector{}
	if runtime.GOOS != "linux" {
		return c
	}
	c.mu.Lock()
	c.cpuPercentLocked() // 取基线
	if _, _, ok := cgroupCPU(); ok {
		c.cgroupPercentLocked() // 容器口径同样要先取基线
	}
	c.mu.Unlock()

	time.Sleep(cpuWarmup)

	c.mu.Lock()
	c.cpuPercentLocked() // 这时才有真实差值
	if _, _, ok := cgroupCPU(); ok {
		c.cgroupPercentLocked()
	}
	c.mu.Unlock()
	return c
}

// Collect 采集一次。CPU 占用需要两次采样之间的差值：New() 里已经预热过，
// 所以正常情况下第一次调用就带真实读数；只有 /proc/stat 读不到时才返回
// CPUReady=false，前端据此显示「—」。
func (c *Collector) Collect() Snapshot {
	s := Snapshot{
		Goroutines: runtime.NumGoroutine(),
		PanelRSS:   panelRSS(),
	}
	if runtime.GOOS != "linux" {
		return s
	}
	s.Supported = true

	mem := memInfo()
	s.MemTotal, s.MemUsed, s.MemCache, s.MemFree = mem.Total, mem.Used, mem.Cache, mem.Free
	s.MemCacheAll = mem.CacheAll
	s.MemAvail = mem.Avail
	s.SwapTotal, s.SwapUsed = mem.SwapTotal, mem.SwapUsed
	s.MemParts = mem.parts()

	// 只有 cgroup 限额明显小于物理内存时才认为读到了容器视角。
	// 真机上 memory.max 要么是 "max"，要么等于物理内存，这里不会命中。
	// 用量取「current - 可回收文件页」：memory.current 里含 page cache，
	// 面板更新一次写十几 MB 二进制就会让它涨一大截，直接展示会把
	// 可回收的缓存报成进程占用。
	//
	// cgroup 没有 MemAvailable，也就没有「缓存里有多少被内核算成可用」这个
	// 区分：已用里只留收不回来的 tmpfs，缓存合计与可回收是同一个数，
	// 所以 MemCacheAll 置 0，前端不显示那行合计。
	if lim, use, cache := cgroupMemDetail(); lim > 0 && lim < s.MemTotal {
		s.MemTotal, s.MemUsed, s.MemCache = lim, use, cache
		s.MemCacheAll = 0
		s.MemFree = memFreeOf(lim, use, cache)
		if use > lim {
			s.MemUsed = lim
		}
		s.Container = true
		// MemAvailable 是宿主机 /proc/meminfo 的数，容器里必须清掉，
		// 否则前端会拿宿主机剩余内存来解释本容器的占用。cgroup v2 没有
		// 对应的「可用」统计，宁可不显示这行说明。
		s.MemAvail = 0
		// 容器口径下 /proc/meminfo 的 anon/slab 是宿主机的，必须换成
		// 本 cgroup 的 memory.stat。
		s.MemParts = cgroupMemParts(s.MemUsed)
	}

	c.mu.Lock()
	if s.Container {
		if pct, ok := c.cgroupPercentLocked(); ok {
			s.CPUPct, s.CPUReady = pct, true
		} else {
			s.CPUPct, s.CPUReady = c.cpuPercentLocked()
		}
	} else {
		s.CPUPct, s.CPUReady = c.cpuPercentLocked()
	}
	c.mu.Unlock()

	s.Load1, s.Load5, s.Load15 = loadAvg()
	s.UptimeSec = uptime()
	s.DiskTotal, s.DiskUsed = diskUsage("/")
	return s
}

// cgroupPercentLocked 用 cgroup 的累计 CPU 时间算容器自身的占用率。
// 分母是「墙钟时间 × 配额核数」，所以 1 核配额跑满就是 100%。
func (c *Collector) cgroupPercentLocked() (float64, bool) {
	usage, cores, ok := cgroupCPU()
	if !ok {
		return c.cgLastPc, c.cgHave
	}
	now := time.Now()
	if !c.cgPrimed {
		c.cgLastU, c.cgLastT, c.cgPrimed = usage, now, true
		return 0, false
	}
	if usage < c.cgLastU {
		// 计数回退（容器迁移 / 计数重置），重新取基线
		c.cgLastU, c.cgLastT = usage, now
		return c.cgLastPc, c.cgHave
	}
	dU := float64(usage - c.cgLastU)
	dT := now.Sub(c.cgLastT).Seconds() * 1e6
	if dT <= 0 {
		// 同一个纳秒内取了两次，沿用上次的数
		return c.cgLastPc, c.cgHave
	}
	c.cgLastU, c.cgLastT = usage, now
	if cores <= 0 {
		// 没设 CPU 配额时，用可见核数当分母，口径与真机 /proc/stat 一致
		cores = float64(runtime.NumCPU())
	}
	if cores <= 0 {
		return c.cgLastPc, c.cgHave
	}
	pct := clampPct(dU / (dT * cores) * 100)
	c.cgLastPc, c.cgHave = pct, true
	return pct, true
}

// cpuPercentLocked 用 /proc/stat 的累计节拍算整机占用率。
//
// 第二个返回值是「这个数可不可信」：读不到 /proc/stat、或只取了一次基线时
// 为 false，前端据此显示「—」；算出的是 0%（机器真空闲）时为 true，
// 前端照实显示 0.0%——空闲不该被画成没数据。
func (c *Collector) cpuPercentLocked() (float64, bool) {
	total, idle, ok := readProcStat()
	if !ok {
		return c.lastPct, c.havePct
	}

	if !c.primed {
		c.lastAll, c.lastIdle, c.primed = total, idle, true
		return 0, false
	}

	// 计数回退：CPU 热插拔、迁移到新宿主机后 /proc/stat 会从头计数。
	// 直接取差会得到一个负的 dAll，这里重新取基线，沿用上一次的读数。
	if total < c.lastAll || idle < c.lastIdle {
		c.lastAll, c.lastIdle = total, idle
		return c.lastPct, c.havePct
	}

	dAll := float64(total - c.lastAll)
	dIdle := float64(idle - c.lastIdle)
	// 两次采样落在同一个时钟节拍里（间隔小于 10ms、或机器全闲）：
	// 没有可算的差值，沿用上一次的数，别把卡片打回「—」。
	if dAll <= 0 {
		return c.lastPct, c.havePct
	}
	c.lastAll, c.lastIdle = total, idle

	pct := clampPct((dAll - dIdle) / dAll * 100)
	c.lastPct, c.havePct = pct, true
	return pct, true
}

// clampPct 把占用率压在 0–100 之间。逐核相加的抖动偶尔会算出 100.4%。
func clampPct(pct float64) float64 {
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// readProcStat 读 /proc/stat 的 cpu 汇总行，返回累计节拍与其中空闲的部分。
func readProcStat() (total, idle uint64, ok bool) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0, 0, false
	}
	fields := strings.Fields(sc.Text())
	if len(fields) < 8 || fields[0] != "cpu" {
		return 0, 0, false
	}
	for i := 1; i < len(fields); i++ {
		v, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			return 0, 0, false
		}
		total += v
		// idle + iowait 视为空闲
		if i == 4 || i == 5 {
			idle += v
		}
	}
	return total, idle, true
}

// memStats 是 /proc/meminfo 换算出来的内存三档。单位字节。
type memStats struct {
	Total     uint64
	Used      uint64 // 已用：总量 - MemAvailable，与 free(1) 的 used 同口径
	Cache     uint64 // 可回收：MemAvailable - MemFree，随时能被内核丢掉
	CacheAll  uint64 // free 的 buff/cache：Buffers + Cached + SReclaimable，含 tmpfs
	Cold      uint64 // CacheAll - Cache：缓存里内核没算进可用的部分，已含在 Used 里
	Free      uint64 // 真正闲置：MemFree
	Avail     uint64 // 内核估算的可用量：MemAvailable，等于 总量 - Used
	SwapTotal uint64
	SwapUsed  uint64

	// 以下三项是 Used 的组成部分，从 /proc/meminfo 直接读到。
	Anon   uint64 // AnonPages
	Shmem  uint64 // Shmem（tmpfs / 共享内存）
	Kernel uint64 // SUnreclaim + KernelStack + PageTables + Percpu + SecPageTables + VmallocUsed
}

// parts 把 memStats 里的构成转成对外结构，余项兜在 Other 里。
func (m memStats) parts() *MemParts {
	anon, kernel := m.Anon, m.Kernel

	// tmpfs 只有「收不回来」的那部分才算进已用：没有 swap 时它全在 Cold 里；
	// 有 swap 时一部分已被算成可用，按 Cold 封顶，避免把它算两遍。
	shmem := m.Shmem
	if shmem > m.Cold {
		shmem = m.Cold
	}
	cold := m.Cold - shmem

	if sum := anon + shmem + kernel + cold; sum > m.Used && sum > 0 {
		// 理论上四者不会超过 Used，但 meminfo 的多行是分别采样的，
		// 抖动时可能自相矛盾。按比例压到 Used 以内，否则前端会出现
		// 「构成比总数还大」这种一眼假的数据。最后一项取余数，
		// 避免整除截断让各项之和差几个字节。
		anon = m.Used * anon / sum
		shmem = m.Used * shmem / sum
		kernel = m.Used * kernel / sum
		cold = m.Used - anon - shmem - kernel
	}

	p := &MemParts{Anon: anon, Shmem: shmem, Kernel: kernel, Cold: cold}
	if sum := anon + shmem + kernel + cold; sum < m.Used {
		p.Other = m.Used - sum
	}
	return p
}

// MemSnapshot 是内存清理前后比对用的原始口径，单位字节。
//
// 只暴露 drop_caches 关心的几项：清理前读一次、清理后再读一次，差值就是
// 这个动作真正换来的空间。主线是 Available——面板的「已用」就是
// 总量 - Available，拿它算才知道清理后数字为什么会变、变了多少。
type MemSnapshot struct {
	Total     uint64 `json:"total"`
	Available uint64 `json:"available"`
	Free      uint64 `json:"free"`
	// CacheAll 是 free(1) 的 buff/cache 列：Buffers + Cached + SReclaimable，含 tmpfs。
	CacheAll  uint64 `json:"cache_all"`
	SwapTotal uint64 `json:"swap_total"`
	SwapUsed  uint64 `json:"swap_used"`
	// Dirty 与 Writeback 决定 sync 要不要等：没有脏页时丢弃缓存是瞬时的。
	Dirty     uint64 `json:"dirty"`
	Writeback uint64 `json:"writeback"`
}

// ReadMemSnapshot 读一次 /proc/meminfo。第二个返回值为 false 表示当前环境
// 读不到（非 Linux、或容器里 /proc 被裁剪），调用方据此判断功能是否可用。
func ReadMemSnapshot() (MemSnapshot, bool) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return MemSnapshot{}, false
	}
	v := parseMeminfoVals(string(raw))
	if v["MemTotal"] == 0 {
		return MemSnapshot{}, false
	}
	s := MemSnapshot{
		Total:     v["MemTotal"],
		Available: v["MemAvailable"],
		Free:      v["MemFree"],
		CacheAll:  v["Buffers"] + v["Cached"] + v["SReclaimable"],
		SwapTotal: v["SwapTotal"],
		Dirty:     v["Dirty"],
		Writeback: v["Writeback"],
	}
	if s.SwapTotal > v["SwapFree"] {
		s.SwapUsed = s.SwapTotal - v["SwapFree"]
	}
	// 3.14 之前没有 MemAvailable，退回「空闲 + 缓存」。
	if s.Available == 0 || s.Available > s.Total {
		s.Available = s.Free + s.CacheAll
		if s.Available > s.Total {
			s.Available = s.Total
		}
	}
	return s, true
}

func memInfo() memStats {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return memStats{}
	}
	return parseMemInfo(string(raw))
}

// parseMemInfo 把 /proc/meminfo 的内容拆成「已用 / 可回收 / 空闲」。
//
// 口径与 free(1) 对齐，用户拿 SSH 里的 `free -h` 一比就能对上：
//
//	已用   = 总量 - MemAvailable
//	可回收 = MemAvailable - MemFree
//	空闲   = MemFree
//	合计   = Buffers + Cached + SReclaimable（free 的 buff/cache 列）
//
// 三档必然满足 已用 + 可回收 + 空闲 = 总量，因为可回收就是从可用量里
// 减出来的。合计与可回收的差额是 Cold：缓存里内核按 min(缓存/2, 水位)
// 判断「不一定收得回来」的那部分——它还在缓存里，但 free 的 used 已经
// 把它算成占用，面板保持一致，并在浮层里单列，差额去哪了一眼能看到。
//
// 为什么不再用 htop 的 `总量 - 空闲 - 缓存`：那个数把全部页缓存都当可回收，
// 一台 960MB 的机器上比 free 低 150MB。数字更好看，但和系统自带工具对不上，
// 排查时反而要多解释一遍。真要看「还能撑多少」，可回收与空闲两档都摆着。
func parseMemInfo(raw string) memStats {
	vals := parseMeminfoVals(raw)

	var m memStats
	m.Total = vals["MemTotal"]

	free, hasFree := vals["MemFree"]
	avail, hasAvail := vals["MemAvailable"]

	// 3.14 之前的内核没有 MemAvailable，退回「空闲 + 缓存」当可用量。
	// 可用量也不可能超过总量（LXC 里 meminfo 会报出这种自相矛盾的值）。
	if !hasAvail || avail == 0 || avail > m.Total {
		avail = free + vals["Buffers"] + vals["Cached"]
	}
	if avail > m.Total {
		avail = m.Total
	}
	m.Avail = avail
	m.Used = m.Total - avail

	// free 的 buff/cache 列：含 tmpfs，它没有 swap 时收不回来。
	m.CacheAll = vals["Buffers"] + vals["Cached"] + vals["SReclaimable"]
	if m.CacheAll > m.Total {
		m.CacheAll = m.Total
	}

	if hasFree {
		// 空闲不可能超过可用量，超过说明 meminfo 自相矛盾。
		if free > avail {
			free = avail
		}
		m.Free = free
		// 可用量里超出空闲的部分，就是内核认为随时能丢的页缓存。
		m.Cache = avail - free
	} else {
		// 裁剪过的 meminfo（部分容器镜像删掉了 MemFree 这一行）：
		// 以可用量为锚，缓存最多占满可用量，剩下的算空闲。
		m.Cache = m.CacheAll
		if m.Cache > avail {
			m.Cache = avail
		}
		m.Free = avail - m.Cache
	}
	if m.Cache > m.CacheAll {
		m.Cache = m.CacheAll
	}

	// 冷缓存：合计里没被算进可用的那块，已经包括在已用里。
	// 没有 MemFree 时连空闲都不知道，冷热无从区分，不硬猜。
	if hasFree && m.CacheAll > m.Cache {
		m.Cold = m.CacheAll - m.Cache
	}
	if m.Cold > m.Used {
		m.Cold = m.Used
	}

	// 「已用」的构成，余项由 parts() 兜到 Other。
	m.Anon = vals["AnonPages"]
	m.Shmem = vals["Shmem"]
	m.Kernel = vals["SUnreclaim"] + vals["KernelStack"] + vals["PageTables"] +
		vals["Percpu"] + vals["SecPageTables"] + vals["VmallocUsed"]

	m.SwapTotal = vals["SwapTotal"]
	if m.SwapTotal > vals["SwapFree"] {
		m.SwapUsed = m.SwapTotal - vals["SwapFree"]
	}
	return m
}

// memFreeOf 算限额里还剩多少，同样要防 uint64 下溢。
func memFreeOf(total, used, cache uint64) uint64 {
	if used >= total {
		return 0
	}
	if cache >= total-used {
		return 0
	}
	return total - used - cache
}

// parseMeminfoVals 把 meminfo 的文本读成 键 → 字节数。
func parseMeminfoVals(raw string) map[string]uint64 {
	vals := make(map[string]uint64, 32)
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		rest := strings.Fields(line[i+1:])
		if len(rest) == 0 {
			continue
		}
		v, err := strconv.ParseUint(rest[0], 10, 64)
		if err != nil {
			continue
		}
		// /proc/meminfo 单位是 kB
		vals[line[:i]] = v * 1024
	}
	return vals
}

func loadAvg() (a, b, c float64) {
	raw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 3 {
		return
	}
	a, _ = strconv.ParseFloat(fields[0], 64)
	b, _ = strconv.ParseFloat(fields[1], 64)
	c, _ = strconv.ParseFloat(fields[2], 64)
	return
}

func uptime() uint64 {
	raw, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	if v < 0 {
		return 0
	}
	return uint64(v)
}

// panelRSS 读取面板自身常驻内存，用于验证「空载 ≤ 50MB」这条硬指标。
func panelRSS() uint64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return v * 1024
	}
	return 0
}
