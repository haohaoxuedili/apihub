#!/usr/bin/env python3
"""Mock OpenAI-compatible upstreams used by the end-to-end test.

9101 rate limit (429)        9102 healthy (JSON + SSE)
9103 200-with-error (quota)  9104 invalid key (401)
9106 server error (500)      9105 intentionally not started (ECONNREFUSED)
"""
import json
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MODES = {
    9101: "rate_limit",
    9102: "ok",
    9103: "quota_200",
    9104: "bad_key",
    9106: "server_error",
}

HITS = {}


class Handler(BaseHTTPRequestHandler):
    mode = "ok"

    def log_message(self, fmt, *args):
        pass

    def _send(self, code, payload, ctype="application/json"):
        body = payload if isinstance(payload, bytes) else json.dumps(payload, ensure_ascii=False).encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path.endswith("/models"):
            if self.mode == "bad_key":
                return self._send(401, {"error": {"message": "Incorrect API key provided"}})
            return self._send(200, {"object": "list", "data": [{"id": "mock-model", "object": "model"}]})
        self._send(404, {"error": {"message": "not found"}})

    def do_POST(self):
        mode = self.mode
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b"{}"
        HITS[mode] = HITS.get(mode, 0) + 1

        if mode == "rate_limit":
            return self._send(429, {"error": {"message": "Rate limit reached for requests", "type": "rate_limit_error"}})
        if mode == "bad_key":
            return self._send(401, {"error": {"message": "Incorrect API key provided: sk-xxx", "code": "invalid_api_key"}})
        if mode == "server_error":
            return self._send(500, {"error": {"message": "The server had an error while processing your request"}})
        if mode == "quota_200":
            return self._send(200, {"error": {"message": "insufficient_quota: 余额不足，请充值", "type": "insufficient_quota"}})

        req = json.loads(raw or b"{}")
        model = req.get("model", "mock-model")
        if req.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.end_headers()
            chunk = {
                "id": "chatcmpl-mock", "object": "chat.completion.chunk", "model": model,
                "choices": [{"index": 0, "delta": {"role": "assistant", "content": "pong"}, "finish_reason": None}],
            }
            self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
            self.wfile.flush()
            tail = {
                "id": "chatcmpl-mock", "object": "chat.completion.chunk", "model": model,
                "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 21, "completion_tokens": 9, "total_tokens": 30},
            }
            self.wfile.write(b"data: " + json.dumps(tail).encode() + b"\n\n")
            self.wfile.flush()
            time.sleep(0.6)
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
            return

        return self._send(200, {
            "id": "chatcmpl-mock",
            "object": "chat.completion",
            "model": model,
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "pong"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 12, "completion_tokens": 5, "total_tokens": 17},
        })


def serve(port, mode):
    cls = type("H" + str(port), (Handler,), {"mode": mode})
    srv = ThreadingHTTPServer(("127.0.0.1", port), cls)
    srv.serve_forever()


if __name__ == "__main__":
    for port, mode in MODES.items():
        threading.Thread(target=serve, args=(port, mode), daemon=True).start()
    print("mock upstreams ready", flush=True)
    try:
        threading.Event().wait()
    except KeyboardInterrupt:
        sys.exit(0)
