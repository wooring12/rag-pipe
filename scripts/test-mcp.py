#!/usr/bin/env python3
"""ragpipe mcp 시험: MCP 서버를 자식 프로세스로 띄워 프로토콜과 도구 13개를 끝에서 끝까지 확인한다.

준비: 설치 폴더(실행 파일·ragpipe.env·config/·tools/·testdata/)가 있고 파이프라인은 꺼져 있어야 한다.
       파이프라인 기동·종료도 도구(pipeline_start/stop)로 하므로 미리 띄우지 않는다.
사용: scripts/test-mcp.py <설치 폴더>     예) scripts/test-mcp.py dev/stage-mcp
끝나면 파이프라인을 내리고, 설정 파일을 시험 전 내용으로 되돌린다. 실패 항목이 있으면 종료 코드 1.
"""
import json, os, queue, shutil, subprocess, sys, threading, time, urllib.request

STAGE = os.path.abspath(sys.argv[1])
EXE = os.path.join(STAGE, "ragpipe.exe" if os.name == "nt" else "ragpipe")
ENV_FILE = os.path.join(STAGE, "ragpipe.env")
TD = os.path.join(STAGE, "testdata")
MODERN = "2026-07-28"
META = {"io.modelcontextprotocol/protocolVersion": MODERN,
        "io.modelcontextprotocol/clientInfo": {"name": "test-mcp", "version": "1"},
        "io.modelcontextprotocol/clientCapabilities": {}}

results = []          # (항목, 통과 여부, 근거)
all_tool_text = []    # 비밀값 누출 검사용


def check(name, ok, detail=""):
    results.append((name, bool(ok), detail))
    print(("PASS " if ok else "FAIL ") + name + ((" :: " + detail[:300].replace("\n", " / ")) if detail else ""), flush=True)


def env_values():
    out = {}
    for line in open(ENV_FILE, encoding="utf-8-sig"):
        line = line.strip()
        if line and not line.startswith("#") and "=" in line:
            k, v = line.split("=", 1)
            out[k.strip()] = v.strip()
    return out


class MCP:
    """줄 단위 JSON-RPC 클라이언트. 표준 출력의 모든 줄이 JSON 인지도 함께 본다."""

    def __init__(self):
        env = dict(os.environ, RAGPIPE_ENV_FILE=ENV_FILE)
        env.pop("RAGPIPE_URL", None)
        env.pop("RAGPIPE_API_TOKEN", None)
        self.p = subprocess.Popen([EXE, "mcp"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(os.path.join(STAGE, "mcp-stderr.log"), "ab"), env=env, cwd=STAGE)
        self.msgs = {}
        self.cv = threading.Condition()
        self.bad_lines = []
        self.order = []
        self.nextid = 0
        threading.Thread(target=self._read, daemon=True).start()

    def _read(self):
        for raw in self.p.stdout:
            line = raw.decode("utf-8", "replace").rstrip("\n")
            try:
                m = json.loads(line)
            except Exception:
                self.bad_lines.append(line[:200])
                continue
            with self.cv:
                key = json.dumps(m.get("id"))
                self.msgs[key] = m
                self.order.append(key)
                self.cv.notify_all()

    def send_raw(self, text):
        self.p.stdin.write(text.encode("utf-8") + b"\n")
        self.p.stdin.flush()

    def send(self, method, params=None, notify=False, rid=None):
        msg = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            msg["params"] = params
        if not notify:
            self.nextid += 1
            rid = rid if rid is not None else self.nextid
            msg["id"] = rid
        self.send_raw(json.dumps(msg, ensure_ascii=False))
        return rid

    def wait(self, rid, timeout=60):
        key = json.dumps(rid)
        end = time.time() + timeout
        with self.cv:
            while key not in self.msgs:
                left = end - time.time()
                if left <= 0:
                    return None
                self.cv.wait(left)
            return self.msgs[key]

    def rpc(self, method, params=None, timeout=60):
        return self.wait(self.send(method, params), timeout)

    def tool(self, name, args=None, timeout=120, modern=False):
        params = {"name": name, "arguments": args if args is not None else {}}
        if modern:
            params["_meta"] = META
        m = self.rpc("tools/call", params, timeout)
        if m is None:
            return None, None, None
        if "error" in m:
            return None, None, m
        text = "".join(c.get("text", "") for c in m["result"].get("content", []))
        all_tool_text.append(text)
        return text, m["result"].get("isError"), m

    def close(self):
        try:
            self.p.stdin.close()
        except Exception:
            pass
        try:
            return self.p.wait(10)
        except subprocess.TimeoutExpired:
            self.p.kill()
            return None


def api_up(port):
    try:
        return urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=3).status == 200
    except Exception:
        return False


def main():
    ev = env_values()
    port = ev["RAGPIPE_LISTEN"].rsplit(":", 1)[1]
    token, pgpw = ev["RAGPIPE_API_TOKEN"], ev["RAGPIPE_PG_PASSWORD"]
    env_backup = open(ENV_FILE, "rb").read()
    if api_up(port):
        sys.exit("파이프라인이 이미 떠 있음. 내리고 다시 실행할 것")

    c = MCP()
    try:
        # ---- 1. 옛 방식 악수 ----
        m = c.rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "t", "version": "1"}})
        r = (m or {}).get("result", {})
        check("initialize: 요청한 옛 버전 그대로 응답", r.get("protocolVersion") == "2025-06-18" and "tools" in r.get("capabilities", {}), json.dumps(r, ensure_ascii=False)[:200])
        m = c.rpc("initialize", {"protocolVersion": "1999-01-01", "capabilities": {}})
        check("initialize: 모르는 버전이면 서버 기본 옛 버전", (m or {}).get("result", {}).get("protocolVersion") == "2025-11-25")
        c.send("notifications/initialized", notify=True)
        check("ping 응답", (c.rpc("ping") or {}).get("result") == {})
        m = c.rpc("tools/list")
        tools = (m or {}).get("result", {}).get("tools", [])
        names = [t["name"] for t in tools]
        want = ["search_documents", "add_document", "document_status", "list_documents", "delete_document", "pipeline_status",
                "pipeline_start", "pipeline_stop", "get_settings", "update_settings", "list_embedding_profiles",
                "retry_failed_documents", "recent_logs"]
        check("tools/list: 도구 13개", names == want, ",".join(names))
        check("tools/list: 모든 도구에 inputSchema(object, additionalProperties false)",
              all(t["inputSchema"].get("type") == "object" and t["inputSchema"].get("additionalProperties") is False and t.get("description") for t in tools))
        check("tools/list: 옛 방식 응답에는 resultType 없음", "resultType" not in (m or {}).get("result", {}))

        # ---- 2. 파이프라인이 꺼진 상태 ----
        t, e, _ = c.tool("pipeline_status")
        check("pipeline_status: 꺼져 있어도 정상 응답(DOWN 표시)", e is False and "DOWN" in (t or ""), t or "")
        t, e, _ = c.tool("search_documents", {"query": "지게차"})
        check("search_documents: 꺼져 있으면 isError + pipeline_start 안내", e is True and "pipeline_start" in (t or ""), t or "")
        t, e, _ = c.tool("pipeline_stop", {"confirm": True})
        check("pipeline_stop: 이미 꺼져 있으면 그 사실만", e is False and "already stopped" in (t or ""), t or "")

        # ---- 3. 시작 ----
        t0 = time.time()
        t, e, _ = c.tool("pipeline_start", {"wait_seconds": 300}, timeout=330)
        check("pipeline_start: 준비 완료까지 대기", e is False and "ready" in (t or ""), f"{time.time()-t0:.0f}s {t}")
        t, e, _ = c.tool("pipeline_start", timeout=60)
        check("pipeline_start: 이미 떠 있으면 그 사실만", e is False and "already running" in (t or ""), t or "")
        t, e, _ = c.tool("pipeline_status")
        check("pipeline_status: API·DB·임베딩 준비, 설정·확장자 표시",
              e is False and "Pipeline API: UP" in t and "Database: UP" in t and "Embedding server: READY" in t and "chunk_tokens" in t and ".hwp" in t, t or "")

        # ---- 4. 문서 넣기 ----
        ids = {}
        for name in ["forklift.md", "보고서.docx", "공고문.hwp", "실적.xlsx"]:
            t, e, _ = c.tool("add_document", {"path": os.path.join(TD, name), "wait_seconds": 300}, timeout=330)
            ok = e is False and "status: done" in (t or "")
            if ok:
                ids[name] = int(t.split("document_id: ")[1].split(" ")[0])
            check(f"add_document: {name} 적재 완료", ok, t or "")
        spaced = os.path.join(STAGE, "폴더 이름 공백", "한글 문서 (사본).txt")
        os.makedirs(os.path.dirname(spaced), exist_ok=True)
        open(spaced, "w", encoding="utf-8").write("비상 연락망 안내\n\n야간 비상 연락은 내선 7788 번으로 한다. 응답이 없으면 당직 책임자에게 직접 알린다.\n")
        t, e, _ = c.tool("add_document", {"path": spaced}, timeout=120)
        check("add_document: 공백·한글·괄호가 든 경로", e is False and "status: done" in (t or ""), t or "")
        if e is False and "document_id: " in (t or ""):
            ids["spaced"] = int(t.split("document_id: ")[1].split(" ")[0])
        t, e, _ = c.tool("add_document", {"path": os.path.join(TD, "forklift.md")}, timeout=60)
        check("add_document: 같은 파일 다시 넣으면 중복 표시와 기존 번호", e is False and "duplicate" in (t or "") and str(ids.get("forklift.md")) in (t or ""), t or "")
        t, e, _ = c.tool("add_document", {"path": os.path.join(TD, "photo.png")}, timeout=60)
        check("add_document: 미지원 형식은 isError + 오류 내용", e is True and "status: failed" in (t or ""), t or "")
        t, e, _ = c.tool("add_document", {"path": os.path.join(TD, "없는파일.docx")})
        check("add_document: 없는 파일 거부", e is True and "not found" in (t or "").lower(), t or "")
        t, e, _ = c.tool("add_document", {"path": TD})
        check("add_document: 폴더 거부", e is True and "regular file" in (t or ""), t or "")
        slow = os.path.join(STAGE, "slow-copy.hwp")  # 내용이 달라야 새 문서로 처리된다(조각 57개, 수 초 이상 걸림)
        shutil.copy(os.path.join(TD, "공고문.hwp"), slow)
        open(slow, "ab").write(b"\0\0")
        t, e, _ = c.tool("add_document", {"path": slow, "wait_seconds": 1}, timeout=30)
        check("add_document: 대기 상한을 넘으면 '처리 중, document_status 로 확인' 응답", e is False and "Still processing after 1 seconds" in (t or "") and "document_status" in (t or ""), t or "")
        t, e, _ = c.tool("add_document", {"path": os.path.join(TD, "datacenter.md"), "wait": False})
        check("add_document: wait=false 면 바로 접수 응답", e is False and "Accepted" in (t or ""), t or "")
        if "document_id: " in (t or ""):
            ids["datacenter.md"] = int(t.split("document_id: ")[1].split(" ")[0])

        # ---- 5. 검색·조회·삭제 ----
        t, e, _ = c.tool("search_documents", {"query": "지게차 정기 점검 주기는 며칠인가"})
        check("search_documents: 정답 조각 1위", e is False and t.split("[2]")[0].count("forklift.md") == 1 and "14일" in t.split("[2]")[0], t[:400])
        t, e, _ = c.tool("search_documents", {"query": "부산 지점 금액", "document_id": ids.get("실적.xlsx", 0), "top_k": "2"})
        check("search_documents: 문서 한정 + top_k 를 문자열로 줘도 처리", e is False and "7654321" in (t or "") and "[3]" not in (t or ""), (t or "")[:300])
        t, e, _ = c.tool("search_documents", {"query": "야간 비상 연락 내선 번호"})
        check("search_documents: 방금 넣은 한글 경로 문서 검색", e is False and "7788" in (t or ""), (t or "")[:300])
        t, e, _ = c.tool("search_documents", {"query": "아무거나", "document_id": 99999999})
        check("search_documents: 결과 없음을 명확히", e is False and "No results" in (t or ""), t or "")
        t, e, _ = c.tool("document_status", {"document_id": ids.get("공고문.hwp", 0)})
        check("document_status: 문서 한 건", e is False and "공고문.hwp" in (t or "") and "status: done" in (t or ""), t or "")
        t, e, _ = c.tool("document_status")
        check("document_status: 번호 없으면 상태별 건수", e is False and "Documents by status" in (t or ""), t or "")
        t, e, _ = c.tool("list_documents", {"status": "done", "limit": 3})
        check("list_documents: 상태·개수 제한", e is False and (t or "").count("document_id:") == 3, t or "")
        t, e, _ = c.tool("list_documents", {"status": "finished"})
        check("list_documents: 잘못된 상태 값 거부", e is True and "must be one of" in (t or ""), t or "")
        t, e, _ = c.tool("delete_document", {"document_id": ids.get("보고서.docx", 0)})
        check("delete_document: 삭제", e is False and "Deleted" in (t or ""), t or "")
        t, e, _ = c.tool("document_status", {"document_id": ids.get("보고서.docx", 0)})
        check("delete_document: 삭제 후 조회 안 됨", e is True and "404" in (t or ""), t or "")
        t, e, _ = c.tool("retry_failed_documents")
        check("retry_failed_documents: 재시도 요청 또는 'API 없음' 안내", t is not None and ("Retry requested" in t or "no retry API" in t), t or "")

        # ---- 6. 인자·프로토콜 오류 ----
        t, e, _ = c.tool("search_documents", {})
        check("필수 인자 빠짐 → isError + 허용 인자 안내", e is True and "Missing required argument" in (t or "") and "Allowed arguments" in (t or ""), t or "")
        t, e, _ = c.tool("search_documents", {"query": "x", "limit": 3})
        check("모르는 인자 → isError", e is True and "Unknown argument" in (t or ""), t or "")
        t, e, _ = c.tool("delete_document", {"document_id": "abc"})
        check("형이 틀린 인자 → isError", e is True and "must be an integer" in (t or ""), t or "")
        m = c.rpc("tools/call", {"name": "search_documents", "arguments": json.dumps({"query": "지게차 점검"}, ensure_ascii=False)})
        check("인자를 문자열로 한 번 더 감싼 경우도 처리", (m or {}).get("result", {}).get("isError") is False)
        _, _, m = c.tool("run_shell", {"cmd": "dir"})
        check("없는 도구 → -32602", (m or {}).get("error", {}).get("code") == -32602, json.dumps(m, ensure_ascii=False)[:200])
        m = c.rpc("resources/list")
        check("모르는 메서드 → -32601", (m or {}).get("error", {}).get("code") == -32601)
        c.send_raw('{"jsonrpc":"2.0","id":7001,"method":"tools/list"')
        m = c.wait(None, 5)
        check("깨진 JSON 줄 → -32700 (id null)", (m or {}).get("error", {}).get("code") == -32700, json.dumps(m)[:200])
        with c.cv:
            c.msgs.pop("null", None)
        c.send_raw('[{"jsonrpc":"2.0","id":7002,"method":"ping"}]')
        m = c.wait(None, 5)
        check("묶음 요청(배열) → -32600", (m or {}).get("error", {}).get("code") == -32600)
        big = "가" * 700000  # UTF-8 로 2.1MB 한 줄
        m = c.rpc("tools/call", {"name": "search_documents", "arguments": {"query": big}}, timeout=60)
        check("2MB 넘는 한 줄 요청도 읽고 응답", m is not None and "result" in m, json.dumps(m, ensure_ascii=False)[:200] if m else "응답 없음")
        check("이후에도 서버 정상(ping)", (c.rpc("ping") or {}).get("result") == {})

        # ---- 7. 새 방식(2026-07-28) ----
        m = c.rpc("server/discover", {"_meta": META})
        r = (m or {}).get("result", {})
        check("server/discover: 지원 버전·capabilities·resultType·serverInfo",
              r.get("supportedVersions") == [MODERN] and "tools" in r.get("capabilities", {}) and r.get("resultType") == "complete"
              and r.get("_meta", {}).get("io.modelcontextprotocol/serverInfo", {}).get("name") == "ragpipe" and r.get("ttlMs", -1) >= 0 and r.get("cacheScope") in ("public", "private"),
              json.dumps(r, ensure_ascii=False)[:300])
        m = c.rpc("tools/list", {"_meta": META})
        r = (m or {}).get("result", {})
        check("새 방식 tools/list: resultType·ttlMs·cacheScope", r.get("resultType") == "complete" and r.get("ttlMs", -1) >= 0 and r.get("cacheScope") == "public" and len(r.get("tools", [])) == 13)
        t, e, m = c.tool("document_status", {}, modern=True)
        check("새 방식 tools/call: resultType complete", e is False and m["result"].get("resultType") == "complete")
        bad = dict(META); bad["io.modelcontextprotocol/protocolVersion"] = "2030-01-01"
        m = c.rpc("tools/list", {"_meta": bad})
        err = (m or {}).get("error", {})
        check("지원하지 않는 버전 → -32022 + supported 목록", err.get("code") == -32022 and err.get("data", {}).get("supported") == [MODERN] and err.get("data", {}).get("requested") == "2030-01-01", json.dumps(err))
        m = c.rpc("tools/list", {"_meta": {"io.modelcontextprotocol/protocolVersion": MODERN}})
        check("clientCapabilities 빠진 새 방식 요청 → -32602", (m or {}).get("error", {}).get("code") == -32602)
        m = c.rpc("server/discover", {})
        check("_meta 없는 server/discover → -32602", (m or {}).get("error", {}).get("code") == -32602)

        # ---- 8. 동시 처리·취소 ----
        rid = c.send("tools/call", {"name": "add_document", "arguments": {"path": os.path.join(TD, "real.hwpx"), "wait_seconds": 300}})
        time.sleep(0.5)
        p0 = time.time()
        pong = c.rpc("ping", timeout=10)
        early = json.dumps(rid) not in c.msgs
        check("긴 넣기 도중에도 다른 요청 응답", pong is not None and early, f"ping {time.time()-p0:.2f}s, 넣기 응답 전={early}")
        m = c.wait(rid, 300)
        txt = "".join(x.get("text", "") for x in (m or {}).get("result", {}).get("content", []))
        check("긴 문서(real.hwpx) 적재 완료", "status: done" in txt, txt)
        shutil.copy(os.path.join(TD, "공고문.hwp"), os.path.join(STAGE, "cancel-me.hwp"))
        open(os.path.join(STAGE, "cancel-me.hwp"), "ab").write(b"\0")  # 내용이 달라야 새 문서로 처리된다
        rid = c.send("tools/call", {"name": "add_document", "arguments": {"path": os.path.join(STAGE, "cancel-me.hwp")}})
        time.sleep(1.0)
        c.send("notifications/cancelled", {"requestId": rid, "reason": "test"}, notify=True)
        check("취소한 요청에는 응답을 보내지 않음", c.wait(rid, 8) is None)

        # ---- 9. 설정 ----
        t, e, _ = c.tool("get_settings")
        check("get_settings: 파일 값과 실행 중 값 표시", e is False and "chunk_tokens = 512" in (t or "") and "running: 512" in (t or "") and "active_profile" in (t or ""), t or "")
        t, e, _ = c.tool("update_settings", {"chunk_tokens": 10})
        check("update_settings: 범위 밖 값 거부", e is True and "Rejected" in (t or ""), t or "")
        t, e, _ = c.tool("update_settings", {"chunk_overlap": 400})
        check("update_settings: 겹침이 조각 절반 초과면 거부", e is True and "half" in (t or ""), t or "")
        t, e, _ = c.tool("update_settings", {"active_profile": "no-such-profile"})
        check("update_settings: 없는 임베딩 설정 이름 거부", e is True and "unknown active_profile" in (t or ""), t or "")
        t, e, _ = c.tool("update_settings", {})
        check("update_settings: 값 없이 부르면 거부", e is True, t or "")
        check("거부된 변경은 파일을 건드리지 않음", open(ENV_FILE, "rb").read() == env_backup)
        t0 = time.time()
        t, e, _ = c.tool("update_settings", {"chunk_tokens": 400, "search_top_k": 3, "workers": 3, "restart": True}, timeout=420)
        check("update_settings: 정상 값 반영 + 재시작", e is False and "400" in (t or "") and "ready" in (t or ""), f"{time.time()-t0:.0f}s {t}")
        after = open(ENV_FILE, encoding="utf-8").read()
        before = env_backup.decode("utf-8")
        kept = [l for l in before.splitlines() if l.startswith("#") or l.startswith("RAGPIPE_PG") or l.startswith("RAGPIPE_API_TOKEN") or l.startswith("RAGPIPE_LLAMA")]
        check("설정 파일: 주석·다른 줄 보존, 해당 키만 변경, .bak 백업",
              all(l in after.splitlines() for l in kept) and "RAGPIPE_CHUNK_TOKENS=400" in after and "RAGPIPE_SEARCH_TOP_K=3" in after and "RAGPIPE_WORKERS=3" in after
              and after.count("RAGPIPE_CHUNK_TOKENS=") == 1 and open(ENV_FILE + ".bak", "rb").read() == env_backup, after)
        req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/status", headers={"Authorization": "Bearer " + token})
        st = json.load(urllib.request.urlopen(req, timeout=40))
        check("재시작 후 실행 값에 반영(/v1/status settings)", st["settings"]["chunk_tokens"] == 400 and st["settings"]["search_top_k"] == 3 and st["settings"]["workers"] == 3, json.dumps(st["settings"]))
        t, e, _ = c.tool("search_documents", {"query": "지게차 정기 점검 주기"})
        check("재시작 후 기존 문서 검색 유지 + 기본 결과 수 3", e is False and "14일" in (t or "") and "[3]" in (t or "") and "[4]" not in (t or ""), (t or "")[:200])
        t, e, _ = c.tool("list_embedding_profiles")
        check("list_embedding_profiles: 이름·모델·활성 표시, 키 값 없음", e is False and "bge-m3-local" in (t or "") and "ACTIVE" in (t or "") and "qwen3-8b-endpoint" in (t or ""), t or "")

        # ---- 10. 종료·재시작 ----
        t, e, _ = c.tool("pipeline_stop", {})
        check("pipeline_stop: confirm 없으면 거부(필수 인자)", e is True, t or "")
        t, e, _ = c.tool("pipeline_stop", {"confirm": False})
        check("pipeline_stop: confirm=false 거부", e is True and "confirm=true" in (t or "") and api_up(port), t or "")
        t, e, _ = c.tool("pipeline_stop", {"confirm": True}, timeout=120)
        check("pipeline_stop: confirm=true 종료", e is False and "stopped" in (t or "").lower() and not api_up(port), t or "")
        t, e, _ = c.tool("pipeline_status")
        check("종료 후 pipeline_status: DOWN", e is False and "DOWN" in (t or ""))
        t, e, _ = c.tool("pipeline_start", {"wait_seconds": 300}, timeout=330)
        check("다시 pipeline_start: 준비 완료", e is False and "ready" in (t or ""), t or "")
        t, e, _ = c.tool("pipeline_status")
        check("재시작 후 pipeline_status: READY", e is False and "Embedding server: READY" in (t or ""))

        # ---- 11. 로그·비밀값 ----
        with open(os.path.join(STAGE, "logs", "ragpipe.log"), "a", encoding="utf-8") as f:
            f.write(f'{{"msg":"leak-test","Authorization":"Bearer {token}","dsn":"postgres://ragpipe:{pgpw}@127.0.0.1/ragpipe","password=hunter2secret":1}}\n')
        t, e, _ = c.tool("recent_logs", {"lines": 5})
        check("recent_logs: 파이프라인 로그 끝부분", e is False and "leak-test" in (t or ""), (t or "")[-300:])
        check("recent_logs: 토큰·비밀번호 가림", token not in (t or "") and pgpw not in (t or "") and "hunter2secret" not in (t or "") and "***" in (t or ""), (t or "")[-300:])
        t, e, _ = c.tool("recent_logs", {"source": "embedding", "lines": 3})
        check("recent_logs: 임베딩 서버 로그", e is False and "embedding log" in (t or ""), (t or "")[:200])
        t, e, _ = c.tool("recent_logs", {"source": "database", "lines": 3})
        check("recent_logs: DB 로그", e is False and "database log" in (t or ""), (t or "")[:200])
        t, e, _ = c.tool("recent_logs", {"source": "../../etc/passwd"})
        check("recent_logs: 정해진 로그 밖 경로 거부", e is True, t or "")
        t, e, _ = c.tool("recent_logs", {"lines": 1000})
        check("recent_logs: 줄 수 상한 거부", e is True, t or "")
        c.tool("get_settings"); c.tool("pipeline_status"); c.tool("list_embedding_profiles")
        joined = "\n".join(x or "" for x in all_tool_text)
        check("모든 도구 출력에 API 토큰·DB 비밀번호 없음", token not in joined and pgpw not in joined, f"출력 {len(all_tool_text)}건 {len(joined)}자")

        # ---- 12. 종료 ----
        check("표준 출력의 모든 줄이 JSON", not c.bad_lines, str(c.bad_lines[:2]))
        code = c.close()
        check("입력이 닫히면 MCP 서버 종료(코드 0)", code == 0, str(code))
        time.sleep(2)
        check("MCP 서버가 끝나도 파이프라인은 계속 실행", api_up(port))
    finally:
        # 뒷정리: 파이프라인을 내리고 설정 파일을 되돌린다.
        c.close()
        c2 = MCP()
        c2.rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}})
        for d in ("cancel-me.hwp",):
            pass
        t, e, _ = c2.tool("pipeline_stop", {"confirm": True}, timeout=120)
        check("뒷정리: 파이프라인 종료", not api_up(port), t or "")
        c2.close()
        open(ENV_FILE, "wb").write(env_backup)
        for f in (ENV_FILE + ".bak",):
            if os.path.exists(f):
                os.remove(f)

    failed = [r for r in results if not r[1]]
    print(f"\n합계 {len(results)}건, 통과 {len(results)-len(failed)}건, 실패 {len(failed)}건")
    for name, _, detail in failed:
        print("  실패:", name, "::", detail[:200].replace("\n", " / "))
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
