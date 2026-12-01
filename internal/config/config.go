// Package config 는 설정 파일(ragpipe.env)·환경 변수·임베딩 설정 파일을 읽는다.
// 모든 값에는 기본값이 있어서, 설정 파일에는 바꾸고 싶은 값만 적으면 된다.
package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// VectorDim 은 DB 벡터 컬럼의 차원이다. 모든 임베딩 설정이 이 값으로 맞춰진다.
const VectorDim = 1024

// Profile 은 임베딩 서버 한 곳의 접속·사용 방법이다.
// 엔드포인트의 큰 모델과 CPU 소형 모델이 이 값만 다르다.
type Profile struct {
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`     // 예: http://127.0.0.1:4561/v1
	Model       string `json:"model"`        // 요청의 model 값
	APIKeyEnv   string `json:"api_key_env"`  // 키가 들어 있는 환경 변수 이름(없으면 빈 값)
	NativeDim   int    `json:"native_dim"`   // 모델이 내는 원래 차원(1024보다 크면 앞부분만 사용)
	QueryPrefix string `json:"query_prefix"` // 검색 질문 앞에 붙이는 글
	DocPrefix   string `json:"doc_prefix"`   // 문서 조각 앞에 붙이는 글
	BatchSize   int    `json:"batch_size"`   // 한 요청에 묶는 조각 수(기본 16)
	TimeoutSec  int    `json:"timeout_sec"`  // 요청 한 번의 제한 시간(기본 300)
}

type Config struct {
	Dir         string // 설치 폴더(설정 파일이 있는 곳)
	Listen      string
	DatabaseURL string
	APIToken    string
	FilesDir    string
	LogDir      string
	LogMaxMB    int // 기록 파일 하나의 최대 크기(MB). 넘으면 묵은 파일로 민다.
	LogKeep     int // 남겨 둘 묵은 기록 파일 수
	MaxUploadMB int64

	ToolsDir       string
	ConvertersFile string
	ConvertTimeout time.Duration

	ChunkTokens  int // 조각 하나의 최대 크기(토큰 어림값)
	ChunkOverlap int // 이웃 조각끼리 겹치는 크기(토큰 어림값)
	SearchTopK   int // 검색 결과 기본 개수
	Workers      int // 동시에 처리하는 문서 수
	MaxAttempts  int // 문서 한 건의 최대 시도 횟수

	Active Profile

	// 아래는 `ragpipe up` 이 직접 띄우는 부품 설정. 빈 값이면 그 부품은 밖에 있는 것을 쓴다.
	PGBin        string // PostgreSQL 실행 파일 폴더(postgres·initdb·pg_ctl)
	PGData       string
	PGPort       int
	PGPassword   string
	LlamaBin     string // llama-server 실행 파일
	LlamaModel   string // GGUF 모델 파일
	LlamaPort    int
	LlamaThreads int
}

// LogMaxBytes 는 기록 파일 하나의 최대 크기(바이트)다.
func (c *Config) LogMaxBytes() int64 { return int64(c.LogMaxMB) << 20 }

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// installDir 는 설정 파일이 있던 폴더, 없으면 실행 파일이 있는 폴더다.
var installDir string

// LoadEnvFile 은 설정 파일(KEY=VALUE 줄)을 환경 변수로 올린다.
// 찾는 순서: RAGPIPE_ENV_FILE → 실행 파일 옆의 ragpipe.env. 이미 설정된 환경 변수는 덮어쓰지 않는다.
// 값 안의 {DIR} 은 설정 파일이 있는 폴더로 바뀐다.
func LoadEnvFile() error {
	if exe, err := os.Executable(); err == nil {
		installDir = filepath.Dir(exe)
	}
	path := os.Getenv("RAGPIPE_ENV_FILE")
	if path == "" {
		path = filepath.Join(installDir, "ragpipe.env")
		if _, err := os.Stat(path); err != nil {
			return nil
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("설정 파일 읽기 실패: %w", err)
	}
	installDir, _ = filepath.Abs(filepath.Dir(path))
	for _, line := range strings.Split(strings.TrimPrefix(string(raw), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, strings.ReplaceAll(v, "{DIR}", installDir))
		}
	}
	return nil
}

// Load 는 설정을 읽고, 값이 맞지 않으면 시작 전에 오류를 낸다.
func Load() (*Config, error) {
	d := installDir
	if d == "" {
		d = "."
	}
	c := &Config{
		Dir:            d,
		Listen:         env("RAGPIPE_LISTEN", "127.0.0.1:4560"),
		DatabaseURL:    os.Getenv("RAGPIPE_DATABASE_URL"),
		APIToken:       os.Getenv("RAGPIPE_API_TOKEN"),
		FilesDir:       env("RAGPIPE_FILES_DIR", filepath.Join(d, "data", "files")),
		LogDir:         env("RAGPIPE_LOG_DIR", filepath.Join(d, "logs")),
		LogMaxMB:       envInt("RAGPIPE_LOG_MAX_MB", 20),
		LogKeep:        envInt("RAGPIPE_LOG_KEEP", 3),
		MaxUploadMB:    int64(envInt("RAGPIPE_MAX_UPLOAD_MB", 200)),
		ToolsDir:       env("RAGPIPE_TOOLS_DIR", filepath.Join(d, "tools")),
		ConvertersFile: env("RAGPIPE_CONVERTERS_FILE", filepath.Join(d, "config", "converters.json")),
		ConvertTimeout: time.Duration(envInt("RAGPIPE_CONVERT_TIMEOUT_SEC", 300)) * time.Second,
		ChunkTokens:    envInt("RAGPIPE_CHUNK_TOKENS", 512),
		ChunkOverlap:   envInt("RAGPIPE_CHUNK_OVERLAP", 50),
		SearchTopK:     envInt("RAGPIPE_SEARCH_TOP_K", 5),
		Workers:        envInt("RAGPIPE_WORKERS", 2),
		MaxAttempts:    envInt("RAGPIPE_MAX_ATTEMPTS", 3),
		PGBin:          os.Getenv("RAGPIPE_PG_BIN"),
		PGData:         env("RAGPIPE_PG_DATA", filepath.Join(d, "data", "pgdata")),
		PGPort:         envInt("RAGPIPE_PG_PORT", 54329),
		PGPassword:     os.Getenv("RAGPIPE_PG_PASSWORD"),
		LlamaBin:       os.Getenv("RAGPIPE_LLAMA_BIN"),
		LlamaModel:     os.Getenv("RAGPIPE_LLAMA_MODEL"),
		LlamaPort:      envInt("RAGPIPE_LLAMA_PORT", 4561),
		LlamaThreads:   envInt("RAGPIPE_LLAMA_THREADS", runtime.NumCPU()),
	}
	if c.ChunkTokens < 50 || c.ChunkTokens > 8000 {
		return nil, fmt.Errorf("RAGPIPE_CHUNK_TOKENS 는 50~8000 (지금 %d)", c.ChunkTokens)
	}
	if c.ChunkOverlap < 0 || c.ChunkOverlap > c.ChunkTokens/2 {
		return nil, fmt.Errorf("RAGPIPE_CHUNK_OVERLAP 는 0~조각 크기의 절반 (지금 %d)", c.ChunkOverlap)
	}
	if c.SearchTopK < 1 || c.SearchTopK > 50 {
		return nil, fmt.Errorf("RAGPIPE_SEARCH_TOP_K 는 1~50 (지금 %d)", c.SearchTopK)
	}
	if c.LogMaxMB < 1 || c.LogMaxMB > 10240 {
		return nil, fmt.Errorf("RAGPIPE_LOG_MAX_MB 는 1~10240 (지금 %d)", c.LogMaxMB)
	}
	if c.LogKeep < 0 || c.LogKeep > 100 {
		return nil, fmt.Errorf("RAGPIPE_LOG_KEEP 는 0~100 (지금 %d)", c.LogKeep)
	}
	if c.Workers < 1 || c.Workers > 32 {
		return nil, fmt.Errorf("RAGPIPE_WORKERS 는 1~32 (지금 %d)", c.Workers)
	}
	// DB 를 직접 띄우는 경우 접속 주소는 여기서 만든다.
	if c.PGBin != "" {
		if c.PGPassword == "" {
			return nil, fmt.Errorf("RAGPIPE_PG_BIN 을 쓰려면 RAGPIPE_PG_PASSWORD 필요")
		}
		c.DatabaseURL = fmt.Sprintf("postgres://ragpipe:%s@127.0.0.1:%d/ragpipe?sslmode=disable", url.QueryEscape(c.PGPassword), c.PGPort)
	}
	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("RAGPIPE_DATABASE_URL 또는 RAGPIPE_PG_BIN 필요")
	}

	path := env("RAGPIPE_PROFILES_FILE", filepath.Join(d, "config", "profiles.json"))
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("임베딩 설정 파일 읽기 실패: %w", err)
	}
	var profiles []Profile
	if err := json.Unmarshal(raw, &profiles); err != nil {
		return nil, fmt.Errorf("임베딩 설정 파일 형식 오류(%s): %w", path, err)
	}
	want := env("RAGPIPE_ACTIVE_PROFILE", "bge-m3-local")
	found := false
	for _, p := range profiles {
		if p.Name == want {
			c.Active, found = p, true
		}
	}
	if !found {
		return nil, fmt.Errorf("RAGPIPE_ACTIVE_PROFILE=%q 가 %s 에 없음", want, path)
	}
	p := &c.Active
	// 직접 띄운 임베딩 서버를 쓰는 설정은 주소의 포트를 설정값에 맞춘다.
	p.BaseURL = strings.ReplaceAll(p.BaseURL, "{LLAMA_PORT}", strconv.Itoa(c.LlamaPort))
	if p.BaseURL == "" || p.Model == "" {
		return nil, fmt.Errorf("설정 %q: base_url·model 필수", p.Name)
	}
	if p.NativeDim < VectorDim {
		return nil, fmt.Errorf("설정 %q: native_dim %d 가 저장 차원 %d 보다 작음", p.Name, p.NativeDim, VectorDim)
	}
	if p.BatchSize <= 0 {
		p.BatchSize = 16
	}
	if v := envInt("RAGPIPE_EMBED_BATCH", 0); v > 0 { // 설정 파일에서 한 줄로 바꿀 수 있게
		p.BatchSize = v
	}
	if p.TimeoutSec <= 0 {
		p.TimeoutSec = 300
	}
	return c, nil
}
