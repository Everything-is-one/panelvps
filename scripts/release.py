#!/usr/bin/env python3
"""把 dist/ 里的产物发成 GitHub Release（在本机运行）。

用法：
    ./scripts/release.py v0.4.21 --body dist/rel-body-04210.md
    ./scripts/release.py v0.4.21 --body rel.md --assets dist/panelvps-linux-amd64

默认资产 = dist/panelvps-linux-amd64、dist/panelvps-linux-arm64、dist/SHA256SUMS。

**为什么必须带 SHA256SUMS**：deploy/bootstrap.sh 的 fetch_sums() 会去 Release 资产
里找它（`fetch_release_asset "SHA256SUMS"`），取不到就降级成「跳过二进制校验」——
安装照样能成，但完整性校验静默消失了。0.4.21 之前每一版都漏了这一个文件。

幂等：同名资产已存在则跳过，可反复执行。
"""
import argparse
import hashlib
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request

REPO = "Everything-is-one/panelvps"
DEFAULT_ASSETS = [
    "dist/panelvps-linux-amd64",
    "dist/panelvps-linux-arm64",
    "dist/SHA256SUMS",
]


def repo_root() -> str:
    return os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def token() -> str:
    p = subprocess.run(
        ["git", "credential", "fill"], cwd=repo_root(),
        input="protocol=https\nhost=github.com\n\n",
        capture_output=True, text=True,
    )
    for line in p.stdout.splitlines():
        if line.startswith("password="):
            return line.split("=", 1)[1]
    sys.exit("取不到 GitHub 令牌：确认 git credential 里存了 github.com 的 token")


class Client:
    def __init__(self, tok: str):
        self.tok = tok

    def req(self, url, method="GET", data=None, ctype="application/vnd.github+json", accept="application/vnd.github+json"):
        r = urllib.request.Request(url, data=data, method=method)
        r.add_header("Authorization", "Bearer " + self.tok)
        r.add_header("Accept", accept)
        r.add_header("X-GitHub-Api-Version", "2022-11-28")
        r.add_header("User-Agent", "panelvps-release")
        if data is not None:
            r.add_header("Content-Type", ctype)
        with urllib.request.urlopen(r, timeout=600) as resp:
            return json.loads(resp.read().decode())


def sha256(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("tag", help="例如 v0.4.21（须已 push）")
    ap.add_argument("--body", default="", help="Release 正文 markdown 文件")
    ap.add_argument("--assets", nargs="*", default=None, help="覆盖默认资产列表")
    args = ap.parse_args()

    root = repo_root()
    os.chdir(root)

    # 标签必须已经推到远端，否则 Release 会指向一个远端不存在的 commit
    ref = subprocess.run(
        ["git", "ls-remote", "--tags", "origin", args.tag],
        capture_output=True, text=True,
    ).stdout.strip()
    if not ref:
        print(f"[!] 远端没有 {args.tag}，先 git push origin {args.tag}", file=sys.stderr)
        return 2

    assets = args.assets if args.assets else DEFAULT_ASSETS
    missing = [a for a in assets if not os.path.isfile(a)]
    if missing:
        print("[!] 缺少产物：" + ", ".join(missing) + "（先跑 scripts/build.sh）", file=sys.stderr)
        return 2
    if not any(os.path.basename(a) == "SHA256SUMS" for a in assets):
        print("[!] 资产里没有 SHA256SUMS：安装脚本会静默跳过二进制校验", file=sys.stderr)
        return 2

    body = ""
    if args.body:
        with open(args.body, encoding="utf-8") as f:
            body = f.read()

    c = Client(token())
    payload = json.dumps({
        "tag_name": args.tag,
        "name": args.tag,
        "body": body,
        "draft": False,
        "prerelease": False,
    }).encode()
    try:
        rel = c.req(f"https://api.github.com/repos/{REPO}/releases", "POST", payload)
        print("创建 release:", rel["html_url"])
    except urllib.error.HTTPError as e:
        msg = e.read().decode()
        if e.code == 422 and "already_exists" in msg:
            rel = c.req(f"https://api.github.com/repos/{REPO}/releases/tags/{args.tag}")
            print("release 已存在，复用:", rel["html_url"])
        else:
            print(f"创建失败 {e.code}: {msg}", file=sys.stderr)
            return 1

    rid = rel["id"]
    existing = {a["name"]: a for a in c.req(f"https://api.github.com/repos/{REPO}/releases/{rid}/assets")}

    for path in assets:
        name = os.path.basename(path)
        if name in existing:
            print(f"[跳过] {name} 已存在")
            continue
        with open(path, "rb") as f:
            data = f.read()
        url = f"https://uploads.github.com/repos/{REPO}/releases/{rid}/assets?name={name}"
        for attempt in range(1, 4):
            try:
                r = urllib.request.Request(url, data=data, method="POST")
                r.add_header("Authorization", "Bearer " + c.tok)
                r.add_header("Content-Type", "application/octet-stream")
                r.add_header("User-Agent", "panelvps-release")
                with urllib.request.urlopen(r, timeout=600) as resp:
                    info = json.loads(resp.read().decode())
                print(f"[上传] {name} {info['size']} B state={info['state']}")
                break
            except urllib.error.HTTPError as e:
                msg = e.read().decode()
                if e.code == 422:
                    print(f"[上传] {name} 422（多半是已传成功）: {msg[:120]}")
                    break
                print(f"[重试 {attempt}] {name}: {e.code} {msg[:120]}")
                time.sleep(5)
            except Exception as ex:
                print(f"[重试 {attempt}] {name}: {ex}")
                time.sleep(5)
        else:
            print(f"上传失败: {name}", file=sys.stderr)
            return 1

    print("\n=== 核对 digest（线上 vs 本地）===")
    final = {a["name"]: a for a in c.req(f"https://api.github.com/repos/{REPO}/releases/{rid}/assets")}
    bad = 0
    for path in assets:
        name = os.path.basename(path)
        a = final.get(name)
        if not a:
            print(f"  {name:26} !! 线上缺失")
            bad += 1
            continue
        got = (a.get("digest") or "").removeprefix("sha256:")
        want = sha256(path)
        ok = got == want and a["size"] == os.path.getsize(path)
        print(f"  {name:26} {a['size']:>9} B  {'OK ' if ok else 'MISMATCH'}  {got[:16]}…")
        bad += 0 if ok else 1

    print(f"\nrelease id {rid}  → https://github.com/{REPO}/releases/tag/{args.tag}")
    return 0 if bad == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
