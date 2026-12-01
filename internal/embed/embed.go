// Package embed 는 OpenAI 호환 임베딩 서버(/v1/embeddings)를 호출한다.
// vLLM(노드포트의 Qwen)과 TEI(CPU의 BGE-M3) 모두 같은 형식이라 코드가 한 벌이다.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"ragpipe/internal/config"
)

// ErrUnavailable 은 임베딩 서버가 응답하지 않거나 과부하인 경우다(문서 잘못이 아님).
var ErrUnavailable = errors.New("임베딩 서버 사용 불가")

// ErrAuth 는 임베딩 서버가 키를 거부한 경우다(401·403). 문서 잘못이 아니므로 ErrUnavailable 의 한 종류다.
var ErrAuth = fmt.Errorf("%w: 임베딩 서버 인증 실패: 키 확인 필요", ErrUnavailable)

// ErrConfig 는 임베딩 설정(주소·모델 이름·차원)이 서버와 맞지 않는 경우다. 역시 문서 잘못이 아니다.
var ErrConfig = fmt.Errorf("%w: 임베딩 설정 오류", ErrUnavailable)

type Client struct {
	p    config.Profile
	key  string
	http *http.Client
}

func New(p config.Profile) *Client {
	key := ""
	if p.APIKeyEnv != "" {
		key = os.Getenv(p.APIKeyEnv)
	}
	return &Client{p: p, key: key, http: &http.Client{Timeout: time.Duration(p.TimeoutSec) * time.Second}}
}

type request struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type response struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

// Documents 는 문서 조각들을 벡터로 바꾼다. 설정의 batch_size 만큼 묶어 보낸다.
func (c *Client) Documents(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += c.p.BatchSize {
		end := min(start+c.p.BatchSize, len(texts))
		batch := make([]string, 0, end-start)
		for _, t := range texts[start:end] {
			batch = append(batch, c.p.DocPrefix+t)
		}
		vecs, err := c.call(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("조각 %d~%d 임베딩 실패: %w", start, end-1, err)
		}
		out = append(out, vecs...)
	}
	return out, nil
}

// Ready 는 임베딩 서버가 실제로 벡터를 내는지 확인한다.
// 상태 조회에서 부르므로 다시 시도하지 않고 한 번만 물어본다.
func (c *Client) Ready(ctx context.Context) error {
	body, _ := json.Marshal(request{Model: c.p.Model, Input: []string{"ready"}})
	_, _, err := c.once(ctx, strings.TrimRight(c.p.BaseURL, "/")+"/embeddings", body, 1)
	return err
}

// Query 는 검색 질문을 벡터로 바꾼다. 모델이 요구하면 질문용 앞머리를 붙인다.
func (c *Client) Query(ctx context.Context, q string) ([]float32, error) {
	vecs, err := c.call(ctx, []string{c.p.QueryPrefix + q})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// call 은 일시적 오류(연결 실패·429·5xx)일 때 세 번까지 다시 시도한다.
func (c *Client) call(ctx context.Context, inputs []string) ([][]float32, error) {
	body, _ := json.Marshal(request{Model: c.p.Model, Input: inputs})
	url := strings.TrimRight(c.p.BaseURL, "/") + "/embeddings"
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*2) * time.Second):
			}
		}
		vecs, retry, err := c.once(ctx, url, body, len(inputs))
		if err == nil {
			return vecs, nil
		}
		lastErr = err
		if !retry {
			return nil, lastErr
		}
	}
	return nil, fmt.Errorf("%w: %v", ErrUnavailable, lastErr)
}

func (c *Client) once(ctx context.Context, url string, body []byte, n int) (vecs [][]float32, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, true, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := string(raw)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			// 키가 틀림: 다시 보내도 같으므로 바로 돌려주되, 문서는 실패로 두지 않게 구분한다.
			return nil, false, fmt.Errorf("%w (응답 %d: %s)", ErrAuth, resp.StatusCode, msg)
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			return nil, false, fmt.Errorf("%w: 주소 또는 모델 이름 확인 필요 (응답 %d: %s)", ErrConfig, resp.StatusCode, msg)
		}
		retry = resp.StatusCode == 429 || resp.StatusCode >= 500
		return nil, retry, fmt.Errorf("임베딩 서버 응답 %d: %s", resp.StatusCode, msg)
	}
	var r response
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, false, fmt.Errorf("임베딩 응답 해석 실패: %w", err)
	}
	if len(r.Data) != n {
		return nil, false, fmt.Errorf("임베딩 개수 불일치: 보낸 %d, 받은 %d", n, len(r.Data))
	}
	vecs = make([][]float32, n)
	for _, d := range r.Data {
		if d.Index < 0 || d.Index >= n || vecs[d.Index] != nil {
			return nil, false, fmt.Errorf("임베딩 응답의 index %d 가 잘못됨", d.Index)
		}
		v, err := fit(d.Embedding, c.p.NativeDim)
		if err != nil {
			return nil, false, err
		}
		vecs[d.Index] = v
	}
	return vecs, false, nil
}

// fit 은 벡터를 저장 차원(1024)에 맞춘다.
// 차원이 더 큰 모델(Qwen 4096)은 앞부분만 남기고 길이를 1로 다시 맞춘다.
func fit(v []float32, nativeDim int) ([]float32, error) {
	if len(v) != nativeDim {
		return nil, fmt.Errorf("%w: 벡터 차원 %d 가 설정의 native_dim %d 와 다름", ErrConfig, len(v), nativeDim)
	}
	v = v[:config.VectorDim]
	var sum float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return nil, fmt.Errorf("벡터에 숫자가 아닌 값이 있음")
		}
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return nil, fmt.Errorf("벡터가 모두 0")
	}
	norm := float32(math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x / norm
	}
	return out, nil
}
