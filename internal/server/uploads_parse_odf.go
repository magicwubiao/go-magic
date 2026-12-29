package server

// OpenDocument（.odt/.ods/.odp）文本抽取：ODF 是 zip 包，正文全在
// content.xml。表格按行/单元格展开为制表符分隔，段落与标题换行；
// 批注（office:annotation）整块跳过，ODP 的备注页加「### 备注」标记。

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
)

// extractODFText 抽取 ODT/ODS/ODP 的 content.xml 文本。
func extractODFText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	f := findZipFile(zr, "content.xml")
	if f == nil {
		return "", fmt.Errorf("content.xml not found")
	}
	rc, err := f.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	var out, row, cell strings.Builder
	depth := 0
	skipDepth := 0
	inCell := false
	cellRepeat := 1
	tableDepth := 0
	inNotes := false

	ensureNewline := func() {
		if out.Len() > 0 && out.String()[out.Len()-1] != '\n' {
			out.WriteString("\n")
		}
	}
	writeText := func(s string) {
		if inCell {
			cell.WriteString(s)
		} else {
			out.WriteString(s)
		}
	}

	dec := xml.NewDecoder(rc)
loop:
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if skipDepth > 0 {
				continue
			}
			if out.Len() > officeMaxOutBytes+4096 {
				break loop
			}
			switch t.Name.Local {
			case "annotation":
				skipDepth = depth
			case "table":
				ensureNewline()
				if name := odfAttr(t, "name"); name != "" {
					out.WriteString("## 表格: " + name + "\n")
				} else {
					out.WriteString("## 表格\n")
				}
				tableDepth++
			case "table-row":
				row.Reset()
			case "table-cell", "covered-table-cell":
				cell.Reset()
				inCell = true
				cellRepeat = 1
				if r := odfAttr(t, "number-columns-repeated"); r != "" {
					if v, e := strconv.Atoi(r); e == nil && v > 1 {
						if v > officeMaxRowCells {
							v = officeMaxRowCells
						}
						cellRepeat = v
					}
				}
			case "page": // draw:page（ODP 幻灯片；备注页里的 draw:page 不重复起头）
				if inNotes {
					break
				}
				ensureNewline()
				if name := odfAttr(t, "name"); name != "" {
					out.WriteString("## 幻灯片: " + name + "\n")
				} else {
					out.WriteString("## 幻灯片\n")
				}
			case "notes": // presentation:notes
				inNotes = true
				ensureNewline()
				out.WriteString("### 备注\n")
			case "s": // text:s 连续空格
				n := 1
				if v := odfAttr(t, "c"); v != "" {
					if x, e := strconv.Atoi(v); e == nil && x > 1 {
						n = x
					}
				}
				if n > 64 {
					n = 64
				}
				writeText(strings.Repeat(" ", n))
			case "tab":
				writeText("\t")
			case "line-break":
				writeText("\n")
			}
		case xml.CharData:
			if skipDepth > 0 {
				continue
			}
			s := string(t)
			// 跳过 XML 缩进空白，保留正文里的普通空格
			if strings.TrimSpace(s) == "" && strings.ContainsAny(s, "\r\n") {
				continue
			}
			writeText(s)
		case xml.EndElement:
			if skipDepth > 0 {
				if depth <= skipDepth {
					skipDepth = 0
				}
				if depth > 0 {
					depth--
				}
				continue
			}
			switch t.Name.Local {
			case "table-cell", "covered-table-cell":
				if inCell {
					txt := strings.Join(strings.Fields(cell.String()), " ")
					for i := 0; i < cellRepeat; i++ {
						row.WriteString(txt)
						row.WriteString("\t")
					}
					cell.Reset()
					inCell = false
				}
			case "table-row":
				s := strings.TrimRight(row.String(), "\t")
				if strings.TrimSpace(s) != "" {
					out.WriteString(s + "\n")
				}
				row.Reset()
			case "table":
				if tableDepth > 0 {
					tableDepth--
				}
				ensureNewline()
				out.WriteString("\n")
			case "p", "h":
				if inCell {
					cell.WriteString(" ")
				} else {
					out.WriteString("\n")
				}
			case "page", "notes":
				if t.Name.Local == "notes" {
					inNotes = false
				}
				out.WriteString("\n")
			}
			if depth > 0 {
				depth--
			}
		}
	}
	text := tidyOfficeText(out.String())
	if text == "" {
		return "", fmt.Errorf("no text extracted from odf")
	}
	return capOfficeText(text), nil
}

// odfAttr 取元素的属性值，比较时忽略命名空间前缀（编码/xml 只保留 Local）。
func odfAttr(se xml.StartElement, local string) string {
	for _, a := range se.Attr {
		if a.Name.Local == local {
			return a.Value
		}
	}
	return ""
}
