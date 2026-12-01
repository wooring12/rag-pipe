#!/usr/bin/env python3
"""시험 문서 묶음 생성: testdata/ 에 문서와 정답표(manifest.json)를 만든다.
  - 사무 문서(실제 형식 22개): 인자로 준 폴더들에서 복사한다(변환 시험에 쓴 문서).
  - 글 파일: 형식마다 서로 다른 사실 하나를 담아 직접 만든다(전체 검색 1위 확인용).
  - 실패해야 맞는 문서: 스캔 PDF, 한글 3.0, 미지원 형식, 깨진 파일, 빈 파일.
사용: scripts/make-testdata.py <사무 문서 폴더>...
"""
import json, os, shutil, struct, sys, zlib

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "testdata")
shutil.rmtree(ROOT, ignore_errors=True)
os.makedirs(ROOT)
manifest = []

def add(name, query="", expect="done", must=(), unique=False, note=""):
    manifest.append({"file": name, "query": query, "expect": expect, "must": list(must), "unique": unique, "note": note})

def write(name, data):
    with open(os.path.join(ROOT, name), "wb") as f:
        f.write(data if isinstance(data, bytes) else data.encode("utf-8"))

# ---- 1. 실제 사무 문서 ----
KEY = {"보고서": ("폐쇄망 문서 변환 시험 목록의 항목", ["폐쇄망 문서 변환 시험", "첫째 항목"]),
       "실적": ("부산 지점 금액", ["부산", "7654321"]),
       "발표": ("발표의 핵심 내용", ["핵심 내용", "첫째 요점"])}
SPECIAL = {"공고문.hwp": ("공무원 임용 공고", ["문화체육관광부"], "한글 5.0"),
           "real.hwpx": ("12월 재난 발생 현황", ["재난"], "한글 HWPX 실제 문서"),
           "SimpleTable.hwpx": ("표", [], "숫자만 있는 표"),
           "hwp3-sample.hwp": ("", None, "한글 3.0 → 미지원 안내"),
           "formatting_table.hml": ("", None, "HML → 미지원 안내")}
for src in sys.argv[1:]:
    for name in sorted(os.listdir(src)):
        path = os.path.join(src, name)
        if not os.path.isfile(path):
            continue
        shutil.copy(path, os.path.join(ROOT, name))
        stem = name.rsplit(".", 1)[0]
        if name in SPECIAL:
            q, must, note = SPECIAL[name]
            add(name, q, "failed" if must is None else "done", must or [], note=note)
        elif stem in KEY:
            add(name, KEY[stem][0], must=KEY[stem][1], note="같은 내용의 형식별 문서")
        else:
            add(name, note="정답표 없음: 적재 여부만 확인")

# ---- 2. 글 파일(내용이 서로 다름 → 전체 검색 1위까지 확인) ----
T = [
 ("forklift.md", "# 창고 운영 지침\n\n## 지게차 점검\n\n창고 A동 지게차의 정기 점검 주기는 14일이다. 점검 기록은 설비팀이 보관한다.\n\n## 출입\n\n야간 출입은 당직자 확인 후 가능하다.\n", "지게차 정기 점검 주기", ["14일"]),
 ("parking.markdown", "# 주차장 이용\n\n방문객 주차는 지하 2층 B구역에 한정하며 최대 3시간까지 무료다.\n", "방문객 주차 무료 시간", ["3시간"]),
 ("coffee.txt", "탕비실 안내\n\n원두는 매주 화요일에 입고되며 담당은 총무팀 구매 파트다. 커피 머신 세척은 금요일 오후에 한다.\n", "원두 입고 요일", ["화요일"]),
 ("badge.text", "출입증 재발급 수수료는 5천 원이며 분실 신고 후 영업일 2일 안에 발급된다.\n", "출입증 재발급 수수료", ["5천 원"]),
 ("batch.log", "2026-03-02 01:10:44 INFO nightly-settlement 시작\n2026-03-02 01:42:10 ERROR nightly-settlement 실패: 환율 테이블 FX_RATE_DAILY 잠금 대기 시간 초과\n2026-03-02 01:42:11 INFO 재시도 예약 03:00\n", "야간 정산 배치 실패 원인", ["FX_RATE_DAILY"]),
 ("deploy.rst", "배포 절차\n========\n\n승인\n----\n\n운영 배포는 변경 자문 회의 승인 후 목요일 22시에만 진행한다. 긴급 배포는 본부장 승인이 필요하다.\n", "운영 배포 가능한 요일과 시간", ["목요일 22시"]),
 ("vpn.adoc", "= 원격 접속 안내\n\n== VPN\n\n사외 접속은 전용 VPN과 일회용 비밀번호를 함께 써야 하며 세션은 8시간 뒤 자동 종료된다.\n", "VPN 세션 자동 종료 시간", ["8시간"]),
 ("shifts.tsv", "요일\t근무조\t책임자\n월\t주간\t최반장\n화\t야간\t한조장\n수\t주간\t최반장\n", "화요일 야간 근무조 책임자", ["한조장"]),
 ("limits.json", json.dumps({"서비스": "결제 게이트웨이", "분당_요청_한도": 600, "초과시_동작": "429 응답 후 60초 차단", "담당": "플랫폼팀"}, ensure_ascii=False, indent=2), "결제 게이트웨이 분당 요청 한도", ["600"]),
 ("retention.yaml", "로그_보관:\n  접속_로그: 180일\n  감사_로그: 5년\n  디버그_로그: 7일\n담당: 보안운영팀\n", "감사 로그 보관 기간", ["5년"]),
 ("oncall.yml", "당직:\n  1차: 인프라팀 주간 순번\n  2차: 서비스 책임자\n  호출_응답_목표: 15분\n", "당직 호출 응답 목표 시간", ["15분"]),
 ("meal.htm", "<html><head><style>p{color:red}</style></head><body><h1>식대 지원</h1><p>야근 식대는 20시 이후 근무 시 1만 2천 원까지 법인카드로 결제한다.</p><script>var x='무시';</script></body></html>", "야근 식대 한도", ["1만 2천 원"]),
]
for name, body, q, must in T:
    write(name, body)
    add(name, q, must=must, unique=True, note="내용이 유일한 글 파일")

# 긴 문서: 조각 여러 개와 겹침 확인용
parts = ["# 전산실 운영 기준\n"]
for i, t in enumerate(["전력", "냉각", "네트워크", "소방", "출입 통제", "백업 전원", "케이블 관리", "모니터링", "자산 반출", "청소", "방문 기록", "정기 훈련"]):
    parts.append(f"\n## {i+1}. {t}\n")
    for j in range(9):
        parts.append(f"\n전산실 {t} 관리 항목 {j+1}: 담당자는 점검표에 따라 상태를 확인하고 이상이 있으면 즉시 상황실에 알린다. 기록은 3년간 보관하며 분기마다 감사 부서가 표본을 검토한다.\n")
    if t == "백업 전원":
        parts.append("\n백업 전원 특이 사항: 무정전 전원 장치의 축전지는 4년마다 전량 교체하며 디젤 발전기는 매월 둘째 주 수요일에 30분간 무부하 시험 가동을 한다.\n")
write("datacenter.md", "".join(parts))
add("datacenter.md", "디젤 발전기 시험 가동 주기", must=["둘째 주 수요일"], unique=True, note="긴 문서(조각 여러 개)")

# ---- 3. 실패해야 맞는 문서 ----
def png(w, h):
    raw = b"".join(b"\x00" + bytes([200, 200, 200]) * w for _ in range(h))
    ch = lambda t, d: struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d) & 0xffffffff)
    return b"\x89PNG\r\n\x1a\n" + ch(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0)) + ch(b"IDAT", zlib.compress(raw)) + ch(b"IEND", b"")

def blank_pdf():  # 글자 없이 사각형만 그린 PDF(스캔본 대용)
    objs = [b"<< /Type /Catalog /Pages 2 0 R >>", b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
            b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R >>"]
    stream = b"0.8 g 100 100 300 400 re f"
    objs.append(b"<< /Length %d >>\nstream\n" % len(stream) + stream + b"\nendstream")
    out, offs = b"%PDF-1.4\n", []
    for i, o in enumerate(objs):
        offs.append(len(out)); out += b"%d 0 obj\n" % (i + 1) + o + b"\nendobj\n"
    xref = len(out)
    out += b"xref\n0 %d\n0000000000 65535 f \n" % (len(objs) + 1) + b"".join(b"%010d 00000 n \n" % o for o in offs)
    return out + b"trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n" % (len(objs) + 1, xref)

write("scan.pdf", blank_pdf()); add("scan.pdf", expect="failed", note="글자 없는 PDF(스캔본 대용) → 글자 인식 필요 안내")
write("photo.png", png(64, 64)); add("photo.png", expect="failed", note="그림 파일 → 지원하지 않는 형식")
write("broken.txt", "깨진 인코딩 시험".encode("euc-kr") + b"\xff\xfe\x00"); add("broken.txt", expect="failed", note="UTF-8 이 아닌 글 파일")
write("broken.docx", b"PK\x03\x04 not a real zip"); add("broken.docx", expect="failed", note="손상된 docx")
write("empty.txt", b""); add("empty.txt", expect="rejected", note="빈 파일 → 접수 거부")

json.dump(manifest, open(os.path.join(ROOT, "manifest.json"), "w", encoding="utf-8"), ensure_ascii=False, indent=1)
print(f"시험 문서 {len(manifest)}개: {os.path.abspath(ROOT)}")
