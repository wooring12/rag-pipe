package chunk

import (
	"strings"
	"testing"
)

func para(n int, tag string) string { // 한글 약 n 토큰짜리 문단(문장 여러 개)
	var b strings.Builder
	for i := 0; EstTokens(b.String()) < n; i++ {
		b.WriteString(tag + " 항목의 점검 내용을 기록한다. ")
	}
	return strings.TrimSpace(b.String())
}

func TestSizeAndOverlap(t *testing.T) {
	var doc strings.Builder
	doc.WriteString("# 기준\n\n")
	for i := 0; i < 30; i++ {
		doc.WriteString(para(120, string(rune('가'+i))) + "\n\n")
	}
	chunks := Split(doc.String(), 512, 50)
	if len(chunks) < 5 {
		t.Fatalf("조각 수 %d", len(chunks))
	}
	for i, c := range chunks {
		if got := EstTokens(c.Content); got > 512+len(strings.Split(c.Content, "\n\n")) {
			t.Errorf("조각 %d 크기 %d > 512", i, got)
		}
		if i == 0 {
			continue
		}
		// 앞 조각의 끝 문장이 이 조각의 앞에 다시 나와야 한다.
		prev := chunks[i-1].Content
		tail := prev[strings.LastIndex(strings.TrimSuffix(prev, "."), ". ")+2:]
		if !strings.HasPrefix(c.Content, tail) && !strings.Contains(c.Content[:min(len(c.Content), 400)], tail) {
			t.Errorf("조각 %d 에 앞 조각 끝부분 없음: %q", i, tail)
		}
	}
}

func TestNoOverlapWhenZero(t *testing.T) {
	doc := para(400, "가") + "\n\n" + para(400, "나")
	chunks := Split(doc, 512, 0)
	if len(chunks) != 2 || strings.Contains(chunks[1].Content, "가 항목") {
		t.Fatalf("겹침 0 인데 겹침: %d", len(chunks))
	}
}

func TestLongSentenceHardCut(t *testing.T) {
	doc := strings.Repeat("가", 5000) // 구분 없는 긴 글
	for i, c := range Split(doc, 512, 50) {
		if got := EstTokens(c.Content); got > 512 {
			t.Errorf("조각 %d 크기 %d", i, got)
		}
	}
}

func TestHeadingPath(t *testing.T) {
	doc := "# 문서\n\n## 1. 전력\n\n" + para(300, "전력") + "\n\n" + para(300, "전력끝") + "\n\n## 2. 냉각\n\n" + para(100, "냉각")
	chunks := Split(doc, 512, 0)
	for _, c := range chunks {
		// 조각에 '냉각' 절이 섞였는데 제목 경로가 '1. 전력' 이면 잘못이다.
		if strings.Contains(c.Content, "## 2. 냉각") && len(c.Headings) > 0 && c.Headings[len(c.Headings)-1] == "1. 전력" {
			t.Errorf("섞인 조각의 제목 경로가 앞 절로 남음: %v", c.Headings)
		}
	}
	last := chunks[len(chunks)-1]
	if !strings.Contains(last.Content, "냉각 항목") {
		t.Fatalf("마지막 조각에 냉각 내용 없음")
	}
}

func TestHeadingPathAfterSizeSplit(t *testing.T) {
	// 한 절이 크기 때문에 둘로 나뉘면, 뒤 조각도 그 절의 제목 경로를 가져야 한다.
	doc := "# 문서\n\n## 1. 전력\n\n" + para(200, "가") + "\n\n" + para(200, "나") + "\n\n" + para(200, "다")
	chunks := Split(doc, 512, 50)
	if len(chunks) != 2 {
		t.Fatalf("조각 수 %d", len(chunks))
	}
	// 앞 조각은 두 제목 줄이 본문에 있으므로 경로가 비고, 임베딩 글은 제목 줄로 시작한다.
	if got := strings.Join(chunks[0].Headings, ">"); got != "" || !strings.HasPrefix(chunks[0].EmbedText, "# 문서") {
		t.Errorf("앞 조각 제목 경로 %q, 임베딩 글 %q", got, chunks[0].EmbedText[:20])
	}
	if got := strings.Join(chunks[1].Headings, ">"); got != "문서>1. 전력" {
		t.Errorf("뒤 조각 제목 경로 %q", got)
	}
}

func TestNoDuplicateTitleInEmbedText(t *testing.T) {
	doc := "# 전산실 운영 기준\n\n## 1. 전력\n\n" + para(100, "전력") + "\n\n## 2. 냉각\n\n" + para(450, "냉각") + "\n\n" + para(300, "냉각끝")
	for i, c := range Split(doc, 512, 50) {
		for _, h := range c.Headings {
			if strings.Count(c.EmbedText, h) > 1 && strings.Contains(c.Content, "# "+h) {
				t.Errorf("조각 %d: 제목 %q 가 임베딩 글에 두 번: %q", i, h, c.EmbedText[:min(len(c.EmbedText), 120)])
			}
		}
	}
	first := Split(doc, 512, 50)[0]
	if strings.HasPrefix(first.EmbedText, "전산실 운영 기준\n# 전산실 운영 기준") {
		t.Errorf("첫 조각 임베딩 글에 제목 중복: %q", first.EmbedText[:60])
	}
}

func TestNoDanglingHeading(t *testing.T) {
	// 제목 줄 바로 뒤에서 크기가 차면, 제목 줄은 본문과 함께 다음 조각으로 가야 한다.
	doc := "# 문서\n\n## 1. 전력\n\n" + para(100, "전력") + "\n\n## 2. 냉각\n\n" + para(450, "냉각")
	chunks := Split(doc, 512, 50)
	if len(chunks) != 2 {
		t.Fatalf("조각 수 %d", len(chunks))
	}
	if strings.Contains(chunks[0].Content, "## 2. 냉각") {
		t.Errorf("앞 조각 끝에 제목 줄만 남음")
	}
	if !strings.Contains(chunks[1].Content, "## 2. 냉각\n\n냉각 항목") {
		t.Errorf("뒤 조각에 제목 줄과 본문이 이어져 있지 않음: %q", chunks[1].Content[:80])
	}
	if got := strings.Join(chunks[1].Headings, ">"); got != "문서" {
		t.Errorf("뒤 조각 제목 경로 %q", got)
	}
}
