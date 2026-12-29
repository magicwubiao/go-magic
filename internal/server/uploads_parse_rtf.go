package server

// RTF 文本抽取。RTF 是带控制字与分组花括号的 7 位文本格式，中文常用
// \'hh 字节转义（按 \ansicpg 声明的代码页解码，常见 936/GBK）或 \uN
// Unicode 转义。这里按分组深度跳过字体表/样式表/图片/域指令等目的地，
// 只保留正文可见文字与段落换行。

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"
)

// rtfSkipDestinations 是只含格式元数据、不含正文的目的地（出现在分组
// 起始位置时整组跳过）。
var rtfSkipDestinations = map[string]bool{
	"fonttbl": true, "colortbl": true, "stylesheet": true, "info": true,
	"title": true, "subject": true, "author": true, "manager": true,
	"company": true, "operator": true, "category": true, "keywords": true,
	"comment": true, "doccomm": true, "hlinkbase": true, "creatim": true,
	"revtim": true, "printim": true, "buptim": true, "version": true,
	"edmins": true, "nofpages": true, "nofwords": true, "nofchars": true,
	"nofcharsws": true, "vern": true, "id": true, "generator": true,
	"listtable": true, "listoverridetable": true, "listtext": true,
	"revtbl": true, "rsidtbl": true, "pict": true, "object": true,
	"objdata": true, "fldinst": true, "pgdsctbl": true, "pgptbl": true,
	"mmathPr": true, "xmlnstbl": true, "themedata": true,
	"colorschememapping": true, "latentstyles": true, "datastore": true,
	"filetbl": true, "fontemb": true, "fontfile": true, "header": true,
	"headerl": true, "headerr": true, "headerf": true, "footer": true,
	"footerl": true, "footerr": true, "footerf": true, "footnote": true,
	"ftnsep": true, "ftnsepc": true, "ftncn": true, "aftnsep": true,
	"aftnsepc": true, "aftncn": true, "atnid": true, "atnauthor": true,
	"atnref": true, "atntime": true, "atnicn": true, "annotation": true,
	"bkmkstart": true, "bkmkend": true, "pntext": true, "pntxta": true,
	"pntxtb": true, "shpinst": true, "shprslt": true, "sp": true,
	"sn": true, "sv": true, "nonshppict": true, "panose": true,
	"falt": true, "fname": true, "listpicture": true,
}

// extractRTFText 把 RTF 文档转成纯文本。
func extractRTFText(data []byte) (string, error) {
	if !bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n"), []byte("{\\rtf")) {
		return "", fmt.Errorf("not an rtf document")
	}

	var out strings.Builder
	var hexBuf []byte
	codepage := 1252

	flushHex := func() {
		if len(hexBuf) == 0 {
			return
		}
		out.WriteString(decodeRTFBytes(hexBuf, codepage))
		hexBuf = hexBuf[:0]
	}
	appendRune := func(r rune) {
		flushHex()
		out.WriteRune(r)
	}
	appendLiteral := func(s string) {
		flushHex()
		out.WriteString(s)
	}

	depth := 0
	skipDepth := 0 // >0 表示正处在被跳过的分组里
	groupStart := false
	ucSkip := 1

	n := len(data)
	for i := 0; i < n; i++ {
		c := data[i]
		if c == '{' {
			depth++
			groupStart = true
			continue
		}
		if c == '}' {
			if skipDepth > 0 && depth <= skipDepth {
				skipDepth = 0
			}
			if depth > 0 {
				depth--
			}
			groupStart = false
			continue
		}
		if skipDepth > 0 {
			continue
		}
		if c == '\r' || c == '\n' {
			continue // RTF 源码里的原始换行不产生输出
		}
		if c == '\\' {
			if i+1 >= n {
				break
			}
			nxt := data[i+1]
			if (nxt >= 'a' && nxt <= 'z') || (nxt >= 'A' && nxt <= 'Z') {
				j := i + 1
				for j < n && ((data[j] >= 'a' && data[j] <= 'z') || (data[j] >= 'A' && data[j] <= 'Z')) {
					j++
				}
				word := string(data[i+1 : j])
				param, hasParam := 0, false
				if j < n && (data[j] == '-' || (data[j] >= '0' && data[j] <= '9')) {
					k := j
					if data[k] == '-' {
						k++
					}
					for k < n && data[k] >= '0' && data[k] <= '9' {
						k++
					}
					if v, err := strconv.Atoi(string(data[j:k])); err == nil {
						param, hasParam = v, true
					}
					j = k
				}
				if j < n && data[j] == ' ' { // 控制字后的空格是分隔符
					j++
				}
				i = j - 1
				if groupStart {
					groupStart = false
					if rtfSkipDestinations[word] {
						skipDepth = depth
						continue
					}
				}
				switch word {
				case "par", "line", "sect", "page":
					appendLiteral("\n")
				case "tab", "cell":
					appendLiteral("\t")
				case "row":
					appendLiteral("\n")
				case "ansicpg":
					if hasParam && param > 0 {
						codepage = param
					}
				case "uc":
					if hasParam && param > 0 && param < 10 {
						ucSkip = param
					}
				case "u":
					if hasParam {
						v := param
						if v < 0 {
							v += 65536
						}
						if v >= 0 && v <= 0x10FFFF && !(v >= 0xD800 && v <= 0xDFFF) {
							appendRune(rune(v))
							// 跳过 uc 个回退表示：写出器惯用 '?' 或 \'hh。不能盲目
							// 吞掉任意下一个字符——不少 RTF 的 \uN 后直接跟正文
							// 标点（如「\u30028!」），吞了就丢字。
							for s := 0; s < ucSkip && i+1 < n; s++ {
								if data[i+1] == '?' {
									i++
								} else if data[i+1] == '\\' && i+4 < n && data[i+2] == '\'' && isHexByte(data[i+3]) && isHexByte(data[i+4]) {
									i += 4
								} else {
									break
								}
							}
						}
					}
				case "emdash":
					appendRune('—')
				case "endash":
					appendRune('–')
				case "lquote":
					appendRune('‘')
				case "rquote":
					appendRune('’')
				case "ldblquote":
					appendRune('“')
				case "rdblquote":
					appendRune('”')
				case "bullet":
					appendRune('•')
				}
				continue
			}
			// 控制符号（\\、\'hh、\* 等）
			groupStart = false
			switch nxt {
			case '*':
				// 可忽略目的地：整组跳过
				skipDepth = depth
				i++
			case '\'':
				if i+3 < n && isHexByte(data[i+2]) && isHexByte(data[i+3]) {
					hexBuf = append(hexBuf, hexVal(data[i+2])<<4|hexVal(data[i+3]))
					i += 3
				} else {
					i++
				}
			case '\\', '{', '}':
				appendRune(rune(nxt))
				i++
			case '~':
				appendRune('\u00A0')
				i++
			case '_':
				appendRune('-')
				i++
			case '-', ':', '|':
				i++
			default:
				i++
			}
			continue
		}
		if c == '\t' {
			continue
		}
		groupStart = false
		if c < 0x80 {
			appendLiteral(string([]byte{c}))
		} else {
			hexBuf = append(hexBuf, c)
		}
	}
	flushHex()

	text := tidyOfficeText(out.String())
	if text == "" {
		return "", fmt.Errorf("no text extracted from rtf")
	}
	return capOfficeText(text), nil
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// decodeRTFBytes 按 RTF 声明的代码页解码 \'hh 字节序列。
func decodeRTFBytes(b []byte, codepage int) string {
	decodeWith := func(t transform.Transformer) (string, bool) {
		if s, _, err := transform.Bytes(t, b); err == nil {
			return string(s), true
		}
		return "", false
	}
	switch codepage {
	case 936:
		if s, ok := decodeWith(simplifiedchinese.GBK.NewDecoder()); ok {
			return s
		}
	case 54936:
		if s, ok := decodeWith(simplifiedchinese.GB18030.NewDecoder()); ok {
			return s
		}
	case 950:
		if s, ok := decodeWith(traditionalchinese.Big5.NewDecoder()); ok {
			return s
		}
	case 932:
		if s, ok := decodeWith(japanese.ShiftJIS.NewDecoder()); ok {
			return s
		}
	case 949:
		if s, ok := decodeWith(korean.EUCKR.NewDecoder()); ok {
			return s
		}
	case 65001:
		return string(b)
	}
	if s, ok := decodeWith(charmap.Windows1252.NewDecoder()); ok {
		return s
	}
	// 兜底：逐字节按 Latin-1 处理，绝不丢内容
	var sb strings.Builder
	for _, x := range b {
		sb.WriteRune(rune(x))
	}
	return sb.String()
}
