// Package worker 는 대기 중인 문서를 꺼내 글 추출 → 조각 나누기 → 임베딩 → 저장을 자동으로 한다.
// 사람이나 Codex 가 단계를 지시하지 않는다. 문서가 들어오면 끝까지 스스로 처리하고,
// 임베딩 서버가 잠시 죽어도 문서를 잃지 않고 기다렸다가 이어서 한다.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"ragpipe/internal/chunk"
	"ragpipe/internal/config"
	"ragpipe/internal/embed"
	"ragpipe/internal/logfile"
	"ragpipe/internal/parse"
	"ragpipe/internal/store"
)

type Worker struct {
	cfg     *config.Config
	st      *store.Store
	emb     *embed.Client
	parser  *parse.Parser
	wake    chan struct{}
	running atomic.Int32
	quiet   *logfile.Throttle // 같은 원인의 경고를 처음 한 번과 10분에 한 번만 남긴다
}

// embedCause 는 임베딩 오류를 원인별로 묶는 이름이다(경고를 원인 단위로 줄이는 데 쓴다).
func embedCause(err error) string {
	switch {
	case errors.Is(err, embed.ErrAuth):
		return "auth"
	case errors.Is(err, embed.ErrConfig):
		return "config"
	}
	return "unavailable"
}

// embedOK 는 임베딩이 다시 되기 시작했을 때, 줄여 두었던 경고를 풀고 한 번 알린다.
func (w *Worker) embedOK() {
	cleared := false
	for _, k := range []string{"auth", "config", "unavailable"} {
		cleared = w.quiet.Clear("embed:"+k) || cleared
		cleared = w.quiet.Clear("backfill:"+k) || cleared
	}
	if cleared {
		slog.Info("임베딩 서버 정상화: 대기 중인 문서를 이어서 처리")
	}
}

func New(cfg *config.Config, st *store.Store, emb *embed.Client, parser *parse.Parser) *Worker {
	return &Worker{cfg: cfg, st: st, emb: emb, parser: parser, wake: make(chan struct{}, 1), quiet: logfile.NewThrottle(10 * time.Minute)}
}

// Wake 는 새 문서가 들어왔음을 알린다(기다리지 않고 바로 처리 시작).
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Worker) Busy() int { return int(w.running.Load()) }

// Run 은 처리기를 띄우고 ctx 가 끝날 때까지 돈다.
func (w *Worker) Run(ctx context.Context) {
	if n, err := w.st.RequeueInterrupted(ctx); err != nil {
		slog.Error("중단된 문서 복구 실패", "err", err)
	} else if n > 0 {
		slog.Info("중단된 문서를 다시 대기열에 넣음", "count", n)
	}
	for i := 0; i < w.cfg.Workers; i++ {
		go w.loop(ctx)
	}
	go w.backfillLoop(ctx)
	<-ctx.Done()
}

func (w *Worker) loop(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		// 대기열이 빌 때까지 이어서 처리한다.
		for ctx.Err() == nil {
			d, err := w.st.Claim(ctx)
			if errors.Is(err, store.ErrNotFound) {
				break
			}
			if err != nil {
				slog.Error("대기 문서 조회 실패", "err", err)
				break
			}
			w.running.Add(1)
			wait := w.process(ctx, d)
			w.running.Add(-1)
			w.Wake() // 다른 처리기도 남은 문서를 보게 한다
			if wait > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(wait):
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-tick.C:
		}
	}
}

// process 는 문서 한 건을 끝까지 처리한다. 돌려주는 값은 다음 문서 전에 쉴 시간이다.
func (w *Worker) process(ctx context.Context, d *store.Document) time.Duration {
	start := time.Now()
	text, route, err := w.parser.File(ctx, d.StoredPath)
	parseDur := time.Since(start)
	var chunks []store.Chunk
	if err == nil {
		chunks = chunk.Split(text, w.cfg.ChunkTokens, w.cfg.ChunkOverlap)
		if len(chunks) == 0 {
			err = fmt.Errorf("%w: 문서에서 조각을 만들지 못함", parse.ErrUnsupported)
		}
	}
	var embedDur time.Duration
	if err == nil {
		err = w.st.SetStatus(ctx, d.ID, "embedding")
	}
	if err == nil {
		t := time.Now()
		texts := make([]string, len(chunks))
		for i, c := range chunks {
			texts[i] = c.EmbedText
		}
		var vecs [][]float32
		if vecs, err = w.emb.Documents(ctx, texts); err == nil {
			w.embedOK()
			embedDur = time.Since(t)
			err = w.st.SaveChunks(ctx, d.ID, chunks, vecs)
		}
	}
	if err == nil {
		slog.Info("문서 적재 완료", "id", d.ID, "file", d.FileName, "route", route, "chunks", len(chunks),
			"parse_ms", parseDur.Milliseconds(), "embed_ms", embedDur.Milliseconds(), "total_ms", time.Since(start).Milliseconds())
		return 0
	}
	if ctx.Err() != nil {
		return 0 // 서버 종료 중: 다음 시작 때 다시 대기열로 돌아간다
	}
	bg := context.WithoutCancel(ctx)
	switch {
	case errors.Is(err, embed.ErrUnavailable):
		// 임베딩 서버가 응답하지 않음: 문서 잘못이 아니므로 시도 횟수를 쓰지 않고 기다린다.
		// 키가 틀리거나 설정이 안 맞는 경우도 여기로 온다: 고치면 쌓인 문서가 그대로 처리된다.
		msg, wait := "임베딩 서버 대기 중: "+err.Error(), 15*time.Second
		switch {
		case errors.Is(err, embed.ErrAuth):
			msg, wait = "임베딩 서버 인증 실패: 키 확인 필요 ("+err.Error()+")", 30*time.Second
		case errors.Is(err, embed.ErrConfig):
			msg, wait = "임베딩 설정 오류: 주소·모델 이름·차원 확인 필요 ("+err.Error()+")", 30*time.Second
		}
		// 문서마다·15~30초마다 같은 글이 쌓이지 않게, 원인별로 처음 한 번과 10분에 한 번만 남긴다
		// (문서별 사유는 문서의 오류 칸에 그대로 적힌다).
		if loud, skipped := w.quiet.Allow("embed:" + embedCause(err)); loud {
			slog.Warn("임베딩 서버 문제로 문서를 대기열로 되돌림", "id", d.ID, "file", d.FileName, "err", err, "suppressed", skipped)
		}
		if ferr := w.st.Requeue(bg, d.ID, msg); ferr != nil {
			slog.Error("대기열 되돌리기 실패", "id", d.ID, "err", ferr)
		}
		return wait
	case errors.Is(err, parse.ErrUnsupported) || d.Attempts >= w.cfg.MaxAttempts:
		// 형식 문제처럼 다시 해도 같은 결과인 오류, 또는 시도 횟수 소진.
		slog.Warn("문서 처리 실패(확정)", "id", d.ID, "file", d.FileName, "route", route, "attempt", d.Attempts, "err", err)
		if ferr := w.st.Fail(bg, d.ID, err.Error(), false); ferr != nil {
			slog.Error("실패 기록 실패", "id", d.ID, "err", ferr)
		}
		return 0
	default:
		slog.Warn("문서 처리 실패(다시 시도)", "id", d.ID, "file", d.FileName, "attempt", d.Attempts, "err", err)
		if ferr := w.st.Fail(bg, d.ID, err.Error(), true); ferr != nil {
			slog.Error("실패 기록 실패", "id", d.ID, "err", ferr)
		}
		return 3 * time.Second
	}
}

// backfillLoop 는 지금 임베딩 설정의 벡터가 없는 조각을 찾아 채운다.
// 임베딩 모델을 바꾸면(예: CPU 소형 모델 → 엔드포인트의 큰 모델) 기존 문서를 다시 넣지 않아도
// 저장해 둔 조각 원문으로 새 벡터를 만든다.
func (w *Worker) backfillLoop(ctx context.Context) {
	for {
		total := 0
		wait := 30 * time.Second
		for ctx.Err() == nil {
			ids, texts, err := w.st.MissingEmbeddings(ctx, w.cfg.Active.BatchSize)
			if err != nil {
				slog.Error("벡터 없는 조각 조회 실패", "err", err)
				break
			}
			if len(ids) == 0 {
				break
			}
			vecs, err := w.emb.Documents(ctx, texts)
			if err != nil {
				if ctx.Err() == nil {
					if loud, skipped := w.quiet.Allow("backfill:" + embedCause(err)); loud {
						slog.Warn("기존 조각 재임베딩 보류", "err", err, "suppressed", skipped)
					}
				}
				// 임베딩 서버가 뜨는 중일 수 있으므로 곧 다시 본다. 키·설정 오류는 사람이 고쳐야 하므로 천천히 본다.
				if wait = 5 * time.Second; errors.Is(err, embed.ErrAuth) || errors.Is(err, embed.ErrConfig) {
					wait = 30 * time.Second
				}
				break
			}
			w.embedOK()
			if err := w.st.SaveEmbeddings(ctx, ids, vecs); err != nil {
				slog.Error("재임베딩 저장 실패", "err", err)
				break
			}
			total += len(ids)
		}
		if total > 0 {
			slog.Info("기존 조각 재임베딩 진행", "chunks", total, "profile", w.cfg.Active.Name)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
