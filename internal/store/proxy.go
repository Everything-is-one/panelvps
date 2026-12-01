package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// 代理相关表。迁移是幂等的（CREATE TABLE IF NOT EXISTS），
// 老库直接启动即可升级，不需要单独的升级命令。
const proxySchema = `
CREATE TABLE IF NOT EXISTS inbounds (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    tag        TEXT    NOT NULL UNIQUE,
    remark     TEXT    NOT NULL DEFAULT '',
    protocol   TEXT    NOT NULL,
    listen     TEXT    NOT NULL DEFAULT '0.0.0.0',
    port       INTEGER NOT NULL,
    public_port INTEGER NOT NULL DEFAULT 0,
    network    TEXT    NOT NULL DEFAULT 'tcp',
    security   TEXT    NOT NULL DEFAULT 'none',
    options    TEXT    NOT NULL DEFAULT '{}',
    enabled    INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbounds_port ON inbounds(port);

CREATE TABLE IF NOT EXISTS clients (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    inbound_id  INTEGER NOT NULL REFERENCES inbounds(id) ON DELETE CASCADE,
    email       TEXT    NOT NULL,
    secret      TEXT    NOT NULL,
    flow        TEXT    NOT NULL DEFAULT '',
    level       INTEGER NOT NULL DEFAULT 0,
    enabled     INTEGER NOT NULL DEFAULT 1,
    up          INTEGER NOT NULL DEFAULT 0,
    down        INTEGER NOT NULL DEFAULT 0,
    total_bytes INTEGER NOT NULL DEFAULT 0,
    expires_at  INTEGER,
    created_at  INTEGER NOT NULL,
    cycle       TEXT    NOT NULL DEFAULT 'none',
    cycle_anchor INTEGER NOT NULL DEFAULT 0,
    quota_auto_disabled INTEGER NOT NULL DEFAULT 0,
    last_reset_at    INTEGER NOT NULL DEFAULT 0,
    last_reset_bytes INTEGER NOT NULL DEFAULT 0,
    last_reset_kind  TEXT    NOT NULL DEFAULT '',
    UNIQUE(inbound_id, email)
);
CREATE INDEX IF NOT EXISTS idx_clients_inbound ON clients(inbound_id);

-- stats 计数器是「自 Xray 启动以来的累计值」，面板重启后归零。
-- 存一份游标，每次只累加增量，避免流量被清零或重复计入。
CREATE TABLE IF NOT EXISTS traffic_cursors (
    name       TEXT PRIMARY KEY,
    value      INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS traffic_samples (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    client_id  INTEGER NOT NULL,
    up         INTEGER NOT NULL DEFAULT 0,
    down       INTEGER NOT NULL DEFAULT 0,
    sampled_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_samples_client ON traffic_samples(client_id, sampled_at);
`

// Inbound 是一条入站配置。
type Inbound struct {
	ID       int64
	Tag      string
	Remark   string
	Protocol string // vless | vmess | trojan | shadowsocks
	Listen   string
	Port     int
	// PublicPort 是对外端口。NAT / 端口映射的机器上，容器内监听 47736、
	// 商家把公网 30986 转发进来，分享链接必须写 30986，否则客户端连不上。
	// 0 表示「与 Port 相同」，非 NAT 环境不用管。
	PublicPort int
	Network    string // tcp | ws | grpc
	Security   string // none | tls | reality
	Options    string // JSON，协议相关参数
	Enabled    bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Client 是一个入站下的用户。
type Client struct {
	ID         int64
	InboundID  int64
	Email      string
	Secret     string // VLESS/VMess 为 UUID，Trojan/SS 为密码
	Flow       string
	Level      int
	Enabled    bool
	Up         int64
	Down       int64
	TotalBytes int64 // 0 表示不限
	ExpiresAt  sql.NullTime
	CreatedAt  time.Time
	// Cycle 是流量配额的重置周期：none（一次性，用完为止）或 monthly。
	Cycle string
	// CycleAnchor 是当前计费周期的起点。按自然月重置时必须记住它：
	// up/down 只增不减，没有起点就无从判断「这个月」是从哪天算起。
	// 0 表示尚未初始化，按月用户会在下次保存时补上。
	CycleAnchor int64
	// QuotaAutoDisabled 标记「因为超额被系统自动停用」。
	// 它和 enabled 分开存是必须的：管理员手动停用的用户，月度重置时
	// 不该被顺手解禁，否则一次重置就把人工封禁放开了。
	QuotaAutoDisabled bool
	// 上一次清零流量的记录。面板里能清零流量的只有两处：
	// 自然月结算（kind=monthly）和「重置已用流量」（kind=manual）。
	// 存下来是为了回答「我的流量怎么变 0 了」——之前只有一句
	// 「自然月重置：N 个用户」的审计，既不知道是谁，也不知道清了多少。
	LastResetAt    int64
	LastResetBytes int64  // 清零那一刻的 up+down
	LastResetKind  string // monthly | manual
}

// QuotaExceeded 判断是否已超出配额。
func (c *Client) QuotaExceeded() bool {
	return c.TotalBytes > 0 && c.Up+c.Down >= c.TotalBytes
}

// Expired 判断是否已过期。
func (c *Client) Expired(now time.Time) bool {
	return c.ExpiresAt.Valid && now.After(c.ExpiresAt.Time)
}

// Active 判断该用户当前是否应写入 Xray 配置。
func (c *Client) Active(now time.Time) bool {
	return c.Enabled && !c.Expired(now) && !c.QuotaExceeded()
}

// ---------- inbounds ----------

// ListInbounds 返回全部入站，按端口升序。
func (s *Store) ListInbounds(ctx context.Context) ([]Inbound, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tag, remark, protocol, listen, port, public_port, network, security, options,
		        enabled, created_at, updated_at
		   FROM inbounds ORDER BY port`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Inbound
	for rows.Next() {
		var in Inbound
		var enabled int
		var created, updated int64
		if err := rows.Scan(&in.ID, &in.Tag, &in.Remark, &in.Protocol, &in.Listen, &in.Port,
			&in.PublicPort, &in.Network, &in.Security, &in.Options, &enabled, &created, &updated); err != nil {
			return nil, err
		}
		in.Enabled = enabled == 1
		in.CreatedAt = time.Unix(created, 0)
		in.UpdatedAt = time.Unix(updated, 0)
		out = append(out, in)
	}
	return out, rows.Err()
}

// InboundByID 按主键查询。
func (s *Store) InboundByID(ctx context.Context, id int64) (*Inbound, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, tag, remark, protocol, listen, port, public_port, network, security, options,
		        enabled, created_at, updated_at
		   FROM inbounds WHERE id = ?`, id)
	return scanInbound(row)
}

// InboundByPort 用于端口冲突检查。
func (s *Store) InboundByPort(ctx context.Context, listen string, port int, excludeID int64) (*Inbound, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, tag, remark, protocol, listen, port, public_port, network, security, options,
		        enabled, created_at, updated_at
		   FROM inbounds WHERE port = ? AND listen = ? AND id <> ?`, port, listen, excludeID)
	return scanInbound(row)
}

func scanInbound(r rowScanner) (*Inbound, error) {
	var in Inbound
	var enabled int
	var created, updated int64
	err := r.Scan(&in.ID, &in.Tag, &in.Remark, &in.Protocol, &in.Listen, &in.Port,
		&in.PublicPort, &in.Network, &in.Security, &in.Options, &enabled, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	in.Enabled = enabled == 1
	in.CreatedAt = time.Unix(created, 0)
	in.UpdatedAt = time.Unix(updated, 0)
	return &in, nil
}

// CreateInbound 新建入站并返回 ID。
func (s *Store) CreateInbound(ctx context.Context, in *Inbound) (int64, error) {
	now := time.Now().Unix()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO inbounds(tag, remark, protocol, listen, port, public_port, network, security,
		                      options, enabled, created_at, updated_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.Tag, in.Remark, in.Protocol, in.Listen, in.Port, in.PublicPort,
		in.Network, in.Security, in.Options,
		boolToInt(in.Enabled), now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateInbound 覆盖式更新。
func (s *Store) UpdateInbound(ctx context.Context, in *Inbound) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE inbounds SET tag=?, remark=?, protocol=?, listen=?, port=?, public_port=?,
		        network=?, security=?, options=?, enabled=?, updated_at=?
		  WHERE id=?`,
		in.Tag, in.Remark, in.Protocol, in.Listen, in.Port, in.PublicPort, in.Network,
		in.Security, in.Options, boolToInt(in.Enabled), time.Now().Unix(), in.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteInbound 删除入站，其下客户端由外键级联删除。
func (s *Store) DeleteInbound(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM inbounds WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- clients ----------

// clientColumns 是所有客户端查询的列清单。四处 SELECT 共用一份，
// 避免加字段时漏掉某一处——scanClient 的列数对不上会直接报错，
// 但漏在 SELECT 里只会让新字段静默取到零值。
const clientColumns = `id, inbound_id, email, secret, flow, level, enabled, up, down,
	       total_bytes, expires_at, created_at, cycle, cycle_anchor, quota_auto_disabled,
	       last_reset_at, last_reset_bytes, last_reset_kind`

// ListClientsByInbound 返回某入站下的全部客户端。
func (s *Store) ListClientsByInbound(ctx context.Context, inboundID int64) ([]Client, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+clientColumns+` FROM clients WHERE inbound_id = ? ORDER BY id`, inboundID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Client
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ClientsByInboundIDs 批量取，避免 N+1 查询。
func (s *Store) ClientsByInboundIDs(ctx context.Context, ids []int64) (map[int64][]Client, error) {
	out := make(map[int64][]Client, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	query := `SELECT ` + clientColumns + `
	            FROM clients WHERE inbound_id IN (?` + placeholders(len(ids)-1) + `) ORDER BY id`
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out[c.InboundID] = append(out[c.InboundID], *c)
	}
	return out, rows.Err()
}

// ClientByID 按主键查询。
func (s *Store) ClientByID(ctx context.Context, id int64) (*Client, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+clientColumns+` FROM clients WHERE id = ?`, id)
	return scanClient(row)
}

// ClientByEmail 用于统计回填时按 email 定位用户。
func (s *Store) ClientByEmail(ctx context.Context, email string) (*Client, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+clientColumns+` FROM clients WHERE email = ?`, email)
	return scanClient(row)
}

func scanClient(r rowScanner) (*Client, error) {
	var c Client
	var enabled, quotaAuto int
	var expires sql.NullInt64
	var created int64
	err := r.Scan(&c.ID, &c.InboundID, &c.Email, &c.Secret, &c.Flow, &c.Level, &enabled,
		&c.Up, &c.Down, &c.TotalBytes, &expires, &created,
		&c.Cycle, &c.CycleAnchor, &quotaAuto,
		&c.LastResetAt, &c.LastResetBytes, &c.LastResetKind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.Enabled = enabled == 1
	c.QuotaAutoDisabled = quotaAuto == 1
	c.CreatedAt = time.Unix(created, 0)
	if expires.Valid {
		c.ExpiresAt = sql.NullTime{Time: time.Unix(expires.Int64, 0), Valid: true}
	}
	return &c, nil
}

// CreateClient 新增用户。email 必须全局唯一（Xray 用它做统计维度）。
func (s *Store) CreateClient(ctx context.Context, c *Client) (int64, error) {
	var expires any
	if c.ExpiresAt.Valid {
		expires = c.ExpiresAt.Time.Unix()
	}
	now := time.Now()
	// 按月用户没有起点就没法判断何时清零，这里兜底补一次，
	// 免得调用方漏设导致「选了每月重置却永远不重置」。
	if c.Cycle == CycleMonthly && c.CycleAnchor == 0 {
		c.CycleAnchor = MonthStart(now).Unix()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO clients(inbound_id, email, secret, flow, level, enabled, up, down,
		                     total_bytes, expires_at, created_at, cycle, cycle_anchor,
		                     quota_auto_disabled)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.InboundID, c.Email, c.Secret, c.Flow, c.Level, boolToInt(c.Enabled),
		c.Up, c.Down, c.TotalBytes, expires, now.Unix(), c.Cycle, c.CycleAnchor,
		boolToInt(c.QuotaAutoDisabled))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateClient 更新用户的可变字段（不动流量计数）。
func (s *Store) UpdateClient(ctx context.Context, c *Client) error {
	var expires any
	if c.ExpiresAt.Valid {
		expires = c.ExpiresAt.Time.Unix()
	}
	if c.Cycle == CycleMonthly && c.CycleAnchor == 0 {
		c.CycleAnchor = MonthStart(time.Now()).Unix()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE clients SET email=?, secret=?, flow=?, level=?, enabled=?,
		        total_bytes=?, expires_at=?, cycle=?, cycle_anchor=?
		  WHERE id=?`,
		c.Email, c.Secret, c.Flow, c.Level, boolToInt(c.Enabled),
		c.TotalBytes, expires, c.Cycle, c.CycleAnchor, c.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteClient 删除用户。
func (s *Store) DeleteClient(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM clients WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// AddClientTraffic 累加流量（增量），并返回累加后的值。
func (s *Store) AddClientTraffic(ctx context.Context, id, upDelta, downDelta int64) error {
	if upDelta == 0 && downDelta == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE clients SET up = up + ?, down = down + ? WHERE id = ?`,
		upDelta, downDelta, id)
	return err
}

// ResetClientTraffic 清零某个用户的流量。
//
// 同时把周期起点推到「当前所在周期的第一天」：手动清零之后，用户重新开始
// 计数，但月度重置的节奏不该被打乱（清零不等于开一个新周期）。
//
// 清零前把当时的用量记进 last_reset_*：事后被问「流量怎么没了」时，
// 这是唯一能说清「什么时候、清了多少、谁清的」的地方。
func (s *Store) ResetClientTraffic(ctx context.Context, id int64) error {
	now := time.Now()
	_, err := s.db.ExecContext(ctx,
		`UPDATE clients SET last_reset_at = ?, last_reset_bytes = up + down, last_reset_kind = 'manual',
		        up = 0, down = 0,
		        cycle_anchor = CASE WHEN cycle = ? AND cycle_anchor > 0 THEN ? ELSE cycle_anchor END
		  WHERE id = ?`,
		now.Unix(), CycleMonthly, MonthStart(now).Unix(), id)
	return err
}

// SyncQuotaState 让 enabled 与配额状态保持一致，返回被改动的行数。
//
// 这是配额真正生效的地方：仅靠生成配置时过滤，用户会一直停在「看起来能用
// 但连不上」的状态；显式置灰才能让界面和实际一致。
//
// 三件事：
//  1. 超额的停用，并打上 quota_auto_disabled，好让月度重置知道该解禁谁；
//  2. 过期的停用，但不打标——过期是终局，重置流量也不该复活；
//  3. 之前因超额被停用、现在不再超额的（管理员调大了配额），恢复启用。
func (s *Store) SyncQuotaState(ctx context.Context, now time.Time) (int64, error) {
	exhausted, err := s.db.ExecContext(ctx,
		`UPDATE clients SET enabled = 0, quota_auto_disabled = 1
		  WHERE enabled = 1 AND total_bytes > 0 AND up + down >= total_bytes`)
	if err != nil {
		return 0, err
	}
	expired, err := s.db.ExecContext(ctx,
		`UPDATE clients SET enabled = 0
		  WHERE enabled = 1 AND expires_at IS NOT NULL AND expires_at > 0 AND expires_at < ?`,
		now.Unix())
	if err != nil {
		return 0, err
	}
	restored, err := s.db.ExecContext(ctx,
		`UPDATE clients SET enabled = 1, quota_auto_disabled = 0
		  WHERE enabled = 0 AND quota_auto_disabled = 1
		    AND (total_bytes = 0 OR up + down < total_bytes)
		    AND (expires_at IS NULL OR expires_at = 0 OR expires_at >= ?)`,
		now.Unix())
	if err != nil {
		return 0, err
	}
	var total int64
	for _, r := range []sql.Result{exhausted, expired, restored} {
		if n, err := r.RowsAffected(); err == nil {
			total += n
		}
	}
	return total, nil
}

// ---------- 计费周期 ----------

// CycleMonthly 表示流量按自然月重置；none（默认）表示一次性，用完为止。
const CycleMonthly = "monthly"

// MonthStart 返回 t 所在自然月的 1 号 00:00（沿用 t 的时区）。
func MonthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
}

// cycleEval 判定一个按月用户在 now 这一刻要不要结算。
//
// 返回值：
//
//	next  该用户此刻应有的周期起点（now 所在月的 1 号 00:00）
//	due   true 表示真的跨月了：清流量，锚点推进到 next
//	move  未跨月，但锚点不是「本月 1 号 00:00」——只校正锚点，**不清流量**
//
// 为什么要把 due 和 move 分开：0.4.13 直接拿「CycleStart 的结果 != 锚点」
// 当跨月判据，于是任何让锚点和本月 1 号对不上的变化都会**白清一次流量**。
// 这类变化至少有三个，且都和「用户用完了额度」毫无关系：
//
//  1. 时区变了（系统改了 timedatectl、容器时区不同）：锚点没变，但换成本地
//     时区一算就落到 1 号 08:00，于是被判成「跨月」，所有人的流量归零；
//  2. 有夏令时的时区（海外 VPS）：那天的 00:00 不存在，Go 会归一化到 01:00；
//  3. 老数据 / 手工改库留下的非整点锚点。
//
// 现在的规则是：只有「now 所在月」严格晚于「锚点所在月」才清流量；
// 同月但对不上整点的，只把锚点搬回本月 1 号 00:00，流量一个字节都不动。
// 代价是锚点被校正后当月的计费周期起点会前移（不影响已记录的数量）。
func cycleEval(anchor, now time.Time) (next time.Time, due, move bool) {
	if anchor.IsZero() {
		return time.Time{}, false, false
	}
	a := anchor.In(now.Location())
	aStart := MonthStart(a)
	nowStart := MonthStart(now)
	switch {
	case nowStart.After(aStart):
		return nowStart, true, true
	case nowStart.Before(aStart):
		// 锚点在未来：时钟被纠正回过去，或者库里的数据本身有问题。
		// 这时候清流量就是纯粹的破坏，什么都不做，等时间追上锚点。
		return a, false, false
	case a.Equal(aStart):
		return a, false, false
	default:
		return nowStart, false, true
	}
}

// CycleStart 返回 now 所在计费周期的起点，仅供展示与测试使用。
//
// 结算判定走 cycleEval：那件事不能只看「起点和锚点是否相等」，
// 理由见上面的三段注释。
func CycleStart(anchor, now time.Time) time.Time {
	if anchor.IsZero() {
		return time.Time{}
	}
	a := anchor.In(now.Location())
	start := MonthStart(a)
	months := (now.Year()-start.Year())*12 + int(now.Month()) - int(start.Month())
	if months <= 0 {
		return MonthStart(now)
	}
	return start.AddDate(0, months, 0)
}

// TrafficReset 是一次流量清零的凭据，用来写日志与回填 last_reset_*。
type TrafficReset struct {
	ClientID int64
	Email    string
	Bytes    int64 // 清零那一刻的 up+down
}

// RolloverTraffic 把跨过自然月边界的用户流量清零。
//
// 只处理 cycle=monthly 的用户。清零时一并处理 quota_auto_disabled：
// 因超额被停用的恢复启用（新周期又有额度了），但已过期的不恢复——
// 否则会出现「界面显示正常、实际连不上」的矛盾状态。
//
// 返回被清零的用户清单（含清掉的字节数），调用方据此写审计：
// 「自然月重置：N 个用户」这种只有计数的记录，事后根本没法回答
// 「到底是谁的流量没了、清之前是多少」。
func (s *Store) RolloverTraffic(ctx context.Context, now time.Time) ([]TrafficReset, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, email, up, down, cycle_anchor FROM clients
		  WHERE cycle = ? AND cycle_anchor > 0`, CycleMonthly)
	if err != nil {
		return nil, err
	}
	type due struct {
		id     int64
		email  string
		bytes  int64
		anchor int64
		reset  bool
	}
	var list []due
	for rows.Next() {
		var d due
		var up, down int64
		if err := rows.Scan(&d.id, &d.email, &up, &down, &d.anchor); err != nil {
			rows.Close()
			return nil, err
		}
		d.bytes = up + down
		next, reset, move := cycleEval(time.Unix(d.anchor, 0), now)
		if reset || move {
			d.anchor = next.Unix()
			d.reset = reset
			list = append(list, d)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var resets []TrafficReset
	for _, d := range list {
		if !d.reset {
			// 只是把锚点搬回整点，流量与配额状态都不动。
			if _, err := tx.ExecContext(ctx,
				`UPDATE clients SET cycle_anchor = ? WHERE id = ?`, d.anchor, d.id); err != nil {
				return nil, err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE clients SET up = 0, down = 0, cycle_anchor = ?,
			        last_reset_at = ?, last_reset_bytes = up + down, last_reset_kind = 'monthly',
			        enabled = CASE WHEN quota_auto_disabled = 1
			                        AND (expires_at IS NULL OR expires_at = 0 OR expires_at > ?)
			                       THEN 1 ELSE enabled END,
			        quota_auto_disabled = 0
			  WHERE id = ?`, d.anchor, now.Unix(), now.Unix(), d.id); err != nil {
			return nil, err
		}
		var bytes int64
		if err := tx.QueryRowContext(ctx,
			`SELECT last_reset_bytes FROM clients WHERE id = ?`, d.id).Scan(&bytes); err != nil {
			return nil, err
		}
		resets = append(resets, TrafficReset{ClientID: d.id, Email: d.email, Bytes: bytes})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return resets, nil
}

// ---------- traffic cursors ----------

// TrafficCursor 读取某个计数器上次的累计值。
func (s *Store) TrafficCursor(ctx context.Context, name string) (int64, error) {
	var v int64
	err := s.db.QueryRowContext(ctx, `SELECT value FROM traffic_cursors WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v, err
}

// SetTrafficCursor 写入累计值。
func (s *Store) SetTrafficCursor(ctx context.Context, name string, value int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO traffic_cursors(name, value, updated_at) VALUES(?,?,?)
		 ON CONFLICT(name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		name, value, time.Now().Unix())
	return err
}

// AddTrafficSample 追加一条采样点，用于画趋势图。
func (s *Store) AddTrafficSample(ctx context.Context, clientID, up, down int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO traffic_samples(client_id, up, down, sampled_at) VALUES(?,?,?,?)`,
		clientID, up, down, time.Now().Unix())
	return err
}

// PruneTrafficSamples 只保留最近 7 天的采样。
func (s *Store) PruneTrafficSamples(ctx context.Context, keep time.Duration) (int64, error) {
	cutoff := time.Now().Add(-keep).Unix()
	res, err := s.db.ExecContext(ctx, `DELETE FROM traffic_samples WHERE sampled_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	out := make([]byte, 0, n*2)
	for i := 0; i < n; i++ {
		out = append(out, ',', '?')
	}
	return string(out)
}
