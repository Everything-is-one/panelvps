# HTTP 接口

面板前端只用这些接口，没有隐藏入口。所有写操作都要 `X-CSRF-Token`，敏感动作还要
`confirm=<关键字>` 二次确认。

## 控制

```
GET    /api/v1/control                  面板 / 账号 / BBR / Xray / 防火墙 / 系统信息
PUT    /api/v1/control/access           改监听地址与端口（confirm=ACCESS）
POST   /api/v1/control/password         重置密码（confirm=RESET，mode=random|custom）
POST   /api/v1/control/bbr              开 / 关 BBR（confirm=BBR）
POST   /api/v1/control/xray/restart     重启 Xray
POST   /api/v1/control/reboot           重启服务器（confirm=REBOOT）
```

## 代理

```
GET    /api/v1/proxies                     概览（状态 + 入站 + 用户 + 链接）
POST   /api/v1/proxies/apply               重建并下发配置
POST   /api/v1/proxies/traffic/collect     立即采样一次流量
PUT    /api/v1/proxies/preferences         设置分享链接用的公网地址
POST   /api/v1/proxies/keys/reality        生成 REALITY 密钥对
POST   /api/v1/proxies/inbounds            新建入站
PATCH  /api/v1/proxies/inbounds/{id}       修改入站（部分字段）
DELETE /api/v1/proxies/inbounds/{id}       删除入站（级联删除用户）
POST   /api/v1/proxies/inbounds/{id}/clients  新建用户
PATCH  /api/v1/proxies/clients/{id}        修改用户
DELETE /api/v1/proxies/clients/{id}        删除用户
POST   /api/v1/proxies/clients/{id}/reset  重置流量
GET    /api/v1/proxies/clients/{id}/links  分享链接
GET    /api/v1/proxies/clients/{id}/qr     二维码 PNG
```

Xray 可执行文件按以下顺序探测：`PANELVPS_XRAY_BIN` 环境变量 → 配置项 `xray_bin`
→ `/usr/local/bin/xray` → `/usr/bin/xray` → 面板同目录 → `PATH`。找不到时面板照常启动，
只是代理页显示「不可用」。

### 用户的流量周期

新建与修改用户都接受 `cycle` 字段：

| 取值 | 含义 |
|---|---|
| `none`（默认） | 一次性配额，`total_bytes` 用完为止，不会恢复 |
| `monthly` | 自然月配额，每月 1 号 00:00（面板所在时区）把已用量清零 |

`PATCH` 时不传 `cycle` 或传空串表示不改动——只切启用状态不会把周期冲掉。
从 `none` 切到 `monthly` 时，周期起点取「本月 1 号」，不是「从此刻起 30 天」。
切换周期不会清零当前已用量，要清得调一次 `POST /clients/{id}/reset`。

`GET /api/v1/proxies` 的 `clients[]` 里会带 `cycle` 与 `cycle_reset_at`
（下次清零时刻，仅 `monthly` 有值）。

配额到顶时用户会被自动停用并从 Xray 配置中移除（不是限速，是直接断开）：
一次性用户就此终结，`monthly` 用户在下个自然月自动恢复。管理员手动停用的账号
不受月度重置影响。

## 中转（端口转发）

```
GET    /api/v1/relays              规则列表（含实时上下行与连接数）
POST   /api/v1/relays              新建规则
PATCH  /api/v1/relays/{id}         修改规则
DELETE /api/v1/relays/{id}         删除规则
POST   /api/v1/relays/{id}/toggle  启用 / 停用
```

规则字段：`name`、`listen`（IP，默认 `0.0.0.0`）、`listen_port`、`target`（`host:port`）、
`network`（`tcp` / `udp` / `both`）。转发引擎不经过 Xray，改规则不会重启 Xray，不会掐断
在线的代理连接；统计只存在内存里，面板重启后清零。

中转机没有装面板也能用同一个二进制跑：

```bash
panelvps relay -listen :8443 -to 1.2.3.4:443        # 只转 TCP
panelvps relay -listen :8443 -to 1.2.3.4:443 -udp   # TCP + UDP
```

协议内容全程透传（REALITY / TLS / gRPC 都不受影响），客户端只改地址与端口，其余参数不动。

## 系统与运维

```
GET    /api/v1/system/stat              资源指标（CPU / 内存 / 磁盘 / 负载）
GET    /api/v1/system/info              系统环境（发行版 / 内核 / cgroup / 时区）
GET    /api/v1/system/disk-usage        磁盘占用扫描（path=&refresh=1，异步任务）
GET    /api/v1/system/junk              磁盘垃圾扫描（refresh=1 绕过缓存，异步任务）
POST   /api/v1/system/junk/clean        按类别清理（keys + confirm=CLEAN）
GET    /api/v1/system/memory            内存缓存状态（能否清理 + 当前读数）
POST   /api/v1/system/memory/clean      丢弃可回收缓存（level + confirm=CLEAN）
GET    /api/v1/files                    目录列表
GET    /api/v1/files/search             按文件名搜索（q=&limit=，子目录递归）
GET    /api/v1/security/records         外网攻击记录（minutes=）
GET    /api/v1/updates/state            版本检查结果
```

磁盘扫描是异步的：首次请求返回 `state=running`，前端轮询同一路径直到 `done`，
结果缓存 3 分钟，同一路径同时只跑一个任务、全局最多 2 个并发。

垃圾扫描同一套节奏（`state=running|done`、结果缓存 2 分钟）。清理接口只收类别键
（`apt` / `journal` / `rotated` / `tmp` / `crash` / `devcache` / `docker` / `trash`），
**不收路径**——具体位置与删除方式由服务端白名单决定；还要 `confirm=CLEAN`，
并记一条 `junk_clean` 审计。每个类别各自返回 `freed` / `files` / `note` / `error`，
一项失败不会中断整批。

内存清理是同步的，没有任务与轮询：`GET /system/memory` 返回
`supported` / `can_clean` / `reason` 与当前 `snapshot`（`total`、`available`、
`free`、`cache_all`、`swap_total`、`swap_used`、`dirty`、`writeback`）。
`POST /system/memory/clean` 收 `level`（1 页缓存、2 可回收 slab、3 两者，缺省 3）
与 `confirm=CLEAN`，返回清理前后的两份快照、`freed`（可用内存增量）、
`cached`（缓存减少量）与一句 `note`，并记 `memory_clean` 审计。
非 Linux 或没有写 `drop_caches` 权限时，`supported` / `can_clean` 为 false，
`reason` 说明原因，清理接口直接报错——不会静默什么都不做。

## 软件与包管理

```
GET    /api/v1/store                     商店清单（含是否已安装）
GET    /api/v1/store/{slug}/plan         安装 / 卸载步骤预览
POST   /api/v1/store/{slug}/install      按清单安装（异步任务）
POST   /api/v1/store/{slug}/uninstall    按清单卸载（异步任务）
GET    /api/v1/packages                  已安装的系统包（q= 按包名/说明过滤）
GET    /api/v1/packages/owner            按 PID 反查所属包（pid=）
GET    /api/v1/packages/{name}/preview   卸载模拟（连带删除清单 + 是否被拦）
POST   /api/v1/packages/{name}/uninstall 卸载（异步任务，autoremove 默认 true）
```

`/packages` 返回的每个包带一个 `kind`，界面默认只列 `app`：

| kind | 含义 | 能否卸载 |
|---|---|---|
| `app` | 装机之后自己装的 | 能 |
| `system` | 系统自带，或系统必需（Essential / required / important / 黑名单 / 当前内核） | 不能 |
| `dep` | 作为依赖被自动装进来的 | 不能（随主包 autoremove） |

判定靠安装时间而不是 apt 的「手动标记」：debootstrap 装机时用 dpkg 直接解包基础
系统，那些包在 `/var/lib/apt/extended_states` 里没有记录，一律会被算成「手动」。
服务端改从 `/var/log/dpkg.log` 的 `install` 记录推「装机时段」，晚于它的才算 `app`。
响应里的 `baseline` 给出结论：`at`（unix 秒，0 表示判不出来）、`basis`
（`dpkg-log` / `unknown`）、`note`（一句给人看的说明）。

装机时刻算出来一次就写进 `settings` 的 `pkg_baseline_at`。`dpkg.log` 会被 logrotate
清掉（Debian 默认约三个月），不固化的话机器用久了判定就会退化成「全部不可卸」。

`basis=unknown`（日志缺失、只剩十几条、或与系统创建时间对不上）时所有包按
`system` 处理：`/preview` 与 `/uninstall` 都直接拒绝并返回原因，不会执行任何
apt 命令。这是有意为之——宁可少一个可卸的包，也不冒险删掉系统包。

`/preview` 与 `/uninstall` 都不依赖前端是否灰化过：直接调接口卸系统包同样会被拒。
