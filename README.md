# PanelVPS

> 把 VPS 日常运维和 Xray 代理管理装进一个网页 —— 只有一个 13MB 的二进制，
> 空载内存 <50MB，一条命令 10 秒装好。

[![CI](https://github.com/Everything-is-one/panelvps/actions/workflows/ci.yml/badge.svg)](https://github.com/Everything-is-one/panelvps/actions/workflows/ci.yml)
[![License: Apache-2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8.svg)](https://go.dev/)
[![Platform](https://img.shields.io/badge/linux-amd64%20%7C%20arm64-lightgrey.svg)](#安装)

<p align="center">
  <img src="docs/screenshots/overview.png" alt="概览：资源占用、磁盘下钻、面板与系统信息" width="880">
</p>

## 为什么是它

- **一个文件，没有依赖**：`go build` 出来的静态二进制，前端资源编译时打包进去，数据存
  SQLite。不用装 Docker、Python、Node，也没有一堆容器要维护。
- **小内存机器也跑得动**：空载 <50MB，512MB 的机器上还能留出空间跑站点和代理。
- **装得快**：脚本自动识别架构、校验 SHA256、配好 systemd，10 秒内打印初始密码。默认只
  监听 `127.0.0.1`，不裸奔。顺手还会把 Xray 装好（多一步十几 MB 的下载，`--no-xray` 可跳过）。
- **不用再装 x-ui**：VLESS / VMess / Trojan / Shadowsocks 多用户、流量统计、配额与到期、
  分享链接与二维码，全在一个页面里。

## 能做什么

- **代理 / 用户 / 中转** —— Xray 入站与多用户（VLESS / VMess / Trojan / SS）、流量配额与
  到期、分享链接与二维码；跨入站用户总表，按到期 / 超额 / 停用筛查；TCP / UDP 端口转发，
  带实时上下行与连接数。流量按月重置的账号在每月 1 号 00:00 清零（面板所在时区），
  结算判据只认「自然月是否真的翻页」——时区改过、锚点不整点、时钟被纠正都不会顺带
  把流量清掉。每次清零都会记下时间、清掉的字节数和来源（自然月 / 手动），直接写在
  用户表的「已用流量」下面：**看到 0 的时候，旁边就写着是谁、什么时候、清了多少。**
  已用量按双向（上传 + 下载）合计判超额，合计数下面再挂一行上传 / 下载明细——
  服务商按单向上行计费时，能直接拿这两个数和账单对。
- **概览** —— CPU / 内存 / 磁盘实时趋势；内存把「已用 / 可回收 / 空闲」分段标出，已用与
  `free` 的 used 完全同口径（总量 - MemAvailable），悬停能看到它由进程匿名、tmpfs、内核、
  冷缓存各占多少——「面板比 htop 高」的那部分有处可查；磁盘卡直接
  显示哪个目录占空间，点开逐层下钻到具体文件。系统环境里的时区带着服务器**当前时刻**
  一起走秒（整页只写这一处），浏览器时区与服务器不同时另给一行「与你的时差 慢 8 小时」，
  对日志时间戳不用心算；
  CPU 卡空闲时显示 0.0% 而不是一条「—」，因为 0% 是真的，没采到才该留白。
- **文件 / 终端** —— 浏览编辑、上传下载、打包解压、回收站、按文件名搜索子目录；xterm.js +
  PTY，双标签独立会话，切走不断、断线重连。
- **网站 / 安全** —— 静态 / PHP 建站、Nginx 配置生成与下发、证书申请；nftables / iptables
  双后端、规则下发、SSH 爆破自动封禁（超阈值直接永久封禁）、攻击记录带来源归属地与网站
  扫描；登录入口支持访问后缀，直接敲 `/` 只会得到 404。
- **清理** —— 白名单扫描 APT 安装包缓存、journald、已轮转日志、`/tmp` 与 `/var/tmp`
  中 7 天未修改的文件、崩溃转储、`/root` 构建缓存、Docker 悬空镜像与面板回收站；
  安全项默认勾选，逐类确认后清理，正在写的日志与运行中的容器不碰。同一页还能
  释放内存的可回收缓存（`drop_caches`），清理前后都是真实读数，并写明它不会减少
  任何进程占用。
- **软件** —— 商店：12 个软件的声明式清单，步骤可预览、失败自动回滚；已安装软件：
  直接读 dpkg 的真实包库，商店清单之外的软件（镜像自带的 VNC 桌面、编译的二进制）
  也能卸。分界线是**面板自己装进这台机器的时刻**（取自数据目录 / 配置文件 / 服务单元的
  btime，文件系统记的事实）：之前就在磁盘上的一切来自镜像，不算你装的；之后新增的才是。
  为「谁装的」这个问题前三版判据（apt 手动标记、首个安装簇、`apt/history.log` 的点名
  安装）都栽在同一处——镜像构建脚本跑的就是 `apt-get -y install vim wget locales …`，
  记录随镜像带过来，命令行和你敲的逐字相同。默认只列「面板装好后」；「面板安装前」的包
  降级显示但仍有「仍要卸载」入口——镜像自带的桌面环境正是常要卸的东西。禁卸只由硬结构
  决定：`Essential`、`Priority: required/important`、库文件、内核、SSH 与包管理器，闸门在
  服务端。卸载前先跑一次 `apt-get -s` 把连带删除的包摊开，模拟结果里出现禁卸包时整单拦下。
  包名前的绿点 = 此刻有进程正从它跑着（`/proc` 反查），是全表唯一不靠推断的信号。
  概览里对着吃内存的进程也能直接反查所属包。
- **日志 / 备份 / 设置** —— 六个固定来源尾部读取，来源列表直接标出文件大小，
  可一键清空（文件截断）或把 journald 回收到指定大小；日志框与终端支持深 / 浅底切换；
  数据库一致性快照与恢复；端口、告警、自更新、服务单元自检。

界面是左侧导航 + 卡片布局，内容区最宽 1280px 居中，桌面与手机都能用。命令行敲
`panelvps` 还有一个数字菜单，负责启停、改端口、重置密码、开 BBR、改 SSH 端口与访问后缀、
重启服务器。

## 安装

Debian 12 / Ubuntu 22.04+，amd64 与 arm64 均支持：

```bash
curl -fsSL https://raw.githubusercontent.com/Everything-is-one/panelvps/main/deploy/bootstrap.sh | sudo bash
```

脚本会下载对应架构的二进制、校验 SHA256、装好 systemd 服务，最后把初始密码打印出来。
默认还会顺手把 **Xray 装好**（代理页离了它跑不起来），装完打开面板就能建入站，不用先去
「软件」页点安装；不想要就加 `--no-xray`。默认只监听 `127.0.0.1:20873`，用 SSH 隧道访问：

```bash
ssh -L 20873:127.0.0.1:20873 root@<服务器IP>
# 浏览器打开 http://127.0.0.1:20873
```

想用 `IP:端口` 直接打开，加 `--public`；不预装 Xray 加 `--no-xray`；锁定版本、容器环境、
国内自建分发源等细节见 [docs/install.md](docs/install.md)。

> 面板自己不做 HTTPS。公网直连请在前面套一层 TLS 反向代理，或至少用 16 位以上随机密码，
> 并只放行自己的出口 IP。

## 界面

<p align="center">
  <img src="docs/screenshots/showcase.png" alt="代理、安全、文件、终端" width="880">
</p>

## 文档

| 文件 | 内容 |
|---|---|
| [docs/install.md](docs/install.md) | 安装、锁定版本、LXC / 容器、自建分发、管理菜单、验收测试 |
| [docs/operations.md](docs/operations.md) | 各模块实现契约、systemd 沙箱、BBR、代理连不上排查、实测记录 |
| [docs/api.md](docs/api.md) | HTTP 接口：控制、代理、中转 |
| [PROVENANCE.md](PROVENANCE.md) | 代码来源与许可合规记录 |

## 从源码构建

```bash
go build -trimpath -ldflags "-s -w" -o bin/panelvps ./cmd/panelvps
./bin/panelvps serve        # 首次启动会打印初始密码，只打印一次、不落盘
```

交叉编译两个架构：`./scripts/build.sh`。

```
cmd/panelvps/     CLI 入口（serve / init / info / check / reset-password / app / relay）
internal/         认证、文件沙箱、防火墙、Xray、站点、商店、备份、自更新…
web/              embed 的前端（零构建原生 JS + xterm.js）
deploy/           systemd 单元、容器覆盖、安装与引导脚本
scripts/          构建、发布、冒烟测试、UI 自测
```

## 许可

[Apache License 2.0](LICENSE)。可商用、修改、闭源分发，需保留版权与许可声明。
洁净室实现，未复制 GPL 代码，详见 [PROVENANCE.md](PROVENANCE.md)。

## 参与

- **安全问题**：请不要开 public issue，走 GitHub 私有漏洞报告（Security → Report a vulnerability）
- **功能与缺陷**：issue 里附上发行版、架构、`panelvps info` 输出与相关日志
- **代码**：fork → 分支 → PR，提交前跑 `go vet ./...`、`go test ./...`、
  `python -m py_compile scripts/smoke_test.py`
