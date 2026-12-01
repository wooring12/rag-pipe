package logfile

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return string(b)
}

func TestRotateBySizeAndKeep(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	w, err := Open(p, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	line := func(c string) []byte { return []byte(strings.Repeat(c, 39) + "\n") } // 40바이트
	for _, c := range []string{"1", "2", "3", "4", "5", "6", "7"} {
		if n, err := w.Write(line(c)); n != 40 || err != nil {
			t.Fatalf("쓰기 %d %v", n, err)
		}
	}
	w.Close()
	// 100바이트 한도에 40바이트 줄: 파일마다 2줄. 7줄이면 지금 파일 1줄(7), .1 = 5·6, .2 = 3·4, 1·2 는 버려짐.
	if got := read(t, p); got != string(line("7")) {
		t.Errorf("지금 파일: %q", got)
	}
	if got := read(t, p+".1"); got != string(line("5"))+string(line("6")) {
		t.Errorf(".1: %q", got)
	}
	if got := read(t, p+".2"); got != string(line("3"))+string(line("4")) {
		t.Errorf(".2: %q", got)
	}
	if _, err := os.Stat(p + ".3"); err == nil {
		t.Errorf("남길 개수(2)를 넘는 .3 이 있음")
	}
}

func TestAppendToExistingAndNoSplitInsideWrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	os.WriteFile(p, bytes.Repeat([]byte("x"), 90), 0o640)
	w, _ := Open(p, 100, 3)
	big := bytes.Repeat([]byte("y"), 250) // 한도보다 큰 한 줄도 쪼개지 않는다
	w.Write(big)
	w.Close()
	if got := read(t, p); got != string(big) {
		t.Errorf("큰 줄이 쪼개짐: %d바이트", len(got))
	}
	if got := read(t, p+".1"); len(got) != 90 {
		t.Errorf("기존 내용이 .1 로 가지 않음: %d", len(got))
	}
}

func TestNoLimitNeverRotates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	w, _ := Open(p, 0, 3)
	for i := 0; i < 50; i++ {
		w.Write(bytes.Repeat([]byte("z"), 100))
	}
	w.Close()
	if st, _ := os.Stat(p); st.Size() != 5000 {
		t.Errorf("크기 %d", st.Size())
	}
	if _, err := os.Stat(p + ".1"); err == nil {
		t.Errorf("한도가 없는데 나뉨")
	}
}

func TestConcurrentWritesKeepWholeLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	w, _ := Open(p, 2000, 50)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				w.Write([]byte(strings.Repeat(string(rune('a'+g)), 49) + "\n"))
			}
		}(g)
	}
	wg.Wait()
	w.Close()
	total := 0
	files, _ := filepath.Glob(p + "*")
	for _, f := range files {
		for _, l := range strings.Split(strings.TrimSuffix(read(t, f), "\n"), "\n") {
			if len(l) != 49 || strings.Trim(l, l[:1]) != "" {
				t.Fatalf("%s 에 깨진 줄: %q", f, l)
			}
			total++
		}
		if st, _ := os.Stat(f); st.Size() > 2000 {
			t.Errorf("%s 크기 %d > 2000", f, st.Size())
		}
	}
	if total != 1600 {
		t.Errorf("줄 수 %d (1600 이어야 함)", total)
	}
}

func TestRotateIfLarge(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pg.log")
	if ok, err := RotateIfLarge(p, 10, 1); ok || err != nil {
		t.Errorf("없는 파일: %v %v", ok, err)
	}
	os.WriteFile(p, []byte("small"), 0o640)
	if ok, _ := RotateIfLarge(p, 10, 1); ok {
		t.Errorf("작은 파일을 밀었음")
	}
	os.WriteFile(p+".1", []byte("old"), 0o640)
	os.WriteFile(p, bytes.Repeat([]byte("b"), 11), 0o640)
	if ok, err := RotateIfLarge(p, 10, 1); !ok || err != nil {
		t.Fatalf("큰 파일을 밀지 않음: %v %v", ok, err)
	}
	if _, err := os.Stat(p); err == nil {
		t.Errorf("원래 파일이 남아 있음")
	}
	if got := read(t, p+".1"); len(got) != 11 {
		t.Errorf(".1 이 새 내용이 아님: %q", got)
	}
}

func TestThrottle(t *testing.T) {
	now := time.Unix(0, 0)
	th := NewThrottle(10 * time.Minute)
	th.now = func() time.Time { return now }
	if ok, _ := th.Allow("auth"); !ok {
		t.Fatal("처음은 허용")
	}
	for i := 1; i <= 5; i++ {
		now = now.Add(30 * time.Second)
		if ok, n := th.Allow("auth"); ok || n != i {
			t.Fatalf("10분 안의 되풀이는 막아야 함: %v %d", ok, n)
		}
	}
	if ok, _ := th.Allow("down"); !ok {
		t.Fatal("다른 원인은 따로 센다")
	}
	now = now.Add(10 * time.Minute)
	if ok, n := th.Allow("auth"); !ok || n != 5 {
		t.Fatalf("10분 뒤에는 허용하고 건너뛴 횟수를 알려야 함: %v %d", ok, n)
	}
	if !th.Clear("auth") || th.Clear("auth") {
		t.Fatal("Clear 는 기록이 있던 원인에만 true")
	}
	if ok, _ := th.Allow("auth"); !ok {
		t.Fatal("원인이 사라졌다 다시 생기면 바로 허용")
	}
}
