// Package api 는 문서 넣기·상태 조회·검색·삭제 HTTP API 다.
package api

import (
	"context"
	"sort"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ragpipe/internal/config"
	"ragpipe/internal/embed"
	"ragpipe/internal/store"
	"ragpipe/internal/worker"
)

type Server struct {
	cfg      *config.Config
	st       *store.Store
	emb      *embed.Client
	wk       *worker.Worker
	exts     []string
	shutdown func()
}

// New 는 API 서버를 만든다. exts 는 받을 수 있는 확장자, shutdown 은 종료 요청을 받았을 때 부를 함수다.
func New(cfg *config.Config, st *store.Store, emb *embed.Client, wk *worker.Worker, exts []string, shutdown func()) *Server {
	sort.Strings(exts)
	return &Server{cfg: cfg, st: st, emb: emb, wk: wk, exts: exts, shutdown: shutdown}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.Handle("POST /v1/documents", s.auth(s.upload))
	mux.Handle("GET /v1/documents", s.auth(s.list))
	mux.Handle("GET /v1/documents/{id}", s.auth(s.get))
	mux.Handle("DELETE /v1/documents/{id}", s.auth(s.remove))
	mux.Handle("POST /v1/documents/{id}/retry", s.auth(s.retry))
	mux.Handle("POST /v1/documents/retry-failed", s.auth(s.retryFailed))
	mux.Handle("POST /v1/search", s.auth(s.search))
	mux.Handle("GET /v1/status", s.auth(s.status))
	mux.Handle("POST /v1/admin/shutdown", s.auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "stopping"})
		go s.shutdown()
	}))
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.APIToken != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.APIToken)) != 1 {
				fail(w, http.StatusUnauthorized, "인증 실패")
				return
			}
		}
		next(w, r)
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.st.Ping(r.Context()); err != nil {
		fail(w, http.StatusServiceUnavailable, "DB 연결 안 됨")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// upload 는 파일을 받아 보관하고 대기열에 넣는다. 글 추출·임베딩은 처리기가 뒤에서 한다.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadMB<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, http.StatusBadRequest, "multipart/form-data 의 file 항목 필요")
		return
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			fail(w, http.StatusBadRequest, "file 항목 없음")
			return
		}
		if err != nil {
			fail(w, http.StatusBadRequest, "업로드 읽기 실패(크기 제한 "+strconv.FormatInt(s.cfg.MaxUploadMB, 10)+"MB)")
			return
		}
		if part.FormName() != "file" || part.FileName() == "" {
			continue
		}
		name := filepath.Base(part.FileName())
		tmp, err := os.CreateTemp(s.cfg.FilesDir, ".upload-*")
		if err != nil {
			slog.Error("임시 파일 생성 실패", "err", err)
			fail(w, http.StatusInternalServerError, "파일 저장 실패")
			return
		}
		defer os.Remove(tmp.Name()) // 이름을 바꾼 뒤에는 아무 일도 하지 않는다
		h := sha256.New()
		size, err := io.Copy(io.MultiWriter(tmp, h), part)
		tmp.Close()
		if err != nil {
			fail(w, http.StatusBadRequest, "업로드 읽기 실패(크기 제한 "+strconv.FormatInt(s.cfg.MaxUploadMB, 10)+"MB)")
			return
		}
		if size == 0 {
			fail(w, http.StatusBadRequest, "빈 파일")
			return
		}
		sha := hex.EncodeToString(h.Sum(nil))
		stored := filepath.Join(s.cfg.FilesDir, sha+strings.ToLower(filepath.Ext(name)))
		if _, err := os.Stat(stored); err != nil {
			if err := os.Rename(tmp.Name(), stored); err != nil {
				slog.Error("파일 보관 실패", "err", err)
				fail(w, http.StatusInternalServerError, "파일 저장 실패")
				return
			}
		}
		doc, created, err := s.st.AddDocument(r.Context(), name, sha, size, stored)
		if err != nil {
			slog.Error("문서 등록 실패", "err", err)
			fail(w, http.StatusInternalServerError, "문서 등록 실패")
			return
		}
		s.wk.Wake()
		code := http.StatusAccepted
		if !created {
			code = http.StatusOK // 같은 내용의 문서가 이미 있음
		}
		writeJSON(w, code, map[string]any{"document": doc, "duplicate": !created})
		return
	}
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		fail(w, http.StatusBadRequest, "문서 번호 오류")
		return
	}
	doc, err := s.st.GetDocument(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "문서 없음")
		return
	}
	if err != nil {
		slog.Error("문서 조회 실패", "err", err)
		fail(w, http.StatusInternalServerError, "조회 실패")
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	docs, err := s.st.ListDocuments(r.Context(), r.URL.Query().Get("status"), limit)
	if err != nil {
		slog.Error("문서 목록 조회 실패", "err", err)
		fail(w, http.StatusInternalServerError, "조회 실패")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"documents": docs})
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		fail(w, http.StatusBadRequest, "문서 번호 오류")
		return
	}
	path, err := s.st.DeleteDocument(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "문서 없음")
		return
	}
	if err != nil {
		slog.Error("문서 삭제 실패", "err", err)
		fail(w, http.StatusInternalServerError, "삭제 실패")
		return
	}
	// 보관 파일은 내용 해시 이름이라 이 문서만 쓴다(내용 중복은 등록 단계에서 막힘).
	if strings.HasPrefix(path, s.cfg.FilesDir) {
		os.Remove(path)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

// retry 는 실패한 문서 한 건을 다시 처리하게 한다. 실패 상태가 아니면 409 와 현재 상태를 돌려준다.
func (s *Server) retry(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		fail(w, http.StatusBadRequest, "문서 번호 오류")
		return
	}
	doc, err := s.st.RetryDocument(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		// 없는 문서인지, 실패 상태가 아닌 문서인지 구분한다.
		cur, gerr := s.st.GetDocument(r.Context(), id)
		if errors.Is(gerr, store.ErrNotFound) {
			fail(w, http.StatusNotFound, "문서 없음")
			return
		}
		if gerr != nil {
			slog.Error("문서 조회 실패", "err", gerr)
			fail(w, http.StatusInternalServerError, "조회 실패")
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": "실패 상태가 아님", "status": cur.Status, "document": cur})
		return
	}
	if err != nil {
		slog.Error("재시도 등록 실패", "err", err)
		fail(w, http.StatusInternalServerError, "재시도 등록 실패")
		return
	}
	slog.Info("실패 문서 재시도 등록", "id", doc.ID, "file", doc.FileName)
	s.wk.Wake()
	writeJSON(w, http.StatusOK, map[string]any{"document": doc})
}

// retryFailed 는 실패한 문서 전부를 다시 처리하게 한다.
func (s *Server) retryFailed(w http.ResponseWriter, r *http.Request) {
	ids, err := s.st.RetryFailed(r.Context())
	if err != nil {
		slog.Error("재시도 등록 실패", "err", err)
		fail(w, http.StatusInternalServerError, "재시도 등록 실패")
		return
	}
	if len(ids) > 0 {
		slog.Info("실패 문서 전체 재시도 등록", "count", len(ids))
		s.wk.Wake()
	}
	writeJSON(w, http.StatusOK, map[string]any{"retried": len(ids), "ids": ids})
}

// embedReason 은 임베딩 서버 오류를 조치할 수 있는 한 줄 글로 바꾼다.
func embedReason(err error) string {
	switch {
	case errors.Is(err, embed.ErrAuth):
		return "임베딩 서버 인증 실패: 키 확인 필요"
	case errors.Is(err, embed.ErrConfig):
		return "임베딩 설정 오류: 주소·모델 이름·차원 확인 필요"
	}
	msg := err.Error()
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:200])
	}
	return "임베딩 서버 응답 없음: " + msg
}

type searchReq struct {
	Query      string `json:"query"`
	TopK       int    `json:"top_k"`
	DocumentID int64  `json:"document_id"`
}

// search 는 질문을 임베딩해 가까운 조각을 돌려준다.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	var req searchReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "JSON 본문 오류")
		return
	}
	req.Query = strings.TrimSpace(req.Query)
	if req.Query == "" {
		fail(w, http.StatusBadRequest, "query 필수")
		return
	}
	if req.TopK <= 0 {
		req.TopK = s.cfg.SearchTopK
	}
	if req.TopK > 50 {
		req.TopK = 50
	}
	t0 := time.Now()
	vec, err := s.emb.Query(r.Context(), req.Query)
	if err != nil {
		slog.Error("질문 임베딩 실패", "err", err)
		fail(w, http.StatusBadGateway, embedReason(err))
		return
	}
	t1 := time.Now()
	hits, err := s.st.Search(r.Context(), vec, req.TopK, req.DocumentID)
	if err != nil {
		slog.Error("검색 실패", "err", err)
		fail(w, http.StatusInternalServerError, "검색 실패")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results":  hits,
		"embed_ms": t1.Sub(t0).Milliseconds(),
		"db_ms":    time.Since(t1).Milliseconds(),
	})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	counts, err := s.st.Counts(r.Context())
	if err != nil {
		slog.Error("상태 조회 실패", "err", err)
		fail(w, http.StatusInternalServerError, "조회 실패")
		return
	}
	embedOK, embedErr := true, ""
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.emb.Ready(ctx); err != nil {
		embedOK, embedErr = false, embedReason(err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"profile": s.cfg.Active.Name, "model": s.cfg.Active.Model, "embedding_ready": embedOK, "embedding_error": embedErr,
		"working": s.wk.Busy(), "counts": counts, "extensions": s.exts,
		"settings": map[string]int{
			"chunk_tokens": s.cfg.ChunkTokens, "chunk_overlap": s.cfg.ChunkOverlap, "embed_batch": s.cfg.Active.BatchSize,
			"workers": s.cfg.Workers, "search_top_k": s.cfg.SearchTopK, "max_attempts": s.cfg.MaxAttempts,
		},
	})
}
