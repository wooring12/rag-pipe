#!/usr/bin/env python3
"""시험용 가짜 임베딩 서버(OpenAI 호환 /v1/embeddings).
키가 맞으면 글에서 계산한 1024차원 벡터를 돌려주고, 틀리면 401 을 낸다.
사용: fake_embed.py --port 4572 --key 맞는키
"""
import argparse, hashlib, json, math, random
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ap = argparse.ArgumentParser(); ap.add_argument("--port", type=int, required=True); ap.add_argument("--key", required=True)
args = ap.parse_args()

def vec(text):
    rnd = random.Random(int.from_bytes(hashlib.sha256(text.encode()).digest()[:8], "big"))
    v = [rnd.uniform(-1, 1) for _ in range(1024)]
    n = math.sqrt(sum(x * x for x in v))
    return [x / n for x in v]

class H(BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def reply(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code); self.send_header("Content-Type", "application/json"); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_POST(self):
        data = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.headers.get("Authorization") != "Bearer " + args.key:
            return self.reply(401, {"error": {"message": "invalid api key"}})
        if not self.path.endswith("/embeddings"):
            return self.reply(404, {"error": {"message": "not found"}})
        inp = json.loads(data)["input"]
        inp = [inp] if isinstance(inp, str) else inp
        self.reply(200, {"object": "list", "data": [{"object": "embedding", "index": i, "embedding": vec(t)} for i, t in enumerate(inp)]})

ThreadingHTTPServer(("127.0.0.1", args.port), H).serve_forever()
