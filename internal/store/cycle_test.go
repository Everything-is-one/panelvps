package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// nullTime 是测试里构造「有到期时间」的简写。
func nullTime(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: true} }

// 自然月的边界要按本地日历算：1 月 20 日还在 1 月周期里，
// 2 月 1 日 00:00 才进入新周期。
func TestCycleStartStaysInSameMonth(t *testing.T) {
	loc := time.Local
	anchor := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)

	cases := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"当月月初", time.Date(2026, 1, 1, 0, 0, 0, 0, loc), anchor},
		{"当月月中", time.Date(2026, 1, 20, 15, 4, 5, 0, loc), anchor},
		{"当月最后一秒", time.Date(2026, 1, 31, 23, 59, 59, 0, loc), anchor},
		{"跨到二月", time.Date(2026, 2, 1, 0, 0, 0, 0, loc), time.Date(2026, 2, 1, 0, 0, 0, 0, loc)},
		{"跨到三月中", time.Date(2026, 3, 15, 8, 0, 0, 0, loc), time.Date(2026, 3, 1, 0, 0, 0, 0, loc)},
		{"跨年", time.Date(2027, 5, 9, 0, 0, 0, 0, loc), time.Date(2027, 5, 1, 0, 0, 0, 0, loc)},
	}
	for _, c := range cases {
		if got := CycleStart(anchor, c.now); !got.Equal(c.want) {
			t.Errorf("%s：得到 %s，期望 %s", c.name, got, c.want)
		}
	}
}

// 时钟倒退（迁移、时区改错）不该算出一个未来的周期起点。
func TestCycleStartNeverGoesFuture(t *testing.T) {
	loc := time.Local
	anchor := time.Date(2026, 5, 1, 0, 0, 0, 0, loc)
	now := time.Date(2026, 3, 20, 0, 0, 0, 0, loc) // 比 anchor 早
	if got := CycleStart(anchor, now); got.After(now) {
		t.Fatalf("周期起点不该在未来：%s > %s", got, now)
	}
}

// anchor 存的是 unix 秒，读回来是 UTC；now 是本地时间。
// 月初那几小时如果按各自的 Location 取月份，就会错一个月。
func TestCycleStartAcrossTimezones(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skip("缺少时区数据，跳过")
	}
	// 北京时间 2026-02-01 00:30，此时 UTC 还是 1 月 31 日 16:30
	now := time.Date(2026, 2, 1, 0, 30, 0, 0, shanghai)
	anchor := time.Date(2026, 1, 1, 0, 0, 0, 0, shanghai)

	got := CycleStart(time.Unix(anchor.Unix(), 0), now)
	want := time.Date(2026, 2, 1, 0, 0, 0, 0, shanghai)
	if !got.Equal(want) {
		t.Fatalf("月初跨时区错位：得到 %s，期望 %s", got, want)
	}
}

func TestMonthStartTrimsToFirstDay(t *testing.T) {
	loc := time.Local
	got := MonthStart(time.Date(2026, 7, 23, 18, 45, 0, 0, loc))
	want := time.Date(2026, 7, 1, 0, 0, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("得到 %s，期望 %s", got, want)
	}
}

func mustCreateClient(t *testing.T, st *Store, c *Client) int64 {
	t.Helper()
	ctx := context.Background()
	in, err := st.CreateInbound(ctx, &Inbound{
		Tag: "in-" + c.Email, Protocol: "vless", Listen: "0.0.0.0", Port: 40000,
		Network: "tcp", Security: "none", Options: "{}", Enabled: true,
	})
	if err != nil {
		t.Fatalf("创建入站失败: %v", err)
	}
	c.InboundID = in
	id, err := st.CreateClient(ctx, c)
	if err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
	return id
}

// 跨月后：流量归零、周期起点推进、超额停用的恢复启用。
func TestRolloverTrafficResetsMonthlyClient(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	loc := time.Local
	anchor := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)

	id := mustCreateClient(t, st, &Client{
		Email: "monthly@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: anchor.Unix(), TotalBytes: 100, Up: 60, Down: 60,
		Enabled: false, QuotaAutoDisabled: true,
	})

	// 当月内：不动
	n, err := st.RolloverTraffic(ctx, time.Date(2026, 1, 28, 0, 0, 0, 0, loc))
	if err != nil {
		t.Fatalf("同期结算失败: %v", err)
	}
	if len(n) != 0 {
		t.Fatalf("同月不该重置，重置了 %d 个", len(n))
	}

	// 跨到 2 月：清零并解禁
	n, err = st.RolloverTraffic(ctx, time.Date(2026, 2, 1, 0, 0, 1, 0, loc))
	if err != nil {
		t.Fatalf("跨月结算失败: %v", err)
	}
	if len(n) != 1 {
		t.Fatalf("应重置 1 个用户，实际 %d", len(n))
	}
	if n[0].Bytes != 120 {
		t.Fatalf("应记下清掉的 120 字节，实际 %d", n[0].Bytes)
	}

	c, err := st.ClientByID(ctx, id)
	if err != nil {
		t.Fatalf("读取用户失败: %v", err)
	}
	if c.Up != 0 || c.Down != 0 {
		t.Fatalf("流量未清零：up=%d down=%d", c.Up, c.Down)
	}
	if !c.Enabled {
		t.Fatal("超额停用的用户在新周期应恢复启用")
	}
	if c.QuotaAutoDisabled {
		t.Fatal("恢复启用后应清掉 auto_disabled 标记")
	}
	if want := time.Date(2026, 2, 1, 0, 0, 0, 0, loc).Unix(); c.CycleAnchor != want {
		t.Fatalf("周期起点未推进：得到 %d，期望 %d", c.CycleAnchor, want)
	}
}

// 管理员手动停用的用户，跨月不该被顺手解禁。
func TestRolloverTrafficKeepsManualDisable(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	loc := time.Local

	id := mustCreateClient(t, st, &Client{
		Email: "manual@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: time.Date(2026, 1, 1, 0, 0, 0, 0, loc).Unix(),
		TotalBytes:  1024, Up: 10, Down: 10, Enabled: false,
	})

	if _, err := st.RolloverTraffic(ctx, time.Date(2026, 2, 2, 0, 0, 0, 0, loc)); err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	c, err := st.ClientByID(ctx, id)
	if err != nil {
		t.Fatalf("读取用户失败: %v", err)
	}
	if c.Enabled {
		t.Fatal("手动停用的用户不该被月度重置解禁")
	}
	if c.Up != 0 {
		t.Fatalf("流量仍应清零，得到 up=%d", c.Up)
	}
}

// 已过期的用户即使流量回到 0 也不该复活。
func TestRolloverTrafficDoesNotReviveExpired(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	loc := time.Local

	id := mustCreateClient(t, st, &Client{
		Email: "expired@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: time.Date(2026, 1, 1, 0, 0, 0, 0, loc).Unix(),
		TotalBytes:  100, Up: 100, Down: 0, Enabled: false, QuotaAutoDisabled: true,
		ExpiresAt: nullTime(time.Date(2026, 1, 15, 0, 0, 0, 0, loc)),
	})

	if _, err := st.RolloverTraffic(ctx, time.Date(2026, 2, 3, 0, 0, 0, 0, loc)); err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	c, err := st.ClientByID(ctx, id)
	if err != nil {
		t.Fatalf("读取用户失败: %v", err)
	}
	if c.Enabled {
		t.Fatal("已过期用户不该因为月度重置被解禁")
	}
}

// 一次性用户（cycle=none）永远不参与月度结算。
func TestRolloverTrafficIgnoresOneShot(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	id := mustCreateClient(t, st, &Client{
		Email: "oneshot@test", Secret: "uuid", TotalBytes: 100, Up: 40, Down: 30,
		Enabled: true,
	})

	n, err := st.RolloverTraffic(ctx, time.Date(2030, 1, 1, 0, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	if len(n) != 0 {
		t.Fatalf("一次性用户不该被重置，重置了 %d 个", len(n))
	}
	c, _ := st.ClientByID(ctx, id)
	if c.Up != 40 || c.Down != 30 {
		t.Fatalf("一次性用户流量被改动：up=%d down=%d", c.Up, c.Down)
	}
}

// 手动「重置已用流量」不该打乱月度节奏：清零后周期起点仍是本月 1 号。
func TestResetClientTrafficKeepsCycleAnchor(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	loc := time.Local
	anchor := MonthStart(time.Now().In(loc))

	id := mustCreateClient(t, st, &Client{
		Email: "reset@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: anchor.Unix(), TotalBytes: 100, Up: 30, Down: 30, Enabled: true,
	})

	if err := st.ResetClientTraffic(ctx, id); err != nil {
		t.Fatalf("重置失败: %v", err)
	}
	c, _ := st.ClientByID(ctx, id)
	if c.Up != 0 || c.Down != 0 {
		t.Fatalf("流量未清零：up=%d down=%d", c.Up, c.Down)
	}
	if c.Cycle != CycleMonthly || c.CycleAnchor != anchor.Unix() {
		t.Fatalf("周期信息被破坏：cycle=%q anchor=%d", c.Cycle, c.CycleAnchor)
	}
}

// 超额 → 停用并打标；调大配额 → 下一轮自动恢复。
func TestSyncQuotaStateDisableAndRestore(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now()

	id := mustCreateClient(t, st, &Client{
		Email: "quota@test", Secret: "uuid", TotalBytes: 100, Up: 80, Down: 40, Enabled: true,
	})

	n, err := st.SyncQuotaState(ctx, now)
	if err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("应停用 1 个用户，实际 %d", n)
	}
	c, _ := st.ClientByID(ctx, id)
	if c.Enabled || !c.QuotaAutoDisabled {
		t.Fatalf("超额用户应停用并打标：enabled=%v auto=%v", c.Enabled, c.QuotaAutoDisabled)
	}

	// 管理员把配额调到 500，用户实际用了 120，应该自动恢复
	c.TotalBytes = 500
	if err := st.UpdateClient(ctx, c); err != nil {
		t.Fatalf("更新用户失败: %v", err)
	}
	if _, err := st.SyncQuotaState(ctx, now); err != nil {
		t.Fatalf("二次同步失败: %v", err)
	}
	c, _ = st.ClientByID(ctx, id)
	if !c.Enabled || c.QuotaAutoDisabled {
		t.Fatalf("调大配额后应恢复启用：enabled=%v auto=%v", c.Enabled, c.QuotaAutoDisabled)
	}
}

// 过期停用不留 auto_disabled 标记，否则调大配额会把它误恢复。
func TestSyncQuotaStateExpiredHasNoAutoFlag(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now()

	id := mustCreateClient(t, st, &Client{
		Email: "exp@test", Secret: "uuid", TotalBytes: 1024,
		ExpiresAt: nullTime(now.Add(-time.Hour)), Enabled: true,
	})

	if _, err := st.SyncQuotaState(ctx, now); err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	c, _ := st.ClientByID(ctx, id)
	if c.Enabled {
		t.Fatal("过期用户应停用")
	}
	if c.QuotaAutoDisabled {
		t.Fatal("过期停用不该打超额标记")
	}
}

// 时区变化不该清流量。
//
// 锚点是在 UTC 机器上写下的「12 月 1 日 00:00」，换成 +0800 之后它落在
// 12 月 1 日 08:00——和「本月 1 号 00:00」对不上。旧判据（起点 != 锚点
// 就算跨月）会因此把所有人的流量清零一次，尽管一个月一天都没过完。
func TestRolloverTrafficSurvivesTimezoneShift(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skip("缺少时区数据，跳过")
	}
	anchor := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	id := mustCreateClient(t, st, &Client{
		Email: "tz@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: anchor.Unix(), TotalBytes: 1000, Up: 300, Down: 200, Enabled: true,
	})

	resets, err := st.RolloverTraffic(ctx, time.Date(2026, 12, 15, 15, 0, 0, 0, shanghai))
	if err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	if len(resets) != 0 {
		t.Fatalf("同一自然月内不该清零，清了 %d 个", len(resets))
	}
	c, _ := st.ClientByID(ctx, id)
	if c.Up != 300 || c.Down != 200 {
		t.Fatalf("流量被动过：up=%d down=%d", c.Up, c.Down)
	}
	// 锚点应该被搬回本月 1 号 00:00（本地时区）
	want := time.Date(2026, 12, 1, 0, 0, 0, 0, shanghai).Unix()
	if c.CycleAnchor != want {
		t.Fatalf("锚点未校正：得到 %d，期望 %d", c.CycleAnchor, want)
	}
}

// 锚点不在 1 号 00:00（老数据、手工改库）时，只校正锚点，不清流量。
func TestRolloverTrafficOffCanonicalAnchorKeepsTraffic(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	loc := time.Local
	anchor := time.Date(2026, 12, 9, 13, 21, 0, 0, loc)

	id := mustCreateClient(t, st, &Client{
		Email: "odd@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: anchor.Unix(), TotalBytes: 1000, Up: 42, Down: 8, Enabled: true,
	})

	resets, err := st.RolloverTraffic(ctx, time.Date(2026, 12, 20, 0, 0, 0, 0, loc))
	if err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	if len(resets) != 0 {
		t.Fatalf("锚点不整点不该清流量，清了 %d 个", len(resets))
	}
	c, _ := st.ClientByID(ctx, id)
	if c.Up != 42 || c.Down != 8 {
		t.Fatalf("流量被动过：up=%d down=%d", c.Up, c.Down)
	}
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, loc).Unix(); c.CycleAnchor != want {
		t.Fatalf("锚点未校正：得到 %d，期望 %d", c.CycleAnchor, want)
	}
}

// 时钟被纠正回过去（锚点在未来）时什么都不做，等时间追上锚点。
func TestRolloverTrafficIgnoresFutureAnchor(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	loc := time.Local
	anchor := time.Date(2026, 12, 1, 0, 0, 0, 0, loc)

	id := mustCreateClient(t, st, &Client{
		Email: "future@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: anchor.Unix(), TotalBytes: 1000, Up: 77, Down: 11, Enabled: true,
	})

	resets, err := st.RolloverTraffic(ctx, time.Date(2026, 11, 5, 0, 0, 0, 0, loc))
	if err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	if len(resets) != 0 {
		t.Fatalf("锚点在未来时不该清零，清了 %d 个", len(resets))
	}
	c, _ := st.ClientByID(ctx, id)
	if c.Up != 77 || c.Down != 11 || c.CycleAnchor != anchor.Unix() {
		t.Fatalf("数据被改动：up=%d down=%d anchor=%d", c.Up, c.Down, c.CycleAnchor)
	}
}

// 真正的跨月：清零并留下凭据（时间 / 字节数 / 来源）。
func TestRolloverTrafficRecordsResetProof(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	loc := time.Local

	id := mustCreateClient(t, st, &Client{
		Email: "proof@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: time.Date(2026, 11, 1, 0, 0, 0, 0, loc).Unix(),
		TotalBytes:  1000, Up: 900, Down: 100, Enabled: true,
	})

	now := time.Date(2026, 12, 1, 0, 0, 30, 0, loc)
	resets, err := st.RolloverTraffic(ctx, now)
	if err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	if len(resets) != 1 || resets[0].Bytes != 1000 {
		t.Fatalf("应清掉 1000 字节，实际 %+v", resets)
	}
	c, _ := st.ClientByID(ctx, id)
	if c.LastResetAt != now.Unix() || c.LastResetBytes != 1000 || c.LastResetKind != "monthly" {
		t.Fatalf("清零凭据不对：at=%d bytes=%d kind=%q",
			c.LastResetAt, c.LastResetBytes, c.LastResetKind)
	}
}

// 手动清零同样留凭据，且不改变计费周期的节奏。
func TestResetClientTrafficRecordsManualProof(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchor := MonthStart(time.Now()).Unix()

	id := mustCreateClient(t, st, &Client{
		Email: "manual-proof@test", Secret: "uuid", Cycle: CycleMonthly,
		CycleAnchor: anchor, TotalBytes: 1000, Up: 400, Down: 100, Enabled: true,
	})
	if err := st.ResetClientTraffic(ctx, id); err != nil {
		t.Fatalf("重置失败: %v", err)
	}
	c, _ := st.ClientByID(ctx, id)
	if c.LastResetBytes != 500 || c.LastResetKind != "manual" || c.LastResetAt == 0 {
		t.Fatalf("清零凭据不对：at=%d bytes=%d kind=%q",
			c.LastResetAt, c.LastResetBytes, c.LastResetKind)
	}
	if c.CycleAnchor != anchor {
		t.Fatalf("周期锚点被改动：%d != %d", c.CycleAnchor, anchor)
	}
}

// 老库升级：clients 表没有 last_reset_* 三列时，Open 必须补上，
// 补上之后 scanClient 的列数才对得上。用户升级面板走的就是这条路。
func TestMigrationAddsLastResetColumns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")

	st, err := Open(path)
	if err != nil {
		t.Fatalf("打开失败: %v", err)
	}
	ctx := context.Background()
	id := mustCreateClient(t, st, &Client{Email: "old@test", Secret: "uuid", Up: 5, Down: 6, Enabled: true})
	// 模拟 0.4.19 之前的库：把三列去掉
	for _, col := range []string{"last_reset_at", "last_reset_bytes", "last_reset_kind"} {
		if _, err := st.DB().ExecContext(ctx, `ALTER TABLE clients DROP COLUMN `+col); err != nil {
			t.Skipf("当前 SQLite 不支持 DROP COLUMN: %v", err)
		}
	}
	st.Close()

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("老库重开失败: %v", err)
	}
	defer st2.Close()
	c, err := st2.ClientByID(ctx, id)
	if err != nil {
		t.Fatalf("补列后读取用户失败: %v", err)
	}
	if c.Up != 5 || c.Down != 6 || c.LastResetAt != 0 {
		t.Fatalf("数据不对：up=%d down=%d lastReset=%d", c.Up, c.Down, c.LastResetAt)
	}
}
