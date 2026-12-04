#!/usr/bin/env python3
"""Minimal SMTP sink used by the e2e test. Writes each message to OUT_DIR."""
import os
import socket
import sys
import threading

PORT = int(os.environ.get("SMTP_PORT", "2525"))
OUT = os.environ.get("SMTP_OUT", os.path.join(os.path.dirname(os.path.abspath(__file__)), "tmp-mail"))


def handle(conn, n):
    f = conn.makefile("rwb")
    f.write(b"220 mock ESMTP\r\n")
    f.flush()
    body, data_mode = [], False
    while True:
        line = f.readline()
        if not line:
            break
        text = line.decode("utf-8", "replace").rstrip("\r\n")
        if data_mode:
            if text == ".":
                data_mode = False
                os.makedirs(OUT, exist_ok=True)
                with open(os.path.join(OUT, f"{n:03d}.eml"), "wb") as fh:
                    fh.write("\r\n".join(body).encode("utf-8", "replace"))
                body = []
                f.write(b"250 OK queued\r\n")
            else:
                body.append(text)
            f.flush()
            continue
        up = text.upper()
        if up.startswith(("EHLO", "HELO")):
            f.write(b"250-mock\r\n250-8BITMIME\r\n250 OK\r\n")
        elif up.startswith("DATA"):
            data_mode = True
            f.write(b"354 end with .\r\n")
        elif up.startswith("QUIT"):
            f.write(b"221 bye\r\n")
            f.flush()
            break
        else:
            f.write(b"250 OK\r\n")
        f.flush()
    try:
        conn.close()
    except OSError:
        pass


def main():
    os.makedirs(OUT, exist_ok=True)
    for name in os.listdir(OUT):
        if name.endswith(".eml"):
            os.remove(os.path.join(OUT, name))
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", PORT))
    srv.listen(16)
    n = 0
    while True:
        conn, _ = srv.accept()
        n += 1
        threading.Thread(target=handle, args=(conn, n), daemon=True).start()


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        sys.exit(0)
