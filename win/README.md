# 윈도우 묶음 구성과 스크립트

인터넷이 차단된 Windows 10(8코어·16GB 가상머신, 2026-11-18)에서 확인한 내용이다.
스크립트(`*.ps1`)는 전부 ASCII로 쓴다. Windows PowerShell 5는 BOM 없는 스크립트를 시스템 코드 페이지(cp949)로 읽어서 한글이 들어가면 다음 줄까지 깨진다.

## 폴더 구조 (예: `C:\ragpipe`)

| 경로 | 내용 | 크기 |
|---|---|---|
| `ragpipe.exe` | 파이프라인 본체 | 14MB |
| `install.ps1` `start.ps1` `stop.ps1` `register-task.ps1` | 설치·시작·종료·부팅 시 자동 시작 | - |
| `config\profiles.json` `config\converters.json` | 임베딩 설정, 확장자별 변환 도구 표 | - |
| `tools\` | 변환 도구 5개(docx2md·doc2md·downmark·goppt·hwp2md) | 60MB |
| `pgsql\` | PostgreSQL 16.15 + pgvector 0.8.6 | 308MB(디버그 파일 제외 시 약 110MB) |
| `llama\` | 임베딩 서버 압축 파일(설치 때 풀림) | 25MB → 풀면 65MB |
| `models\bge-m3-Q8_0.gguf` | 임베딩 모델 | 605MB |
| `testdata\` | 자체 시험 문서 | - |
| `ragpipe.env` | 설정(설치 때 생성, DB 비밀번호·API 토큰 포함) | - |
| `data\` `logs\` | DB·원본 파일 보관, 기록(실행 중 생성) | - |

- 전체 약 1.1GB. `pgsql\Library\symbols`, `pgsql\Library\include`, `pgsql\**\*.pdb`(합쳐 약 200MB)는 실행에 필요 없다(빼고 돌려 보지는 않음).

## 순서

1. `powershell -NoProfile -ExecutionPolicy Bypass -File install.ps1`
2. `powershell -NoProfile -ExecutionPolicy Bypass -File start.ps1` (첫 실행은 DB 생성 포함 약 20초, 이후 약 10초)
3. `ragpipe.exe add --wait <파일>` / `ragpipe.exe search "<질문>"` / `ragpipe.exe status`
4. `powershell -NoProfile -ExecutionPolicy Bypass -File stop.ps1`
5. 부팅 시 자동 시작: 관리자 PowerShell에서 `register-task.ps1` (해제는 `-Remove`)

## 확인된 함정

- 깨끗한 Windows 10에는 Visual C++ 런타임(vcruntime140.dll 등)이 없어 `llama-server.exe`가 종료 코드 0xC0000135로 바로 꺼진다. `install.ps1`이 `pgsql\`에 든 런타임 DLL을 `llama\`로 복사한다.
- `pg_ctl start`의 출력을 파이프로 받으면 서버가 그 파이프를 물고 있어 호출한 쪽이 끝나지 않는다. 출력은 파일로 보내거나 버린다.
- 이미 떠 있는 DB에 `pg_ctl start`를 또 부르면 대기 시간(`-t`)을 다 쓰고 종료 코드 1로 끝난다. 먼저 `pg_ctl status`(실행 중 0, 꺼짐 3)로 확인한다.
- PowerShell 변수는 대소문자를 구분하지 않는다(`$T`와 `$t`, `$D`와 `$d`, `$R`과 `$r`은 같은 변수).
- `Get-ChildItem -Filter *.hwp`는 `.hwpx`도 잡는다. 확장자는 `$_.Extension -eq '.hwp'`로 비교한다.
- `schtasks /Query`의 항목 이름은 한글 윈도우에서 한글로 나온다. 조회는 `Get-ScheduledTask`를 쓴다.
