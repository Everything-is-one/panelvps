# -*- coding: utf-8 -*-
"""离线渲染「用户」页，验证「上次清零」这一行提示的排版。

起因：升级后某个用户的流量变 0，界面上没有任何解释。现在每次清零都会把
时间、字节数、来源（自然月 / 手动）写进 clients.last_reset_*，这里用一份
假后端把三种形态画出来：
  alice  —— 12-01 自然月清零 47.3 GB（用户那台机器的形态）
  bob    —— 11-30 手动清零 3.2 GB
  carol  —— 从没清过，不显示这一行
"""
import json
import os
import threading
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer

from playwright.sync_api import sync_playwright

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "web", "static")
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".workbuddy", "shot", "users-0422.png")

DEC1 = 1796083200      # 2026-12-01 00:00 +0800
NOV30 = 1795982400     # 2026-11-30 12:00 +0800
JAN1 = 1798732800      # 2027-01-01 00:00 +0800
GB = 1024 * 1024 * 1024


def client(cid, email, up, down, total, cycle, **kw):
    c = {
        "id": cid, "inbound_id": 1, "email": email, "secret": "9f2c1a44-8b7d-4e21-9a06-6c1d2f3b5a77",
        "level": 0, "enabled": True, "up": up, "down": down, "total_bytes": total,
        "active": True, "cycle": cycle,
    }
    if cycle == "monthly":
        c["cycle_reset_at"] = JAN1
    c.update(kw)
    return c


CLIENTS = [
    client(1, "alice", 21 * GB, 26 * GB, 200 * GB, "monthly",
           last_reset_at=DEC1, last_reset_bytes=int(47.3 * GB), last_reset_kind="monthly"),
    client(2, "bob", int(1.8 * GB), int(1.4 * GB), 50 * GB, "none",
           last_reset_at=NOV30, last_reset_bytes=int(3.2 * GB), last_reset_kind="manual"),
    client(3, "carol", int(0.4 * GB), int(0.2 * GB), 0, "none"),
    client(4, "david", 0, 0, 100 * GB, "monthly", enabled=False, active=False,
           last_reset_at=DEC1, last_reset_bytes=int(100 * GB), last_reset_kind="monthly"),
]

INBOUND = {
    "id": 1, "tag": "vless-reality", "remark": "香港节点", "protocol": "vless",
    "listen": "0.0.0.0", "port": 27756, "public_port": 0, "network": "tcp",
    "security": "reality", "options": {"server_names": ["www.microsoft.com"], "dest": "www.microsoft.com:443"},
    "enabled": True, "clients": CLIENTS,
    "up": sum(c["up"] for c in CLIENTS), "down": sum(c["down"] for c in CLIENTS),
}


def payload():
    return {
        "inbounds": [INBOUND], "public_port": 0,
        # 代理页读的是 data.status（xray 运行态）；缺这个对象整页渲染就停在 'available' 上
        "status": {"available": True, "running": True, "version": "1.8.24",
                   "uptime_sec": 97100, "last_error": ""},
    }


class H(SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=ROOT, **kw)

    def log_message(self, *a):
        pass

    def _json(self, body):
        raw = json.dumps(body, ensure_ascii=False).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        p = self.path.split("?")[0]
        if p == "/api/v1/auth/state":
            return self._json({"csrf": "x", "initialized": True, "authenticated": True,
                               "user": {"username": "admin", "must_change_password": False}})
        if p == "/api/v1/proxies":
            return self._json(payload())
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
        pg = b.new_page(viewport={"width": 1440, "height": 900}, device_scale_factor=2)
        pg.goto("http://127.0.0.1:%d/" % port, wait_until="networkidle")
        pg.wait_for_timeout(600)
        pg.evaluate("renderApp('users')")
        pg.wait_for_timeout(900)
        pg.screenshot(path=OUT, full_page=True)

        # 窄屏：六列挤在一起，确认上传/下载那行不会把表格撑破
        pg.set_viewport_size({"width": 960, "height": 900})
        pg.wait_for_timeout(400)
        pg.screenshot(path=OUT.replace(".png", "-960.png"), full_page=True)
        pg.set_viewport_size({"width": 1440, "height": 900})
        pg.wait_for_timeout(300)

        # 代理页的入站卡片里同样有客户端流量表，口径必须一致
        pg.evaluate("renderApp('proxy')")
        pg.wait_for_timeout(900)
        pg.screenshot(path=OUT.replace(".png", "-proxy.png"), full_page=True)
        pg.evaluate("renderApp('users')")
        pg.wait_for_timeout(700)

        # 编辑弹窗里也要能看到「上次清零」这一行
        pg.click("text=编辑 >> nth=0")
        pg.wait_for_timeout(600)
        pg.screenshot(path=OUT.replace(".png", "-modal.png"), full_page=True)
        b.close()
    srv.shutdown()
    print("ok", os.path.abspath(OUT))


if __name__ == "__main__":
    main()
