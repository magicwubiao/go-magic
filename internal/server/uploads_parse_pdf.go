package server

// PDF 文本抽取：用纯 Go 的 ledongthuc/pdf 读内容流，再按坐标把文字重排成
// 「行」——库自带的 GetPlainText 只按内容流顺序拼接，双栏/表格会串行。
// 本文件按 Y 聚类成行、行内按 X 排序，并按字符间距插入空格/制表符，
// 尽量保留版面结构。扫描件（无文字层）与加密/损坏文件返回明确提示，
// 让模型知道为什么读不到内容，而不是继续在磁盘上瞎找。

import (
	"bytes"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/ledongthuc/pdf"
)

const pdfMaxPages = 50 // 最多抽取的页数，避免长报告把上下文撑爆

// parsePDFAttachment 是 PDF 附件的入口：总能给出「文本或可操作的提示」。
func parsePDFAttachment(data []byte) (string, bool) {
	head := data
	if len(head) > 1024 {
		head = head[:1024]
	}
	if !bytes.Contains(head, []byte("%PDF-")) {
		return "", false // 不是 PDF，交给调用方的二进制回落
	}
	text, pages, err := extractPDFText(data)
	if err != nil {
		return "PDF 解析失败（文件可能已加密、损坏或结构不完整），无法直接抽取文本。请让用户提供未加密的文字版 PDF、原始可编辑文档，或将页面截图发来识别。", true
	}
	text = strings.TrimSpace(text)
	if text == "" {
		if pages > 0 {
			return fmt.Sprintf("PDF 共 %d 页，但未抽取到文本——可能是扫描件/图片型 PDF（文字以图片形式存在）。如需内容，请让用户提供文字版 PDF、原始文档，或把页面截图发来识别。", pages), true
		}
		return "PDF 中未抽取到文本（可能是扫描件/图片型 PDF）。如需内容，请让用户提供文字版或页面截图。", true
	}
	if pages > pdfMaxPages {
		text = fmt.Sprintf("（PDF 共 %d 页，以下为前 %d 页的文本）\n\n%s", pages, pdfMaxPages, text)
	}
	return capOfficeText(text), true
}

// extractPDFText 抽取 PDF 正文文本（带页码小标题）。返回总页数。
func extractPDFText(data []byte) (text string, pages int, err error) {
	defer func() {
		if r := recover(); r != nil {
			text, err = "", fmt.Errorf("malformed pdf: %v", r)
		}
	}()
	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", 0, err
	}
	pages = reader.NumPage()
	if pages <= 0 {
		return "", 0, fmt.Errorf("no pages")
	}

	limit := pages
	if limit > pdfMaxPages {
		limit = pdfMaxPages
	}
	var out bytes.Buffer
	truncated := false
	for i := 1; i <= limit; i++ {
		if out.Len() >= officeMaxOutBytes {
			truncated = true
			break
		}
		if pageText := strings.TrimSpace(pdfPageText(reader, i)); pageText != "" {
			fmt.Fprintf(&out, "## 第 %d 页\n%s\n\n", i, pageText)
		}
	}
	res := strings.TrimSpace(out.String())
	if truncated || (pages > pdfMaxPages && res != "") {
		res += "\n\n…(内容过长或页数过多，已截断)"
	}
	return res, pages, nil
}

// pdfPageText 抽取单页文本。单页解析 panic 只影响这一页。
func pdfPageText(r *pdf.Reader, pageNum int) (text string) {
	defer func() {
		if rec := recover(); rec != nil {
			text = ""
		}
	}()
	p := r.Page(pageNum)
	if p.V.IsNull() {
		return ""
	}
	content := p.Content()
	if len(content.Text) > 0 {
		if s := layoutPDFText(content.Text); strings.TrimSpace(s) != "" {
			return s
		}
	}
	// 部分生成器把文字放在 Form XObject 中，Content() 拿不到时退回库的
	// 顺序纯文本抽取（会丢失坐标，聊胜于无）。
	plain, err := p.GetPlainText(nil)
	if err != nil {
		return ""
	}
	return tidyOfficeText(sanitizePDFRunes(plain))
}

// pdfLineItem 是排版用的文本片段。
type pdfLineItem struct {
	x, y, w, size float64
	s             string
}

// layoutPDFText 按坐标把片段重排为行：Y 相近归为同一行，行内按 X 升序，
// 间距过大时补空格/制表符（表格列），并去掉同位置的重影重复。
func layoutPDFText(src []pdf.Text) string {
	items := make([]pdfLineItem, 0, len(src))
	for _, it := range src {
		// 库在 TJ 结束时补一个 S="\n" 的伪片段，不是真实文字
		if it.S == "\n" || it.S == "\r" {
			continue
		}
		s := sanitizePDFRunes(it.S)
		s = strings.ReplaceAll(s, "\n", " ")
		s = strings.ReplaceAll(s, "\r", " ")
		if s == "" {
			continue
		}
		fs := math.Abs(it.FontSize)
		if !(fs > 0) || math.IsInf(fs, 0) {
			fs = 10
		}
		x, y, w := it.X, it.Y, it.W
		if math.IsNaN(x) || math.IsInf(x, 0) {
			x = 0
		}
		if math.IsNaN(y) || math.IsInf(y, 0) {
			y = 0
		}
		// 保留原始 W（0 表示字体缺宽度信息），去重逻辑靠它区分「同位置重影」
		// 与「无宽度信息导致字形重叠」；估算宽度在拼行时再做。
		if !(w > 0) || math.IsNaN(w) || math.IsInf(w, 0) {
			w = 0
		}
		items = append(items, pdfLineItem{x: x, y: y, w: w, size: fs, s: s})
	}
	if len(items) == 0 {
		return ""
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].y != items[j].y {
			return items[i].y > items[j].y // PDF 的 Y 向上增大：从上到下
		}
		return items[i].x < items[j].x
	})

	var out strings.Builder
	var line []pdfLineItem
	lineY, lineTol := 0.0, 2.0

	flush := func() {
		if len(line) == 0 {
			return
		}
		sort.SliceStable(line, func(i, j int) bool { return line[i].x < line[j].x })
		var b strings.Builder
		var last *pdfLineItem
		for i := range line {
			it := &line[i]
			if last != nil {
				// 同位置重影：只对带宽度信息的完整片段去重。字形级片段
				// （W=0，例如字体缺 /Widths 时所有字都停在同一 X）不能去重，
				// 否则 "Appendix" 里的连续 "pp" 会被吞掉。
				if it.s == last.s && math.Abs(it.x-last.x) < 0.01 && last.w > 0 {
					continue
				}
				sep := ""
				// 空格字形本身已提供间隔，不再额外补
				if it.s != " " && last.s != " " {
					// 字体缺 /Widths 时库给的 W=0，需要按字形估算占位宽度，
					// 否则整段字距都会被误判成词间空格。
					adv := last.w
					if adv <= 0 {
						adv = estimatePDFWidth(last.s, last.size)
					}
					gap := it.x - (last.x + adv)
					fs := it.size
					if fs <= 0 {
						fs = 10
					}
					switch {
					case gap > 3*fs:
						sep = "\t"
					case gap > 0.9*fs:
						sep = "  "
					case gap > 0.22*fs:
						sep = " "
					}
					if sep == " " && endsCJK(last.s) && startsCJK(it.s) {
						sep = "" // 中文之间的轻微字距不算空格
					}
				}
				b.WriteString(sep)
			}
			b.WriteString(it.s)
			last = it
		}
		if s := strings.TrimRight(b.String(), " \t"); strings.TrimSpace(s) != "" {
			out.WriteString(s)
			out.WriteString("\n")
		}
		line = line[:0]
	}

	for _, it := range items {
		if len(line) == 0 {
			line = append(line, it)
			lineY = it.y
			lineTol = math.Max(2.0, 0.45*it.size)
			continue
		}
		if math.Abs(it.y-lineY) <= lineTol {
			line = append(line, it)
			continue
		}
		flush()
		line = append(line, it)
		lineY = it.y
		lineTol = math.Max(2.0, 0.45*it.size)
	}
	flush()
	return tidyOfficeText(out.String())
}

// estimatePDFWidth 在字体宽度信息缺失时按字形估算占位宽度。按常见无衬线
// 字体（Helvetica/Arial）的每字 em 系数分档，误差远小于把所有字都当半角
// 的粗暴估计——后者会在 D/m/w 等宽字符后凭空多出空格。
func estimatePDFWidth(s string, fs float64) float64 {
	w := 0.0
	for _, r := range s {
		w += pdfGlyphEm(r)
	}
	if w <= 0 {
		return fs
	}
	return w * fs
}

// pdfGlyphEm 返回单个字符的近似宽度系数（相对 em）。
func pdfGlyphEm(r rune) float64 {
	switch {
	case r == ' ' || r == '\u00A0':
		return 0.28
	case r >= 0x2E80: // CJK 与全角
		return 1.0
	case r >= '0' && r <= '9':
		return 0.56
	case r >= 'A' && r <= 'Z':
		switch r {
		case 'I':
			return 0.28
		case 'M':
			return 0.83
		case 'W':
			return 0.94
		case 'J':
			return 0.5
		default:
			return 0.67
		}
	case r >= 'a' && r <= 'z':
		switch r {
		case 'i', 'l', 'j':
			return 0.23
		case 'f', 't', 'r':
			return 0.33
		case 'm', 'w':
			return 0.8
		default:
			return 0.52
		}
	case r == '.' || r == ',' || r == ':' || r == ';' || r == '!' || r == '|' ||
		r == '\'' || r == '[' || r == ']' || r == '(' || r == ')':
		return 0.3
	case r == '-' || r == '/':
		return 0.33
	default:
		return 0.55
	}
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) ||
		(r >= 0x3000 && r <= 0x303F) || (r >= 0xFF00 && r <= 0xFFEF)
}

func startsCJK(s string) bool {
	for _, r := range s {
		return isCJKRune(r)
	}
	return false
}

func endsCJK(s string) bool {
	var last rune
	seen := false
	for _, r := range s {
		last, seen = r, true
	}
	return seen && isCJKRune(last)
}

// sanitizePDFRunes 去掉不可见控制字符，统一空白类字符，保留可读文本。
func sanitizePDFRunes(s string) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\uFEFF':
			continue
		case r == '\u00A0':
			b.WriteByte(' ')
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteRune(r)
		case r == unicode.ReplacementChar:
			continue
		case r < 0x20 || (r >= 0x7F && r <= 0x9F):
			b.WriteByte(' ')
		case !unicode.IsPrint(r) && !isCJKRune(r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
