// Package chunk 는 뽑아 낸 글을 검색 단위 조각으로 나눈다.
// 제목 → 문단 → 문장 순으로 경계를 잡고, 조각마다 속한 제목 경로와 쪽 범위를 붙인다.
package chunk

import (
	"regexp"
	"strings"

	"ragpipe/internal/store"
)

// EstTokens 는 토큰 수를 어림한다(토크나이저 없이 빠르게 계산).
// 한글·한자·가나는 글자당 0.75, 그 밖은 0.28 로 넉넉하게 잡아 실제 토큰 수를 넘지 않게 한다.
func EstTokens(s string) int {
	var wide, narrow int
	for _, r := range s {
		if r >= 0x1100 {
			wide++
		} else {
			narrow++
		}
	}
	return (wide*75 + narrow*28 + 99) / 100
}

var (
	headingRe = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*$`)
	paraRe    = regexp.MustCompile(`\n[ \t]*\n+`)
	// 문장 끝: 마침표류 뒤 공백, 또는 줄바꿈.
	sentRe = regexp.MustCompile(`([.!?。！？][ \t]+|\n)`)
)

type builder struct {
	max     int
	overlap int
	out     []store.Chunk

	// 지금 만들고 있는 조각
	parts     []string
	partTok   []int    // parts 각각의 토큰 어림값
	partPage  []int    // parts 각각의 쪽 번호
	partTitle []string // parts 가 제목 줄이면 그 제목 글, 아니면 ""
	tokens    int
	body      int      // 제목 줄을 뺀 본문 크기(제목만 모인 상태인지 구분용)
	headings  []string // 조각의 제목 경로
}

func (b *builder) push(text string, tok, page int, title string) {
	b.parts = append(b.parts, text)
	b.partTok = append(b.partTok, tok)
	b.partPage = append(b.partPage, page)
	b.partTitle = append(b.partTitle, title)
	b.tokens += tok
	if title == "" {
		b.body += tok
	}
}

func (b *builder) reset() {
	b.parts, b.partTok, b.partPage, b.partTitle, b.tokens, b.body = nil, nil, nil, nil, 0, 0
}

func (b *builder) flush() {
	if len(b.parts) == 0 {
		return
	}
	content := strings.TrimSpace(strings.Join(b.parts, "\n\n"))
	// 제목 경로에는 본문에 없는 상위 제목만 남긴다(본문에 제목 줄로 이미 있으면 같은 글이 두 번 들어간다).
	path := []string{}
	for _, h := range b.headings {
		dup := false
		for _, t := range b.partTitle {
			dup = dup || t == h
		}
		if !dup {
			path = append(path, h)
		}
	}
	c := store.Chunk{Content: content, EmbedText: content, Headings: path, Tokens: b.tokens}
	if len(path) > 0 {
		// 제목 경로를 앞에 붙여 임베딩하면 짧은 조각도 문맥을 잃지 않는다.
		c.EmbedText = strings.Join(path, " > ") + "\n" + content
	}
	if from, to := b.partPage[0], b.partPage[len(b.partPage)-1]; from > 0 {
		c.PageFrom, c.PageTo = &from, &to
	}
	b.out = append(b.out, c)
	b.reset()
}

// flushOverlap 은 크기가 차서 조각을 끊을 때 쓴다. next 는 바로 뒤에 붙을 글의 크기다.
//   - 조각 끝에 제목 줄만 남아 있으면(뒤따를 본문이 다음 조각으로 넘어가는 경우) 그 제목 줄은 다음 조각으로 옮긴다.
//   - 끊긴 조각의 끝부분(겹침 크기 이내)을 다음 조각 앞에 다시 넣어, 경계에 걸친 내용이 잘리지 않게 한다.
//     끝부분은 문단 단위로 먼저 고르고, 문단 하나가 겹침 크기보다 크면 그 문단의 끝 문장들만 가져온다.
func (b *builder) flushOverlap(next int) {
	parts, toks, pages, titles := b.parts, b.partTok, b.partPage, b.partTitle
	// 1) 끝에 붙은 제목 줄 떼어 내기(본문이 하나도 없는 조각이면 떼지 않는다).
	cut := len(parts)
	for cut > 0 && titles[cut-1] != "" {
		cut--
	}
	if cut == 0 {
		cut = len(parts)
	}
	moved := 0 // 옮기는 제목 줄 크기
	for i := cut; i < len(parts); i++ {
		moved += toks[i]
	}
	b.parts, b.partTok, b.partPage, b.partTitle = parts[:cut], toks[:cut], pages[:cut], titles[:cut]
	b.flush()

	// 2) 겹침: 떼어 낸 제목 줄 앞의 본문에서 고른다.
	budget := min(b.overlap, b.max-next-moved-1) // 1 은 이어 붙일 때 들어가는 빈 줄 몫
	if budget > 0 {
		start, sum := cut, 0
		for i := cut - 1; i > 0; i-- { // 조각 전체를 되풀이하지 않도록 첫 부분은 남긴다
			if sum+toks[i] > budget {
				break
			}
			sum += toks[i]
			start = i
		}
		// 통째로 못 가져온 바로 앞 문단에서, 남은 겹침 크기만큼 끝 문장을 가져온다(제목 줄은 자르지 않는다).
		if prev := start - 1; titles[prev] == "" {
			if frag := tailSentences(parts[prev], budget-sum); frag != "" && frag != parts[prev] {
				b.push(frag, EstTokens(frag), pages[prev], "")
			}
		}
		for i := start; i < cut; i++ {
			b.push(parts[i], toks[i], pages[i], titles[i])
		}
	}
	// 3) 옮기는 제목 줄.
	for i := cut; i < len(parts); i++ {
		b.push(parts[i], toks[i], pages[i], titles[i])
	}
}

// add 는 글 한 덩이를 지금 조각에 붙인다. stack 은 이 글이 속한 제목 경로, title 은 제목 줄일 때 그 제목 글이다.
func (b *builder) add(text string, page int, stack []string, title string) {
	t := EstTokens(text)
	if b.tokens > 0 && b.tokens+t > b.max {
		b.flushOverlap(t)
		// 크기 때문에 새로 시작한 조각의 제목 경로는 새로 붙는 글 기준으로 잡는다
		// (앞에 겹쳐 넣은 끝부분도 같은 절이거나 바로 앞 절이다).
		b.headings = append([]string{}, stack...)
	}
	if len(b.parts) == 0 {
		b.headings = append([]string{}, stack...)
	}
	b.push(text, t, page, title)
}

// tailSentences 는 글의 끝에서부터 budget(토큰 어림값) 안에 들어가는 문장들을 돌려준다.
// 문장 하나도 안 들어가면, 낱말 경계에 맞춰 끝부분을 잘라 돌려준다.
func tailSentences(text string, budget int) string {
	if budget <= 0 {
		return ""
	}
	sentences := sentences(text)
	start, sum := len(sentences), 0
	for i := len(sentences) - 1; i >= 0; i-- {
		t := EstTokens(sentences[i])
		if sum+t > budget {
			break
		}
		sum += t
		start = i
	}
	if start < len(sentences) {
		return strings.TrimSpace(strings.Join(sentences[start:], ""))
	}
	// 마지막 문장이 겹침 크기보다 길다: 끝에서부터 글자를 세어 자르고, 잘린 낱말은 버린다.
	runes := []rune(sentences[len(sentences)-1])
	tok100, cut := 0, len(runes)
	for i := len(runes) - 1; i >= 0; i-- {
		if runes[i] >= 0x1100 {
			tok100 += 75
		} else {
			tok100 += 28
		}
		if tok100 > budget*100 {
			break
		}
		cut = i
	}
	frag := string(runes[cut:])
	if cut > 0 && cut < len(runes) {
		if i := strings.IndexAny(frag, " \t\n"); i >= 0 {
			frag = frag[i+1:]
		}
	}
	return strings.TrimSpace(frag)
}

// sentences 는 글을 문장(끝의 공백·줄바꿈 포함)으로 나눈다. 이어 붙이면 원문과 같다.
func sentences(text string) []string {
	var out []string
	last := 0
	for _, loc := range sentRe.FindAllStringIndex(text, -1) {
		out = append(out, text[last:loc[1]])
		last = loc[1]
	}
	if last < len(text) {
		out = append(out, text[last:])
	}
	return out
}

// Split 은 글을 최대 maxTokens(어림) 크기의 조각으로 나눈다.
// overlap 은 크기 때문에 끊긴 이웃 조각끼리 겹치는 양이다(제목에서 끊길 때는 겹치지 않는다).
func Split(doc string, maxTokens, overlap int) []store.Chunk {
	b := &builder{max: maxTokens, overlap: overlap}
	var stack []string // 현재 제목 경로(1단계, 2단계, …)
	for _, seg := range []struct {
		Page int
		Text string
	}{{0, doc}} {
		text := strings.ReplaceAll(seg.Text, "\r\n", "\n")
		for _, para := range paraRe.Split(text, -1) {
			para = strings.TrimSpace(para)
			if para == "" {
				continue
			}
			first, rest, _ := strings.Cut(para, "\n")
			if m := headingRe.FindStringSubmatch(first); m != nil {
				level := len(m[1])
				// 새 제목이 나오면, 지금 조각이 어느 정도 찼을 때 끊는다(작은 절은 이어 붙인다).
				if b.tokens >= b.max/4 {
					b.flush()
				}
				if level-1 < len(stack) {
					stack = stack[:level-1]
				}
				parent := append([]string{}, stack...)
				stack = append(stack, m[2])
				// 이어 붙이는 경우의 제목 경로:
				//  - 지금까지 제목 줄만 모였으면(본문 없음) 새 제목의 상위 경로로 바꾼다.
				//  - 본문이 있으면 두 절이 섞이므로, 두 절이 함께 속한 상위 제목까지만 남긴다.
				if len(b.parts) > 0 {
					if b.body == 0 {
						b.headings = append([]string{}, parent...)
					} else {
						n := 0
						for n < len(b.headings) && n < len(parent) && b.headings[n] == parent[n] {
							n++
						}
						b.headings = b.headings[:n]
					}
				}
				// 제목 줄은 내용에 남기되, 조각의 제목 경로에는 상위 제목만 둔다(중복 방지).
				b.add(first, seg.Page, parent, m[2])
				if strings.TrimSpace(rest) == "" {
					continue
				}
				para = strings.TrimSpace(rest)
			}
			// 문단 하나의 크기 한도: 겹침이 들어갈 자리를 남긴다.
			limit := b.max - b.overlap
			if EstTokens(para) <= limit {
				b.add(para, seg.Page, stack, "")
				continue
			}
			// 한 문단이 너무 길면 문장 단위로, 그래도 길면 글자 수로 자른다.
			for _, piece := range splitLong(para, limit) {
				b.add(piece, seg.Page, stack, "")
			}
		}
	}
	b.flush()
	return b.out
}

func splitLong(para string, max int) []string {
	sentences := sentences(para)
	var out []string
	var cur strings.Builder
	curTok := 0
	emit := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
		curTok = 0
	}
	for _, s := range sentences {
		t := EstTokens(s)
		if t > max {
			emit()
			out = append(out, hardCut(s, max)...)
			continue
		}
		if curTok+t > max {
			emit()
		}
		cur.WriteString(s)
		curTok += t
	}
	emit()
	return out
}

// hardCut 은 문장 구분이 없는 긴 글을 글자 수 기준으로 자른다.
func hardCut(s string, max int) []string {
	var out []string
	runes := []rune(s)
	start, tok100 := 0, 0
	for i, r := range runes {
		w := 28
		if r >= 0x1100 {
			w = 75
		}
		if tok100+w > max*100 && i > start { // 이 글자를 넣으면 한도를 넘는다: 앞에서 끊는다
			if t := strings.TrimSpace(string(runes[start:i])); t != "" {
				out = append(out, t)
			}
			start, tok100 = i, 0
		}
		tok100 += w
	}
	if start < len(runes) {
		if t := strings.TrimSpace(string(runes[start:])); t != "" {
			out = append(out, t)
		}
	}
	return out
}
