package server

// PPTX（OOXML 演示文稿）文本抽取：按幻灯片顺序输出正文与演讲者备注。
// 表格按「单元格 \t 分隔、行换行」展开；形状、文本框里的段落逐行输出。
// 与 xlsx/docx 抽取共用 officeMaxOutBytes 上限，防止长文稿撑爆上下文。

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
)

const officeMaxNotesRunes = 4000 // 单页备注上限

// extractPPTXText 抽取 pptx 的全部幻灯片文本，末尾附带备注。
func extractPPTXText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	if findZipFile(zr, "ppt/presentation.xml") == nil {
		return "", fmt.Errorf("ppt/presentation.xml not found")
	}

	type slideEntry struct {
		num  int
		name string
	}
	var slides []slideEntry
	for _, f := range zr.File {
		name := strings.TrimPrefix(f.Name, "/")
		if !strings.HasPrefix(name, "ppt/slides/slide") || !strings.HasSuffix(name, ".xml") {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, "ppt/slides/slide"), ".xml")
		num, err := strconv.Atoi(mid)
		if err != nil {
			continue // slideLayouts 等非页面条目
		}
		slides = append(slides, slideEntry{num: num, name: name})
	}
	if len(slides) == 0 {
		return "", fmt.Errorf("no slides found")
	}
	sort.Slice(slides, func(i, j int) bool { return slides[i].num < slides[j].num })

	var out bytes.Buffer
	for i, sl := range slides {
		if i >= officeMaxSlides {
			fmt.Fprintf(&out, "…(共 %d 页，仅提取前 %d 页)\n", len(slides), officeMaxSlides)
			break
		}
		body := strings.TrimSpace(extractPPTXSlideText(zr, sl.name))
		notes := strings.TrimSpace(extractPPTXNotesText(zr, pptxNotesEntry(zr, sl.name)))
		if body == "" && notes == "" {
			continue
		}
		fmt.Fprintf(&out, "## 幻灯片 %d\n", i+1)
		if body != "" {
			out.WriteString(body)
			out.WriteString("\n")
		}
		if notes != "" {
			if r := []rune(notes); len(r) > officeMaxNotesRunes {
				notes = string(r[:officeMaxNotesRunes]) + "…"
			}
			out.WriteString("### 备注\n")
			out.WriteString(notes)
			out.WriteString("\n")
		}
		out.WriteString("\n")
		if out.Len() > officeMaxOutBytes {
			break
		}
	}
	return out.String(), nil
}

// pptxNotesEntry 通过 ppt/slides/_rels/slideN.xml.rels 找到该页关联的备注页
// 条目路径（备注页编号与幻灯片编号不保证一致）。
func pptxNotesEntry(zr *zip.Reader, slideName string) string {
	dir, base := path.Split(slideName)
	relsName := path.Join(dir, "_rels", base+".rels")
	f := findZipFile(zr, relsName)
	if f == nil {
		return ""
	}
	rc, err := f.Open()
	if err != nil {
		return ""
	}
	defer rc.Close()

	var target string
	dec := xml.NewDecoder(rc)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "Relationship" {
			continue
		}
		var typ, tgt string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "Type":
				typ = a.Value
			case "Target":
				tgt = a.Value
			}
		}
		if strings.HasSuffix(typ, "/notesSlide") && tgt != "" {
			target = tgt
			break
		}
	}
	if target == "" {
		return ""
	}
	if strings.HasPrefix(target, "/") {
		return strings.TrimPrefix(path.Clean(target), "/")
	}
	return path.Clean(path.Join(dir, target))
}

// extractPPTXSlideText 流式读取单页幻灯片 XML，输出段落与表格文本。
func extractPPTXSlideText(zr *zip.Reader, entry string) string {
	f := findZipFile(zr, entry)
	if f == nil {
		return ""
	}
	rc, err := f.Open()
	if err != nil {
		return ""
	}
	defer rc.Close()

	var out, cell strings.Builder
	inT := false
	tblDepth := 0
	inCell := false

	write := func(s string) {
		if inCell {
			cell.WriteString(s)
		} else {
			out.WriteString(s)
		}
	}

	dec := xml.NewDecoder(rc)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inT = true
			case "tbl":
				tblDepth++
			case "tc":
				if tblDepth == 1 {
					inCell = true
					cell.Reset()
				}
			case "tab":
				if inCell {
					cell.WriteString("\t")
				} else {
					out.WriteString("\t")
				}
			case "br":
				if !inCell {
					out.WriteString("\n")
				}
			}
		case xml.CharData:
			if inT {
				write(string(t))
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inT = false
			case "p":
				if inCell {
					cell.WriteString(" ")
				} else {
					out.WriteString("\n")
				}
			case "tc":
				if tblDepth == 1 && inCell {
					out.WriteString(strings.TrimSpace(cell.String()))
					out.WriteString("\t")
					cell.Reset()
					inCell = false
				}
			case "tr":
				if tblDepth == 1 {
					s := strings.TrimRight(out.String(), "\t")
					out.Reset()
					out.WriteString(s)
					out.WriteString("\n")
				}
			case "tbl":
				if tblDepth > 0 {
					tblDepth--
				}
				if tblDepth == 0 && !inCell {
					out.WriteString("\n")
				}
			}
		}
		if out.Len() > officeMaxOutBytes+4096 {
			break
		}
	}
	return tidyOfficeText(out.String())
}

// extractPPTXNotesText 只取备注页中「正文占位符（ph type=body）」的文字，
// 跳过页码、日期、页眉页脚等噪声占位符。
func extractPPTXNotesText(zr *zip.Reader, entry string) string {
	if entry == "" {
		return ""
	}
	f := findZipFile(zr, entry)
	if f == nil {
		return ""
	}
	rc, err := f.Open()
	if err != nil {
		return ""
	}
	defer rc.Close()

	var out strings.Builder
	var sp strings.Builder
	inSp := false
	inT := false
	phType := ""

	dec := xml.NewDecoder(rc)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if !inSp {
				if t.Name.Local == "sp" {
					inSp = true
					sp.Reset()
					phType = ""
				}
				continue
			}
			switch t.Name.Local {
			case "ph":
				for _, a := range t.Attr {
					if a.Name.Local == "type" {
						phType = a.Value
					}
				}
			case "t":
				inT = true
			case "tab":
				sp.WriteString("\t")
			case "br":
				sp.WriteString("\n")
			}
		case xml.CharData:
			if inSp && inT {
				sp.Write(t)
			}
		case xml.EndElement:
			if inSp {
				switch t.Name.Local {
				case "t":
					inT = false
				case "p":
					sp.WriteString("\n")
				case "sp":
					if phType == "body" {
						if s := strings.TrimSpace(sp.String()); s != "" {
							out.WriteString(s)
							out.WriteString("\n")
						}
					}
					inSp = false
					inT = false
				}
			}
		}
		if out.Len() > officeMaxOutBytes+4096 {
			break
		}
	}
	return tidyOfficeText(out.String())
}

// tidyOfficeText 规整抽取出的纯文本：统一换行、去掉行尾空白、压缩多余空行。
func tidyOfficeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, ln := range lines {
		ln = strings.TrimRight(ln, " \t")
		if strings.TrimSpace(ln) == "" {
			blank++
			if blank > 1 {
				continue
			}
			out = append(out, "")
			continue
		}
		blank = 0
		out = append(out, ln)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
