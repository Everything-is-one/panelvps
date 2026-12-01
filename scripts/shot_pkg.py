# -*- coding: utf-8 -*-
"""离线渲染「已安装软件」页，验证新版分界（面板安装前 / 后）与文案。

面板的包管理只在 Linux 上工作，Windows 上跑起来是「不支持」——
所以这里起一个假的后端，把 /api/v1/packages 换成一份真实形态的数据，
前端代码仍是仓库里的那一份（web/static 原样服务）。

两种数据：
  PRE  = 用户那台机器的真实形态：包全在面板安装之前（镜像构建产物），
         所以「面板装好后」是空表——空表是正确答案，文案必须说清楚。
  POST = 面板之后新增过包的样子，用来验证「卸载 / 自动依赖」两档的渲染。
"""
import json
import os
import threading
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer

from playwright.sync_api import sync_playwright

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "web", "static")
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".workbuddy", "shot", "pkg-0419.png")

IMG = 1754035200      # 2025-08-19，镜像构建那天
IMG2 = 1754784000     # 2025-08-10，基础系统装的那天
BASE = 1795800000     # 2026-11-28 21:00，面板装进这台机器的时刻
LATE = 1796000000     # 2026-11-30，面板装好之后新增的包

LIBP = "库文件（libs），由依赖它的程序带进来，不单独卸载"


def pkg(name, ver, kb, summary, at, section="", essential=False, prot="",
        priority="optional", kind="system", running=False):
    return {"name": name, "version": ver, "summary": summary, "size_kb": kb,
            "priority": priority, "installed_at": at, "section": section,
            "kind": kind, "manual": kind != "dep",
            "essential": essential, "protected": prot,
            "era": "post" if at >= BASE else "pre",
            "removable": prot == "", "running": running}


# 面板装进来之前就在磁盘上的（镜像构建 + 基础系统）
PRE = [
    pkg("vim", "2:9.0.1378-2+deb12u2", 3600, "Vi IMproved - enhanced vi editor", IMG, "editors"),
    pkg("tcpdump", "4.99.3-1", 1300, "command-line network traffic analyzer", IMG, "net"),
    pkg("nload", "0.7.4-2+b1", 160, "realtime console network usage monitor", IMG, "net"),
    pkg("cloud-init", "22.4.2-1+deb12u2", 2600, "initialization system for infrastructure cloud instances", IMG, "admin"),
    pkg("gdisk", "1.0.9-2.1", 885, "GPT fdisk text-mode partitioning tool", IMG2, "admin"),
    pkg("os-prober", "1.81", 110, "utility to detect other OSes on a set of drives", IMG2, "admin"),
    pkg("task-english", "3.73", 6, "General English environment", IMG2, "admin"),
    pkg("task-ssh-server", "3.73", 6, "SSH server", IMG2, "admin"),
    pkg("xz-utils", "5.4.1-1", 1200, "XZ-format compression utilities", IMG2, "utils"),
    pkg("wget", "1.21.3-1+b2", 3400, "retrieves files from the web", IMG2, "web"),
    pkg("wamerican", "2020.12.07-2", 1000, "American English dictionary words for /usr/share/dict", IMG2, "text"),
    pkg("python3-reportbug", "12.0.0", 353, "Python modules for interacting with bug tracking systems", IMG2, "python"),
    pkg("reportbug", "12.0.0", 190, "reports bugs in the Debian distribution", IMG2, "utils"),
    pkg("systemd-timesyncd", "252.36-1~deb12u1", 147, "minimalistic service to synchronize local time with NTP servers", IMG2, "admin"),
    pkg("netcat-traditional", "1.10-47", 143, "TCP/IP swiss army knife", IMG2, "net"),
    pkg("ncurses-term", "6.4-4", 4200, "additional terminal type definitions", IMG2, "misc"),
    pkg("intel-microcode", "3.20231114.1~deb12u1", 15800, "Processor microcode firmware for Intel CPUs", IMG, "non-free-firmware"),
    pkg("qemu-guest-agent", "1:7.2+dfsg-7+deb12u5", 1100, "Guest-side qemu-system agent", IMG, "misc"),
    pkg("bash-completion", "1:2.11-6", 1400, "programmable completion for the bash shell", IMG, "shells"),
    pkg("locales", "2.36-9+deb12u10", 13500, "GNU C Library: National Language (locale) data [support]", IMG, "libs", prot=LIBP),
    pkg("libssl3", "3.0.16-1~deb12u1", 6820, "Secure Sockets Layer toolkit - shared libraries", IMG, "libs", prot=LIBP),
    pkg("libpam-systemd", "252.36-1~deb12u1", 531, "system and service manager - PAM module", IMG, "admin",
        prot="系统重要包（Priority: important）", priority="important"),
    pkg("systemd", "252.36-1~deb12u1", 12500, "system and service manager", IMG, "admin", essential=True,
        prot="系统必需包（Essential: yes）", priority="important"),
    pkg("bash", "5.2.15-2", 1800, "GNU Bourne Again SHell", IMG, "shells", essential=True,
        prot="系统必需包（Essential: yes）", priority="required"),
    pkg("openssh-server", "1:9.2p1-2+deb12u5", 1200, "secure shell server, an rshd replacement", IMG, "net",
        prot="SSH 登录，卸载后服务器可能无法登录或启动"),
    pkg("tigervnc-standalone-server", "1.12.0+dfsg-8", 4820, "Virtual network computing server software", IMG, "net", running=True),
    pkg("xserver-xorg-core", "2:21.1.7-3", 9210, "Xorg X server - core server", IMG, "x11", kind="dep", running=True),
]

# 面板装好之后新增的样子（换一台机器 / 换一段时间线就长这样）
POST = [
    pkg("htop", "3.2.2-2", 400, "interactive processes viewer", LATE, "utils", kind="free", running=True),
    pkg("libncursesw6", "6.4-4", 420, "shared libraries for terminal handling", LATE, "libs", prot=LIBP),
    pkg("xserver-xorg-video-intel", "2:2.99.917+git20210115-1", 2100, "X.Org X server -- Intel i8xx, i9xx display driver",
        LATE, "x11", kind="dep"),
]


def payload(items):
    counts = {"post": 0, "pre": 0, "protected": 0, "running": 0, "dep": 0}
    for it in items:
        counts["post" if it["era"] == "post" else "pre"] += 1
        if not it["removable"]:
            counts["protected"] += 1
        if it.get("running"):
            counts["running"] += 1
        if it["kind"] == "dep":
            counts["dep"] += 1
    return {"items": items, "supported": True, "counts": counts,
            "baseline": {"at": BASE, "source": "数据目录"},
            "total_kb": sum(i["size_kb"] for i in items), "count": len(items)}


MODE = {"post": False}
STORE = {"supported": True, "items": [
    {"name": "Xray", "slug": "xray", "category": "代理", "summary": "Xray 内核，支持 VLESS / VMess / Trojan", "installed": True},
    {"name": "TigerVNC", "slug": "vnc", "category": "远程", "summary": "VNC 远程桌面", "installed": False},
]}


class H(SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=ROOT, **kw)

    def log_message(self, *a):
        pass

    def _json(self, data):
        body = json.dumps({"code": 0, "data": data}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        p = self.path.split("?")[0]
        if p == "/api/v1/auth/state":
            return self._json({"csrf": "x", "initialized": True, "authenticated": True,
                               "user": {"username": "admin", "must_change_password": False}})
        if p == "/api/v1/packages":
            return self._json(payload(PRE + POST if MODE["post"] else PRE))
        if p == "/api/v1/store":
            return self._json(STORE)
        if p == "/api/v1/system/unit":
            return self._json({"present": True, "match": True})
        if p.startswith("/api/"):
            return self._json({})
        return super().do_GET()


def main():
    srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
    port = srv.server_address[1]
    threading.Thread(target=srv.serve_forever, daemon=True).start()

    with sync_playwright() as p:
        b = p.chromium.launch(channel="msedge")
        pg = b.new_page(viewport={"width": 1440, "height": 1000}, device_scale_factor=2)
        pg.goto("http://127.0.0.1:%d/" % port, wait_until="networkidle")
        pg.wait_for_timeout(600)
        pg.evaluate("renderApp('store')")
        pg.wait_for_timeout(500)
        pg.click(".seg button[data-k='packages']")
        pg.wait_for_timeout(900)
        # 默认视图：面板装好之后 = 空表（用户那台机器的真实形态）
        pg.screenshot(path=OUT, full_page=True)

        # 全部：安装前的包带「仍要卸载」，硬闸的带灰标签
        pg.select_option(".card select >> nth=0", "all")
        pg.wait_for_timeout(400)
        pg.screenshot(path=OUT.replace(".png", "-all.png"), full_page=True)

        pg.select_option(".card select >> nth=0", "running")
        pg.wait_for_timeout(400)
        pg.screenshot(path=OUT.replace(".png", "-run.png"), full_page=True)

        # 换一套数据重放：面板之后确实装过东西的样子
        MODE["post"] = True
        pg.reload(wait_until="networkidle")
        pg.wait_for_timeout(500)
        pg.evaluate("renderApp('store')")
        pg.wait_for_timeout(400)
        pg.click(".seg button[data-k='packages']")
        pg.wait_for_timeout(900)
        pg.screenshot(path=OUT.replace(".png", "-post.png"), full_page=True)
        b.close()
    srv.shutdown()
    print("ok", os.path.abspath(OUT))


if __name__ == "__main__":
    main()
