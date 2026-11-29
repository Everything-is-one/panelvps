package memclean

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Everything-is-one/panelvps/internal/metrics"
)

func noSync() *bool {
	v := false
	return &v
}

// tempDrop 用一个可写的空文件冒充 drop_caches：
// 真正的那条路径只在 Linux 上存在，测试要能在任何平台跑。
func tempDrop(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "drop_caches")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatalf("建临时文件失败: %v", err)
	}
	return p
}

func reader(vals ...metrics.MemSnapshot) func() (metrics.MemSnapshot, bool) {
	i := 0
	return func() (metrics.MemSnapshot, bool) {
		if i < len(vals) {
			v := vals[i]
			i++
			return v, true
		}
		// 多读几次时返回最后一份，避免测试因为调用次数变化而崩。
		return vals[len(vals)-1], true
	}
}

func TestStateWithoutMeminfo(t *testing.T) {
	c := New(&Options{
		DropPath: tempDrop(t),
		Read:     func() (metrics.MemSnapshot, bool) { return metrics.MemSnapshot{}, false },
	})
	st := c.State()
	if st.Supported || st.CanClean {
		t.Fatalf("读不到 meminfo 时不该显示可用，得到 %+v", st)
	}
	if !strings.Contains(st.Reason, "/proc/meminfo") {
		t.Fatalf("原因要说清读不到 meminfo，得到 %q", st.Reason)
	}
}

func TestStateMissingDropPath(t *testing.T) {
	c := New(&Options{
		DropPath: filepath.Join(t.TempDir(), "nope"),
		Read:     reader(metrics.MemSnapshot{Total: 1 << 30}),
	})
	st := c.State()
	if st.Supported || st.CanClean {
		t.Fatalf("drop_caches 不存在时不该显示可用，得到 %+v", st)
	}
	if !strings.Contains(st.Reason, "drop_caches") {
		t.Fatalf("原因要提到 drop_caches，得到 %q", st.Reason)
	}
	if _, err := c.Drop(3); err == nil {
		t.Fatal("接口不可用时 Drop 必须报错")
	}
}

func TestDropWritesLevelAndSummarizes(t *testing.T) {
	drop := tempDrop(t)
	before := metrics.MemSnapshot{
		Total: 1 << 30, Available: 700 << 20, Free: 330 << 20,
		CacheAll: 500 << 20, SwapTotal: 1 << 30, SwapUsed: 128 << 20,
	}
	after := metrics.MemSnapshot{
		Total: 1 << 30, Available: 860 << 20, Free: 860 << 20,
		CacheAll: 8 << 20, SwapTotal: 1 << 30, SwapUsed: 128 << 20,
	}
	c := New(&Options{
		DropPath: drop,
		Sync:     noSync(),
		Read:     reader(before, after),
	})

	res, err := c.Drop(3)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if got, _ := os.ReadFile(drop); string(got) != "3" {
		t.Fatalf("drop_caches 应写入级别 3，实际写入 %q", string(got))
	}
	if res.Freed != 160<<20 {
		t.Errorf("可用内存增量应为 160 MB，得到 %d", res.Freed)
	}
	if res.Cached != 492<<20 {
		t.Errorf("缓存减少量应为 492 MB，得到 %d", res.Cached)
	}
	for _, want := range []string{"进程占用一分没变", "页缓存"} {
		if !strings.Contains(res.Note, want) {
			t.Errorf("说明里应包含 %q，实际 %q", want, res.Note)
		}
	}
}

func TestDropDefaultsToLevel3(t *testing.T) {
	drop := tempDrop(t)
	same := metrics.MemSnapshot{Total: 1 << 30, Available: 600 << 20, CacheAll: 400 << 20}
	c := New(&Options{DropPath: drop, Sync: noSync(), Read: reader(same, same)})

	res, err := c.Drop(0)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if res.Level != 3 {
		t.Errorf("不传级别应按 3 处理，得到 %d", res.Level)
	}
	if got, _ := os.ReadFile(drop); string(got) != "3" {
		t.Fatalf("应写入 3，实际 %q", string(got))
	}
	// 什么都没释放时不能编出一个「已释放」的结论。
	if res.Freed != 0 || res.Cached != 0 {
		t.Errorf("没有变化时增量应为 0，得到 freed=%d cached=%d", res.Freed, res.Cached)
	}
	if !strings.Contains(res.Note, "本来就没有多少可回收缓存") {
		t.Errorf("没有变化时说明要讲清楚，实际 %q", res.Note)
	}
}

func TestDropRejectsBadLevel(t *testing.T) {
	c := New(&Options{
		DropPath: tempDrop(t),
		Sync:     noSync(),
		Read:     reader(metrics.MemSnapshot{Total: 1 << 30}),
	})
	for _, lv := range []int{-1, 4} {
		if _, err := c.Drop(lv); err == nil {
			t.Fatalf("级别 %d 应被拒绝", lv)
		}
	}
}

func TestDropCooldown(t *testing.T) {
	drop := tempDrop(t)
	same := metrics.MemSnapshot{Total: 1 << 30, Available: 600 << 20, CacheAll: 400 << 20}
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.Local)
	c := New(&Options{
		DropPath: drop,
		Sync:     noSync(),
		Read:     reader(same, same, same, same),
		Now:      func() time.Time { return now },
	})
	if _, err := c.Drop(1); err != nil {
		t.Fatalf("第一次清理应成功: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := c.Drop(1); err == nil {
		t.Fatal("5 秒内连点应被拦住")
	} else if !strings.Contains(err.Error(), "请等") {
		t.Fatalf("提示应说明要等一会儿，得到 %q", err.Error())
	}
	now = now.Add(cooldown)
	if _, err := c.Drop(1); err != nil {
		t.Fatalf("冷却结束后应能再清: %v", err)
	}
}
