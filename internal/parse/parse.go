// Package parse 는 파일을 마크다운 글로 바꾼다.
// 글 파일(md·txt 등)은 그대로 읽고, 사무 문서는 형식별로 지정한 변환 도구를 실행한다.
// 변환 도구는 폐쇄망 윈도우에서 빌드·출력이 확인된 Go 도구들이며, 어떤 형식에 어떤 도구를 쓸지는
// 설정 파일(converters.json)에서 바꿀 수 있다.
package parse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ErrUnsupported 는 다시 시도해도 처리할 수 없는 문서다(형식 미지원, 손상, 글 없음 등).
var ErrUnsupported = errors.New("처리할 수 없는 문서")

// 그대로 읽는 글 형식.
var textExts = map[string]bool{
	".md": true, ".markdown": true, ".txt": true, ".text": true, ".log": true, ".rst": true, ".adoc": true,
	".csv": true, ".tsv": true, ".json": true, ".yaml": true, ".yml": true,
}

// Parser 는 확장자별 변환 도구 표를 들고 있다.
type Parser struct {
	toolsDir   string
	converters map[string][]string // 확장자 → [도구 이름, 인자…]
	timeout    time.Duration
}

// New 는 변환 도구 표를 읽고, 표에 적힌 도구가 실제로 있는지 확인한다.
func New(toolsDir, convertersFile string, timeout time.Duration) (*Parser, error) {
	p := &Parser{toolsDir: toolsDir, converters: map[string][]string{}, timeout: timeout}
	raw, err := os.ReadFile(convertersFile)
	if err != nil {
		return nil, fmt.Errorf("변환 도구 표 읽기 실패: %w", err)
	}
	var table map[string][]string
	if err := json.Unmarshal(raw, &table); err != nil {
		return nil, fmt.Errorf("변환 도구 표 형식 오류(%s): %w", convertersFile, err)
	}
	for ext, cmd := range table {
		if strings.HasPrefix(ext, "_") { // 설명용 항목
			continue
		}
		if len(cmd) == 0 {
			return nil, fmt.Errorf("변환 도구 표: %s 항목이 비어 있음", ext)
		}
		if _, err := os.Stat(p.toolPath(cmd[0])); err != nil {
			return nil, fmt.Errorf("변환 도구 없음: %s (%s 용)", p.toolPath(cmd[0]), ext)
		}
		p.converters[strings.ToLower(ext)] = cmd
	}
	return p, nil
}

func (p *Parser) toolPath(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(p.toolsDir, name)
}

// Supported 는 처리할 수 있는 확장자인지 알려 준다.
func (p *Parser) Supported(ext string) bool {
	return textExts[ext] || p.converters[ext] != nil
}

// Extensions 는 처리할 수 있는 확장자 목록이다.
func (p *Parser) Extensions() []string {
	var out []string
	for e := range textExts {
		out = append(out, e)
	}
	for e := range p.converters {
		out = append(out, e)
	}
	return out
}

// File 은 파일을 마크다운 글로 바꾼다. route 는 쓴 방법("text" 또는 도구 이름)이다.
func (p *Parser) File(ctx context.Context, path string) (text, route string, err error) {
	ext := strings.ToLower(filepath.Ext(path))
	// 보관해 둔 원본이 사라졌으면 몇 번을 다시 해도 같은 결과다: 확정 실패로 알린다.
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("%w: 원본 파일 없음(보관 폴더에서 사라짐, 문서를 다시 넣어야 함)", ErrUnsupported)
	}
	if textExts[ext] {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", "text", err
		}
		raw = bytes.TrimPrefix(raw, []byte("\ufeff"))
		if !utf8.Valid(raw) {
			return "", "text", fmt.Errorf("%w: UTF-8 글 파일이 아님", ErrUnsupported)
		}
		return checked(string(raw), "text")
	}
	cmd := p.converters[ext]
	if cmd == nil {
		return "", "", fmt.Errorf("%w: 지원하지 않는 형식 %q", ErrUnsupported, ext)
	}
	if err := precheck(path, ext); err != nil {
		return "", cmd[0], err
	}
	cctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var out, errb bytes.Buffer
	c := exec.CommandContext(cctx, p.toolPath(cmd[0]), append(append([]string{}, cmd[1:]...), path)...)
	c.Stdout, c.Stderr = &out, &errb
	c.Dir = os.TempDir() // 일부 도구가 현재 폴더에 부산물을 남기므로 임시 폴더에서 실행
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			return "", cmd[0], ctx.Err()
		}
		if cctx.Err() != nil {
			return "", cmd[0], fmt.Errorf("%w: 변환 시간 초과(%s, %s)", ErrUnsupported, cmd[0], p.timeout)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) { // 도구가 문서를 거부함: 손상·암호·미지원 세부 형식
			hint := ""
			if ext == ".pdf" { // 글자 층이 없는 PDF 가 가장 흔한 원인이다
				hint = " (그림만 있는 스캔 PDF 는 글자 인식이 필요)"
			}
			return "", cmd[0], fmt.Errorf("%w: 변환 실패(%s): %s%s", ErrUnsupported, cmd[0], lastLine(errb.String()), hint)
		}
		return "", cmd[0], fmt.Errorf("변환 도구 실행 실패(%s): %w", cmd[0], err) // 실행 파일 문제: 다시 시도 대상
	}
	if !utf8.Valid(out.Bytes()) {
		return "", cmd[0], fmt.Errorf("%w: 변환 결과가 글이 아님(%s)", ErrUnsupported, cmd[0])
	}
	text = out.String()
	// 종료 코드 0 이어도 원문(XML·압축 파일)을 그대로 쏟아낸 경우를 걸러 낸다.
	head := strings.TrimSpace(text)
	if strings.HasPrefix(head, "<?xml") || strings.HasPrefix(head, "PK\x03\x04") || strings.HasPrefix(head, "{\\rtf") {
		return "", cmd[0], fmt.Errorf("%w: 변환 결과가 원문 그대로임(%s)", ErrUnsupported, cmd[0])
	}
	return checked(text, cmd[0])
}

// precheck 는 도구가 조용히 잘못 처리하는 것으로 확인된 경우를 미리 막는다.
func precheck(path, ext string) error {
	if ext != ".hwp" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sig := make([]byte, 8)
	f.Read(sig)
	// 한글 5.0 은 OLE 복합 문서다. 3.0 이하는 변환 도구가 도움말만 내고 성공으로 끝난다.
	if !bytes.Equal(sig, []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}) {
		return fmt.Errorf("%w: 한글 5.0 형식이 아님(3.0 이하 또는 손상)", ErrUnsupported)
	}
	return nil
}

// checked 는 글이 사실상 비어 있으면(스캔 PDF 등) 실패로 돌린다.
func checked(text, route string) (string, string, error) {
	n := 0
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if n++; n >= 3 {
				return text, route, nil
			}
		}
	}
	return "", route, fmt.Errorf("%w: 문서에서 읽은 글이 거의 없음(그림만 있는 문서는 글자 인식 필요)", ErrUnsupported)
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		s = s[i+1:]
	}
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	if s == "" {
		return "오류 내용 없음"
	}
	return s
}
