<div align="center">

# rag-pipe (`ragpipe`)

**오피스·한글·PDF 문서를 마크다운 변환 → 계층 청킹 → pgvector 벡터 색인까지 단일 Go 바이너리로 자동화하는 오프라인 친화 RAG 파이프라인**

[![Go Version](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platforms](https://img.shields.io/badge/Platform-Linux%20%7C%20Windows-2f363d?logo=linux&logoColor=white)](#download--installation)
[![Vector DB](https://img.shields.io/badge/PostgreSQL-pgvector%20HNSW%20(1024d)-336791?logo=postgresql&logoColor=white)](#architecture)
[![MCP Server](https://img.shields.io/badge/MCP-stdio%2013%20Tools-6741d9?logo=anthropic&logoColor=white)](#mcp-server-integration)
[![Zero CGO](https://img.shields.io/badge/Build-CGO__ENABLED%3D0%20Static%20Binary-0969da?logo=gnu-bash&logoColor=white)](#download--installation)

<br/>

<p>
  <a href="#quick-start">
    <img src="https://img.shields.io/badge/Quick%20Start-CLI%20%26%20API-1f6feb?style=for-the-badge&logo=rocket&logoColor=white" alt="Quick Start"/>
  </a>
  <a href="#architecture">
    <img src="https://img.shields.io/badge/Architecture-Pipeline%20Map-8957e5?style=for-the-badge&logo=bookstack&logoColor=white" alt="Architecture"/>
  </a>
  <a href="#mcp-server-integration">
    <img src="https://img.shields.io/badge/Agent-MCP%20Server-238636?style=for-the-badge&logo=terminal&logoColor=white" alt="MCP Server"/>
  </a>
</p>

[Demo](#demo) · [Tech Stack](#tech-stack) · [Architecture](#architecture) · [Key Features](#key-features) · [Installation](#download--installation) · [Quick Start](#quick-start) · [MCP Server](#mcp-server-integration) · [Project Structure](#project-structure) · [References](#references--inspirations)

</div>

---

## Demo

<div align="center">
  <img src="./docs/demo.gif" alt="rag-pipe CLI & Selftest Demo" width="100%"/>
</div>

`rag-pipe`는 **폐쇄망 Windows · Linux 환경**에서도 컨테이너나 외부 SaaS 없이 **문서 파싱 · 제목 경로 보존 청킹 · OpenAI 호환 임베딩(`llama-server` / vLLM) · PostgreSQL `pgvector` HNSW 검색 · 에이전트용 MCP 서버**를 하나의 정적 Go 바이너리(`ragpipe`)로 구동·감독하는 로컬 RAG 파이프라인입니다.

---

## Tech Stack

<div align="center">

![Go](https://img.shields.io/badge/Go%201.26-00ADD8?style=for-the-badge&logo=go&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL%2016-336791?style=for-the-badge&logo=postgresql&logoColor=white)
![pgvector](https://img.shields.io/badge/pgvector%20HNSW-4169E1?style=for-the-badge&logo=postgresql&logoColor=white)
![llama.cpp](https://img.shields.io/badge/llama--server%20%2F%20vLLM-1e1e1e?style=for-the-badge&logo=cplusplus&logoColor=white)
![MCP](https://img.shields.io/badge/MCP%20JSON--RPC%202.0-6741d9?style=for-the-badge&logo=json&logoColor=white)
![Linux](https://img.shields.io/badge/Linux-FCC624?style=for-the-badge&logo=linux&logoColor=black)
![Windows](https://img.shields.io/badge/Windows%2010%2B-0078D6?style=for-the-badge&logo=windows&logoColor=white)
![PowerShell](https://img.shields.io/badge/PowerShell%205%2B-5391FE?style=for-the-badge&logo=powershell&logoColor=white)
![Python](https://img.shields.io/badge/Python%203%20(Tests)-3776AB?style=for-the-badge&logo=python&logoColor=white)

</div>

---

## Architecture

<div align="center">
  <img src="./docs/architecture.svg" alt="rag-pipe Excalidraw-style Architecture Map" width="100%"/>
</div>

> **원문·청크·벡터 3단 분리 스키마**: PostgreSQL `ragpipe` 스키마는 `document`(SHA-256 중복 방지·상태 큐) → `chunk`(원문·제목 경로·쪽 번호) → `chunk_embedding`(`profile_id`별 `vector(1024)` + 부분 HNSW 코사인 인덱스)을 분리 저장합니다. 임베딩 프로필을 전환해도 문서를 재파싱하지 않고 `backfillLoop` 워커가 기존 청크의 새 벡터를 자동 생성합니다.

---

## Key Features

| 영역 | 구현 상세 |
| :--- | :--- |
| **단일 명령 프로세스 감독** | `ragpipe up` 하나로 로컬 PostgreSQL(`initdb`·`pg_ctl`)과 CPU/로컬 `llama-server`를 기동·감시하고 장애 시 자동 재시작 (`internal/supervise`). 외부 DB/vLLM 사용 시 `ragpipe serve`로 API·워커만 분리 실행 |
| **오피스·한글·PDF 포맷 지원** | `.md`/`.txt`/`.csv`/`.tsv`/`.json`/`.yaml` 직독과 더불어 `config/converters.json` 매핑을 통해 `docx2md`(`.docx`, `.docm`), `doc2md`(`.pdf`, `.xlsx`, `.pptx`, `.html`, `.odt`, `.rtf`), `downmark`(`.doc`), `goppt`(`.ppt`), `hwp2md`(`.hwp` 5.0 OLE 검증·`.hwpx`) 실행 |
| **제목 경로·페이지 보존 청킹** | `internal/chunk`가 Markdown 헤딩(`#`~`######`) → 문단 → 문장 순으로 경계를 나누고 한·중·일/영문 가중 토큰 어림(`EstTokens`)과 오버랩을 계산하며, 상위 제목 경로(`headings`)를 임베딩 입력 앞에 결합 |
| **프로필 기반 유연한 임베딩** | `config/profiles.json`으로 로컬 `bge-m3-local`(1024d)과 원격 `qwen3-8b-endpoint`(4096d → MRL 앞 1024차원 절단 + L2 재정규화) 등을 선언하고 `/v1/embeddings` 배치 호출 및 백오프 재시도 지원 |
| **장애 복원 비동기 워커** | `internal/worker`가 서버 재시작 시 `parsing`/`embedding` 중단 문서를 자동 재큐잉하며, 임베딩 서버 일시 장애·인증 오류(`401/403`)·설정 오류(`404`) 시 문서를 실패 처리하지 않고 대기열로 되돌려 복구 시 자동 이어하기 |
| **에이전트용 MCP 서버 내장** | `ragpipe mcp`가 표준 입출력 JSON-RPC 2.0(`2026-07-28` 및 `2025-11-25`~`2024-11-05`)으로 검색·적재·상태·운영·설정·로그 13개 도구를 제공하고 응답 내 토큰·DB 비밀번호를 자동 마스킹(`***`) |
| **내장 자체 검증(`selftest`)** | `ragpipe selftest`가 정답표(`manifest.json`) 기반으로 형식별 업로드·검색 순위·필수 키워드 포함 여부를 검증하고 오프라인 단일 HTML 보고서를 생성 |

---

## Download & Installation

### 1. 소스 빌드 (Linux / Windows 정적 바이너리)

의존성이 `vendor/` 구성을 기준으로 정적(`CGO_ENABLED=0`) 빌드되도록 스크립트가 준비되어 있습니다.

```bash
git clone https://github.com/wooring12/rag-pipe.git
cd rag-pipe

# Go vet + internal 단위 테스트 + Linux/Windows(amd64) 크로스 빌드
./scripts/build.sh
# 산출물: out/linux/ragpipe, out/windows/ragpipe.exe
```

### 2. Windows 폐쇄망 오프라인 설치 번들

Windows 10+ 환경에서는 `win/`의 PowerShell 스크립트(UTF-8/cp949 호환 순수 ASCII 작성)로 오프라인 번들을 구성·운영할 수 있습니다. ([win/README.md](./win/README.md) 참고)

```powershell
# 1) 번들 검증 + llama-server 압축 해제 + VC++ 런타임 복사 + ragpipe.env(랜덤 토큰/비밀번호) 생성
powershell -NoProfile -ExecutionPolicy Bypass -File .\win\install.ps1

# 2) PostgreSQL + llama-server + ragpipe API 백그라운드 시작
powershell -NoProfile -ExecutionPolicy Bypass -File .\win\start.ps1

# 3) 부팅 시 자동 시작 작업 등록 (관리자 PowerShell, 해제 시 -Remove)
powershell -NoProfile -ExecutionPolicy Bypass -File .\win\register-task.ps1

# 4) 안전 종료
powershell -NoProfile -ExecutionPolicy Bypass -File .\win\stop.ps1
```

---

## Quick Start

### 1. 파이프라인 기동 및 문서 적재·검색

```bash
# DB · 임베딩 서버 · HTTP API(127.0.0.1:4560) 일괄 기동
ragpipe up

# 다른 터미널에서 문서 적재 (--wait: 파싱·청킹·임베딩 완료까지 대기)
ragpipe add --wait ./docs/manual.pdf ./docs/notice.hwpx

# 자연어 유사도 검색 (-k 결과 수, --doc 특정 문서 한정, --json JSON 출력)
ragpipe search -k 5 "임베딩 프로필 전환 시 재처리 여부"

# 전체 현황 및 단건 문서 상태 조회
ragpipe status
ragpipe status 1

# 실패 문서 재처리 · 삭제 · 전체 종료
ragpipe retry --all
ragpipe rm 1
ragpipe down
```

### 2. HTTP API 엔드포인트 (`RAGPIPE_LISTEN`, 기본 `127.0.0.1:4560`)

`RAGPIPE_API_TOKEN` 설정 시 `/healthz`를 제외한 모든 엔드포인트에 `Authorization: Bearer <TOKEN>` 헤더가 필요합니다.

| Method & Path | 설명 |
| :--- | :--- |
| `GET /healthz` | DB 연결 상태 확인 |
| `POST /v1/documents` | `multipart/form-data` (`file`) 업로드 및 SHA-256 중복 검사·대기열 등록 |
| `GET /v1/documents` / `{id}` | 문서 목록(`?status=...&limit=...`) 및 단건 메타데이터 조회 |
| `DELETE /v1/documents/{id}` | 문서·청크·벡터 및 보관 파일 삭제 |
| `POST /v1/documents/{id}/retry` / `retry-failed` | 실패 문서 단건 또는 일괄 재큐잉 |
| `POST /v1/search` | `{"query", "top_k", "document_id"}` 벡터 코사인 유사도 검색 |
| `GET /v1/status` | 프로필·임베딩 서버 준비 상태·설정·큐/청크 집계 조회 |
| `POST /v1/admin/shutdown` | 안전 종료 트리거 |

### 3. 자체 검증 (`selftest`) 및 단위 테스트

```bash
# Go 단위 테스트 (청킹·로그 로테이션 등)
go test ./internal/...

# 시험 문서 생성 → API 서버 대상 형식별 E2E 검증 → HTML 보고서 출력
python3 scripts/make-testdata.py ./testdata
ragpipe selftest --dir ./testdata --out selftest-report.html

# MCP 13종 도구 E2E 프로토콜 시험
python3 scripts/test-mcp.py <설치_폴더>
```

---

## MCP Server Integration

`ragpipe mcp`는 Codex 등 MCP 클라이언트와 표준 입출력으로 통신하며, 파이프라인 미기동 상태에서도 설정 조회·수정·기동·로그 확인이 가능합니다.

| 분류 | 제공 도구 (13종) |
| :--- | :--- |
| **문서 검색·관리** | `search_documents`, `add_document`, `document_status`, `list_documents`, `delete_document`, `retry_failed_documents` |
| **파이프라인 제어** | `pipeline_status`, `pipeline_start`, `pipeline_stop` (`confirm: true` 필수) |
| **설정·진단** | `get_settings`, `update_settings` (`chunk_tokens`, `workers`, `active_profile` 등 검증 후 `ragpipe.env` 반영), `list_embedding_profiles`, `recent_logs` |

```toml
# ~/.codex/config.toml 등록 예시
[mcp_servers.ragpipe]
command = "/path/to/ragpipe"
args = ["mcp"]
```

---

## Project Structure

```text
rag-pipe/
├── cmd/ragpipe/
│   ├── main.go                 # CLI 진입점 (up/serve/down/add/search/status/rm/retry/selftest/mcp)
│   ├── server.go               # 로그 로테이션·파서·슈퍼바이저·워커·HTTP 서버 라이프사이클
│   ├── mcp.go                  # stdio JSON-RPC 2.0 MCP 서버 (13종 도구 · 시크릿 마스킹)
│   ├── mcp_proc_other.go       # POSIX 백그라운드 기동/종료 헬퍼
│   ├── mcp_proc_windows.go     # Windows 백그라운드 기동/종료 헬퍼
│   ├── retry.go                # 실패 문서 재시도 CLI 핸들러
│   └── selftest.go             # 형식별 적재·검색 E2E 검증 및 HTML 보고서 생성기
├── config/
│   ├── converters.json         # 확장자별 외부 변환 도구 매핑표
│   └── profiles.json           # 임베딩 프로필 (bge-m3-local, qwen3-8b-endpoint 등)
├── db/
│   ├── embed.go                # SQL 마이그레이션 파일 임베딩 (go:embed)
│   └── migrations/001_init.sql # embed_profile · document · chunk · chunk_embedding 스키마
├── docs/
│   ├── architecture.svg        # Excalidraw 스타일 아키텍처 다이어그램
│   └── demo.gif                # 빌드·기동·적재·검색·자체검증 터미널 데모
├── internal/
│   ├── api/api.go              # Bearer 인증 및 REST HTTP API 핸들러
│   ├── chunk/                  # 제목·문단·문장 계층 청킹 및 CJK/영문 토큰 어림 (+ 단위 테스트)
│   ├── config/config.go        # ragpipe.env({DIR} 치환)·환경변수·프로필 로더 및 검증
│   ├── embed/embed.go          # OpenAI 호환 /v1/embeddings 클라이언트 (배치·재시도·MRL 절단/정규화)
│   ├── logfile/                # 크기 기반 로그 로테이션 및 원인별 알림 스로틀링 (+ 단위 테스트)
│   ├── parse/parse.go          # 텍스트 직독 및 외부 변환기 실행·HWP OLE 시그니처/빈 문서 사전 검사
│   ├── store/store.go          # pgxpool·마이그레이션 락·부분 HNSW 인덱스 생성·벡터 검색
│   ├── supervise/supervise.go  # PostgreSQL(initdb/pg_ctl) · llama-server 감시 및 자동 재시작
│   └── worker/worker.go        # 비동기 파싱/임베딩 워커 및 프로필 전환 시 백필 루프
├── scripts/
│   ├── build.sh                # CGO_ENABLED=0 정적 Linux/Windows 크로스 빌드
│   ├── fake_embed.py           # 오프라인 테스트용 결정적 가짜 임베딩 HTTP 서버
│   ├── make-testdata.py        # 다형식 테스트 문서 및 manifest.json 생성기
│   └── test-mcp.py             # MCP 프로토콜·도구 13종 E2E 검증 스크립트
└── win/
    ├── README.md               # Windows 폐쇄망 번들 구성 및 트러블슈팅 안내
    ├── install.ps1             # 번들 무결성 검사·압축 해제·VC++ DLL 복사·ragpipe.env 생성
    ├── start.ps1               # Windows 백그라운드 기동 스크립트
    ├── stop.ps1                # 안전 종료 스크립트
    └── register-task.ps1       # Windows 작업 스케줄러 등록/해제 스크립트
```

---

## References & Inspirations

| 분류 | 레퍼런스 | 반영된 핵심 설계 |
| :--- | :--- | :--- |
| **PostgreSQL Driver** | [jackc/pgx](https://github.com/jackc/pgx) | 커넥션 풀(`pgxpool`), 배치(`pgx.Batch`) 청크·벡터 트랜잭션 적재, Advisory Lock 마이그레이션 |
| **Vector Indexing** | [pgvector](https://github.com/pgvector/pgvector) · [pgvector-go](https://github.com/pgvector/pgvector-go) | 프로필별 부분 HNSW(`vector_cosine_ops`) 인덱스, 단건 문서 Materialized CTE 검색 |
| **Local Embedding Runtime** | [ggml-org/llama.cpp](https://github.com/ggml-org/llama.cpp) | CPU 기반 GGUF(`bge-m3`) 로컬 `/v1/embeddings` 서버 감시 및 자동 재기동 |
| **Embedding Models** | [BAAI/bge-m3](https://huggingface.co/BAAI/bge-m3) · [Qwen3-Embedding](https://github.com/QwenLM/Qwen3-Embedding) | 다국어 로컬 CPU 프로필(`1024d`) 및 대형 엔드포인트 MRL 절단·L2 정규화 프로필(`4096d → 1024d`) |
| **Agent Tool Protocol** | [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) | 줄 단위 stdio JSON-RPC 2.0 서버(`2026-07-28` 및 레거시 호환), 도구 결과 시크릿 마스킹 |

---

## License

별도의 `LICENSE` 파일이 저장소에 등록되어 있지 않습니다.
