# -*- coding: utf-8 -*-
"""离线渲染「概览」页，验证三件事：

1. CPU 空闲（cpu_pct = 0 且 cpu_ready = true）显示 0.0%，不再是「—」；
   真的没采到（cpu_ready = false）才留白。
2. 时区行带服务器当前时刻，且时间是**服务器时区**的墙钟，不是浏览器的。
   假后端故意把服务器设成 Etc/UTC（偏移 0），本机浏览器是 UTC+8：
   若前端用 getHours() 就会把服务器时间画成 8 小时后的时间，一眼可辨。
3. 时区不同时，本地时间行下面并排一行「你的本地」，用来对照日志时间戳。

用法：python scripts/shot_overview.py
"""
import json
import os
import threading
import time
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer

from playwright.sync_api import sync_playwright

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "web", "static")
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".workbuddy", "shot", "overview-0421b")

MODE = {"ready": True}

# 一台 1C1G 的典型空闲机器：CPU 0%、内存用掉三分之一、磁盘 1.2G/9.6G
METRICS = {
    "cpu_pct": 0.0, "cpu_ready": True,
    "mem_total": 1019117568, "mem_used": 292782080, "mem_cache": 45613056,
    "mem_free": 681574400, "mem_available": 726302720, "mem_cache_all": 91645542,
    "swap_total": 0, "swap_used": 0,
    "disk_total": 10307921510, "disk_used": 1288490188,
    "load1": 0.06, "load5": 0.04, "load15": 0.16,
    "uptime_sec": 97100, "supported": True, "panel_rss": 26843545,
    "goroutines": 14, "container": False,
    "mem_parts": {"anon": 146800640, "shmem": 20971520, "kernel": 52428800, "cold": 31457280, "other": 41115648},
}


def info():
    now = time.time()
    # "same" 模拟服务器与浏览器同一时区（UTC+8）：这时「与你的时差」那一行不该出现。
    if MODE.get("tz") == "same":
        tz_name, tz_off = "Asia/Shanghai", 28800
    else:
        tz_name, tz_off = "Etc/UTC", 0
    return {
        "os": {"hostname": "hopeai", "distro": "Debian GNU/Linux 12 (bookworm)",
               "kernel": "6.1.0-31-amd64", "arch": "x86_64", "cpu_cores": 1},
        "cgroup": 2,
        "timezone": tz_name,
        "tz_offset_sec": tz_off,
        "local_time": time.strftime("%Y-%m-%d %H:%M:%S", time.gmtime(now + tz_off)),
        "unix": int(now),
        "metrics": METRICS,
        "panel": {"version": "0.4.21", "listen": "127.0.0.1:20873", "loopback": True,
                  "data_dir": "/opt/panelvps/data", "db_path": "/opt/panelvps/data/panel.db",
                  "file_root": "/", "sites_root": "/var/www", "backup_dir": "/opt/panelvps/data/backups",
                  "terminal_enabled": True, "files_available": True,
                  "update_repo": "Everything-is-one/panelvps"},
    }


class H(SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=ROOT, **kw)

    def log_message(self, *a):
        pass

    def _json(self, obj):
        body = json.dumps(obj).encode()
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
        if p == "/api/v1/system/info":
            return self._json(info())
        if p == "/api/v1/system/stat":
            m = dict(METRICS)
            m["cpu_ready"] = MODE["ready"]
            return self._json({"metrics": m, "listen": "127.0.0.1:20873", "loopback": True,
                               "data_dir": "/opt/panelvps/data", "db_path": "/opt/panelvps/data/panel.db",
                               "audit_count": 42, "version": "0.4.21",
                               "session_expires_at": None})
        if p.startswith("/api/"):
            return self._json({})
        return super().do_GET()


def shoot(pg, name, width, height=1000):
    pg.set_viewport_size({"width": width, "height": height})
    pg.wait_for_timeout(400)
    path = "%s-%d-%s.png" % (OUT, width, name)
    pg.screenshot(path=path, full_page=True)
    print("ok", path)


def main():
    srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
    port = srv.server_address[1]
    threading.Thread(target=srv.serve_forever, daemon=True).start()

    with sync_playwright() as p:
        b = p.chromium.launch(channel="msedge")
        pg = b.new_page(viewport={"width": 1440, "height": 1000}, device_scale_factor=2)
        pg.goto("http://127.0.0.1:%d/" % port, wait_until="networkidle")
        pg.wait_for_timeout(800)
        pg.evaluate("renderApp('overview')")
        pg.wait_for_timeout(1200)   # 让秒针走两拍，确认两处时间同步
        shoot(pg, "ready", 1440)
        shoot(pg, "ready", 960)

        # 未采到：只有这时才该出现「—」
        MODE["ready"] = False
        pg.set_viewport_size({"width": 1440, "height": 1000})
        pg.evaluate("renderApp('overview')")
        pg.wait_for_timeout(1200)
        shoot(pg, "noready", 1440)

        # 同一时区：不该有「与你的时差」这一行
        MODE["ready"] = True
        MODE["tz"] = "same"
        pg.evaluate("renderApp('overview')")
        pg.wait_for_timeout(1200)
        shoot(pg, "sametz", 1440)
        b.close()
    srv.shutdown()


if __name__ == "__main__":
    main()
