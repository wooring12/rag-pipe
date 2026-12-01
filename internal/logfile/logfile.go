// Package logfile 은 기록 파일이 끝없이 커지지 않게 한다.
//   - Writer: 크기가 한도를 넘으면 파일을 .1, .2 … 로 밀고 새 파일에 이어 쓰는 io.Writer.
//   - RotateIfLarge: 다른 프로그램이 쓰는 기록 파일을, 그 프로그램이 꺼져 있을 때 한 번 밀어 둔다.
//   - Throttle: 같은 원인의 경고가 되풀이될 때 처음 한 번과 일정 시간에 한 번만 남기게 한다.
// 외부 라이브러리 없이 표준 라이브러리만 쓴다.
package logfile

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// Writer 는 크기 기준으로 파일을 나누는 기록 파일이다. 여러 흐름에서 동시에 써도 된다.
type Writer struct {
	mu   sync.Mutex
	path string
	max  int64 // 파일 하나의 최대 크기(바이트). 0 이하면 나누지 않는다.
	keep int   // 남겨 둘 묵은 파일 수(.1 ~ .keep)
	f    *os.File
	size int64
}

// Open 은 path 에 이어 쓰는 Writer 를 연다. 묵은 파일은 path.1(가장 최근) ~ path.keep 이다.
func Open(path string, maxBytes int64, keep int) (*Writer, error) {
	w := &Writer{path: path, max: maxBytes, keep: keep}
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Writer) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.f, w.size = f, st.Size()
	return nil
}

// Write 는 한 번에 받은 글(기록 한 줄)을 쪼개지 않는다. 넣으면 한도를 넘을 때 먼저 파일을 민다.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		if err := w.open(); err != nil {
			return 0, err
		}
	}
	if w.max > 0 && w.size > 0 && w.size+int64(len(p)) > w.max {
		w.rotate()
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// rotate 는 지금 파일을 .1 로 밀고 새 파일을 연다.
// 밀기에 실패해도(다른 프로그램이 파일을 잡고 있는 경우 등) 기록은 잃지 않게 원래 파일에 이어 쓴다.
func (w *Writer) rotate() {
	w.f.Close()
	w.f = nil
	if err := shift(w.path, w.keep); err != nil {
		fmt.Fprintf(os.Stderr, "기록 파일 나누기 실패(%s): %v\n", w.path, err)
	}
	if err := w.open(); err != nil {
		fmt.Fprintf(os.Stderr, "기록 파일 다시 열기 실패(%s): %v\n", w.path, err)
	}
}

func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// shift 는 path.(keep-1) → path.keep, …, path → path.1 로 민다. keep 이 0 이면 path 를 지운다.
func shift(path string, keep int) error {
	if keep <= 0 {
		return os.Remove(path)
	}
	os.Remove(fmt.Sprintf("%s.%d", path, keep))
	for i := keep - 1; i >= 1; i-- {
		from := fmt.Sprintf("%s.%d", path, i)
		if _, err := os.Stat(from); err == nil {
			if err := os.Rename(from, fmt.Sprintf("%s.%d", path, i+1)); err != nil {
				return err
			}
		}
	}
	return os.Rename(path, path+".1")
}

// RotateIfLarge 는 path 가 maxBytes 를 넘으면 묵은 파일로 민다.
// 그 파일을 쓰는 프로그램이 꺼져 있을 때만 불러야 한다. 밀었으면 true.
func RotateIfLarge(path string, maxBytes int64, keep int) (bool, error) {
	st, err := os.Stat(path)
	if err != nil || maxBytes <= 0 || st.Size() <= maxBytes {
		return false, nil
	}
	return true, shift(path, keep)
}

// Throttle 은 같은 원인(key)의 기록을 처음 한 번과 그 뒤 every 에 한 번만 허용한다.
type Throttle struct {
	mu    sync.Mutex
	every time.Duration
	now   func() time.Time
	seen  map[string]*seen
}

type seen struct {
	last    time.Time
	skipped int
}

func NewThrottle(every time.Duration) *Throttle {
	return &Throttle{every: every, now: time.Now, seen: map[string]*seen{}}
}

// Allow 는 지금 기록해도 되는지 알려 준다. skipped 는 지난번 기록 뒤로 건너뛴 횟수다.
func (t *Throttle) Allow(key string) (ok bool, skipped int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.seen[key]
	now := t.now()
	if s == nil {
		t.seen[key] = &seen{last: now}
		return true, 0
	}
	if now.Sub(s.last) < t.every {
		s.skipped++
		return false, s.skipped
	}
	skipped = s.skipped
	s.last, s.skipped = now, 0
	return true, skipped
}

// Clear 는 원인이 사라졌을 때 부른다. 다음에 같은 원인이 생기면 바로 기록된다.
// 그 원인이 기록된 적이 있었으면 true 를 돌려준다("정상화" 기록을 남길지 판단용).
func (t *Throttle) Clear(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, had := t.seen[key]
	delete(t.seen, key)
	return had
}
