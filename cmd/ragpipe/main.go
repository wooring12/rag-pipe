// ragpipe: 문서 적재·검색 파이프라인.
//
//	ragpipe up                        DB·임베딩 서버·API 를 모두 띄우고 지켜봄
//	ragpipe serve                     API 만 실행(DB·임베딩 서버는 따로 있는 경우)
//	ragpipe down                      실행 중인 서버 종료
//	ragpipe add [--wait] <파일>...    문서 넣기(글 추출·조각·임베딩은 서버가 자동 처리)
//	ragpipe search [-k N] [--doc ID] [--json] "<질문>"
//	ragpipe status [문서번호]         전체 현황 또는 문서 한 건의 상태
//	ragpipe rm <문서번호>             문서 삭제
//	ragpipe retry <문서번호|--all>    실패한 문서를 다시 처리(--all: 실패 문서 전부)
//	ragpipe selftest                  형식별 시험 후 HTML 보고서 작성
//
// add·search·status·rm 은 서버 API 를 부르는 얇은 명령이다.
// 주소는 RAGPIPE_URL, 없으면 설정의 RAGPIPE_LISTEN 포트(기본 http://127.0.0.1:4560). 인증은 RAGPIPE_API_TOKEN.
// 실행 파일 옆에 ragpipe.env 가 있으면 그 값을 먼저 읽는다.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ragpipe/internal/config"
	"ragpipe/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	err := config.LoadEnvFile()
	if err != nil {
		fmt.Fprintln(os.Stderr, "오류:", err)
		os.Exit(1)
	}
	switch os.Args[1] {
	case "up": // 부품(DB·임베딩 서버)까지 직접 띄우고 지켜본다
		err = serve(true)
	case "serve": // 부품은 밖에서 따로 띄운 경우
		err = serve(false)
	case "down":
		err = cmdDown()
	case "add":
		err = cmdAdd(os.Args[2:])
	case "search":
		err = cmdSearch(os.Args[2:])
	case "status":
		err = cmdStatus(os.Args[2:])
	case "rm":
		err = cmdRm(os.Args[2:])
	case "retry":
		err = cmdRetry(os.Args[2:])
	case "selftest":
		err = cmdSelftest(os.Args[2:])
	case "mcp": // 에이전트(Codex)용 도구 서버(표준 입출력)
		err = cmdMCP()
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "오류:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `사용법:
  ragpipe up                        DB·임베딩 서버·API 를 모두 띄움(종료: ragpipe down)
  ragpipe serve                     API 만 띄움(DB·임베딩 서버는 따로 있는 경우)
  ragpipe down
  ragpipe add [--wait] <파일>...
  ragpipe search [-k N] [--doc ID] [--json] "<질문>"
  ragpipe status [문서번호]
  ragpipe rm <문서번호>
  ragpipe retry <문서번호|--all>    실패한 문서 다시 처리
  ragpipe selftest [--dir 시험문서폴더] [--out 보고서.html] [--keep]
  ragpipe mcp                       에이전트용 MCP 서버(표준 입출력, Codex 설정에 등록해 사용)`)
	os.Exit(2)
}

// ---- 아래는 서버 API 를 부르는 명령 ----

// baseURL 은 명령과 MCP 도구가 부를 API 주소다. 정하는 순서:
//  1) RAGPIPE_URL 이 있으면 그 값
//  2) 없으면 RAGPIPE_LISTEN(서버가 듣는 주소)의 포트를 따라간다. 모든 주소에서 듣는 설정(":포트", 0.0.0.0, ::)이면 127.0.0.1 로 부른다.
//  3) 둘 다 없으면 기본 127.0.0.1:4560
// 설정 파일에서 포트만 바꿔도 status·add·search·down 과 MCP 가 같은 곳을 보게 하기 위한 규칙이다.
func baseURL() string {
	if v := os.Getenv("RAGPIPE_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	if l := os.Getenv("RAGPIPE_LISTEN"); l != "" {
		if host, port, err := net.SplitHostPort(l); err == nil && port != "" {
			if host == "" || host == "0.0.0.0" || host == "::" {
				host = "127.0.0.1"
			}
			return "http://" + net.JoinHostPort(host, port)
		}
	}
	return "http://127.0.0.1:4560"
}

func call(method, path string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequest(method, baseURL()+path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if tok := os.Getenv("RAGPIPE_API_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return fmt.Errorf("%s (HTTP %d)", e.Error, resp.StatusCode)
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return json.Unmarshal(raw, out)
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func cmdAdd(args []string) error {
	wait := false
	var files []string
	for _, a := range args {
		if a == "--wait" || a == "-w" {
			wait = true
		} else {
			files = append(files, a)
		}
	}
	if len(files) == 0 {
		usage()
	}
	type docT struct {
		ID         int64   `json:"id"`
		FileName   string  `json:"file_name"`
		Status     string  `json:"status"`
		Error      *string `json:"error,omitempty"`
		ChunkCount int     `json:"chunk_count"`
	}
	var ids []int64
	failed := false
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		go func() {
			fw, err := mw.CreateFormFile("file", filepath.Base(path))
			if err == nil {
				_, err = io.Copy(fw, f)
			}
			f.Close()
			mw.Close()
			pw.CloseWithError(err)
		}()
		var res struct {
			Document  docT `json:"document"`
			Duplicate bool `json:"duplicate"`
		}
		if err := call(http.MethodPost, "/v1/documents", pr, mw.FormDataContentType(), &res); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		ids = append(ids, res.Document.ID)
		if !wait {
			printJSON(res)
		}
	}
	if !wait {
		return nil
	}
	// --wait: 모든 문서가 완료 또는 실패가 될 때까지 상태를 확인한다.
	for _, id := range ids {
		for {
			var d docT
			if err := call(http.MethodGet, "/v1/documents/"+strconv.FormatInt(id, 10), nil, "", &d); err != nil {
				return err
			}
			if d.Status == "done" || d.Status == "failed" {
				printJSON(d)
				failed = failed || d.Status == "failed"
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if failed {
		return errors.New("실패한 문서 있음")
	}
	return nil
}

func cmdSearch(args []string) error {
	k, doc, asJSON := 0, int64(0), false
	var words []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--json":
			asJSON = true
		case (a == "-k" || a == "--doc") && i+1 < len(args):
			n, err := strconv.ParseInt(args[i+1], 10, 64)
			if err != nil {
				return fmt.Errorf("%s 값은 숫자", a)
			}
			if a == "-k" {
				k = int(n)
			} else {
				doc = n
			}
			i++
		default:
			words = append(words, a)
		}
	}
	if len(words) == 0 {
		usage()
	}
	body, _ := json.Marshal(map[string]any{"query": strings.Join(words, " "), "top_k": k, "document_id": doc})
	var res struct {
		Results []store.Hit `json:"results"`
		EmbedMS int64       `json:"embed_ms"`
		DBMS    int64       `json:"db_ms"`
	}
	if err := call(http.MethodPost, "/v1/search", bytes.NewReader(body), "application/json", &res); err != nil {
		return err
	}
	if asJSON {
		printJSON(res)
		return nil
	}
	if len(res.Results) == 0 {
		fmt.Println("결과 없음")
		return nil
	}
	for i, h := range res.Results {
		loc := fmt.Sprintf("문서 %d %s #%d", h.DocumentID, h.FileName, h.ChunkNo)
		if h.PageFrom != nil {
			loc += fmt.Sprintf(" p.%d", *h.PageFrom)
			if h.PageTo != nil && *h.PageTo != *h.PageFrom {
				loc += fmt.Sprintf("-%d", *h.PageTo)
			}
		}
		if len(h.Headings) > 0 {
			loc += " | " + strings.Join(h.Headings, " > ")
		}
		fmt.Printf("[%d] %.3f %s\n%s\n\n", i+1, h.Score, loc, h.Content)
	}
	return nil
}

func cmdStatus(args []string) error {
	var out any
	path := "/v1/status"
	if len(args) > 0 {
		path = "/v1/documents/" + args[0]
	}
	if err := call(http.MethodGet, path, nil, "", &out); err != nil {
		return err
	}
	printJSON(out)
	return nil
}

// cmdDown 은 서버에 종료를 요청하고, 실제로 꺼질 때까지(DB·임베딩 서버 정리 포함) 기다린다.
// 꺼지기 전에 돌아오면 바로 이어서 다시 띄우거나 폴더를 지울 때 문제가 생기기 때문이다.
func cmdDown() error {
	var out any
	if err := call(http.MethodPost, "/v1/admin/shutdown", nil, "", &out); err != nil {
		return err
	}
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(baseURL() + "/healthz")
		if err != nil { // 접속이 안 되면 API 는 내려간 것
			// API 가 닫힌 뒤 부품(DB·임베딩 서버)을 끄는 데 걸리는 시간을 조금 더 준다.
			time.Sleep(3 * time.Second)
			printJSON(map[string]string{"status": "stopped"})
			return nil
		}
		resp.Body.Close()
	}
	return errors.New("120초 안에 꺼지지 않음")
}

func cmdRm(args []string) error {
	if len(args) != 1 {
		usage()
	}
	var out any
	if err := call(http.MethodDelete, "/v1/documents/"+args[0], nil, "", &out); err != nil {
		return err
	}
	printJSON(out)
	return nil
}
