// Package supervise 는 파이프라인이 쓰는 부품(PostgreSQL, 임베딩 서버)을 직접 띄우고 지켜본다.
// 도커나 서비스 관리 도구가 없는 PC 에서도 `ragpipe up` 하나로 전체가 올라오게 하기 위한 것이다.
//   - PostgreSQL: 첫 실행 때 저장소를 만들고(initdb), 꺼져 있으면 다시 켠다.
//   - 임베딩 서버(llama-server): 자식 프로세스로 띄우고, 죽으면 다시 띄운다.
// 설정에서 경로를 비워 둔 부품은 건드리지 않는다(밖에 있는 DB·엔드포인트를 쓰는 경우).
package supervise

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"ragpipe/internal/config"
	"ragpipe/internal/logfile"
)

type Supervisor struct {
	cfg   *config.Config
	wg    sync.WaitGroup
	stop  context.CancelFunc
	quiet *logfile.Throttle // 같은 원인의 경고를 처음 한 번과 10분에 한 번만 남긴다
}

func exe(dir, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

// Start 는 설정된 부품을 띄우고, DB 가 접속 가능해질 때까지 기다린다.
func Start(ctx context.Context, cfg *config.Config) (*Supervisor, error) {
	if err := os.MkdirAll(cfg.LogDir, 0o750); err != nil {
		return nil, err
	}
	sctx, cancel := context.WithCancel(ctx)
	s := &Supervisor{cfg: cfg, stop: cancel, quiet: logfile.NewThrottle(10 * time.Minute)}
	// 파일 확인을 먼저 한다: 뒤에서 실패하면 이미 띄운 DB 가 남기 때문이다.
	if cfg.LlamaBin != "" {
		if _, err := os.Stat(cfg.LlamaBin); err != nil {
			cancel()
			return nil, fmt.Errorf("임베딩 서버 실행 파일 없음: %s", cfg.LlamaBin)
		}
		if _, err := os.Stat(cfg.LlamaModel); err != nil {
			cancel()
			return nil, fmt.Errorf("임베딩 모델 파일 없음: %s", cfg.LlamaModel)
		}
	}
	if cfg.PGBin != "" {
		if err := s.startPostgres(sctx); err != nil {
			cancel()
			return nil, err
		}
		s.wg.Add(1)
		go s.watchPostgres(sctx)
	}
	if cfg.LlamaBin != "" {
		s.wg.Add(1)
		go s.runLlama(sctx)
	}
	return s, nil
}

// Stop 은 띄운 부품을 차례로 끈다.
func (s *Supervisor) Stop() {
	s.stop()
	s.wg.Wait()
	if s.cfg.PGBin != "" {
		out, err := exec.Command(exe(s.cfg.PGBin, "pg_ctl"), "stop", "-D", s.cfg.PGData, "-m", "fast", "-w", "-t", "60").CombinedOutput()
		if err != nil {
			slog.Warn("PostgreSQL 종료 실패", "err", err, "out", string(out))
		} else {
			slog.Info("PostgreSQL 종료")
		}
	}
}

// ---- PostgreSQL ----

func (s *Supervisor) pgRunning() bool {
	return exec.Command(exe(s.cfg.PGBin, "pg_ctl"), "status", "-D", s.cfg.PGData).Run() == nil
}

func (s *Supervisor) pgStart() error {
	// postgres.log 는 PostgreSQL 이 직접 쓰는 파일이라 실행 중에는 나눌 수 없다.
	// 서버가 꺼져 있는 지금, 한도를 넘었으면 묵은 파일로 밀어 둔다.
	pgLog := filepath.Join(s.cfg.LogDir, "postgres.log")
	if moved, err := logfile.RotateIfLarge(pgLog, s.cfg.LogMaxBytes(), s.cfg.LogKeep); err != nil {
		slog.Warn("PostgreSQL 기록 파일 나누기 실패", "err", err)
	} else if moved {
		slog.Info("PostgreSQL 기록 파일을 묵은 파일로 옮김", "file", pgLog+".1")
	}
	opts := fmt.Sprintf("-p %d -c listen_addresses=127.0.0.1", s.cfg.PGPort)
	cmd := exec.Command(exe(s.cfg.PGBin, "pg_ctl"), "start", "-D", s.cfg.PGData, "-w", "-t", "180",
		"-l", filepath.Join(s.cfg.LogDir, "postgres.log"), "-o", opts)
	// pg_ctl 이 띄운 서버가 이 프로세스의 출력 통로를 붙잡지 않게 출력은 버린다(기록은 -l 파일에 남는다).
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("PostgreSQL 시작 실패(자세한 내용은 %s): %w", filepath.Join(s.cfg.LogDir, "postgres.log"), err)
	}
	return nil
}

func (s *Supervisor) startPostgres(ctx context.Context) error {
	c := s.cfg
	if _, err := os.Stat(exe(c.PGBin, "pg_ctl")); err != nil {
		return fmt.Errorf("PostgreSQL 실행 파일 없음: %s", exe(c.PGBin, "pg_ctl"))
	}
	// 첫 실행: 저장소를 만든다. 접속은 이 PC 안에서만, 비밀번호 인증으로 받는다.
	if _, err := os.Stat(filepath.Join(c.PGData, "PG_VERSION")); err != nil {
		if err := os.MkdirAll(filepath.Dir(c.PGData), 0o750); err != nil {
			return err
		}
		pw, err := os.CreateTemp("", "ragpipe-pw-*")
		if err != nil {
			return err
		}
		defer os.Remove(pw.Name())
		pw.WriteString(c.PGPassword + "\n")
		pw.Close()
		slog.Info("PostgreSQL 저장소 생성", "dir", c.PGData)
		out, err := exec.CommandContext(ctx, exe(c.PGBin, "initdb"), "-D", c.PGData, "-U", "ragpipe",
			"-A", "scram-sha-256", "--pwfile="+pw.Name(), "-E", "UTF8", "--locale=C").CombinedOutput()
		if err != nil {
			os.WriteFile(filepath.Join(c.LogDir, "initdb.log"), out, 0o640)
			return fmt.Errorf("PostgreSQL 저장소 생성 실패(자세한 내용은 %s): %w", filepath.Join(c.LogDir, "initdb.log"), err)
		}
	}
	if !s.pgRunning() {
		if err := s.pgStart(); err != nil {
			return err
		}
		slog.Info("PostgreSQL 시작", "port", c.PGPort)
	} else {
		slog.Info("PostgreSQL 이미 실행 중", "port", c.PGPort)
	}
	// 파이프라인용 DB 가 없으면 만든다.
	admin := fmt.Sprintf("postgres://ragpipe:%s@127.0.0.1:%d/postgres?sslmode=disable", urlEscape(c.PGPassword), c.PGPort)
	var conn *pgx.Conn
	var err error
	for i := 0; i < 30; i++ {
		if conn, err = pgx.Connect(ctx, admin); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return fmt.Errorf("PostgreSQL 접속 실패: %w", err)
	}
	defer conn.Close(ctx)
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'ragpipe')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := conn.Exec(ctx, `CREATE DATABASE ragpipe ENCODING 'UTF8' TEMPLATE template0`); err != nil {
			return fmt.Errorf("DB 생성 실패: %w", err)
		}
		slog.Info("DB 생성", "name", "ragpipe")
	}
	return nil
}

func (s *Supervisor) watchPostgres(ctx context.Context) {
	defer s.wg.Done()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if s.pgRunning() {
				continue
			}
			// 계속 못 띄우는 상황이면 10초마다 같은 글이 쌓이므로, 처음과 10분에 한 번만 남긴다.
			loud, skipped := s.quiet.Allow("pg-down")
			if loud {
				slog.Warn("PostgreSQL 꺼짐 감지, 다시 시작", "suppressed", skipped)
			}
			if err := s.pgStart(); err != nil {
				if loud {
					slog.Error("PostgreSQL 재시작 실패", "err", err)
				}
			} else {
				slog.Info("PostgreSQL 다시 시작됨")
				s.quiet.Clear("pg-down")
			}
		}
	}
}

// ---- 임베딩 서버 ----

func (s *Supervisor) llamaHealthy() bool {
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://127.0.0.1:" + strconv.Itoa(s.cfg.LlamaPort) + "/health")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (s *Supervisor) runLlama(ctx context.Context) {
	defer s.wg.Done()
	c := s.cfg
	parallel := min(c.Workers+1, 4)
	logPath := filepath.Join(c.LogDir, "embed-server.log")
	fails := 0 // 뜨자마자 죽은 횟수(연속). 늘수록 다시 띄우는 간격을 벌린다.
	for ctx.Err() == nil {
		if s.llamaHealthy() {
			// 이미 떠 있는 서버(이전 실행에서 남은 것)를 그대로 쓰고, 죽는지만 지켜본다.
			fails = 0
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
			continue
		}
		// 직전 실행의 기록은 embed-server.prev.log 로 남긴다(죽은 원인이 새 기록에 덮이지 않게).
		if st, err := os.Stat(logPath); err == nil && st.Size() > 0 {
			os.Rename(logPath, filepath.Join(c.LogDir, "embed-server.prev.log"))
		}
		// 임베딩 서버는 요청마다 기록을 남기므로, 오래 돌면 커진다: 크기 기준으로 나눈다.
		logf, err := logfile.Open(logPath, c.LogMaxBytes(), 1)
		if err != nil {
			slog.Error("임베딩 서버 기록 파일 열기 실패", "err", err)
			return
		}
		cmd := exec.Command(c.LlamaBin, "-m", c.LlamaModel, "--embedding", "--pooling", "cls",
			"--host", "127.0.0.1", "--port", strconv.Itoa(c.LlamaPort),
			"-c", strconv.Itoa(2048*parallel), "-b", "2048", "-ub", "2048",
			"--parallel", strconv.Itoa(parallel), "-t", strconv.Itoa(c.LlamaThreads))
		dir := filepath.Dir(c.LlamaBin)
		cmd.Dir = dir
		libPath := dir
		if old := os.Getenv("LD_LIBRARY_PATH"); old != "" {
			libPath += string(os.PathListSeparator) + old
		}
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+libPath)
		cmd.Stdout, cmd.Stderr = logf, logf
		started := time.Now()
		// 계속 바로 죽는 상황에서는 같은 글이 되풀이되므로, 처음과 10분에 한 번만 남긴다.
		loud, skipped := true, 0
		if fails > 0 {
			loud, skipped = s.quiet.Allow("embed-crash")
		}
		if err := cmd.Start(); err != nil {
			logf.Close()
			fails++
			if loud {
				slog.Error("임베딩 서버 시작 실패", "err", err, "fails", fails, "suppressed", skipped)
			}
		} else {
			if loud {
				slog.Info("임베딩 서버 시작", "port", c.LlamaPort, "threads", c.LlamaThreads, "pid", cmd.Process.Pid)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-ctx.Done():
				cmd.Process.Kill()
				<-done
				logf.Close()
				slog.Info("임베딩 서버 종료")
				return
			case err := <-done:
				logf.Close()
				// 30초도 못 버티고 죽으면 실행 환경 문제(라이브러리 없음, 모델 파일 오류 등)로 보고 간격을 벌린다.
				if time.Since(started) < 30*time.Second {
					fails++
				} else {
					fails = 0
					s.quiet.Clear("embed-crash")
					loud = true
				}
				if loud {
					slog.Warn("임베딩 서버가 꺼짐", "err", fmt.Sprint(err), "ran_sec", int(time.Since(started).Seconds()),
						"fails", fails, "suppressed", skipped, "last_log", tailFile(logPath, 400), "log", logPath)
				}
			}
		}
		// 다시 띄우기 전 대기: 3초에서 시작해 연속 실패마다 두 배, 최대 60초.
		wait := 3 * time.Second
		for i := 1; i < fails && wait < 60*time.Second; i++ {
			wait *= 2
		}
		if wait > 60*time.Second {
			wait = 60 * time.Second
		}
		if fails == 3 { // 한 번만 크게 알린다(이후는 위의 10분 간격 경고로 이어진다)
			slog.Error("임베딩 서버가 계속 바로 꺼짐: 실행 파일·모델 파일·기록 확인 필요", "fails", fails, "retry_in_sec", int(wait.Seconds()), "log", logPath)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// tailFile 은 기록 파일의 끝부분(최대 n 바이트)을 한 줄로 돌려준다. 꺼진 원인을 로그에 남기는 용도다.
func tailFile(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > n {
		f.Seek(-n, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	return strings.Join(strings.Fields(strings.ToValidUTF8(string(b), "?")), " ")
}

func urlEscape(s string) string {
	const hex = "0123456789ABCDEF"
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_' || b == '.' {
			out = append(out, b)
		} else {
			out = append(out, '%', hex[b>>4], hex[b&15])
		}
	}
	return string(out)
}
