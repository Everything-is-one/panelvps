# -*- coding: utf-8 -*-
"""离线渲染「已安装软件」页，验证新版分组/排序/文案。

面板的包管理只在 Linux 上工作，Windows 上跑起来是「不支持」——
所以这里起一个假的后端，把 /api/v1/packages 换成一份真实形态的数据，
前端代码仍是仓库里的那一份（web/static 原样服务）。
"""
import json
import os
import threading
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer

from playwright.sync_api import sync_playwright

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "web", "static")
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".workbuddy", "shot", "pkg-0418.png")

IMG = 1754035200      # 2025-08-19，镜像构建那天
LATE = 1795000000     # 2026-11-30，用户自己装的那天


def pkg(name, ver, kb, summary, kind, at, section="", essential=False, prot="", priority="optional"):
    return {"name": name, "version": ver, "summary": summary, "size_kb": kb,
            "priority": priority, "installed_at": at, "section": section,
            "kind": kind, "manual": kind != "dep",
            "essential": essential, "protected": prot}


LIBP = "库文件（libs），由依赖它的程序带进来，不单独卸载"

ITEMS = [
    pkg("xray", "26.11.9", 15360, "Xray, Penetrates Everything.", "free", LATE, "net"),
    pkg("tigervnc-standalone-server", "1.12.0+dfsg-8", 4820, "Virtual network computing server software", "free", LATE, "net"),
    pkg("xfce4", "4.18.1", 3120, "Meta-package for the Xfce Lightweight Desktop Environment", "free", LATE, "x11"),
    pkg("xserver-xorg-core", "2:21.1.7-3", 9210, "Xorg X server - core server", "dep", LATE, "x11"),
    pkg("intel-microcode", "3.20231114.1~deb12u1", 15800, "Processor microcode firmware for Intel CPUs", "free", IMG, "non-free-firmware"),
    pkg("locales", "2.36-9+deb12u10", 13500, "GNU C Library: National Language (locale) data [support]", "system", IMG, "libs", prot=LIBP),
    pkg("ncurses-term", "6.4-4", 4200, "additional terminal type definitions", "free", IMG, "misc"),
    pkg("vim", "2:9.0.1378-2+deb12u2", 3600, "Vi IMproved - enhanced vi editor", "free", IMG, "editors"),
    pkg("wget", "1.21.3-1+b2", 3400, "retrieves files from the web", "free", IMG, "web"),
    pkg("xfonts-utils", "1:7.7+6", 3400, "X Window System font utility programs", "free", IMG, "x11"),
    pkg("keyboard-configuration", "1.221", 2700, "system-wide keyboard preferences", "free", IMG, "admin"),
    pkg("cloud-init", "22.4.2-1+deb12u2", 2600, "initialization system for infrastructure cloud instances", "free", IMG, "admin"),
    pkg("zstd", "1.5.4+dfsg2-5", 2100, "fast lossless compression algorithm -- CLI tool", "free", IMG, "utils"),
    pkg("manpages", "6.0.1-2", 1500, "Manual pages about using a GNU/Linux system", "free", IMG, "doc"),
    pkg("bash-completion", "1:2.11-6", 1400, "programmable completion for the bash shell", "free", IMG, "shells"),
    pkg("tcpdump", "4.99.3-1", 1300, "command-line network traffic analyzer", "free", IMG, "net"),
    pkg("xz-utils", "5.4.1-0.2", 1300, "XZ-format compression utilities", "free", IMG, "utils"),
    pkg("qemu-guest-agent", "1:7.2+dfsg-7+deb12u5", 1100, "Guest-side qemu-system agent", "free", IMG, "misc"),
    pkg("wamerican", "2020.12.07-2", 1000, "American English dictionary words for /usr/share/dict", "free", IMG, "text"),
    pkg("gdisk", "1.0.9-2.1", 885, "GPT fdisk text-mode partitioning tool", "free", IMG, "admin"),
    pkg("busybox", "1:1.35.0-4+b4", 817, "Tiny utilities for small and embedded systems", "free", IMG, "utils"),
    pkg("debian-faq", "11.1", 798, "Debian Frequently Asked Questions", "free", IMG, "doc"),
    pkg("perl", "5.36.0-7+deb12u2", 678, "Larry Wall's Practical Extraction and Report Language", "free", IMG, "perl"),
    pkg("gettext-base", "0.21-12", 645, "GNU Internationalization utilities for the base system", "free", IMG, "utils"),
    pkg("atop", "2.8.1-1+deb12u1", 533, "Monitor for system resources and process activity", "free", IMG, "admin"),
    pkg("libpam-systemd", "252.36-1~deb12u1", 531, "system and service manager - PAM module", "system", IMG, "admin", prot="系统重要包（Priority: important）"),
    pkg("bind9-dnsutils", "1:9.18.33-1~deb12u2", 496, "Clients provided with BIND 9", "free", IMG, "net"),
    pkg("curl", "7.88.1-10+deb12u12", 480, "command line tool for transferring data with URL syntax", "free", IMG, "web"),
    pkg("lsof", "4.95.0-1", 462, "utility to list open files", "free", IMG, "utils"),
    pkg("console-setup", "1.221", 420, "console font and keymap setup program", "free", IMG, "admin"),
    pkg("apt-listchanges", "3.26", 423, "package change history notification tool", "free", IMG, "admin"),
    pkg("libssl3", "3.0.16-1~deb12u1", 6820, "Secure Sockets Layer toolkit - shared libraries", "system", IMG, "libs", prot=LIBP),
    pkg("systemd", "252.36-1~deb12u1", 12500, "system and service manager", "system", IMG, "admin", essential=True, prot="系统必需包（Essential: yes）", priority="important"),
    pkg("bash", "5.2.15-2", 1800, "GNU Bourne Again SHell", "system", IMG, "shells", essential=True, prot="系统必需包（Essential: yes）", priority="required"),
    pkg("openssh-server", "1:9.2p1-2+deb12u5", 1200, "secure shell server, an rshd replacement", "system", IMG, "net", prot="SSH 登录，卸载后服务器可能无法登录或启动"),
]

for it in ITEMS:
    if it["name"] in ("xray", "tigervnc-standalone-server", "xserver-xorg-core"):
        it["running"] = True

COUNTS = {"free": 0, "dep": 0, "system": 0}
for it in ITEMS:
    COUNTS[it["kind"]] += 1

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
            return self._json({"items": ITEMS, "supported": True, "counts": COUNTS,
                               "total_kb": sum(i["size_kb"] for i in ITEMS), "count": len(ITEMS)})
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
        pg = b.new_page(viewport={"width": 1440, "height": 1100}, device_scale_factor=2)
        pg.goto("http://127.0.0.1:%d/" % port, wait_until="networkidle")
        pg.wait_for_timeout(600)
        pg.evaluate("renderApp('store')")
        pg.wait_for_timeout(500)
        pg.click(".seg button[data-k='packages']")
        pg.wait_for_timeout(900)
        pg.screenshot(path=OUT, full_page=True)

        # 再截一张「可卸载」筛选 + 搜索 xfce 的对照，确认筛选与排序都活着
        pg.select_option(".card select >> nth=0", "free")
        pg.wait_for_timeout(400)
        pg.screenshot(path=OUT.replace(".png", "-free.png"), full_page=True)
        pg.select_option(".card select >> nth=0", "running")
        pg.wait_for_timeout(400)
        pg.screenshot(path=OUT.replace(".png", "-run.png"), full_page=True)
        b.close()
    srv.shutdown()
    print("ok", os.path.abspath(OUT))


if __name__ == "__main__":
    main()
