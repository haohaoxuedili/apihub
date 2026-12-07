#!/usr/bin/env python3
"""End-to-end test: single public model, failover, idle recovery, manual mode,
priority arrows, quota e-mail, logs and stats."""
import base64
import http.client
import http.cookiejar
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = os.environ.get("BASE", "http://127.0.0.1:18080")
HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
DATA = os.path.join(HERE, "tmp-data")
MAILDIR = os.path.join(HERE, "tmp-mail")
MODEL = "gpt-test"

failures = []
checks = 0


def check(name, cond, extra=""):
    global checks
    checks += 1
    print(f"[{'PASS' if cond else 'FAIL'}] {name}{(' — ' + str(extra)) if extra else ''}")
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
    try:
        with (opener_ or opener).open(req, timeout=30) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def api(method, path, payload=None):
    status, body = raw(method, path, payload)
    try:
        return status, json.loads(body or b"{}")
    except json.JSONDecodeError:
        return status, {}


def relay(payload, key):
    req = urllib.request.Request(
        BASE + "/v1/chat/completions",
        data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + key},
        method="POST",
    )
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


def channels():
    st, d = api("GET", "/api/channels")
    assert st == 200 and "channels" in d, (st, d)
    return d["channels"]


def by_name():
    return {c["name"]: c for c in channels()}


def settings(**kw):
    st, d = api("PUT", "/api/settings", kw)
    assert st == 200, d


def mails():
    out = []
    if not os.path.isdir(MAILDIR):
        return out
    for name in sorted(os.listdir(MAILDIR)):
        raw_msg = open(os.path.join(MAILDIR, name), "rb").read().decode("utf-8", "replace")
        head, _, body = raw_msg.partition("\r\n\r\n")
        try:
            text = base64.b64decode("".join(body.split())).decode("utf-8", "replace")
        except Exception:
            text = body
        subj = ""
        m = re.search(r"Subject: =\?UTF-8\?B\?([^?]+)\?=", head)
        if m:
            subj = base64.b64decode(m.group(1)).decode("utf-8", "replace")
        out.append(subj + "\n" + text)
    return out


def main():
    for path in (DATA, MAILDIR):
        if os.path.isdir(path):
            shutil.rmtree(path)
    os.makedirs(DATA)
    mock = subprocess.Popen([sys.executable, os.path.join(HERE, "mock_upstream.py")],
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    smtp = subprocess.Popen([sys.executable, os.path.join(HERE, "mock_smtp.py")],
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                            env=dict(os.environ, SMTP_PORT="2525", SMTP_OUT=MAILDIR))
    env = dict(os.environ, ADDR=":18080", DATA_DIR=DATA)
    gw = subprocess.Popen([os.path.join(ROOT, "apihub")], env=env,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    try:
        assert wait_up(BASE + "/healthz"), "gateway did not start"
        assert wait_up("http://127.0.0.1:9102/v1/models"), "mock did not start"

        st, d = api("POST", "/api/setup", {"password": "testpass123", "site_name": "测试聚合台"})
        check("初始化创建管理员", st == 200 and d.get("api_key", "").startswith("sk-apihub-"), st)
        key = d.get("api_key", "")

        settings(public_model=MODEL, fail_threshold=2, recover_idle_seconds=2, max_attempts=5, mode="auto",
                 smtp_host="127.0.0.1", smtp_port=2525, smtp_from="alert@test.local",
                 smtp_to="me@test.local", smtp_tls=False, alert_enabled=True)

        a = channel({"name": "A-限流", "base_url": "http://127.0.0.1:9101", "api_key": "k1",
                     "model": "model-a", "priority": 10})
        b = channel({"name": "B-正常", "base_url": "http://127.0.0.1:9102/v1", "api_key": "k2",
                     "model": "model-b", "priority": 20})

        st, body, hdr = relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        check("主渠道 429 后自动切换", st == 200 and b"pong" in body, st)
        check("响应头标记实际渠道", hdr.get("X-Apihub-Channel") == str(b["id"]), hdr.get("X-Apihub-Channel"))
        check("上游模型被改写为渠道模型", b'"model": "model-b"' in body or b'"model":"model-b"' in body,
              body[:160])

        st, d = api("POST", f'/api/channels/{b["id"]}/test', {})
        check("渠道测试发真实请求并返回 Token", st == 200 and d.get("ok") is True
              and "tokens" in d and d.get("latency_ms") is not None, d)

        relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = by_name()
        check("连续 2 次失败后 A 自动降级", ch["A-限流"]["status"] == "auto_down", ch["A-限流"]["status"])
        check("失败计数为 2", ch["A-限流"]["consecutive_fails"] == 2, ch["A-限流"]["consecutive_fails"])

        before = ch["A-限流"]["attempts"]
        st, _, hdr = relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = by_name()
        check("降级期间不再调用 A", st == 200 and ch["A-限流"]["attempts"] == before,
              f'{before} -> {ch["A-限流"]["attempts"]}')

        req = urllib.request.Request(BASE + "/v1/models", headers={"Authorization": "Bearer " + key})
        with urllib.request.urlopen(req) as r:
            models = [m["id"] for m in json.loads(r.read())["data"]]
        check("/v1/models 只暴露一个模型", models == [MODEL], models)

        st, body, _ = relay({"model": "other-model", "messages": []}, key)
        check("其他模型名被拒绝", st == 404, st)

        time.sleep(3)
        st, _, hdr = relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = by_name()
        check("静默期后重新尝试主渠道", st == 200 and hdr.get("X-Apihub-Channel") == str(b["id"]), st)
        check("主渠道重试失败 1 次后仍在候选", ch["A-限流"]["status"] == "active" and ch["A-限流"]["consecutive_fails"] == 1,
              (ch["A-限流"]["status"], ch["A-限流"]["consecutive_fails"]))

        relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = by_name()
        check("再失败 2 次重新降级", ch["A-限流"]["status"] == "auto_down", ch["A-限流"]["status"])

        c = channel({"name": "C-无余额", "base_url": "http://127.0.0.1:9103", "api_key": "k3",
                     "model": "model-c", "priority": 5})
        st, _, hdr = relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = by_name()
        check("余额不足立即转人工", ch["C-无余额"]["status"] == "manual_down", ch["C-无余额"]["status"])
        check("同一次请求由 B 兜底", st == 200 and hdr.get("X-Apihub-Channel") == str(b["id"]), st)

        deadline = time.time() + 6
        while time.time() < deadline and not mails():
            time.sleep(0.3)
        box = mails()
        check("余额不足发送邮件", len(box) == 1, len(box))
        check("邮件内容含渠道与原因", bool(box) and "C-无余额" in box[0] and "余额不足" in box[0],
              box[0][:120] if box else "")

        beforec = ch["C-无余额"]["attempts"]
        relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = by_name()
        check("人工恢复前 C 一直被跳过", ch["C-无余额"]["attempts"] == beforec, ch["C-无余额"]["attempts"])

        api("POST", f'/api/channels/{c["id"]}/recover', {})
        ch = by_name()
        check("点击恢复后 C 回到正常", ch["C-无余额"]["status"] == "active", ch["C-无余额"]["status"])
        api("POST", f'/api/channels/{c["id"]}/disable', {})

        settings(mode="manual", manual_channel_id=b["id"])
        st, _, hdr = relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        check("手动模式固定走所选渠道", st == 200 and hdr.get("X-Apihub-Channel") == str(b["id"]), st)

        dch = channel({"name": "D-手动坏渠道", "base_url": "http://127.0.0.1:9101", "api_key": "k4",
                       "model": "model-d", "priority": 1})
        settings(mode="manual", manual_channel_id=dch["id"])
        st, body, hdr = relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        check("手动模式报错不回退", st == 429, (st, body[:120]))
        ch = by_name()
        check("手动模式不改渠道健康状态", ch["D-手动坏渠道"]["status"] == "active",
              ch["D-手动坏渠道"]["status"])
        st, logs = api("GET", f'/api/logs?channel_id={dch["id"]}&page_size=10')
        check("手动模式只产生一次尝试", logs.get("total") == 1, logs.get("total"))
        api("POST", f'/api/channels/{dch["id"]}/disable', {})

        settings(mode="auto")
        st, _, hdr = relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}], "stream": True}, key)
        text = _.decode("utf-8", "replace")
        check("流式请求透传", st == 200 and "[DONE]" in text, f"{st} {text[:120]!r}")

        time.sleep(0.3)
        _, lg = api("GET", "/api/logs?page=1&page_size=1&final=1")
        row = (lg.get("logs") or [{}])[0]
        check("流式 Token 回填入库", row.get("prompt_tokens") == 21 and row.get("completion_tokens") == 9
              and row.get("total_tokens") == 30,
              {k: row.get(k) for k in ("prompt_tokens", "completion_tokens", "total_tokens")})
        check("日志记录渠道模型", row.get("channel_model") == "model-b", row.get("channel_model"))

        # 客户端拿到 finish_reason 就断开（不等 [DONE]）不应记为失败
        u = urllib.parse.urlsplit(BASE)
        conn = http.client.HTTPConnection(u.hostname, u.port, timeout=10)
        sbody = json.dumps({"model": MODEL, "messages": [{"role": "user", "content": "hi"}],
                            "stream": True}).encode()
        conn.request("POST", "/v1/chat/completions", sbody,
                     {"Authorization": "Bearer " + key, "Content-Type": "application/json"})
        resp = conn.getresponse()
        seen = b""
        while b'"finish_reason": "stop"' not in seen and b'"finish_reason":"stop"' not in seen:
            part = resp.read(64)
            if not part:
                break
            seen += part
        conn.close()
        row2 = {}
        for _ in range(10):
            time.sleep(0.2)
            _, lg2 = api("GET", "/api/logs?page=1&page_size=1&final=1")
            row2 = (lg2.get("logs") or [{}])[0]
            if row2 and row2.get("ok") is True:
                break
        check("客户端提前断开不记失败", row2.get("ok") is True and not row2.get("err"),
              (row2.get("ok"), row2.get("status_code"), row2.get("err")))

        e = channel({"name": "E-连不上", "base_url": "http://127.0.0.1:9105", "api_key": "k5",
                     "model": "model-e", "priority": 3})
        st, _, hdr = relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = by_name()
        check("连接失败计入连续失败", ch["E-连不上"]["consecutive_fails"] == 1, ch["E-连不上"]["status"])
        api("POST", f'/api/channels/{e["id"]}/disable', {})

        g = channel({"name": "G-坏Key", "base_url": "http://127.0.0.1:9104", "api_key": "k6",
                     "model": "model-g", "priority": 2})
        relay({"model": MODEL, "messages": [{"role": "user", "content": "hi"}]}, key)
        ch = by_name()
        check("Key 失效立即转人工", ch["G-坏Key"]["status"] == "manual_down", ch["G-坏Key"]["status"])
        check("坏 Key 不触发邮件", len(mails()) == 1, len(mails()))
        check("列表返回最后一次报错", "Incorrect API key" in (ch["G-坏Key"].get("last_error") or "")
              and ch["G-坏Key"].get("last_error_at", 0) > 0, ch["G-坏Key"].get("last_error"))

        m1 = channel({"name": "M1-排序", "base_url": "http://127.0.0.1:9102", "api_key": "k7",
                      "model": "model-m", "priority": 900})
        m2 = channel({"name": "M2-排序", "base_url": "http://127.0.0.1:9102", "api_key": "k8",
                      "model": "model-m", "priority": 901})
        st, _ = api("POST", f'/api/channels/{m2["id"]}/move', {"direction": "up"})
        order = [c["name"] for c in channels()]
        check("箭头可上调优先级", st == 200 and order.index("M2-排序") < order.index("M1-排序"), order)
        check("优先级连续重排", [c["priority"] for c in channels()] == list(range(1, len(order) + 1)),
              [c["priority"] for c in channels()])

        fresh = channel({"base_url": "http://127.0.0.1:9102", "api_key": "k9", "model": "model-n"})
        chs = channels()
        check("新增渠道默认排在最后", chs[-1]["id"] == fresh["id"], [c["name"] for c in chs])
        check("不填名称时按域名命名", fresh["name"] == "127.0.0.1:9102", fresh["name"])

        ids = [c["id"] for c in chs if c["id"] != m1["id"]]
        ids.remove(fresh["id"])
        ids.insert(0, fresh["id"])
        st, _ = api("POST", "/api/channels/apply", {"order": ids, "deleted": [m1["id"]]})
        after = channels()
        check("一次保存完成排序与删除", st == 200 and after[0]["id"] == fresh["id"]
              and all(c["id"] != m1["id"] for c in after), [c["name"] for c in after])
        check("保存后优先级连续", [c["priority"] for c in after] == list(range(1, len(after) + 1)),
              [c["priority"] for c in after])

        st, body, _ = relay({"model": MODEL, "messages": []}, "sk-wrong-key")
        check("错误密钥被拒绝", st == 401, st)

        st, d = api("GET", f'/api/logs?channel_id={a["id"]}&page_size=100')
        check("日志可按渠道筛选", st == 200 and d["total"] >= 4 and all(l["channel_id"] == a["id"] for l in d["logs"]),
              d.get("total"))
        check("被切换的尝试标记为非最终", all(l["final"] is False for l in d["logs"]))

        now = int(time.time())
        st, d = api("GET", f"/api/logs?from={now - 3600}&to={now + 60}&final=1")
        check("日志可按时间筛选", d.get("total", 0) >= 8, d.get("total"))
        st, d = api("GET", f"/api/logs?to={now - 7200}")
        check("时间范围外为空", d.get("total") == 0, d.get("total"))
        st, d = api("GET", "/api/logs?status=fail&page_size=100")
        check("日志可按结果筛选", d.get("total", 0) >= 3, d.get("total"))

        st, d = api("GET", f'/api/channels/{b["id"]}?range=24h')
        stat = d.get("stat", {})
        check("渠道详情含成功率", stat.get("attempts", 0) >= 3 and stat.get("successes", 0) >= 3, stat)
        check("渠道详情含 Token", stat.get("total_tokens", 0) > 0, stat.get("total_tokens"))
        check("渠道详情含趋势", len(d.get("series", [])) > 2, len(d.get("series", [])))

        st, d = api("GET", "/api/overview?range=24h")
        check("概览统计有请求", d.get("totals", {}).get("requests", 0) >= 8, d.get("totals"))
        check("概览返回运行模式", d.get("mode") == "auto", d.get("mode"))
        check("概览返回当前并发", isinstance(d.get("concurrency"), int), d.get("concurrency"))
        check("概览返回实时 RPM/TPM", "rpm" in d.get("live", {}) and "tpm" in d.get("live", {}), d.get("live"))
        now2 = int(time.time())
        st, d = api("GET", f"/api/overview?from={now2 - 3600}&to={now2 + 60}")
        check("概览支持日期区间", d.get("range", {}).get("label") == "custom"
              and d.get("totals", {}).get("requests", 0) >= 8, d.get("range"))

        st, body = raw("GET", "/api/logs.csv?range=24h")
        check("日志可导出 CSV", st == 200 and "请求ID".encode() in body, st)
        st, body = raw("GET", "/static/app.css")
        check("静态资源可访问", st == 200 and b"--accent" in body, st)

        # ---- management token: drive /api/* without a browser session ----
        tokop = urllib.request.build_opener(NoRedirect())  # no cookie jar
        def tokraw(method, path, payload=None, token=""):
            data = json.dumps(payload).encode() if payload is not None else None
            h = {"Content-Type": "application/json", "X-Apihub-Token": token}
            req = urllib.request.Request(BASE + path, data=data, headers=h, method=method)
            try:
                with tokop.open(req, timeout=30) as r:
                    return r.status, r.read()
            except urllib.error.HTTPError as e:
                return e.code, e.read()

        st, body = tokraw("GET", "/api/channels")
        check("无 Token 访问管理接口 401", st == 401, st)
        st, d = api("POST", "/api/admin-tokens", {"name": "e2e脚本"})
        check("创建管理 Token", st == 200 and d.get("token", "").startswith("sk-admin-"), d.get("token"))
        adm = d.get("token", "")
        st, body = tokraw("GET", "/api/channels", token=adm)
        check("管理 Token 可读渠道", st == 200 and b"channels" in body, st)
        st, body = tokraw("GET", "/api/overview?range=24h", token=adm)
        check("管理 Token 可读概览", st == 200 and b"totals" in body, st)
        st, body = tokraw("GET", "/api/logs?page_size=1", token=adm)
        check("管理 Token 可读日志", st == 200 and b"logs" in body, st)
        st, body = tokraw("PUT", "/api/settings", {"site_name": "令牌改名测试"}, token=adm)
        _, sc = api("GET", "/api/settings")
        check("管理 Token 可改设置", st == 200 and sc.get("site_name") == "令牌改名测试", sc.get("site_name"))
        st, body = tokraw("POST", "/api/channels", {"base_url": "http://127.0.0.1:9102", "api_key": "kt", "model": "tok-model"}, token=adm)
        newch = json.loads(body).get("channel", {}) if st == 200 else {}
        check("管理 Token 可建渠道", st == 200 and newch.get("id"), st)
        st, _ = tokraw("DELETE", f"/api/channels/{newch.get('id')}", token=adm)
        check("管理 Token 可删渠道", st == 200, st)
        st, _ = tokraw("GET", "/api/channels", token="sk-admin-bogus")
        check("无效管理 Token 被拒 401", st == 401, st)
        st, _ = tokraw("GET", "/api/channels", token="")
        check("空 Token 等同未登录 401", st == 401, st)
        st, d = api("GET", "/api/admin-tokens")
        tid = (d.get("tokens") or [{}])[0].get("id")
        api("POST", f"/api/admin-tokens/{tid}/toggle", {"enabled": False})
        st, _ = tokraw("GET", "/api/channels", token=adm)
        check("停用后 Token 失效", st == 401, st)
        api("POST", f"/api/admin-tokens/{tid}/toggle", {"enabled": True})
        st, _ = tokraw("GET", "/api/channels", token=adm)
        check("重新启用后 Token 恢复", st == 200, st)

        st, _ = raw("GET", "/api/channels", opener_=urllib.request.build_opener(NoRedirect()))
        check("未登录接口返回 401", st == 401, st)
    finally:
        for p in (gw, mock, smtp):
            if p.poll() is None:
                p.send_signal(signal.SIGTERM)
        time.sleep(0.6)
        for p in (gw, mock, smtp):
            if p.poll() is None:
                p.kill()
        for name, p in (("gateway", gw), ("mock", mock), ("smtp", smtp)):
            out = p.stdout.read() if p.stdout else ""
            if out.strip():
                print(f"--- {name} output ---\n{out[-2000:]}")

    print(f"\n{checks - len(failures)}/{checks} checks passed")
    if failures:
        print("failed:", ", ".join(failures))
        sys.exit(1)


if __name__ == "__main__":
    main()
