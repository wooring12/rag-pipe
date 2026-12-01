-- rag-pipe 기본 스키마
-- 문서 원본 정보 → 조각(원문) → 조각별 벡터(임베딩 설정별) 로 나눈다.
-- 조각 원문과 벡터를 분리해 두면 임베딩 모델을 바꿀 때 글 추출을 다시 하지 않아도 된다.

CREATE EXTENSION IF NOT EXISTS vector;
CREATE SCHEMA IF NOT EXISTS ragpipe;

-- 임베딩 설정(모델) 목록. 서버가 시작할 때 설정 파일 값을 등록한다.
CREATE TABLE ragpipe.embed_profile (
    id          smallint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name        text        NOT NULL UNIQUE,
    model       text        NOT NULL,
    dim         int         NOT NULL CHECK (dim = 1024),   -- 벡터 컬럼이 1024차원 고정
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 문서 한 건. status 가 작업 대기열 역할도 한다.
CREATE TABLE ragpipe.document (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    file_name     text        NOT NULL,
    content_sha256 char(64)   NOT NULL UNIQUE,              -- 같은 파일 중복 적재 방지
    size_bytes    bigint      NOT NULL CHECK (size_bytes >= 0),
    stored_path   text        NOT NULL,                     -- 원본 파일 보관 위치
    status        text        NOT NULL DEFAULT 'queued'
                  CHECK (status IN ('queued','parsing','embedding','done','failed')),
    error         text,
    attempts      int         NOT NULL DEFAULT 0,
    chunk_count   int         NOT NULL DEFAULT 0,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    finished_at   timestamptz
);
CREATE INDEX document_queue_idx ON ragpipe.document (id) WHERE status = 'queued';

-- 문서에서 잘라 낸 조각 원문.
CREATE TABLE ragpipe.chunk (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    document_id  bigint NOT NULL REFERENCES ragpipe.document(id) ON DELETE CASCADE,
    chunk_no     int    NOT NULL CHECK (chunk_no >= 0),
    content      text   NOT NULL,                           -- 검색 결과로 돌려주는 원문
    embed_text   text   NOT NULL,                           -- 임베딩에 넣은 글(제목 경로 포함)
    headings     text[] NOT NULL DEFAULT '{}',
    page_from    int,
    page_to      int,
    token_count  int,
    UNIQUE (document_id, chunk_no)
);

-- 조각별 벡터. 임베딩 설정마다 한 행.
CREATE TABLE ragpipe.chunk_embedding (
    chunk_id    bigint   NOT NULL REFERENCES ragpipe.chunk(id) ON DELETE CASCADE,
    profile_id  smallint NOT NULL REFERENCES ragpipe.embed_profile(id),
    embedding   vector(1024) NOT NULL,
    PRIMARY KEY (chunk_id, profile_id)
);
-- 벡터 인덱스는 설정별 부분 인덱스로 서버가 등록 시점에 만든다
-- (서로 다른 모델의 벡터가 한 인덱스에 섞이지 않게).
