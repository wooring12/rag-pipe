package main

// ragpipe mcp: Codex 같은 에이전트가 도구 호출로 파이프라인을 쓰고 운전하게 하는 MCP 서버(표준 입출력).
//
// 에이전트가 셸 명령 문자열을 직접 짜지 않아도 되도록, 이름과 인자가 정해진 도구만 내놓는다.
// 문서 넣기·검색 도구는 기존 HTTP API 를 부르는 얇은 층이고, 운전 도구(시작·종료·설정·로그)는
// 같은 설치 폴더의 ragpipe.env·logs/ 를 직접 다룬다.
//
// 규격: MCP 는 줄 단위 JSON-RPC 2.0 이다. 두 세대를 모두 받는다.
//   - 새 방식(2026-07-28): 악수 없이 요청마다 _meta 에 프로토콜 버전을 싣는다. server/discover 필수.
//   - 옛 방식(2025-11-25 이하): initialize 악수 후 tools/list·tools/call.
// 표준 출력에는 프로토콜 메시지만 쓰고, 기록은 표준 오류로 보낸다.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	mcpModernVersion = "2026-07-28"
	mcpServerName    = "ragpipe"
	mcpServerVersion = "0.1.0"

	metaProtocolVersion = "io.modelcontextprotocol/protocolVersion"
	metaClientCaps      = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo      = "io.modelcontextprotocol/serverInfo"
)

// 옛 방식에서 받아 주는 버전(최신이 앞).
var mcpLegacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

const mcpInstructions = "Document search pipeline (ragpipe). " +
	"Use search_documents to find passages in indexed documents before answering questions about them. " +
	"Use add_document with an absolute file path to index a new file; parsing, chunking and embedding are automatic. " +
	"If a tool reports that the pipeline is not running, call pipeline_start, then retry. " +
	"Use pipeline_status to see health, queue and settings."

// ---- JSON-RPC ----

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpServer struct {
	outMu sync.Mutex
	out   *bufio.Writer

	cancelMu sync.Mutex
	cancels  map[string]context.CancelFunc // 실행 중인 도구 호출(요청 id → 취소)
	wg       sync.WaitGroup

	dir       string            // 설치 폴더(ragpipe.env 가 있는 곳)
	envPath   string            // ragpipe.env 경로
	fileAtRun map[string]string // 시작할 때 설정 파일에 있던 값(자식 프로세스 환경 정리에 쓴다)
	tools     []mcpTool
}

func cmdMCP() error {
	s := &mcpServer{out: bufio.NewWriterSize(os.Stdout, 1<<16), cancels: map[string]context.CancelFunc{}}
	s.envPath = mcpEnvFilePath()
	s.dir = filepath.Dir(s.envPath)
	s.fileAtRun, _ = readEnvFile(s.envPath, s.dir)
	s.tools = s.toolList()
	mcpLog("시작: 설치 폴더 %s, API %s", s.dir, mcpBaseURL())

	// 한 줄이 아주 길어도(큰 인자) 읽히게 줄 길이 제한 없이 읽는다.
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			s.handle(bytes.TrimSpace(line))
		}
		if err != nil {
			break // 입력이 닫히면 끝낸다(규격의 정상 종료 신호)
		}
	}
	// 진행 중인 도구 호출은 취소하고 끝낸다.
	s.cancelMu.Lock()
	for _, c := range s.cancels {
		c()
	}
	s.cancelMu.Unlock()
	s.wg.Wait()
	return nil
}

func mcpLog(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "[ragpipe-mcp] "+format+"\n", a...)
}

func (s *mcpServer) send(v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil { // Encode 는 한 줄 + 줄바꿈으로 쓴다(본문 안 줄바꿈은 \n 으로 바뀐다)
		mcpLog("응답 만들기 실패: %v", err)
		return
	}
	s.outMu.Lock()
	s.out.Write(buf.Bytes())
	s.out.Flush()
	s.outMu.Unlock()
}

func (s *mcpServer) reply(id json.RawMessage, result any) {
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (s *mcpServer) fail(id json.RawMessage, code int, msg string, data any) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcError{Code: code, Message: msg, Data: data}})
}

// done 은 새 방식 응답에 필요한 공통 필드를 붙인다.
func done(modern bool, result map[string]any) map[string]any {
	if modern {
		result["resultType"] = "complete"
		result["_meta"] = map[string]any{metaServerInfo: map[string]string{"name": mcpServerName, "version": mcpServerVersion}}
	}
	return result
}

func (s *mcpServer) handle(line []byte) {
	if line[0] == '[' {
		s.fail(nil, -32600, "Batch requests are not supported", nil)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		s.fail(nil, -32700, "Parse error: "+err.Error(), nil)
		return
	}
	isNotification := len(req.ID) == 0
	if req.Method == "" {
		if !isNotification {
			// method 없는 메시지는 응답이다. 이 서버는 요청을 보내지 않으므로 무시한다.
			var probe map[string]json.RawMessage
			json.Unmarshal(line, &probe)
			if _, ok := probe["result"]; ok {
				return
			}
			if _, ok := probe["error"]; ok {
				return
			}
			s.fail(req.ID, -32600, "Invalid request: missing method", nil)
		}
		return
	}
	if strings.HasPrefix(req.Method, "notifications/") || isNotification {
		if req.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			json.Unmarshal(req.Params, &p)
			s.cancelMu.Lock()
			if c := s.cancels[string(p.RequestID)]; c != nil {
				c()
			}
			s.cancelMu.Unlock()
		}
		return // 알림에는 응답하지 않는다
	}

	// 요청마다 _meta 에 버전이 있으면 새 방식이다.
	var meta struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	json.Unmarshal(req.Params, &meta)
	var requested string
	modern := false
	if raw, ok := meta.Meta[metaProtocolVersion]; ok {
		modern = true
		json.Unmarshal(raw, &requested)
	}
	if modern {
		if requested != mcpModernVersion {
			s.fail(req.ID, -32022, "Unsupported protocol version",
				map[string]any{"supported": []string{mcpModernVersion}, "requested": requested})
			return
		}
		if _, ok := meta.Meta[metaClientCaps]; !ok {
			s.fail(req.ID, -32602, "Invalid params: _meta."+metaClientCaps+" is required", nil)
			return
		}
	}

	switch req.Method {
	case "initialize": // 옛 방식 악수
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := mcpLegacyVersions[0]
		for _, v := range mcpLegacyVersions {
			if v == p.ProtocolVersion {
				version = v
			}
		}
		s.reply(req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": mcpServerName, "version": mcpServerVersion},
			"instructions":    mcpInstructions,
		})
	case "ping":
		s.reply(req.ID, done(modern, map[string]any{}))
	case "server/discover":
		if !modern {
			s.fail(req.ID, -32602, "Invalid params: _meta."+metaProtocolVersion+" is required", nil)
			return
		}
		s.reply(req.ID, done(true, map[string]any{
			"supportedVersions": []string{mcpModernVersion},
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"instructions":      mcpInstructions,
			"ttlMs":             3600000,
			"cacheScope":        "public",
		}))
	case "tools/list":
		list := make([]map[string]any, 0, len(s.tools))
		for _, t := range s.tools {
			list = append(list, map[string]any{"name": t.Name, "title": t.Title, "description": t.Description, "inputSchema": t.schema()})
		}
		res := map[string]any{"tools": list}
		if modern {
			res["ttlMs"] = 3600000
			res["cacheScope"] = "public"
		}
		s.reply(req.ID, done(modern, res))
	case "tools/call":
		s.callTool(req, modern)
	default:
		s.fail(req.ID, -32601, "Method not found: "+req.Method, nil)
	}
}

// callTool 은 도구를 따로 도는 흐름에서 실행한다(오래 걸리는 넣기 중에도 다른 요청을 받기 위해).
func (s *mcpServer) callTool(req rpcRequest, modern bool) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
		s.fail(req.ID, -32602, "Invalid params: tools/call needs name and arguments", nil)
		return
	}
	var tool *mcpTool
	for i := range s.tools {
		if s.tools[i].Name == p.Name {
			tool = &s.tools[i]
		}
	}
	if tool == nil {
		s.fail(req.ID, -32602, "Unknown tool: "+p.Name, nil)
		return
	}
	finish := func(text string, isErr bool) {
		s.reply(req.ID, done(modern, map[string]any{
			"content": []map[string]string{{"type": "text", "text": s.redact(text)}},
			"isError": isErr,
		}))
	}
	args, err := parseArgs(p.Arguments, tool)
	if err != nil {
		finish(err.Error(), true) // 인자 오류는 모델이 고쳐 다시 부를 수 있게 도구 결과로 돌려준다
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	key := string(req.ID)
	s.cancelMu.Lock()
	s.cancels[key] = cancel
	s.cancelMu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.cancelMu.Lock()
			delete(s.cancels, key)
			s.cancelMu.Unlock()
			cancel()
			if r := recover(); r != nil {
				mcpLog("도구 %s 실행 중 오류: %v", tool.Name, r)
				finish(fmt.Sprintf("Internal error in tool %s: %v", tool.Name, r), true)
			}
		}()
		text, isErr := tool.Run(ctx, args)
		if ctx.Err() != nil {
			return // 취소된 요청에는 더 보내지 않는다
		}
		finish(text, isErr)
	}()
}

// ---- 도구 정의와 인자 ----

type mcpParam struct {
	Name, Type, Desc string
	Required         bool
	Enum             []string
}

type mcpTool struct {
	Name, Title, Description string
	Params                   []mcpParam
	Run                      func(ctx context.Context, a toolArgs) (text string, isError bool)
}

func (t mcpTool) schema() map[string]any {
	props := map[string]any{}
	required := []string{}
	for _, p := range t.Params {
		prop := map[string]any{"type": p.Type, "description": p.Desc}
		if len(p.Enum) > 0 {
			prop["enum"] = p.Enum
		}
		props[p.Name] = prop
		if p.Required {
			required = append(required, p.Name)
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

type toolArgs map[string]json.RawMessage

// parseArgs 는 인자를 검사한다. 온프렘 모델이 자주 하는 실수(숫자를 문자열로, 인자 전체를 문자열로)는 받아 준다.
func parseArgs(raw json.RawMessage, t *mcpTool) (toolArgs, error) {
	a := toolArgs{}
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' { // 인자 객체를 문자열로 한 번 더 감싼 경우
		var inner string
		if json.Unmarshal(raw, &inner) == nil {
			raw = []byte(strings.TrimSpace(inner))
		}
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("Invalid arguments for %s: expected a JSON object. %s", t.Name, t.usage())
		}
	}
	known := map[string]bool{}
	for _, p := range t.Params {
		known[p.Name] = true
		v, ok := a[p.Name]
		if ok && string(bytes.TrimSpace(v)) == "null" {
			delete(a, p.Name)
			ok = false
		}
		if p.Required && !ok {
			return nil, fmt.Errorf("Missing required argument %q for %s. %s", p.Name, t.Name, t.usage())
		}
	}
	for k := range a {
		if !known[k] {
			return nil, fmt.Errorf("Unknown argument %q for %s. %s", k, t.Name, t.usage())
		}
	}
	return a, nil
}

func (t mcpTool) usage() string {
	if len(t.Params) == 0 {
		return "This tool takes no arguments."
	}
	var parts []string
	for _, p := range t.Params {
		s := p.Name + " (" + p.Type
		if p.Required {
			s += ", required"
		}
		parts = append(parts, s+")")
	}
	return "Allowed arguments: " + strings.Join(parts, ", ") + "."
}

func (a toolArgs) str(name string) (string, bool) {
	raw, ok := a[name]
	if !ok {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	return strings.TrimSpace(string(raw)), true // 숫자 등을 글자로 받은 경우
}

func (a toolArgs) integer(name string) (int64, bool, error) {
	raw, ok := a[name]
	if !ok {
		return 0, false, nil
	}
	text := strings.TrimSpace(string(raw))
	var s string
	if json.Unmarshal(raw, &s) == nil {
		text = strings.TrimSpace(s)
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n, true, nil
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil && f == float64(int64(f)) {
		return int64(f), true, nil
	}
	return 0, true, fmt.Errorf("Argument %q must be an integer, got %s", name, string(raw))
}

func (a toolArgs) boolean(name string) (bool, bool, error) {
	raw, ok := a[name]
	if !ok {
		return false, false, nil
	}
	text := strings.ToLower(strings.Trim(strings.TrimSpace(string(raw)), `"`))
	switch text {
	case "true", "1", "yes":
		return true, true, nil
	case "false", "0", "no":
		return false, true, nil
	}
	return false, true, fmt.Errorf("Argument %q must be true or false, got %s", name, string(raw))
}

// ---- 설치 폴더·설정 파일 ----

func mcpEnvFilePath() string {
	if p := os.Getenv("RAGPIPE_ENV_FILE"); p != "" {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	dir := "."
	if exe, err := os.Executable(); err == nil {
		dir = filepath.Dir(exe)
	}
	return filepath.Join(dir, "ragpipe.env")
}

var bom = string(rune(0xFEFF))

// readEnvFile 은 설정 파일의 KEY=VALUE 를 읽는다. dir 을 주면 {DIR} 을 그 폴더로 바꾼다.
func readEnvFile(path, dir string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}, err
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimPrefix(string(raw), bom), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if dir != "" {
			v = strings.ReplaceAll(v, "{DIR}", dir)
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}

func (s *mcpServer) logDir() string {
	if v := os.Getenv("RAGPIPE_LOG_DIR"); v != "" {
		return v
	}
	return filepath.Join(s.dir, "logs")
}

func (s *mcpServer) profilesPath() string {
	if v := os.Getenv("RAGPIPE_PROFILES_FILE"); v != "" {
		return v
	}
	return filepath.Join(s.dir, "config", "profiles.json")
}

// 에이전트가 고칠 수 있는 설정. 한도는 internal/config 의 검증과 같다.
type settingDef struct {
	Arg, Key string
	Default  string
	Min, Max int64
	Note     string
}

var mcpSettings = []settingDef{
	{"chunk_tokens", "RAGPIPE_CHUNK_TOKENS", "512", 50, 8000, "max chunk size in estimated tokens"},
	{"chunk_overlap", "RAGPIPE_CHUNK_OVERLAP", "50", 0, 4000, "overlap between neighbouring chunks, at most half of chunk_tokens"},
	{"embed_batch", "RAGPIPE_EMBED_BATCH", "profile default (16)", 1, 256, "chunks per embedding request"},
	{"workers", "RAGPIPE_WORKERS", "2", 1, 32, "documents processed at the same time"},
	{"search_top_k", "RAGPIPE_SEARCH_TOP_K", "5", 1, 50, "default number of search results"},
}

const activeProfileKey = "RAGPIPE_ACTIVE_PROFILE"
const activeProfileDefault = "bge-m3-local"

// 절대 내보내지 않는 값이 든 환경 변수.
var secretKeys = []string{"RAGPIPE_API_TOKEN", "RAGPIPE_PG_PASSWORD", "RAGPIPE_EMBED_API_KEY", "RAGPIPE_DATABASE_URL"}

type profileInfo struct {
	Name      string `json:"name"`
	BaseURL   string `json:"base_url"`
	Model     string `json:"model"`
	APIKeyEnv string `json:"api_key_env"`
	NativeDim int    `json:"native_dim"`
	BatchSize int    `json:"batch_size"`
}

func (s *mcpServer) readProfiles() ([]profileInfo, error) {
	raw, err := os.ReadFile(s.profilesPath())
	if err != nil {
		return nil, err
	}
	var ps []profileInfo
	if err := json.Unmarshal(raw, &ps); err != nil {
		return nil, err
	}
	return ps, nil
}

var (
	secretKVRe  = regexp.MustCompile(`(?i)((?:token|password|passwd|secret|api[_-]?key|authorization)["']?\s*[=:]\s*["']?(?:bearer\s+)?)([^\s"',;&}]+)`)
	bearerRe    = regexp.MustCompile(`(?i)(bearer\s+)([A-Za-z0-9._~+/=-]{8,})`)
	urlPasswdRe = regexp.MustCompile(`(://[^/\s:@"']+:)([^@\s"']+)(@)`)
)

// redact 는 모든 도구 결과에서 비밀값 자체(API 토큰·DB 비밀번호·임베딩 키)를 가린다.
func (s *mcpServer) redact(text string) string {
	keys := append([]string{}, secretKeys...)
	if ps, err := s.readProfiles(); err == nil {
		for _, p := range ps {
			if p.APIKeyEnv != "" {
				keys = append(keys, p.APIKeyEnv)
			}
		}
	}
	file, _ := readEnvFile(s.envPath, s.dir)
	for _, k := range keys {
		for _, v := range []string{os.Getenv(k), file[k], s.fileAtRun[k]} {
			if len(v) >= 6 {
				text = strings.ReplaceAll(text, v, "***")
				if esc := url.QueryEscape(v); esc != v {
					text = strings.ReplaceAll(text, esc, "***")
				}
			}
		}
	}
	return text
}

// redactPatterns 는 로그처럼 무엇이 들어 있을지 모르는 글에서 토큰·비밀번호처럼 보이는 표기까지 가린다.
// (검색 결과 같은 문서 본문에는 쓰지 않는다. 본문 내용이 바뀌면 안 되기 때문이다.)
func redactPatterns(text string) string {
	text = urlPasswdRe.ReplaceAllString(text, "${1}***${3}")
	text = bearerRe.ReplaceAllString(text, "${1}***")
	return secretKVRe.ReplaceAllString(text, "${1}***")
}

// ---- HTTP API 호출 ----

// mcpBaseURL 은 API 주소다. 명령들과 같은 규칙(baseURL)을 쓴다.
func mcpBaseURL() string { return baseURL() }

var errPipelineDown = errors.New("pipeline API not reachable")

func (s *mcpServer) api(ctx context.Context, timeout time.Duration, method, path string, body io.Reader, contentType string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, mcpBaseURL()+path, body)
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if tok := os.Getenv("RAGPIPE_API_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return 0, nil, fmt.Errorf("request to the pipeline API timed out after %s", timeout)
		}
		return 0, nil, fmt.Errorf("%w: %v", errPipelineDown, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return resp.StatusCode, raw, err
}

// apiJSON 은 API 를 부르고 결과를 out 에 푼다. 실패하면 모델에게 보여 줄 설명을 돌려준다.
func (s *mcpServer) apiJSON(ctx context.Context, method, path string, in any, out any) (problem string) {
	var body io.Reader
	ctype := ""
	if in != nil {
		b, _ := json.Marshal(in)
		body, ctype = bytes.NewReader(b), "application/json"
	}
	code, raw, err := s.api(ctx, 120*time.Second, method, path, body, ctype)
	if err != nil {
		return s.explain(err)
	}
	if code >= 300 {
		return s.explainStatus(code, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return "Unexpected response from the pipeline API: " + err.Error()
		}
	}
	return ""
}

func (s *mcpServer) explain(err error) string {
	if errors.Is(err, errPipelineDown) {
		return "The pipeline is not running (no answer from " + mcpBaseURL() + "). Call the pipeline_start tool, then retry. " +
			"(Manual alternative: run `ragpipe up` in the install folder.)"
	}
	return "Request failed: " + err.Error()
}

func (s *mcpServer) explainStatus(code int, raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	if code == http.StatusUnauthorized {
		return "Authentication failed (HTTP 401): the API token used by this MCP server does not match the running pipeline. " +
			"Both read RAGPIPE_API_TOKEN from ragpipe.env in the install folder; restart the MCP server after changing it."
	}
	return fmt.Sprintf("Pipeline API error (HTTP %d): %s", code, msg)
}

func (s *mcpServer) healthy(ctx context.Context) bool {
	code, _, err := s.api(ctx, 5*time.Second, http.MethodGet, "/healthz", nil, "")
	return err == nil && code == http.StatusOK
}

type statusInfo struct {
	Profile    string           `json:"profile"`
	Model      string           `json:"model"`
	EmbedReady bool             `json:"embedding_ready"`
	Working    int              `json:"working"`
	Counts     map[string]int64 `json:"counts"`
	Extensions []string         `json:"extensions"`
	Settings   map[string]int   `json:"settings"`
}

type docInfo struct {
	ID         int64      `json:"id"`
	FileName   string     `json:"file_name"`
	SizeBytes  int64      `json:"size_bytes"`
	Status     string     `json:"status"`
	Error      *string    `json:"error"`
	Attempts   int        `json:"attempts"`
	ChunkCount int        `json:"chunk_count"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

func (d docInfo) line() string {
	s := fmt.Sprintf("document_id: %d | file: %s | status: %s | chunks: %d | attempts: %d | added: %s",
		d.ID, d.FileName, d.Status, d.ChunkCount, d.Attempts, d.CreatedAt.Local().Format("2006-01-02 15:04:05"))
	if d.Error != nil && *d.Error != "" {
		s += " | error: " + *d.Error
	}
	return s
}

func statusHelp(status string) string {
	switch status {
	case "done":
		return "The document is indexed and searchable."
	case "failed":
		return "Processing failed; see the error. Unsupported or damaged files cannot be retried."
	case "queued", "parsing", "embedding":
		return "Still processing. Call document_status with this document_id to check again."
	}
	return ""
}

// ---- 도구 목록 ----

func (s *mcpServer) toolList() []mcpTool {
	return []mcpTool{
		{
			Name: "search_documents", Title: "Search indexed documents",
			Description: "Semantic search over all indexed documents. Returns the most relevant text chunks with file name, document_id, page and section. " +
				"Call this before answering any question about the documents. Write the query in the language of the documents.",
			Params: []mcpParam{
				{Name: "query", Type: "string", Desc: "What to look for, as a natural-language question or phrase.", Required: true},
				{Name: "top_k", Type: "integer", Desc: "Number of chunks to return, 1-50. Default: the pipeline setting (5)."},
				{Name: "document_id", Type: "integer", Desc: "Optional. Search only inside this document."},
			},
			Run: s.toolSearch,
		},
		{
			Name: "add_document", Title: "Add a document",
			Description: "Index one file from this computer. Text extraction, chunking and embedding run automatically. " +
				"Waits up to wait_seconds for processing to finish and returns the document_id, status and chunk count; " +
				"if it is still processing, check later with document_status. " +
				"Adding the same file content twice returns the existing document.",
			Params: []mcpParam{
				{Name: "path", Type: "string", Desc: "Absolute path of the file, e.g. C:\\docs\\report.docx or /home/user/report.pdf.", Required: true},
				{Name: "wait", Type: "boolean", Desc: "Wait until processing finishes. Default true."},
				{Name: "wait_seconds", Type: "integer", Desc: "Maximum seconds to wait, 1-1800. Default 50."},
			},
			Run: s.toolAdd,
		},
		{
			Name: "document_status", Title: "Document status",
			Description: "Status of one document (queued, parsing, embedding, done, failed) with its error if any. Without document_id: counts of documents by status.",
			Params: []mcpParam{
				{Name: "document_id", Type: "integer", Desc: "Optional. The document to check."},
			},
			Run: s.toolDocStatus,
		},
		{
			Name: "list_documents", Title: "List documents",
			Description: "List indexed documents, newest first, with document_id, file name, status and chunk count.",
			Params: []mcpParam{
				{Name: "status", Type: "string", Desc: "Optional filter.", Enum: []string{"queued", "parsing", "embedding", "done", "failed"}},
				{Name: "limit", Type: "integer", Desc: "Maximum documents to list, 1-1000. Default 50."},
			},
			Run: s.toolList_,
		},
		{
			Name: "delete_document", Title: "Delete a document (destructive)",
			Description: "DESTRUCTIVE: permanently removes one document, its chunks and vectors from the index. The original file on disk is not touched. Cannot be undone.",
			Params: []mcpParam{
				{Name: "document_id", Type: "integer", Desc: "The document to delete.", Required: true},
			},
			Run: s.toolDelete,
		},
		{
			Name: "pipeline_status", Title: "Pipeline status",
			Description: "Health overview: whether the API, database and embedding server are up, queue counts, current settings, supported file extensions and the 5 most recent failed documents. Works even when the pipeline is stopped.",
			Run:         s.toolPipelineStatus,
		},
		{
			Name: "pipeline_start", Title: "Start the pipeline",
			Description: "Start the pipeline (database, embedding server and API) if it is not running, and wait until it is ready. Safe to call when it is already running.",
			Params: []mcpParam{
				{Name: "wait_seconds", Type: "integer", Desc: "Maximum seconds to wait for readiness, 10-600. Default 50."},
			},
			Run: s.toolStart,
		},
		{
			Name: "pipeline_stop", Title: "Stop the pipeline (disruptive)",
			Description: "DISRUPTIVE: shuts down the API, embedding server and database. Search and indexing stop until pipeline_start is called. Indexed data is kept. Requires confirm=true.",
			Params: []mcpParam{
				{Name: "confirm", Type: "boolean", Desc: "Must be true to stop the pipeline.", Required: true},
			},
			Run: s.toolStop,
		},
		{
			Name: "get_settings", Title: "Show settings",
			Description: "Show the tunable settings (chunk size, overlap, embedding batch, workers, default result count, active embedding profile) from the settings file and the values the running pipeline uses.",
			Run:         s.toolGetSettings,
		},
		{
			Name: "update_settings", Title: "Change settings",
			Description: "Change tunable settings in the settings file. Only the given values change. Changes apply after a restart (set restart=true to restart now). " +
				"Chunk settings affect only documents added afterwards. Changing active_profile re-embeds existing chunks automatically.",
			Params: []mcpParam{
				{Name: "chunk_tokens", Type: "integer", Desc: "Max chunk size in estimated tokens, 50-8000."},
				{Name: "chunk_overlap", Type: "integer", Desc: "Overlap between neighbouring chunks, 0 to half of chunk_tokens."},
				{Name: "embed_batch", Type: "integer", Desc: "Chunks per embedding request, 1-256."},
				{Name: "workers", Type: "integer", Desc: "Documents processed at the same time, 1-32."},
				{Name: "search_top_k", Type: "integer", Desc: "Default number of search results, 1-50."},
				{Name: "active_profile", Type: "string", Desc: "Embedding profile name from list_embedding_profiles."},
				{Name: "restart", Type: "boolean", Desc: "Restart the pipeline now so the changes take effect. Default false."},
			},
			Run: s.toolUpdateSettings,
		},
		{
			Name: "list_embedding_profiles", Title: "List embedding profiles",
			Description: "List the available embedding profiles (name, model, dimension, server address) and show which one is active.",
			Run:         s.toolProfiles,
		},
		{
			Name: "retry_failed_documents", Title: "Retry failed documents",
			Description: "Put failed documents back in the processing queue. With document_id: only that document. Without: all failed documents.",
			Params: []mcpParam{
				{Name: "document_id", Type: "integer", Desc: "Optional. Retry only this document."},
			},
			Run: s.toolRetry,
		},
		{
			Name: "recent_logs", Title: "Recent log lines",
			Description: "Show the last lines of a pipeline log for troubleshooting. Secrets are masked.",
			Params: []mcpParam{
				{Name: "lines", Type: "integer", Desc: "Number of lines, 1-300. Default 50."},
				{Name: "source", Type: "string", Desc: "Which log. Default pipeline.", Enum: []string{"pipeline", "embedding", "database"}},
			},
			Run: s.toolLogs,
		},
	}
}

// ---- 문서 도구 ----

func (s *mcpServer) toolSearch(ctx context.Context, a toolArgs) (string, bool) {
	query, _ := a.str("query")
	query = strings.TrimSpace(query)
	if query == "" {
		return "Argument \"query\" must not be empty.", true
	}
	topK, _, err := a.integer("top_k")
	if err != nil {
		return err.Error(), true
	}
	docID, hasDoc, err := a.integer("document_id")
	if err != nil {
		return err.Error(), true
	}
	if topK < 0 || topK > 50 {
		return "Argument \"top_k\" must be between 1 and 50.", true
	}
	var res struct {
		Results []struct {
			DocumentID int64    `json:"document_id"`
			FileName   string   `json:"file_name"`
			ChunkNo    int      `json:"chunk_no"`
			Score      float64  `json:"score"`
			Headings   []string `json:"headings"`
			PageFrom   *int     `json:"page_from"`
			PageTo     *int     `json:"page_to"`
			Content    string   `json:"content"`
		} `json:"results"`
	}
	if p := s.apiJSON(ctx, http.MethodPost, "/v1/search", map[string]any{"query": query, "top_k": topK, "document_id": docID}, &res); p != "" {
		return p, true
	}
	if len(res.Results) == 0 {
		msg := fmt.Sprintf("No results for %q.", query)
		if hasDoc && docID != 0 {
			msg += fmt.Sprintf(" The search was limited to document_id %d; check it with document_status.", docID)
		} else {
			msg += " The index may be empty or still processing; check with pipeline_status."
		}
		return msg, false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d result(s) for %q, best first. Cite the file name (and page if shown) when you use a passage.\n", len(res.Results), query)
	for i, h := range res.Results {
		fmt.Fprintf(&b, "\n[%d] score: %.3f | file: %s | document_id: %d | chunk: %d", i+1, h.Score, h.FileName, h.DocumentID, h.ChunkNo)
		if h.PageFrom != nil {
			if h.PageTo != nil && *h.PageTo != *h.PageFrom {
				fmt.Fprintf(&b, " | pages: %d-%d", *h.PageFrom, *h.PageTo)
			} else {
				fmt.Fprintf(&b, " | page: %d", *h.PageFrom)
			}
		}
		if len(h.Headings) > 0 {
			fmt.Fprintf(&b, " | section: %s", strings.Join(h.Headings, " > "))
		}
		b.WriteString("\n" + strings.TrimSpace(h.Content) + "\n")
	}
	return b.String(), false
}

func (s *mcpServer) toolAdd(ctx context.Context, a toolArgs) (string, bool) {
	path, _ := a.str("path")
	path = strings.TrimSpace(path)
	path = strings.Trim(path, `"'`)
	path = strings.TrimPrefix(path, "file://")
	if path == "" {
		return "Argument \"path\" must not be empty.", true
	}
	wait, hasWait, err := a.boolean("wait")
	if err != nil {
		return err.Error(), true
	}
	if !hasWait {
		wait = true
	}
	waitSec, hasSec, err := a.integer("wait_seconds")
	if err != nil {
		return err.Error(), true
	}
	if !hasSec {
		waitSec = 50 // 에이전트 쪽 도구 호출 제한 시간(흔히 60초)보다 짧게 잡는다
	}
	if waitSec < 1 || waitSec > 1800 {
		return "Argument \"wait_seconds\" must be between 1 and 1800.", true
	}
	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "Argument \"path\" must be an absolute path.", true
		}
		path = abs
	}
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Sprintf("File not found: %s. Give the absolute path of an existing file.", path), true
	}
	if !st.Mode().IsRegular() {
		return fmt.Sprintf("Not a regular file: %s. add_document takes one file, not a folder.", path), true
	}
	if st.Size() == 0 {
		return fmt.Sprintf("The file is empty: %s.", path), true
	}

	// 파일은 메모리에 다 올리지 않고 흘려보낸다.
	f, err := os.Open(path)
	if err != nil {
		return "Cannot open the file: " + err.Error(), true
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
	code, raw, err := s.api(ctx, 15*time.Minute, http.MethodPost, "/v1/documents", pr, mw.FormDataContentType())
	pr.Close()
	if err != nil {
		return s.explain(err), true
	}
	if code >= 300 {
		return s.explainStatus(code, raw), true
	}
	var up struct {
		Document  docInfo `json:"document"`
		Duplicate bool    `json:"duplicate"`
	}
	if err := json.Unmarshal(raw, &up); err != nil {
		return "Unexpected response from the pipeline API: " + err.Error(), true
	}
	doc := up.Document
	prefix := "Accepted. "
	if up.Duplicate {
		prefix = fmt.Sprintf("This file content is already in the index as document_id %d (duplicate, nothing was re-processed). ", doc.ID)
	}
	if wait {
		deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
		for doc.Status != "done" && doc.Status != "failed" && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return "Cancelled.", true
			case <-time.After(500 * time.Millisecond):
			}
			var d docInfo
			if p := s.apiJSON(ctx, http.MethodGet, "/v1/documents/"+strconv.FormatInt(doc.ID, 10), nil, &d); p == "" {
				doc = d
			}
		}
	}
	text := prefix + doc.line() + "\n" + statusHelp(doc.Status)
	if wait && doc.Status != "done" && doc.Status != "failed" {
		text = prefix + doc.line() + fmt.Sprintf("\nStill processing after %d seconds. Call document_status with document_id %d to check again.", waitSec, doc.ID)
	}
	return text, doc.Status == "failed"
}

func (s *mcpServer) toolDocStatus(ctx context.Context, a toolArgs) (string, bool) {
	id, has, err := a.integer("document_id")
	if err != nil {
		return err.Error(), true
	}
	if has && id > 0 {
		var d docInfo
		if p := s.apiJSON(ctx, http.MethodGet, "/v1/documents/"+strconv.FormatInt(id, 10), nil, &d); p != "" {
			return p, true
		}
		return d.line() + "\n" + statusHelp(d.Status), false
	}
	var st statusInfo
	if p := s.apiJSON(ctx, http.MethodGet, "/v1/status", nil, &st); p != "" {
		return p, true
	}
	return "Documents by status: " + countsLine(st.Counts) + fmt.Sprintf("\nCurrently processing: %d | embedding server ready: %v", st.Working, st.EmbedReady) +
		"\nSupported extensions: " + strings.Join(st.Extensions, " "), false
}

func countsLine(c map[string]int64) string {
	return fmt.Sprintf("done %d, queued %d, parsing %d, embedding %d, failed %d | searchable chunks %d | chunks waiting for re-embedding %d",
		c["done"], c["queued"], c["parsing"], c["embedding"], c["failed"], c["chunks"], c["chunks_waiting_embedding"])
}

func (s *mcpServer) toolList_(ctx context.Context, a toolArgs) (string, bool) {
	status, _ := a.str("status")
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case "", "queued", "parsing", "embedding", "done", "failed":
	default:
		return "Argument \"status\" must be one of: queued, parsing, embedding, done, failed.", true
	}
	limit, has, err := a.integer("limit")
	if err != nil {
		return err.Error(), true
	}
	if !has {
		limit = 50
	}
	if limit < 1 || limit > 1000 {
		return "Argument \"limit\" must be between 1 and 1000.", true
	}
	var res struct {
		Documents []docInfo `json:"documents"`
	}
	q := url.Values{"limit": {strconv.FormatInt(limit, 10)}}
	if status != "" {
		q.Set("status", status)
	}
	if p := s.apiJSON(ctx, http.MethodGet, "/v1/documents?"+q.Encode(), nil, &res); p != "" {
		return p, true
	}
	if len(res.Documents) == 0 {
		if status != "" {
			return "No documents with status " + status + ".", false
		}
		return "The index has no documents yet. Use add_document to add one.", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d document(s), newest first:\n", len(res.Documents))
	for _, d := range res.Documents {
		b.WriteString(d.line() + "\n")
	}
	return b.String(), false
}

func (s *mcpServer) toolDelete(ctx context.Context, a toolArgs) (string, bool) {
	id, _, err := a.integer("document_id")
	if err != nil {
		return err.Error(), true
	}
	if id <= 0 {
		return "Argument \"document_id\" must be a positive integer.", true
	}
	if p := s.apiJSON(ctx, http.MethodDelete, "/v1/documents/"+strconv.FormatInt(id, 10), nil, nil); p != "" {
		return p, true
	}
	return fmt.Sprintf("Deleted document_id %d and its chunks from the index.", id), false
}

func (s *mcpServer) toolRetry(ctx context.Context, a toolArgs) (string, bool) {
	id, has, err := a.integer("document_id")
	if err != nil {
		return err.Error(), true
	}
	path := "/v1/documents/retry-failed"
	if has && id > 0 {
		path = "/v1/documents/" + strconv.FormatInt(id, 10) + "/retry"
	}
	code, raw, err := s.api(ctx, 60*time.Second, http.MethodPost, path, nil, "")
	if err != nil {
		return s.explain(err), true
	}
	// 재시도 API 가 없는 서버 판은 경로 자체가 없어 JSON 이 아닌 404·405 를 낸다.
	if (code == http.StatusNotFound || code == http.StatusMethodNotAllowed) && !json.Valid(raw) {
		return "This pipeline build has no retry API. Workaround: call add_document again with the original file path; a failed document is re-queued when the same file is added again.", true
	}
	if code >= 300 {
		return s.explainStatus(code, raw), true
	}
	return "Retry requested. Server answer: " + strings.TrimSpace(string(raw)) + "\nUse document_status or pipeline_status to follow progress.", false
}

// ---- 운전 도구 ----

func (s *mcpServer) settingsLines(running *statusInfo) string {
	file, ferr := readEnvFile(s.envPath, "")
	var b strings.Builder
	fmt.Fprintf(&b, "Settings file: %s", s.envPath)
	if ferr != nil {
		b.WriteString(" (not found; defaults are used)")
	}
	b.WriteString("\n")
	for _, d := range mcpSettings {
		v, ok := file[d.Key]
		if !ok {
			v = d.Default + " (default)"
		}
		fmt.Fprintf(&b, "  %s = %s   [%s; allowed %d-%d]", d.Arg, v, d.Note, d.Min, d.Max)
		if running != nil {
			if rv, ok := running.Settings[d.Arg]; ok {
				fmt.Fprintf(&b, "  running: %d", rv)
			}
		}
		b.WriteString("\n")
	}
	ap, ok := file[activeProfileKey]
	if !ok {
		ap = activeProfileDefault + " (default)"
	}
	fmt.Fprintf(&b, "  active_profile = %s", ap)
	if running != nil {
		fmt.Fprintf(&b, "  running: %s (model %s)", running.Profile, running.Model)
	}
	b.WriteString("\n")
	return b.String()
}

func (s *mcpServer) toolPipelineStatus(ctx context.Context, a toolArgs) (string, bool) {
	var b strings.Builder
	base := mcpBaseURL()
	if !s.healthy(ctx) {
		// 닿긴 하는데 DB 만 죽은 경우와 아예 꺼진 경우를 나눈다.
		code, _, err := s.api(ctx, 5*time.Second, http.MethodGet, "/healthz", nil, "")
		if err == nil && code == http.StatusServiceUnavailable {
			fmt.Fprintf(&b, "Pipeline API: UP at %s\nDatabase: DOWN (the API cannot reach it; the pipeline restarts it automatically within about 10 seconds when it manages the database)\n", base)
		} else {
			fmt.Fprintf(&b, "Pipeline API: DOWN (no answer from %s)\nDatabase: unknown\nEmbedding server: unknown\nAction: call pipeline_start.\n\n", base)
		}
		b.WriteString(s.settingsLines(nil))
		return b.String(), false
	}
	var st statusInfo
	if p := s.apiJSON(ctx, http.MethodGet, "/v1/status", nil, &st); p != "" {
		fmt.Fprintf(&b, "Pipeline API: UP at %s\nDatabase: UP\nStatus details unavailable: %s\n", base, p)
		return b.String(), false
	}
	embed := "READY"
	if !st.EmbedReady {
		embed = "NOT READY (documents wait in the queue and are processed when it comes back; see recent_logs source=embedding)"
	}
	fmt.Fprintf(&b, "Pipeline API: UP at %s\nDatabase: UP\nEmbedding server: %s\n", base, embed)
	fmt.Fprintf(&b, "Embedding profile: %s (model %s)\n", st.Profile, st.Model)
	fmt.Fprintf(&b, "Queue: %s\nCurrently processing: %d document(s)\n", countsLine(st.Counts), st.Working)
	fmt.Fprintf(&b, "Supported extensions: %s\n\n", strings.Join(st.Extensions, " "))
	b.WriteString(s.settingsLines(&st))
	var failed struct {
		Documents []docInfo `json:"documents"`
	}
	if p := s.apiJSON(ctx, http.MethodGet, "/v1/documents?status=failed&limit=5", nil, &failed); p == "" {
		if len(failed.Documents) == 0 {
			b.WriteString("\nRecent failed documents: none\n")
		} else {
			b.WriteString("\nRecent failed documents (newest first):\n")
			for _, d := range failed.Documents {
				e := ""
				if d.Error != nil {
					e = *d.Error
				}
				fmt.Fprintf(&b, "  document_id: %d | file: %s | error: %s\n", d.ID, d.FileName, e)
			}
		}
	}
	return b.String(), false
}

// childEnv 는 `up` 자식 프로세스에 줄 환경이다.
// 이 프로세스는 시작할 때 설정 파일 값을 환경 변수로 올려 두었으므로, 그대로 물려주면
// 그 뒤에 고친 설정 파일이 무시된다. 설정 파일에서 온 값은 빼서 자식이 파일을 다시 읽게 한다.
func (s *mcpServer) childEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if fv, ok := s.fileAtRun[k]; ok && fv == v {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "RAGPIPE_ENV_FILE="+s.envPath)
}

func tailFile(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > maxBytes {
		f.Seek(-maxBytes, io.SeekEnd)
	}
	raw, _ := io.ReadAll(f)
	return string(bytes.ToValidUTF8(raw, []byte("?")))
}

func lastLines(text string, n int) []string {
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func (s *mcpServer) toolStart(ctx context.Context, a toolArgs) (string, bool) {
	waitSec, has, err := a.integer("wait_seconds")
	if err != nil {
		return err.Error(), true
	}
	if !has {
		waitSec = 50
	}
	if waitSec < 10 || waitSec > 600 {
		return "Argument \"wait_seconds\" must be between 10 and 600.", true
	}
	return s.startPipeline(ctx, time.Duration(waitSec)*time.Second)
}

func (s *mcpServer) startPipeline(ctx context.Context, wait time.Duration) (string, bool) {
	if s.healthy(ctx) {
		var st statusInfo
		if p := s.apiJSON(ctx, http.MethodGet, "/v1/status", nil, &st); p == "" {
			return fmt.Sprintf("The pipeline is already running at %s (embedding server ready: %v). Nothing was started.", mcpBaseURL(), st.EmbedReady), false
		}
		return "The pipeline is already running at " + mcpBaseURL() + ". Nothing was started.", false
	}
	exe, err := os.Executable()
	if err != nil {
		return "Cannot find the ragpipe executable: " + err.Error(), true
	}
	if err := os.MkdirAll(s.logDir(), 0o750); err != nil {
		return "Cannot create the log folder: " + err.Error(), true
	}
	outPath := filepath.Join(s.logDir(), "mcp-up.out")
	exited := make(chan error, 1)
	var startErr error
	// 부모(에이전트)가 끝나도 살아남게 분리해서 띄운다. 윈도우에서 작업 개체 탈출이 막혀 있으면 탈출 없이 다시 시도한다.
	for _, breakaway := range []bool{true, false} {
		logf, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
		if err != nil {
			return "Cannot write " + outPath + ": " + err.Error(), true
		}
		cmd := exec.Command(exe, "up")
		cmd.Dir = s.dir
		cmd.Env = s.childEnv()
		cmd.Stdout, cmd.Stderr = logf, logf
		detachProcess(cmd, breakaway)
		startErr = cmd.Start()
		logf.Close()
		if startErr == nil {
			mcpLog("파이프라인 시작: pid %d", cmd.Process.Pid)
			go func() { exited <- cmd.Wait() }()
			break
		}
		if !breakawayMatters {
			break
		}
	}
	if startErr != nil {
		return "Could not start the pipeline: " + startErr.Error(), true
	}
	deadline := time.Now().Add(wait)
	apiUp := false
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "Cancelled while waiting; the pipeline may still be starting. Check with pipeline_status.", true
		case err := <-exited:
			tail := redactPatterns(strings.Join(lastLines(tailFile(outPath, 16<<10), 8), "\n"))
			return fmt.Sprintf("The pipeline process exited during start (%v). Last output:\n%s", err, tail), true
		case <-time.After(time.Second):
		}
		if !apiUp {
			apiUp = s.healthy(ctx)
			continue
		}
		var st statusInfo
		if p := s.apiJSON(ctx, http.MethodGet, "/v1/status", nil, &st); p == "" && st.EmbedReady {
			return fmt.Sprintf("Pipeline started and ready at %s. Embedding profile: %s (model %s). Queue: %s",
				mcpBaseURL(), st.Profile, st.Model, countsLine(st.Counts)), false
		}
	}
	if apiUp {
		return fmt.Sprintf("The API and database are up at %s, but the embedding server was not ready after %s. "+
			"Search and indexing work once it is ready; documents added now wait in the queue. Check pipeline_status, and recent_logs with source=embedding.",
			mcpBaseURL(), wait), false
	}
	// 프로세스는 살아 있는데 아직 준비 전이다(첫 실행의 DB 생성, 모델 올리기 등).
	tail := redactPatterns(strings.Join(lastLines(tailFile(outPath, 16<<10), 5), "\n"))
	return fmt.Sprintf("The pipeline process is running but not reachable yet after %s (first start can take longer). "+
		"Call pipeline_status in a few seconds. Last output:\n%s", wait, tail), false
}

func (s *mcpServer) toolStop(ctx context.Context, a toolArgs) (string, bool) {
	confirm, _, err := a.boolean("confirm")
	if err != nil {
		return err.Error(), true
	}
	if !confirm {
		return "Not stopped: pipeline_stop requires confirm=true. Stopping makes search and indexing unavailable until pipeline_start is called.", true
	}
	return s.stopPipeline(ctx)
}

func (s *mcpServer) stopPipeline(ctx context.Context) (string, bool) {
	code, raw, err := s.api(ctx, 30*time.Second, http.MethodPost, "/v1/admin/shutdown", nil, "")
	if errors.Is(err, errPipelineDown) {
		return "The pipeline is already stopped.", false
	}
	if err != nil {
		return s.explain(err), true
	}
	if code >= 300 {
		return s.explainStatus(code, raw), true
	}
	// 실제로 내려갈 때까지 기다린다(DB 정리까지 수 초 걸린다).
	for i := 0; i < 90; i++ {
		select {
		case <-ctx.Done():
			return "Cancelled while waiting for shutdown.", true
		case <-time.After(time.Second):
		}
		if _, _, err := s.api(ctx, 3*time.Second, http.MethodGet, "/healthz", nil, ""); errors.Is(err, errPipelineDown) {
			return "Pipeline stopped. Indexed data is kept. Call pipeline_start to start it again.", false
		}
	}
	return "Shutdown was requested but the API still answers after 90 seconds. Check recent_logs.", true
}

func (s *mcpServer) toolGetSettings(ctx context.Context, a toolArgs) (string, bool) {
	var running *statusInfo
	if s.healthy(ctx) {
		var st statusInfo
		if p := s.apiJSON(ctx, http.MethodGet, "/v1/status", nil, &st); p == "" {
			running = &st
		}
	}
	text := s.settingsLines(running)
	if running == nil {
		text += "The pipeline is not running, so only file values are shown.\n"
	}
	text += "Change values with update_settings. File values take effect after a restart."
	return text, false
}

func (s *mcpServer) toolUpdateSettings(ctx context.Context, a toolArgs) (string, bool) {
	file, _ := readEnvFile(s.envPath, "")
	changes := map[string]string{} // 환경 변수 이름 → 새 값
	var order []string
	effective := func(key, def string) int64 {
		v := def
		if fv, ok := file[key]; ok {
			v = fv
		}
		if nv, ok := changes[key]; ok {
			v = nv
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	}
	for _, d := range mcpSettings {
		n, has, err := a.integer(d.Arg)
		if err != nil {
			return err.Error(), true
		}
		if !has {
			continue
		}
		if n < d.Min || n > d.Max {
			return fmt.Sprintf("Rejected: %s must be between %d and %d (got %d). Nothing was changed.", d.Arg, d.Min, d.Max, n), true
		}
		changes[d.Key] = strconv.FormatInt(n, 10)
		order = append(order, d.Key)
	}
	tokens, overlap := effective("RAGPIPE_CHUNK_TOKENS", "512"), effective("RAGPIPE_CHUNK_OVERLAP", "50")
	if _, c1 := changes["RAGPIPE_CHUNK_TOKENS"]; c1 || changes["RAGPIPE_CHUNK_OVERLAP"] != "" {
		if overlap > tokens/2 {
			return fmt.Sprintf("Rejected: chunk_overlap (%d) must be at most half of chunk_tokens (%d). Nothing was changed.", overlap, tokens), true
		}
	}
	if name, has := a.str("active_profile"); has {
		name = strings.TrimSpace(name)
		ps, err := s.readProfiles()
		if err != nil {
			return "Rejected: cannot read the embedding profiles file: " + err.Error(), true
		}
		var names []string
		found := false
		for _, p := range ps {
			names = append(names, p.Name)
			found = found || p.Name == name
		}
		if !found {
			return fmt.Sprintf("Rejected: unknown active_profile %q. Available: %s. Nothing was changed.", name, strings.Join(names, ", ")), true
		}
		changes[activeProfileKey] = name
		order = append(order, activeProfileKey)
	}
	restart, _, err := a.boolean("restart")
	if err != nil {
		return err.Error(), true
	}
	if len(changes) == 0 && !restart {
		return "No setting was given. Pass at least one of: chunk_tokens, chunk_overlap, embed_batch, workers, search_top_k, active_profile, restart.", true
	}

	var b strings.Builder
	if len(changes) > 0 {
		if err := s.writeEnvFile(changes, order); err != nil {
			return "Could not write the settings file: " + err.Error(), true
		}
		b.WriteString("Updated " + s.envPath + " (previous version saved as ragpipe.env.bak):\n")
		for _, k := range order {
			old, ok := file[k]
			if !ok {
				old = "(not set)"
			}
			fmt.Fprintf(&b, "  %s: %s -> %s\n", k, old, changes[k])
			// 진짜 환경 변수가 따로 걸려 있으면 파일보다 우선한다.
			if ev, set := os.LookupEnv(k); set && ev != s.fileAtRun[k] && ev != changes[k] {
				fmt.Fprintf(&b, "  WARNING: the environment variable %s=%s is set outside the settings file and overrides it.\n", k, ev)
			}
		}
		b.WriteString("Notes: changes apply after a restart. Chunk settings affect only documents added afterwards (existing documents keep their chunks). " +
			"A changed active_profile re-embeds existing chunks automatically in the background; search results are incomplete until chunks_waiting_embedding reaches 0.\n")
	}
	if !restart {
		if s.healthy(ctx) {
			b.WriteString("The pipeline is still running with the old values. Call update_settings with restart=true, or pipeline_stop then pipeline_start.")
		} else {
			b.WriteString("The pipeline is not running; the new values are used at the next pipeline_start.")
		}
		return b.String(), false
	}
	stopText, stopErr := s.stopPipeline(ctx)
	b.WriteString("Restart: " + stopText + "\n")
	if stopErr {
		return b.String(), true
	}
	startText, startErr := s.startPipeline(ctx, 40*time.Second)
	b.WriteString("Restart: " + startText)
	return b.String(), startErr
}

// writeEnvFile 은 설정 파일에서 해당 키의 줄만 바꾼다. 없는 키는 끝에 붙이고, 주석과 다른 줄·줄바꿈 형식은 그대로 둔다.
func (s *mcpServer) writeEnvFile(changes map[string]string, order []string) error {
	raw, err := os.ReadFile(s.envPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if werr := os.WriteFile(s.envPath+".bak", raw, 0o600); werr != nil {
			return fmt.Errorf("backup failed: %w", werr)
		}
	}
	text := string(raw)
	eol := "\n"
	if strings.Contains(text, "\r\n") {
		eol = "\r\n"
	}
	lines := []string{}
	if text != "" {
		lines = strings.Split(strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	}
	written := map[string]bool{}
	for i, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimPrefix(line, bom))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, _, ok := strings.Cut(trimmed, "=")
		k = strings.TrimSpace(k)
		if nv, change := changes[k]; ok && change {
			prefix := ""
			if strings.HasPrefix(line, bom) {
				prefix = bom
			}
			lines[i] = prefix + k + "=" + nv
			written[k] = true
		}
	}
	for _, k := range order {
		if !written[k] {
			lines = append(lines, k+"="+changes[k])
		}
	}
	tmp := s.envPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, eol)+eol), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.envPath)
}

func (s *mcpServer) toolProfiles(ctx context.Context, a toolArgs) (string, bool) {
	ps, err := s.readProfiles()
	if err != nil {
		return "Cannot read the embedding profiles file: " + err.Error(), true
	}
	file, _ := readEnvFile(s.envPath, "")
	configured := activeProfileDefault
	if v, ok := file[activeProfileKey]; ok {
		configured = v
	}
	running := ""
	if s.healthy(ctx) {
		var st statusInfo
		if p := s.apiJSON(ctx, http.MethodGet, "/v1/status", nil, &st); p == "" {
			running = st.Profile
		}
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].Name < ps[j].Name })
	var b strings.Builder
	fmt.Fprintf(&b, "%d embedding profile(s). Stored vectors are always 1024-dimensional; larger models are truncated to the first 1024 values.\n", len(ps))
	for _, p := range ps {
		addr := strings.ReplaceAll(p.BaseURL, "{LLAMA_PORT}", envOr("RAGPIPE_LLAMA_PORT", "4561"))
		if u, err := url.Parse(addr); err == nil && u.User != nil {
			u.User = nil
			addr = u.String()
		}
		mark := ""
		if p.Name == running {
			mark += " [ACTIVE in the running pipeline]"
		}
		if p.Name == configured && running != configured {
			mark += " [selected in the settings file]"
		}
		batch := p.BatchSize
		if batch <= 0 {
			batch = 16
		}
		auth := "none"
		if p.APIKeyEnv != "" {
			auth = "API key from environment variable " + p.APIKeyEnv
		}
		fmt.Fprintf(&b, "- %s%s | model: %s | native dimension: %d | server: %s | batch: %d | auth: %s\n", p.Name, mark, p.Model, p.NativeDim, addr, batch, auth)
	}
	b.WriteString("Switch with update_settings active_profile=<name> restart=true.")
	return b.String(), false
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func (s *mcpServer) toolLogs(ctx context.Context, a toolArgs) (string, bool) {
	n, has, err := a.integer("lines")
	if err != nil {
		return err.Error(), true
	}
	if !has {
		n = 50
	}
	if n < 1 || n > 300 {
		return "Argument \"lines\" must be between 1 and 300.", true
	}
	source, _ := a.str("source")
	files := map[string]string{"pipeline": "ragpipe.log", "embedding": "embed-server.log", "database": "postgres.log"}
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "" {
		source = "pipeline"
	}
	name, ok := files[source]
	if !ok {
		return "Argument \"source\" must be one of: pipeline, embedding, database.", true
	}
	path := filepath.Join(s.logDir(), name)
	if _, err := os.Stat(path); err != nil {
		return fmt.Sprintf("No %s log yet (%s does not exist). The pipeline may never have been started, or this part runs outside the pipeline.", source, path), false
	}
	lines := lastLines(tailFile(path, 512<<10), int(n))
	for i, l := range lines {
		if r := []rune(l); len(r) > 600 {
			lines[i] = string(r[:600]) + " …"
		}
	}
	return fmt.Sprintf("Last %d line(s) of the %s log (%s):\n%s", len(lines), source, path, redactPatterns(strings.Join(lines, "\n"))), false
}
