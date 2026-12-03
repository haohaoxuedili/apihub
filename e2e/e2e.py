#!/usr/bin/env python3
"""End-to-end test for the API gateway: failover, manual recovery, stats, logs."""
import json
import os
import shutil
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request
import http.cookiejar

BASE = os.environ.get("BASE", "http://127.0.0.1:18080")
HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
DATA = os.path.join(HERE, "tmp-data")

failures = []
checks = 0


def check(name, cond, extra=""):
    global checks
    checks += 1
    mark = "PASS" if cond else "FAIL"
    print(f"[{mark}] {name}{(' — ' + str(extra)) if extra else ''}")
    if not cond:
        failures.append(name)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))


def raw(method, path, payload=None, headers=None, opener_=None):
    data = json.dumps(payload).encode() if payload is not None else None
    h = {"Content-Type": "application/json"}
    if method != "GET":
        h["X-Apihub-CSRF"] = "1"
    if headers:
        h.update(headers)
    req = urllib.request.Request(BASE + path, data=data, headers=h, method=method)
    op = opener_ or opener
    try:
        with op.open(req, timeout=30) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def api(method, path, payload=None):
    status, body = raw(method, path, payload)
    try:
        return status, json.loads(body or b"{}")
    except json.JSONDecodeError:
        return status, {}


def relay(payload, key, stream=False):
    data = json.dumps(payload).encode()
    req = urllib.request.Request(BASE + "/v1/chat/completions", data=data,
                                 headers={"Content-Type": "application/json", "Authorization": "Bearer " + key},
                                 method="POST")
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            return r.status, r.read(), dict(r.headers)
    except urllib.error.HTTPError as e:
        return e.code, e.read(), dict(e.headers)


def wait_up(url, seconds=25):
    deadline = time.time() + seconds
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2) as r:
                if r.status == 200:
                    return True
        except Exception:
            time.sleep(0.25)
    return False


def channel(payload):
    st, d = api("POST", "/api/channels", payload)
    assert st == 200, d
    return d["channel"]


def channels_by_name():
    st, d = api("GET", "/api/channels")
    if "channels" not in d:
        raise SystemExit(f"DEBUG /api/channels -> {st} {d} cookies={[c.name for c in jar]}")
    return {c["name"]: c for c in d["channels"]}


def main():
    if os.path.isdir(DATA):
        shutil.rmtree(DATA)
    os.makedirs(DATA)
    mock = subprocess.Popen([sys.executable, os.path.join(HERE, "mock_upstream.py")],
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    env = dict(os.environ, ADDR=":18080", DATA_DIR=DATA)
    gw = subprocess.Popen([os.path.join(ROOT, "apihub")], env=env,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    try:
        assert wait_up(BASE + "/healthz"), "gateway did not start"
        assert wait_up("http://127.0.0.1:9102/v1/models"), "mock did not start"

        st, d = api("POST", "/api/setup", {"password": "testpass123", "site_name": "测试聚合台"})
        check("初始化创建管理员", st == 200 and d.get("api_key", "").startswith("sk-apihub-"), st)
        key = d.get("api_key", "")

        st, body = raw("GET", "/")
        check("登录后可打开控制台", st == 200 and "概览".encode() in body, st)

        a = channel({"name": "A-限流", "base_url": "http://127.0.0.1:9101", "api_key": "k1",
                     "model": "m1", "priority": 10})
        b = channel({"name": "B-正常", "base_url": "http://127.0.0.1:9102/v1", "api_key": "k2",
                     "model": "m1", "priority": 20})

        st, body, hdr = relay({"model": "m1", "messages": [{"role": "user", "content": "hi"}]}, key)
        check("首次请求 429 后自动切换成功", st == 200 and b"pong" in body, st)
        check("响应头标记实际渠道", hdr.get("X-Apihub-Channel") == str(b["id"]), hdr.get("X-Apihub-Channel"))

        st, body, _ = relay({"model": "m1", "messages": [{"role": "user", "content": "hi"}]}, key)
        check("第二次请求仍成功", st == 200, st)
        ch = channels_by_name()
        check("连续 2 次失败后 A 自动降级", ch["A-限流"]["status"] == "auto_down",
              ch["A-限流"]["status"])
        check("失败计数为 2", ch["A-限流"]["consecutive_fails"] == 2, ch["A-限流"]["consecutive_fails"])

        before = ch["A-限流"]["attempts"]
        st, body, _ = relay({"model": "m1", "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = channels_by_name()
        check("降级后不再调用 A", st == 200 and ch["A-限流"]["attempts"] == before,
              f'{before} -> {ch["A-限流"]["attempts"]}')

        c = channel({"name": "C-无余额", "base_url": "http://127.0.0.1:9103", "api_key": "k3",
                     "model": "m1", "priority": 5})
        st, body, hdr = relay({"model": "m1", "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = channels_by_name()
        check("无余额错误时立即停用 C", ch["C-无余额"]["status"] == "manual_down",
              ch["C-无余额"]["status"])
        check("同一次请求仍由 B 兜底成功", st == 200 and hdr.get("X-Apihub-Channel") == str(b["id"]),
              (st, hdr.get("X-Apihub-Channel")))

        time.sleep(2)
        ch = channels_by_name()
        check("人工恢复前 C 不会被冷却自动拉起", ch["C-无余额"]["status"] == "manual_down")

        st, d = api("POST", f'/api/channels/{c["id"]}/recover', {})
        ch = channels_by_name()
        check("点击恢复后 C 回到正常", st == 200 and ch["C-无余额"]["status"] == "active",
              ch["C-无余额"]["status"])
        api("POST", f'/api/channels/{c["id"]}/disable', {})

        d2 = channel({"name": "B2-流式", "base_url": "http://127.0.0.1:9102", "api_key": "k4",
                      "model": "m2", "priority": 10})
        st, body, hdr = relay({"model": "m2", "messages": [{"role": "user", "content": "hi"}], "stream": True}, key, True)
        text = body.decode("utf-8", "replace")
        check("流式请求透传", st == 200 and "pong" in text and "[DONE]" in text,
              f"{st} len={len(body)} head={text[:160]!r}")
        check("流式 Content-Type", "text/event-stream" in hdr.get("Content-Type", ""), hdr.get("Content-Type"))

        e = channel({"name": "E-连不上", "base_url": "http://127.0.0.1:9105", "api_key": "k5",
                     "model": "m3", "priority": 10})
        f = channel({"name": "F-兜底", "base_url": "http://127.0.0.1:9102", "api_key": "k6",
                     "model": "m3", "priority": 20})
        st, body, hdr = relay({"model": "m3", "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = channels_by_name()
        check("连接失败自动切换", st == 200 and hdr.get("X-Apihub-Channel") == str(f["id"]), st)
        check("连接失败计入连续失败", ch["E-连不上"]["consecutive_fails"] == 1,
              ch["E-连不上"]["consecutive_fails"])

        g = channel({"name": "G-坏Key", "base_url": "http://127.0.0.1:9104", "api_key": "k7",
                     "model": "m4", "priority": 10})
        h = channel({"name": "H-兜底", "base_url": "http://127.0.0.1:9102", "api_key": "k8",
                     "model": "m4", "priority": 20})
        st, body, hdr = relay({"model": "m4", "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = channels_by_name()
        check("Key 失效立即转人工", ch["G-坏Key"]["status"] == "manual_down", ch["G-坏Key"]["status"])
        check("坏 Key 渠道被跳过由 H 兜底", st == 200 and hdr.get("X-Apihub-Channel") == str(h["id"]), st)

        st, body, _ = relay({"model": "m1", "messages": []}, "sk-wrong-key")
        check("错误密钥被拒绝", st == 401, st)

        st, body, _ = relay({"model": "no-such-model", "messages": []}, key)
        check("没有可用渠道返回 503", st == 503, st)

        req = urllib.request.Request(BASE + "/v1/models", headers={"Authorization": "Bearer " + key})
        with urllib.request.urlopen(req) as r:
            models = [m["id"] for m in json.loads(r.read())["data"]]
        check("模型列表聚合渠道模型", set(["m1", "m2", "m3", "m4"]).issubset(set(models)), models)

        st, d = api("GET", f'/api/logs?channel_id={a["id"]}&page_size=100')
        check("日志可按渠道筛选", st == 200 and d["total"] == 2 and all(l["channel_id"] == a["id"] for l in d["logs"]),
              d.get("total"))
        check("被切换的尝试标记为非最终", all(l["final"] is False for l in d["logs"]))

        now = int(time.time())
        st, d = api("GET", f'/api/logs?from={now - 3600}&to={now + 60}&final=1')
        check("日志可按时间筛选（近 1 小时）", d.get("total", 0) >= 6, d.get("total"))
        st, d = api("GET", f'/api/logs?to={now - 7200}')
        check("日志时间筛选之外为空", d.get("total") == 0, d.get("total"))

        st, d = api("GET", f'/api/logs?status=fail&page_size=100')
        check("日志可按结果筛选", d.get("total", 0) >= 3, d.get("total"))

        st, d = api("GET", f'/api/channels/{b["id"]}?range=24h')
        stat = d.get("stat", {})
        check("渠道详情含成功率数据", st == 200 and stat.get("attempts", 0) >= 3 and stat.get("successes", 0) >= 3,
              stat)
        check("渠道详情含 Token 统计", stat.get("total_tokens", 0) > 0, stat.get("total_tokens"))
        check("渠道详情含趋势序列", len(d.get("series", [])) > 2, len(d.get("series", [])))

        st, d = api("GET", "/api/overview?range=24h")
        check("概览统计有请求", d.get("totals", {}).get("requests", 0) >= 6, d.get("totals"))

        st, body = raw("GET", "/api/logs.csv?range=24h")
        check("日志可导出 CSV", st == 200 and "请求ID".encode() in body, st)

        st, body = raw("GET", "/static/app.css")
        check("静态资源可访问", st == 200 and b"--accent" in body, st)

        st, body = raw("GET", "/api/channels", opener_=urllib.request.build_opener(NoRedirect()))
        check("未登录接口返回 401", st == 401, st)
    finally:
        for p in (gw, mock):
            if p.poll() is None:
                p.send_signal(signal.SIGTERM)
        time.sleep(0.6)
        for p in (gw, mock):
            if p.poll() is None:
                p.kill()
        for name, p in (("gateway", gw), ("mock", mock)):
            out = p.stdout.read() if p.stdout else ""
            if out.strip():
                print(f"--- {name} output ---\n{out[-3000:]}")

    print(f"\n{checks - len(failures)}/{checks} checks passed")
    if failures:
        print("failed:", ", ".join(failures))
        sys.exit(1)


if __name__ == "__main__":
    main()
