package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"ragpipe/internal/api"
	"ragpipe/internal/config"
	"ragpipe/internal/embed"
	"ragpipe/internal/logfile"
	"ragpipe/internal/parse"
	"ragpipe/internal/store"
	"ragpipe/internal/supervise"
	"ragpipe/internal/worker"
)

// serve 는 서버를 띄운다. managed 가 참이면 DB·임베딩 서버까지 직접 띄우고 지켜본다.
func serve(managed bool) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.LogDir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.FilesDir, 0o750); err != nil {
		return err
	}
	// 기록은 파일(logs/ragpipe.log)에 남기고, 크기가 한도를 넘으면 .1 ~ .N 으로 민다.
	// 화면에는 사람이 창에서 직접 띄웠을 때만 함께 보여 준다. 출력이 파일로 돌려져 있으면
	// (nohup, 예약 작업, MCP 가 띄운 경우) 그 파일이 끝없이 커지므로 보내지 않는다.
	logf, err := logfile.Open(filepath.Join(cfg.LogDir, "ragpipe.log"), cfg.LogMaxBytes(), cfg.LogKeep)
	if err != nil {
		return err
	}
	defer logf.Close()
	var logTo io.Writer = logf
	if st, err := os.Stdout.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		logTo = io.MultiWriter(os.Stdout, logf)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logTo, nil)))

	parser, err := parse.New(cfg.ToolsDir, cfg.ConvertersFile, cfg.ConvertTimeout)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 정리 순서: DB 연결 → 부품(임베딩 서버·DB). 한 번만 실행된다.
	// 종료 요청 때는 이 정리를 끝낸 뒤에 API 를 닫는다. 그래야 `ragpipe down` 이
	// "API 접속 안 됨 = 전부 꺼짐" 으로 판단할 수 있다.
	var sup *supervise.Supervisor
	var st *store.Store
	cleanup := sync.OnceFunc(func() {
		if st != nil {
			st.Close()
		}
		if sup != nil {
			sup.Stop()
		}
	})
	defer cleanup()

	if managed {
		if sup, err = supervise.Start(ctx, cfg); err != nil {
			sup = nil
			return err
		}
	}

	// DB 가 늦게 뜨는 경우를 대비해 잠시 기다리며 다시 시도한다.
	for i := 0; ; i++ {
		var s *store.Store
		if s, err = store.Open(ctx, cfg.DatabaseURL, cfg.Active); err == nil {
			st = s
			break
		}
		if i >= 30 || ctx.Err() != nil {
			return err
		}
		slog.Warn("DB 준비 대기", "err", err.Error())
		time.Sleep(2 * time.Second)
	}

	emb := embed.New(cfg.Active)
	wk := worker.New(cfg, st, emb, parser)
	go wk.Run(ctx)

	srv := &http.Server{Addr: cfg.Listen, Handler: api.New(cfg, st, emb, wk, parser.Extensions(), stop).Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		slog.Info("종료 요청 받음, 부품 정리 시작")
		cleanup()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	slog.Info("ragpipe 시작", "listen", cfg.Listen, "managed", managed, "profile", cfg.Active.Name, "model", cfg.Active.Model,
		"chunk_tokens", cfg.ChunkTokens, "chunk_overlap", cfg.ChunkOverlap, "embed_batch", cfg.Active.BatchSize, "workers", cfg.Workers)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	slog.Info("ragpipe 종료")
	return nil
}
