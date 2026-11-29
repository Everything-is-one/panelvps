// Package memclean 释放 Linux 的可回收内存缓存（page cache 与可回收 slab）。
//
// 它只做一件事：sync 之后把一个级别写进 /proc/sys/vm/drop_caches。
// 进程内存一分都动不了，swap 也不碰——这一点必须在界面上写清楚，
// 否则「内存清理」这四个字会让人以为能凭空变出内存。
//
// 为什么不顺手做 swapoff/swapon：把用掉的 swap 换回物理内存，需要同样多的
// 空闲页，在 1GB 的机器上极易触发 OOM；换回来还要把所有匿名页重新写一遍，
// 期间机器几乎不可用。收益只是把 swap 数字清零，风险与收益完全不对等。
package memclean

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/Everything-is-one/panelvps/internal/metrics"
)

const (
	// defaultDropPath 是内核暴露的丢弃缓存入口。
	defaultDropPath = "/proc/sys/vm/drop_caches"

	// syncTimeout 刷脏页的上限。真有大量写入时 sync 可能很久，与其把
	// HTTP 请求挂在那里，不如报错让用户过一会儿再来。
	syncTimeout = 60 * time.Second

	// cooldown 防止连点：drop_caches 本身幂等，但 sync 不便宜。
	cooldown = 5 * time.Second
)

// Options 只在测试里改。生产一律用 New(nil) 的默认值。
type Options struct {
	// DropPath 默认 /proc/sys/vm/drop_caches。
	DropPath string
	// Read 默认 metrics.ReadMemSnapshot。
	Read func() (metrics.MemSnapshot, bool)
	// Sync 默认 true：先刷脏页，否则脏页丢不掉，白清一次。
	Sync *bool
	// Now 默认 time.Now。
	Now func() time.Time
}

// State 是「能不能清、现在什么状况」，前端据此决定按钮是否可用。
type State struct {
	Supported bool                `json:"supported"`
	CanClean  bool                `json:"can_clean"`
	Reason    string              `json:"reason,omitempty"`
	Snapshot  metrics.MemSnapshot `json:"snapshot"`
}

// Result 是一次清理的结果。Before / After 都是真实读数，不是估算。
type Result struct {
	Level     int                 `json:"level"`
	Before    metrics.MemSnapshot `json:"before"`
	After     metrics.MemSnapshot `json:"after"`
	Freed     uint64              `json:"freed"`
	Cached    uint64              `json:"cached"`
	SyncMS    int64               `json:"sync_ms"`
	ElapsedMS int64               `json:"elapsed_ms"`
	Note      string              `json:"note"`
}

// Cleaner 串行化清理动作。全局同时只允许一次，避免两个请求一起 sync。
type Cleaner struct {
	dropPath string
	read     func() (metrics.MemSnapshot, bool)
	doSync   bool
	now      func() time.Time

	mu   sync.Mutex
	last time.Time
}

// New 建一个清理器。opt 为 nil 时全部用默认值。
func New(opt *Options) *Cleaner {
	c := &Cleaner{
		dropPath: defaultDropPath,
		read:     metrics.ReadMemSnapshot,
		doSync:   true,
		now:      time.Now,
	}
	if opt != nil {
		if opt.DropPath != "" {
			c.dropPath = opt.DropPath
		}
		if opt.Read != nil {
			c.read = opt.Read
		}
		if opt.Sync != nil {
			c.doSync = *opt.Sync
		}
		if opt.Now != nil {
			c.now = opt.Now
		}
	}
	return c
}

// capability 是「这个环境能不能写 drop_caches」的结论。
type capability struct {
	supported bool
	canClean  bool
	reason    string
}

// probe 只探测接口，不读内存状况：State 与 Drop 共用同一份判断，
// 避免两处各写一遍权限逻辑。
//
// 只以「打开」判定，不实际写入：对 drop_caches 来说 open(O_WRONLY) 没有
// 任何副作用，写才有。
func (c *Cleaner) probe() capability {
	f, err := os.OpenFile(c.dropPath, os.O_WRONLY, 0)
	if err == nil {
		_ = f.Close()
		return capability{supported: true, canClean: true}
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// 面板跑在容器里、或内核没开 CONFIG_PROC_SYS 时会是这样。
		return capability{reason: "当前内核没有暴露 drop_caches 接口（非 Linux，或容器裁剪了 /proc）"}
	case errors.Is(err, fs.ErrPermission):
		return capability{supported: true, reason: "面板进程没有 root 权限，写不了 drop_caches；容器里需要在宿主机上操作"}
	default:
		return capability{supported: true, reason: "无法写 drop_caches：" + err.Error()}
	}
}

// State 探测能力并带上当前内存状况，前端据此决定按钮是否可用。
func (c *Cleaner) State() State {
	capa := c.probe()
	if !capa.supported {
		return State{Reason: capa.reason}
	}
	snap, ok := c.read()
	if !ok {
		return State{Reason: "读不到 /proc/meminfo：内存清理只在 Linux 上可用"}
	}
	return State{Supported: true, CanClean: capa.canClean, Reason: capa.reason, Snapshot: snap}
}

// Drop 执行一次清理。level：1 页缓存、2 可回收 slab、3 两者都丢。
func (c *Cleaner) Drop(level int) (*Result, error) {
	if level == 0 {
		level = 3
	}
	if level < 1 || level > 3 {
		return nil, errors.New("缓存级别只能是 1（页缓存）、2（可回收 slab）或 3（两者）")
	}
	if capa := c.probe(); !capa.supported || !capa.canClean {
		return nil, errors.New(capa.reason)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	start := c.now()
	if !c.last.IsZero() {
		if gap := start.Sub(c.last); gap < cooldown {
			left := int(math.Ceil((cooldown - gap).Seconds()))
			return nil, fmt.Errorf("刚清理过，请等 %d 秒再试", left)
		}
	}

	before, ok := c.read()
	if !ok {
		return nil, errors.New("读不到 /proc/meminfo，无法记录清理前的状态")
	}
	res := &Result{Level: level, Before: before}

	// 脏页不刷掉，drop_caches 只能丢掉干净的页，等于白清一次。
	// 没有脏页时干脆不调 sync，省掉一次 fork。
	if c.doSync && before.Dirty+before.Writeback > 0 {
		t0 := time.Now()
		if err := runSync(); err != nil {
			return nil, err
		}
		res.SyncMS = time.Since(t0).Milliseconds()
	}

	if err := c.write(level); err != nil {
		return nil, err
	}

	after, ok := c.read()
	if !ok {
		return nil, errors.New("清理已执行，但读不到清理后的 /proc/meminfo")
	}
	res.After = after
	res.ElapsedMS = time.Since(start).Milliseconds()
	res.summarize()
	c.last = start
	return res, nil
}

func (c *Cleaner) write(level int) error {
	f, err := os.OpenFile(c.dropPath, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("打开 %s 失败：%v", c.dropPath, err)
	}
	defer f.Close()
	if _, err := f.WriteString(strconv.Itoa(level)); err != nil {
		return fmt.Errorf("写入 %s 失败：%v", c.dropPath, err)
	}
	return nil
}

func runSync() error {
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sync").CombinedOutput()
	if err == nil {
		return nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("刷脏页超过 %d 秒，机器上可能有大量写入，稍后再试", int(syncTimeout.Seconds()))
	}
	msg := string(out)
	if msg == "" {
		msg = err.Error()
	}
	return errors.New("刷脏页失败：" + msg)
}

// summarize 只做算术与措辞，不发 IO，方便单测。
func (r *Result) summarize() {
	if r.After.Available > r.Before.Available {
		r.Freed = r.After.Available - r.Before.Available
	}
	if r.Before.CacheAll > r.After.CacheAll {
		r.Cached = r.Before.CacheAll - r.After.CacheAll
	}

	var b string
	if r.Cached > 0 {
		b = fmt.Sprintf("丢掉缓存 %s，可用内存 %s → %s", mb(r.Cached), mb(r.Before.Available), mb(r.After.Available))
	} else {
		b = fmt.Sprintf("可用内存 %s → %s", mb(r.Before.Available), mb(r.After.Available))
	}
	if r.Freed > 0 {
		b += "（+" + mb(r.Freed) + "）"
	} else if r.Cached == 0 {
		b += "，本来就没有多少可回收缓存"
	}
	b += "。进程占用一分没变：掉下去的是页缓存，系统马上会重新读盘，短时间内变慢属正常。"
	r.Note = b
}

func mb(n uint64) string {
	f := float64(n)
	switch {
	case f >= 1<<30:
		return fmt.Sprintf("%.1f GB", f/(1<<30))
	case f >= 1<<20:
		return fmt.Sprintf("%.1f MB", f/(1<<20))
	case f >= 1<<10:
		return fmt.Sprintf("%.1f KB", f/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
