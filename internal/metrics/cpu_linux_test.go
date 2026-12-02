//go:build linux

package metrics

import (
	"os"
	"runtime"
	"testing"
)

// TestCollectorCPUReadyAfterWarmup 盯住「第一屏就有 CPU 数」这条：
// New() 内部已经预热过（读基线 → 等 100ms → 再读），所以第一次 Collect
// 就该带真实读数，CPUReady 必须是 true。之前这里返回 0 且没有就绪标记，
// 前端只能把「0%」当成「没数据」，空闲机器上永远是一条杠。
func TestCollectorCPUReadyAfterWarmup(t *testing.T) {
	if _, err := os.Stat("/proc/stat"); err != nil {
		t.Skip("没有 /proc/stat，跳过")
	}
	c := New()
	s := c.Collect()
	if !s.CPUReady {
		t.Fatalf("预热后 CPUReady 仍为 false，第一屏会显示「—」")
	}
	if s.CPUPct < 0 || s.CPUPct > 100 {
		t.Fatalf("CPUPct = %v，超出 0–100", s.CPUPct)
	}
}

// TestCollectorIdleZeroStaysReady 模拟「空闲机器算出 0%」：
// 连着采集两次、中间几乎不留间隔，dAll 可能为 0，读数要么沿用上次、
// 要么是真实的 0，但绝不能退回「未就绪」。
func TestCollectorIdleZeroStaysReady(t *testing.T) {
	if _, err := os.Stat("/proc/stat"); err != nil {
		t.Skip("没有 /proc/stat，跳过")
	}
	c := New()
	c.Collect()
	for i := 0; i < 5; i++ {
		s := c.Collect() // 紧挨着采，差值为 0 的概率不小
		if !s.CPUReady {
			t.Fatalf("第 %d 次紧邻采样后 CPUReady 变成 false", i+1)
		}
	}
}

// TestClampPct 逐核相加的抖动偶尔会算出 100.x，别让它溢出进度条。
func TestClampPct(t *testing.T) {
	cases := []struct{ in, want float64 }{
		{-3, 0}, {0, 0}, {0.4, 0.4}, {99.9, 99.9}, {100, 100}, {100.7, 100},
	}
	for _, c := range cases {
		if got := clampPct(c.in); got != c.want {
			t.Errorf("clampPct(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestReadProcStatShape 校验解析：cpu 汇总行至少 8 列，空闲 = idle + iowait。
func TestReadProcStatShape(t *testing.T) {
	total, idle, ok := readProcStat()
	if !ok {
		t.Skip("读不到 /proc/stat，跳过")
	}
	if total == 0 {
		t.Fatalf("total = 0，解析可能没读到汇总行")
	}
	if idle > total {
		t.Fatalf("idle(%d) > total(%d)，列对应关系错位", idle, total)
	}
	// 空闲不可能来自第一列（user），粗查一下：idle 应当明显小于 total
	if runtime.NumCPU() > 0 && idle == total {
		t.Fatalf("idle 等于 total，说明把整行都当成空闲了")
	}
}
