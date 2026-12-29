package server

// 旧版/错标扩展名的办公附件处理：
//   - .doc/.xls/.ppt 实际是 RTF、OOXML(zip) 或 HTML（导出系统常见）时按真实内容解析；
//   - 真正的 OLE 复合文档（Word 97-2003 二进制）无法可靠抽取，返回可操作提示，
//     让模型明确知道需要用户另存为新格式或提供截图，而不是继续在磁盘上找文件。

import (
	"archive/zip"
	"bytes"
	"fmt"
	"html"
	"strings"
)

// OLE2 复合文档魔数（.doc/.xls/.ppt 老二进制格式）
var oleMagic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}

const legacyOfficeHint = "该文件是旧版二进制 Office 格式（.doc/.xls/.ppt，OLE 复合文档），无法直接抽取文本。请让用户用 Office/WPS/LibreOffice 另存为 .docx/.xlsx/.pptx 后重新上传，或请用户把关键内容截图/粘贴到对话里。"

// parseLegacyOfficeAttachment 处理 .doc/.xls/.ppt：先按真实魔数纠正格式，
// 真正的 OLE 二进制则给出提示。
func parseLegacyOfficeAttachment(data []byte) (string, bool) {
	trimmed := bytes.TrimLeft(data, " \t\r\n")

	// 1) RTF 伪装成 .doc（不少系统导出的「Word 文档」其实是 RTF）
	if bytes.HasPrefix(trimmed, []byte("{\\rtf")) {
		return nonEmptyResult(extractRTFText(data))
	}

	// 2) 文件实际是 zip 容器（OOXML 改名或 ODF）
	if len(data) > 4 && data[0] == 'P' && data[1] == 'K' {
		switch kind := detectZipKind(data); kind {
		case "docx", "xlsx", "pptx":
			if s, ok := parseLeafOfficeText(kind, data); ok {
				return s, true
			}
		case "odf":
			if s, ok := nonEmptyResult(extractODFText(data)); ok {
				return s, true
			}
		}
	}

	// 3) 老二进制 OLE 复合文档：明确告知无法抽取
	if bytes.HasPrefix(data, oleMagic) {
		return legacyOfficeHint, true
	}

	// 4) 有些系统把 .doc/.xls 导出成 HTML
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	lower := strings.ToLower(string(head))
	if strings.Contains(lower, "<html") || strings.Contains(lower, "<!doctype html") {
		return nonEmptyResult(extractHTMLText(data))
	}
	return "", false
}

// detectZipKind 通过 zip 目录判断 OOXML/ODF 容器类型。
func detectZipKind(data []byte) string {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return ""
	}
	hasPrefix := func(prefix string) bool {
		for _, f := range zr.File {
			if strings.HasPrefix(strings.ToLower(f.Name), prefix) {
				return true
			}
		}
		return false
	}
	switch {
	case hasPrefix("word/document.xml"):
		return "docx"
	case hasPrefix("xl/workbook.xml"):
		return "xlsx"
	case hasPrefix("ppt/presentation.xml"):
		return "pptx"
	case hasPrefix("content.xml"):
		return "odf"
	}
	return ""
}

// extractHTMLText 把 HTML（.doc/.xls 的 HTML 导出、网页另存等）转成纯文本：
// 跳过 script/style，块级标签断行，td/th 用制表符分列，解码实体。
func extractHTMLText(data []byte) (string, error) {
	lower := bytes.ToLower(data)
	var out strings.Builder
	i := 0
	for i < len(data) {
		if data[i] != '<' {
			j := bytes.IndexByte(data[i:], '<')
			if j < 0 {
				j = len(data) - i
			}
			out.WriteString(html.UnescapeString(string(data[i : i+j])))
			i += j
			continue
		}
		end := bytes.IndexByte(data[i:], '>')
		if end < 0 {
			break
		}
		tagRaw := string(data[i+1 : i+end])
		i += end + 1
		tag := strings.ToLower(strings.TrimSpace(tagRaw))
		closing := strings.HasPrefix(tag, "/")
		if closing {
			tag = strings.TrimSpace(strings.TrimPrefix(tag, "/"))
		}
		name := tag
		if sp := strings.IndexAny(name, " \t\r\n/"); sp >= 0 {
			name = name[:sp]
		}
		if !closing && (name == "script" || name == "style") {
			closeTag := []byte("</" + name)
			if idx := bytes.Index(lower[i:], closeTag); idx >= 0 {
				i += idx
				if gt := bytes.IndexByte(data[i:], '>'); gt >= 0 {
					i += gt + 1
				} else {
					i = len(data)
				}
			} else {
				break
			}
			continue
		}
		if closing {
			continue
		}
		switch name {
		case "br", "p", "div", "tr", "li", "h1", "h2", "h3", "h4", "h5", "h6",
			"table", "section", "article", "header", "footer", "blockquote", "pre":
			out.WriteString("\n")
		case "td", "th":
			out.WriteString("\t")
		}
	}
	text := tidyOfficeText(out.String())
	if text == "" {
		return "", fmt.Errorf("no text extracted from html")
	}
	return capOfficeText(text), nil
}
