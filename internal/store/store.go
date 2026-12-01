// Package store 는 DB 읽기·쓰기를 맡는다.
package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	pgxvec "github.com/pgvector/pgvector-go/pgx"

	"ragpipe/db"
	"ragpipe/internal/config"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	pool      *pgxpool.Pool
	profileID int16
}

type Document struct {
	ID         int64      `json:"id"`
	FileName   string     `json:"file_name"`
	SHA256     string     `json:"sha256"`
	SizeBytes  int64      `json:"size_bytes"`
	StoredPath string     `json:"-"`
	Status     string     `json:"status"`
	Error      *string    `json:"error,omitempty"`
	Attempts   int        `json:"attempts"`
	ChunkCount int        `json:"chunk_count"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type Chunk struct {
	Content   string
	EmbedText string
	Headings  []string
	PageFrom  *int
	PageTo    *int
	Tokens    int
}

type Hit struct {
	DocumentID int64    `json:"document_id"`
	FileName   string   `json:"file_name"`
	ChunkNo    int      `json:"chunk_no"`
	Score      float64  `json:"score"`
	Headings   []string `json:"headings"`
	PageFrom   *int     `json:"page_from,omitempty"`
	PageTo     *int     `json:"page_to,omitempty"`
	Content    string   `json:"content"`
}

const docCols = `id, file_name, content_sha256, size_bytes, stored_path, status, error, attempts, chunk_count, created_at, finished_at`

func scanDoc(row pgx.Row) (*Document, error) {
	var d Document
	err := row.Scan(&d.ID, &d.FileName, &d.SHA256, &d.SizeBytes, &d.StoredPath, &d.Status, &d.Error, &d.Attempts, &d.ChunkCount, &d.CreatedAt, &d.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &d, err
}

// Open 은 DB에 연결하고, 스키마 변경 파일을 적용하고, 임베딩 설정을 등록한다.
func Open(ctx context.Context, url string, p config.Profile) (*Store, error) {
	// 1) 확장·스키마가 있어야 vector 타입을 등록할 수 있으므로 먼저 단일 연결로 적용한다.
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("DB 연결 실패: %w", err)
	}
	if err := migrate(ctx, conn); err != nil {
		conn.Close(ctx)
		return nil, err
	}
	conn.Close(ctx)

	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { return pgxvec.RegisterTypes(ctx, c) }
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s := &Store{pool: pool}
	if err := s.registerProfile(ctx, p); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() { s.pool.Close() }

func migrate(ctx context.Context, conn *pgx.Conn) error {
	// 여러 프로세스가 동시에 시작해도 한 번만 적용되게 잠근다.
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(727401)`); err != nil {
		return err
	}
	defer conn.Exec(ctx, `SELECT pg_advisory_unlock(727401)`)
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS public.ragpipe_migration (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	names, err := fs.Glob(db.Migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.ragpipe_migration WHERE name=$1)`, name).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sql, _ := db.Migrations.ReadFile(name)
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("스키마 변경 %s 실패: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.ragpipe_migration(name) VALUES ($1)`, name); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

// registerProfile 은 임베딩 설정을 표에 넣고, 그 설정 전용 벡터 인덱스를 만든다.
func (s *Store) registerProfile(ctx context.Context, p config.Profile) error {
	// 먼저 찾고, 없을 때만 넣는다. (넣기부터 하면 이미 있어도 번호가 하나씩 소모되어,
	// 재시작을 많이 하면 smallint 번호가 바닥난다.)
	var model string
	find := func() error {
		return s.pool.QueryRow(ctx, `SELECT id, model FROM ragpipe.embed_profile WHERE name = $1`, p.Name).Scan(&s.profileID, &model)
	}
	err := find()
	if errors.Is(err, pgx.ErrNoRows) {
		// 여러 프로세스가 동시에 시작해도 한 행만 생기게 하고, 누가 넣었든 다시 읽는다.
		if _, err = s.pool.Exec(ctx, `INSERT INTO ragpipe.embed_profile (name, model, dim) VALUES ($1, $2, $3)
			ON CONFLICT (name) DO NOTHING`, p.Name, p.Model, config.VectorDim); err == nil {
			err = find()
		}
	}
	if err != nil {
		return fmt.Errorf("임베딩 설정 등록 실패: %w", err)
	}
	if model != p.Model {
		// 같은 이름으로 다른 모델의 벡터가 섞이면 검색 결과가 무의미해진다.
		return fmt.Errorf("설정 %q 는 이미 모델 %q 로 등록됨(지금 값 %q). 모델을 바꾸려면 설정 이름도 바꿀 것", p.Name, model, p.Model)
	}
	_, err = s.pool.Exec(ctx, fmt.Sprintf(
		`CREATE INDEX IF NOT EXISTS chunk_embedding_hnsw_p%d ON ragpipe.chunk_embedding
		 USING hnsw (embedding vector_cosine_ops) WHERE profile_id = %d`, s.profileID, s.profileID))
	return err
}

// AddDocument 는 문서를 대기 상태로 등록한다. 같은 내용의 파일이 이미 있으면 그 문서를 돌려준다.
func (s *Store) AddDocument(ctx context.Context, name, sha string, size int64, path string) (doc *Document, created bool, err error) {
	doc, err = scanDoc(s.pool.QueryRow(ctx, `
		INSERT INTO ragpipe.document (file_name, content_sha256, size_bytes, stored_path)
		VALUES ($1, $2, $3, $4) ON CONFLICT (content_sha256) DO NOTHING
		RETURNING `+docCols, name, sha, size, path))
	if err == nil {
		return doc, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	// 이미 있는 문서. 실패 상태였다면 다시 대기열에 넣는다.
	doc, err = scanDoc(s.pool.QueryRow(ctx, `
		UPDATE ragpipe.document
		SET status = CASE WHEN status = 'failed' THEN 'queued' ELSE status END,
		    attempts = CASE WHEN status = 'failed' THEN 0 ELSE attempts END,
		    error = CASE WHEN status = 'failed' THEN NULL ELSE error END,
		    updated_at = now()
		WHERE content_sha256 = $1 RETURNING `+docCols, sha))
	return doc, false, err
}

func (s *Store) GetDocument(ctx context.Context, id int64) (*Document, error) {
	return scanDoc(s.pool.QueryRow(ctx, `SELECT `+docCols+` FROM ragpipe.document WHERE id = $1`, id))
}

func (s *Store) ListDocuments(ctx context.Context, status string, limit int) ([]*Document, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+docCols+` FROM ragpipe.document
		WHERE ($1 = '' OR status = $1) ORDER BY id DESC LIMIT $2`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Document{}
	for rows.Next() {
		d, err := scanDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteDocument 는 문서와 조각·벡터를 지우고, 지울 원본 파일 경로를 돌려준다.
func (s *Store) DeleteDocument(ctx context.Context, id int64) (string, error) {
	var path string
	err := s.pool.QueryRow(ctx, `DELETE FROM ragpipe.document WHERE id = $1 RETURNING stored_path`, id).Scan(&path)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return path, err
}

// Claim 은 대기 중인 문서 하나를 가져와 처리 중으로 표시한다. 없으면 ErrNotFound.
func (s *Store) Claim(ctx context.Context) (*Document, error) {
	return scanDoc(s.pool.QueryRow(ctx, `
		UPDATE ragpipe.document SET status = 'parsing', attempts = attempts + 1, error = NULL, updated_at = now()
		WHERE id = (SELECT id FROM ragpipe.document WHERE status = 'queued' ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING `+docCols))
}

func (s *Store) SetStatus(ctx context.Context, id int64, status string) error {
	_, err := s.pool.Exec(ctx, `UPDATE ragpipe.document SET status = $2, updated_at = now() WHERE id = $1`, id, status)
	return err
}

// Fail 은 실패를 기록한다. retry 가 참이면 다시 대기열로 돌린다.
func (s *Store) Fail(ctx context.Context, id int64, msg string, retry bool) error {
	status := "failed"
	if retry {
		status = "queued"
	}
	_, err := s.pool.Exec(ctx, `UPDATE ragpipe.document SET status = $2, error = $3, updated_at = now(),
		finished_at = CASE WHEN $2 = 'failed' THEN now() ELSE NULL END WHERE id = $1`, id, status, msg)
	return err
}

// Requeue 는 문서 잘못이 아닌 이유(임베딩 서버 중단 등)로 멈춘 문서를 시도 횟수를 쓰지 않고 대기열로 되돌린다.
func (s *Store) Requeue(ctx context.Context, id int64, msg string) error {
	_, err := s.pool.Exec(ctx, `UPDATE ragpipe.document SET status = 'queued', error = $2,
		attempts = GREATEST(attempts - 1, 0), updated_at = now() WHERE id = $1`, id, msg)
	return err
}

// MissingEmbeddings 는 지금 임베딩 설정의 벡터가 없는 조각을 돌려준다(완료된 문서만).
func (s *Store) MissingEmbeddings(ctx context.Context, limit int) (ids []int64, texts []string, err error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.embed_text FROM ragpipe.chunk c
		JOIN ragpipe.document d ON d.id = c.document_id AND d.status = 'done'
		WHERE NOT EXISTS (SELECT 1 FROM ragpipe.chunk_embedding e WHERE e.chunk_id = c.id AND e.profile_id = $1)
		ORDER BY c.id LIMIT $2`, s.profileID, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var t string
		if err := rows.Scan(&id, &t); err != nil {
			return nil, nil, err
		}
		ids, texts = append(ids, id), append(texts, t)
	}
	return ids, texts, rows.Err()
}

// SaveEmbeddings 는 기존 조각에 지금 임베딩 설정의 벡터를 붙인다.
func (s *Store) SaveEmbeddings(ctx context.Context, ids []int64, vecs [][]float32) error {
	batch := &pgx.Batch{}
	for i, id := range ids {
		batch.Queue(`INSERT INTO ragpipe.chunk_embedding (chunk_id, profile_id, embedding)
			SELECT $1, $2, $3 WHERE EXISTS (SELECT 1 FROM ragpipe.chunk WHERE id = $1)
			ON CONFLICT DO NOTHING`, id, s.profileID, pgvector.NewVector(vecs[i]))
	}
	return s.pool.SendBatch(ctx, batch).Close()
}

// RetryDocument 는 실패한 문서 한 건을 처음부터 다시 처리하도록 대기열에 넣는다.
// 실패 상태가 아니면 ErrNotFound 를 돌려준다(없는 문서인지 상태가 다른지는 호출한 쪽에서 구분).
func (s *Store) RetryDocument(ctx context.Context, id int64) (*Document, error) {
	return scanDoc(s.pool.QueryRow(ctx, `
		UPDATE ragpipe.document SET status = 'queued', attempts = 0, error = NULL, finished_at = NULL, updated_at = now()
		WHERE id = $1 AND status = 'failed' RETURNING `+docCols, id))
}

// RetryFailed 는 실패한 문서 전부를 대기열에 넣고 그 번호들을 돌려준다.
func (s *Store) RetryFailed(ctx context.Context) ([]int64, error) {
	rows, err := s.pool.Query(ctx, `
		UPDATE ragpipe.document SET status = 'queued', attempts = 0, error = NULL, finished_at = NULL, updated_at = now()
		WHERE status = 'failed' RETURNING id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// RequeueInterrupted 는 서버가 꺼질 때 처리 중이던 문서를 다시 대기열로 돌린다.
func (s *Store) RequeueInterrupted(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE ragpipe.document SET status = 'queued', updated_at = now() WHERE status IN ('parsing','embedding')`)
	return tag.RowsAffected(), err
}

// SaveChunks 는 조각과 벡터를 한 트랜잭션으로 저장하고 문서를 완료로 바꾼다.
// 다시 처리한 문서라면 예전 조각을 먼저 지운다.
func (s *Store) SaveChunks(ctx context.Context, docID int64, chunks []Chunk, vecs [][]float32) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM ragpipe.chunk WHERE document_id = $1`, docID); err != nil {
		return err
	}
	batch := &pgx.Batch{}
	for i, c := range chunks {
		batch.Queue(`
			WITH c AS (
				INSERT INTO ragpipe.chunk (document_id, chunk_no, content, embed_text, headings, page_from, page_to, token_count)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id)
			INSERT INTO ragpipe.chunk_embedding (chunk_id, profile_id, embedding) SELECT id, $9, $10 FROM c`,
			docID, i, c.Content, c.EmbedText, c.Headings, c.PageFrom, c.PageTo, c.Tokens, s.profileID, pgvector.NewVector(vecs[i]))
	}
	br := tx.SendBatch(ctx, batch)
	for range chunks {
		if _, err := br.Exec(); err != nil {
			br.Close()
			return fmt.Errorf("조각 저장 실패: %w", err)
		}
	}
	if err := br.Close(); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE ragpipe.document SET status = 'done', chunk_count = $2, error = NULL,
		updated_at = now(), finished_at = now() WHERE id = $1`, docID, len(chunks))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("처리 중 문서가 삭제됨")
	}
	return tx.Commit(ctx)
}

// Search 는 질문 벡터와 가까운 조각을 돌려준다. docID 가 0이 아니면 그 문서 안에서만 찾는다.
//   - 전체 검색: 임베딩 설정별 부분 인덱스(HNSW)를 탄다. 조건이 인덱스 조건과 같아서 결과가 걸러져 비는 일이 없다.
//   - 문서 한정 검색: 그 문서의 조각만 먼저 모아 전부 비교한다(조각 수가 적어 빠르고, 인덱스 뒤에서 걸러 결과가 비는 문제가 없다).
// pgvector 버전에 따라 달라지는 설정을 쓰지 않으므로 어느 버전에서나 같은 결과를 낸다.
func (s *Store) Search(ctx context.Context, q []float32, topK int, docID int64) ([]Hit, error) {
	// profile_id 는 DB에서 받은 정수라 그대로 써도 안전하고, 그래야 설정별 부분 인덱스를 탄다.
	sql := fmt.Sprintf(`
		SELECT d.id, d.file_name, c.chunk_no, 1 - (e.embedding <=> $1) AS score, c.headings, c.page_from, c.page_to, c.content
		FROM ragpipe.chunk_embedding e
		JOIN ragpipe.chunk c ON c.id = e.chunk_id
		JOIN ragpipe.document d ON d.id = c.document_id
		WHERE e.profile_id = %d
		ORDER BY e.embedding <=> $1 LIMIT $2`, s.profileID)
	args := []any{pgvector.NewVector(q), topK}
	if docID != 0 {
		sql = fmt.Sprintf(`
		WITH doc AS MATERIALIZED (
			SELECT c.chunk_no, c.headings, c.page_from, c.page_to, c.content, e.embedding
			FROM ragpipe.chunk c
			JOIN ragpipe.chunk_embedding e ON e.chunk_id = c.id AND e.profile_id = %d
			WHERE c.document_id = $3)
		SELECT d.id, d.file_name, doc.chunk_no, 1 - (doc.embedding <=> $1) AS score, doc.headings, doc.page_from, doc.page_to, doc.content
		FROM doc JOIN ragpipe.document d ON d.id = $3
		ORDER BY doc.embedding <=> $1 LIMIT $2`, s.profileID)
		args = append(args, docID)
	}
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := []Hit{}
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.DocumentID, &h.FileName, &h.ChunkNo, &h.Score, &h.Headings, &h.PageFrom, &h.PageTo, &h.Content); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// Counts 는 상태별 문서 수와 전체 조각 수를 돌려준다.
func (s *Store) Counts(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{"queued": 0, "parsing": 0, "embedding": 0, "done": 0, "failed": 0}
	rows, err := s.pool.Query(ctx, `SELECT status, count(*) FROM ragpipe.document GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n int64
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var chunks int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM ragpipe.chunk_embedding WHERE profile_id = $1`, s.profileID).Scan(&chunks); err != nil {
		return nil, err
	}
	out["chunks"] = chunks
	// 지금 임베딩 설정으로 아직 벡터가 없는 조각(모델을 바꾼 직후에 생긴다).
	var pending int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM ragpipe.chunk c JOIN ragpipe.document d ON d.id = c.document_id AND d.status = 'done'
		WHERE NOT EXISTS (SELECT 1 FROM ragpipe.chunk_embedding e WHERE e.chunk_id = c.id AND e.profile_id = $1)`, s.profileID).Scan(&pending); err != nil {
		return nil, err
	}
	out["chunks_waiting_embedding"] = pending
	return out, nil
}

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }
