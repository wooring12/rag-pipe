package main

// ragpipe selftest: 시험 문서 폴더(정답표 manifest.json 포함)를 서버에 넣어 보고
// 형식별 적재·검색 결과를 HTML 보고서로 남긴다. 실행 파일만으로 돌아가므로 폐쇄망에서도 쓸 수 있다.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ragpipe/internal/store"
)

type testCase struct {
	File   string   `json:"file"`
	Query  string   `json:"query"`
	Expect string   `json:"expect"` // done | failed | rejected
	Must   []string `json:"must"`   // 이 문서 안 검색 결과(상위 3개)에 모두 들어 있어야 하는 낱말
	Unique bool     `json:"unique"` // 참이면 전체 검색에서도 이 문서가 1위여야 한다
	Note   string   `json:"note"`
}

type testRow struct {
	testCase
	Ext       string
	Actual    string // done | failed | rejected | timeout | error
	Pass      bool
	Chunks    int
	Seconds   float64
	Rank      int // 검색 결과에서 이 문서의 순위(0 = 3위 안에 없음)
	Score     float64
	Detail    string // 1위 조각 내용 또는 오류 내용
	Where     string // 쪽·제목 경로
	Duplicate bool
	docID     int64
}

func rawCall(method, path string, body io.Reader, contentType string) (int, []byte, error) {
	req, err := http.NewRequest(method, baseURL()+path, body)
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if tok := os.Getenv("RAGPIPE_API_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func uploadFile(path string) (int, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, nil, err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", filepath.Base(path))
	fw.Write(data)
	mw.Close()
	return rawCall(http.MethodPost, "/v1/documents", &buf, mw.FormDataContentType())
}

func errText(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(raw))
}

func cmdSelftest(args []string) error {
	dir, out, keep := "testdata", "selftest-report.html", false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--keep":
			keep = true
		case args[i] == "--dir" && i+1 < len(args):
			dir = args[i+1]
			i++
		case args[i] == "--out" && i+1 < len(args):
			out = args[i+1]
			i++
		default:
			return fmt.Errorf("알 수 없는 인자 %q (사용: selftest [--dir 폴더] [--out 보고서.html] [--keep])", args[i])
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return fmt.Errorf("정답표 읽기 실패: %w", err)
	}
	var cases []testCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		return fmt.Errorf("정답표 형식 오류: %w", err)
	}

	var info struct {
		Profile string `json:"profile"`
		Model   string `json:"model"`
		Ready   bool   `json:"embedding_ready"`
		Settings map[string]int `json:"settings"`
	}
	if err := call(http.MethodGet, "/v1/status", nil, "", &info); err != nil {
		return fmt.Errorf("서버 접속 실패: %w", err)
	}

	started := time.Now()
	rows := make([]testRow, 0, len(cases))
	for _, tc := range cases {
		row := testRow{testCase: tc, Ext: strings.ToLower(filepath.Ext(tc.File))}
		fmt.Fprintf(os.Stderr, "시험: %s ... ", tc.File)
		t0 := time.Now()
		code, body, err := uploadFile(filepath.Join(dir, tc.File))
		switch {
		case err != nil:
			row.Actual, row.Detail = "error", err.Error()
		case code >= 400:
			row.Actual, row.Detail = "rejected", fmt.Sprintf("HTTP %d: %s", code, errText(body))
		default:
			var up struct {
				Document  store.Document `json:"document"`
				Duplicate bool           `json:"duplicate"`
			}
			json.Unmarshal(body, &up)
			row.docID, row.Duplicate = up.Document.ID, up.Duplicate
			// 완료 또는 실패가 될 때까지 상태 확인(최대 15분).
			doc := up.Document
			for doc.Status != "done" && doc.Status != "failed" {
				if time.Since(t0) > 15*time.Minute {
					break
				}
				time.Sleep(200 * time.Millisecond)
				c, b, err := rawCall(http.MethodGet, "/v1/documents/"+strconv.FormatInt(row.docID, 10), nil, "")
				if err != nil || c != http.StatusOK {
					continue
				}
				json.Unmarshal(b, &doc)
			}
			row.Chunks = doc.ChunkCount
			switch doc.Status {
			case "done":
				row.Actual = "done"
			case "failed":
				row.Actual = "failed"
				if doc.Error != nil {
					row.Detail = *doc.Error
				}
			default:
				row.Actual, row.Detail = "timeout", "15분 안에 끝나지 않음"
			}
		}
		row.Seconds = time.Since(t0).Seconds()

		row.Pass = row.Actual == tc.Expect
		// 적재된 문서는 질문을 던져 확인한다.
		//  1) 이 문서 안에서 검색해 상위 조각에 정답 낱말이 들어 있는지(글 추출·임베딩·검색이 모두 맞아야 통과)
		//  2) 내용이 유일한 문서는 전체 검색에서도 1위인지
		if row.Actual == "done" && tc.Query != "" {
			search := func(docID int64) ([]store.Hit, error) {
				q, _ := json.Marshal(map[string]any{"query": tc.Query, "top_k": 3, "document_id": docID})
				var res struct {
					Results []store.Hit `json:"results"`
				}
				err := call(http.MethodPost, "/v1/search", bytes.NewReader(q), "application/json", &res)
				return res.Results, err
			}
			hits, err := search(row.docID)
			switch {
			case err != nil:
				row.Pass, row.Detail = false, "검색 오류: "+err.Error()
			case len(hits) == 0:
				row.Pass, row.Detail = false, "문서 안 검색 결과 없음"
			default:
				h := hits[0]
				row.Score, row.Detail = h.Score, snippet(h.Content, 160)
				if h.PageFrom != nil {
					row.Where = fmt.Sprintf("%d쪽", *h.PageFrom)
				}
				if len(h.Headings) > 0 {
					row.Where = strings.TrimSpace(row.Where + " " + strings.Join(h.Headings, " > "))
				}
				var all strings.Builder
				for _, x := range hits {
					all.WriteString(x.Content + "\n")
				}
				for _, m := range tc.Must {
					if !strings.Contains(all.String(), m) {
						row.Pass = false
						row.Detail = "정답 낱말 없음: " + m + " / " + row.Detail
						break
					}
				}
			}
			if row.Pass && tc.Unique {
				all, err := search(0)
				for i, x := range all {
					if x.DocumentID == row.docID {
						row.Rank = i + 1
						break
					}
				}
				if err != nil || row.Rank != 1 {
					row.Pass = false
					row.Detail = "전체 검색 1위 아님 / " + row.Detail
				}
			}
		}
		if row.Pass {
			fmt.Fprintln(os.Stderr, "통과")
		} else {
			fmt.Fprintln(os.Stderr, "실패 —", row.Detail)
		}
		rows = append(rows, row)
	}

	// 같은 파일을 다시 넣으면 중복으로 알려 주는지, 삭제가 되는지 확인한다.
	type extra struct {
		Name, Result string
		Pass         bool
	}
	var extras []extra
	for _, r := range rows {
		if r.Actual != "done" {
			continue
		}
		code, body, err := uploadFile(filepath.Join(dir, r.File))
		var up struct {
			Document  store.Document `json:"document"`
			Duplicate bool           `json:"duplicate"`
		}
		json.Unmarshal(body, &up)
		ok := err == nil && code == http.StatusOK && up.Duplicate && up.Document.ID == r.docID
		extras = append(extras, extra{"같은 파일 다시 넣기(" + r.File + ")", fmt.Sprintf("HTTP %d, 중복 표시 %v, 같은 문서 번호 %v", code, up.Duplicate, up.Document.ID == r.docID), ok})
		break
	}
	if !keep {
		deleted, gone := 0, 0
		total := 0
		for _, r := range rows {
			if r.docID == 0 || r.Duplicate {
				continue // 시험 전부터 있던 문서는 지우지 않는다
			}
			total++
			if c, _, err := rawCall(http.MethodDelete, "/v1/documents/"+strconv.FormatInt(r.docID, 10), nil, ""); err == nil && c == http.StatusOK {
				deleted++
			}
			if c, _, err := rawCall(http.MethodGet, "/v1/documents/"+strconv.FormatInt(r.docID, 10), nil, ""); err == nil && c == http.StatusNotFound {
				gone++
			}
		}
		extras = append(extras, extra{"시험 문서 삭제", fmt.Sprintf("대상 %d건, 삭제 %d건, 삭제 후 조회 안 됨 %d건", total, deleted, gone), total == deleted && total == gone})
	}

	pass, chunks, loadSec := 0, 0, 0.0
	for _, r := range rows {
		if r.Pass {
			pass++
		}
		if r.Actual == "done" {
			chunks += r.Chunks
			loadSec += r.Seconds
		}
	}
	extraFail := 0
	for _, e := range extras {
		if !e.Pass {
			extraFail++
		}
	}
	rate := 0.0
	if loadSec > 0 {
		rate = float64(chunks) / loadSec
	}
	host, _ := os.Hostname()
	data := map[string]any{
		"When": started.Format("2006-01-02 15:04:05"), "Host": host, "URL": baseURL(),
		"Profile": info.Profile, "Model": info.Model, "Settings": info.Settings, "OS": runtime.GOOS + "/" + runtime.GOARCH,
		"Total": len(rows), "Pass": pass, "Fail": len(rows) - pass, "ExtraFail": extraFail,
		"Chunks": chunks, "LoadSec": fmt.Sprintf("%.1f", loadSec), "Rate": fmt.Sprintf("%.2f", rate),
		"Elapsed": fmt.Sprintf("%.1f", time.Since(started).Seconds()),
		"Rows":    rows, "Extras": extras, "Kept": keep,
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := reportTmpl.Execute(f, data); err != nil {
		return err
	}
	fmt.Printf("시험 %d건 중 통과 %d건, 실패 %d건, 부가 확인 실패 %d건 / 조각 %d개, 초당 %.2f조각 / 보고서: %s\n",
		len(rows), pass, len(rows)-pass, extraFail, chunks, rate, out)
	if pass != len(rows) || extraFail > 0 {
		return fmt.Errorf("실패 항목 있음")
	}
	return nil
}

func snippet(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

var reportTmpl = template.Must(template.New("r").Funcs(template.FuncMap{
	"label": func(s string) string {
		switch s {
		case "done":
			return "적재 완료"
		case "failed":
			return "처리 실패"
		case "rejected":
			return "접수 거부"
		case "timeout":
			return "시간 초과"
		}
		return "오류"
	},
	"join":  func(a []string) string { return strings.Join(a, ", ") },
	"sec":   func(f float64) string { return fmt.Sprintf("%.1f", f) },
	"score": func(f float64) string { return fmt.Sprintf("%.3f", f) },
}).Parse(`<!doctype html>
<html lang="ko"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>ragpipe 형식별 시험 결과</title>
<style>
*{box-sizing:border-box;border-radius:0}
body{margin:0;padding:32px 40px;font:14px/1.55 "Malgun Gothic","Noto Sans KR",system-ui,sans-serif;color:#1c1c1c;background:#fff}
h1{font-size:20px;margin:0 0 4px;font-weight:700}
h2{font-size:15px;margin:32px 0 8px;font-weight:700}
.meta{color:#555;font-size:13px;margin-bottom:20px}
.sum{display:grid;grid-template-columns:repeat(6,minmax(110px,1fr));border-top:1px solid #1c1c1c;border-bottom:1px solid #ccc;margin-bottom:8px}
.sum div{padding:10px 12px;border-right:1px solid #e2e2e2}
.sum div:last-child{border-right:0}
.sum b{display:block;font-size:20px;font-weight:700}
.sum span{font-size:12px;color:#555}
table{width:100%;border-collapse:collapse;font-size:13px}
th,td{text-align:left;vertical-align:top;padding:7px 8px;border-bottom:1px solid #e2e2e2}
th{border-top:1px solid #1c1c1c;border-bottom:1px solid #1c1c1c;font-weight:700;white-space:nowrap;background:#f6f6f6}
td.n{text-align:right;white-space:nowrap;font-variant-numeric:tabular-nums}
td.f{white-space:nowrap;font-family:Consolas,"D2Coding",monospace}
.ok{color:#0a6b2d;font-weight:700}.no{color:#b3261e;font-weight:700}
.dim{color:#666}
tr.bad td{background:#fff4f3}
</style></head><body>
<h1>ragpipe 형식별 시험 결과</h1>
<div class="meta">시험 일시 {{.When}} · 실행 위치 {{.Host}} · 서버 {{.URL}} ({{.OS}}) · 임베딩 설정 {{.Profile}} ({{.Model}})<br>조각 크기 {{index .Settings "chunk_tokens"}} · 겹침 {{index .Settings "chunk_overlap"}} · 임베딩 묶음 {{index .Settings "embed_batch"}} · 동시 처리 {{index .Settings "workers"}} · 검색 결과 수 {{index .Settings "search_top_k"}}</div>
<div class="sum">
<div><b>{{.Total}}</b><span>시험 문서</span></div>
<div><b class="ok">{{.Pass}}</b><span>통과</span></div>
<div><b class="{{if .Fail}}no{{end}}">{{.Fail}}</b><span>실패</span></div>
<div><b>{{.Chunks}}</b><span>적재 조각</span></div>
<div><b>{{.Rate}}</b><span>초당 조각(적재 구간)</span></div>
<div><b>{{.Elapsed}}초</b><span>전체 소요</span></div>
</div>
<div class="meta">판정 기준: 기대 결과와 실제 결과 일치. 적재 대상 문서는 문서 안 검색 상위 3개 조각에 정답 낱말 포함. 내용이 유일한 문서는 전체 검색 1위(순위 칸 표시).</div>

<h2>문서별 결과</h2>
<table>
<tr><th>파일</th><th>형식</th><th>기대</th><th>실제</th><th>판정</th><th>조각</th><th>소요(초)</th><th>검색 질문</th><th>정답 낱말</th><th>전체 순위</th><th>점수</th><th>1위 조각 / 오류 내용</th><th>비고</th></tr>
{{range .Rows}}<tr{{if not .Pass}} class="bad"{{end}}>
<td class="f">{{.File}}</td><td class="f">{{.Ext}}</td><td>{{label .Expect}}</td><td>{{label .Actual}}</td>
<td>{{if .Pass}}<span class="ok">통과</span>{{else}}<span class="no">실패</span>{{end}}</td>
<td class="n">{{if eq .Actual "done"}}{{.Chunks}}{{end}}</td><td class="n">{{sec .Seconds}}</td>
<td>{{.Query}}</td><td>{{join .Must}}</td><td class="n">{{if .Rank}}{{.Rank}}{{end}}</td><td class="n">{{if .Score}}{{score .Score}}{{end}}</td>
<td>{{.Detail}}{{if .Where}} <span class="dim">[{{.Where}}]</span>{{end}}</td>
<td class="dim">{{.Note}}{{if .Duplicate}} 기존 문서와 중복{{end}}</td>
</tr>{{end}}
</table>

<h2>부가 확인</h2>
<table>
<tr><th>항목</th><th>결과</th><th>판정</th></tr>
{{range .Extras}}<tr{{if not .Pass}} class="bad"{{end}}><td>{{.Name}}</td><td>{{.Result}}</td><td>{{if .Pass}}<span class="ok">통과</span>{{else}}<span class="no">실패</span>{{end}}</td></tr>{{end}}
{{if .Kept}}<tr><td>시험 문서 삭제</td><td>--keep 지정으로 미실행</td><td class="dim">해당 없음</td></tr>{{end}}
</table>
</body></html>
`))
