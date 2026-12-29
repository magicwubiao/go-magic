package server

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// --- PPTX ---

const testSlide1 = `<?xml version="1.0"?>
<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree>
    <p:sp><p:txBody>
      <a:p><a:r><a:t>项目进展汇报</a:t></a:r></a:p>
      <a:p><a:r><a:t>第二段正文</a:t></a:r></a:p>
    </p:txBody></p:sp>
    <p:graphicFrame><a:graphic><a:graphicData>
      <a:tbl>
        <a:tr>
          <a:tc><a:txBody><a:p><a:r><a:t>指标</a:t></a:r></a:p></a:txBody></a:tc>
          <a:tc><a:txBody><a:p><a:r><a:t>数值</a:t></a:r></a:p></a:txBody></a:tc>
        </a:tr>
        <a:tr>
          <a:tc><a:txBody><a:p><a:r><a:t>收入</a:t></a:r></a:p></a:txBody></a:tc>
          <a:tc><a:txBody><a:p><a:r><a:t>100</a:t></a:r></a:p></a:txBody></a:tc>
        </a:tr>
      </a:tbl>
    </a:graphicData></a:graphic></p:graphicFrame>
  </p:spTree></p:cSld>
</p:sld>`

const testSlide2 = `<?xml version="1.0"?>
<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree><p:sp><p:txBody>
    <a:p><a:r><a:t>谢谢观看</a:t></a:r></a:p>
  </p:txBody></p:sp></p:spTree></p:cSld>
</p:sld>`

const testSlide1Rels = `<?xml version="1.0"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="../notesSlides/notesSlide2.xml"/>
</Relationships>`

const testNotesSlide = `<?xml version="1.0"?>
<p:notes xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree>
    <p:sp><p:nvSpPr><p:nvPr><p:ph type="sldNum"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:r><a:t>3</a:t></a:r></a:p></p:txBody></p:sp>
    <p:sp><p:nvSpPr><p:nvPr><p:ph type="body"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:r><a:t>讲解要点：强调增长</a:t></a:r></a:p></p:txBody></p:sp>
  </p:spTree></p:cSld>
</p:notes>`

func TestExtractPPTXText(t *testing.T) {
	pptx := buildTestZip(t, map[string]string{
		"ppt/presentation.xml":             `<p:presentation/>`,
		"ppt/slides/slide1.xml":            testSlide1,
		"ppt/slides/slide2.xml":            testSlide2,
		"ppt/slides/_rels/slide1.xml.rels": testSlide1Rels,
		"ppt/notesSlides/notesSlide2.xml":  testNotesSlide,
	})
	out, err := extractPPTXText(pptx)
	if err != nil {
		t.Fatalf("extractPPTXText: %v", err)
	}
	for _, want := range []string{
		"## 幻灯片 1",
		"项目进展汇报",
		"第二段正文",
		"指标\t数值",
		"收入\t100",
		"### 备注",
		"讲解要点：强调增长",
		"## 幻灯片 2",
		"谢谢观看",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("pptx output missing %q\n---\n%s", want, out)
		}
	}
	// 页码占位符不应出现在备注里
	if strings.Contains(out, "\n3\n") {
		t.Errorf("notes placeholder sldNum leaked:\n%s", out)
	}
	// 顺序：第 1 页在第 2 页之前
	if strings.Index(out, "## 幻灯片 1") > strings.Index(out, "## 幻灯片 2") {
		t.Errorf("slides out of order:\n%s", out)
	}

	// 分发给 parseOfficeText，.pptm 也走同一条路径
	if s, ok := parseOfficeText("季度汇报.pptm", pptx); !ok || !strings.Contains(s, "项目进展汇报") {
		t.Errorf("pptm dispatch failed: ok=%v out=%q", ok, s)
	}
}

// --- PDF ---

// buildTestPDF 拼一个带正确 xref 偏移的最小 PDF（Helvetica 西文字体）。
// withWidths=false 模拟缺少 /Widths 的字体：库无法推进 X，所有字形停在同一
// 坐标，用于验证抽取器不会因此吞字。
func buildTestPDF(t *testing.T, pageStreams []string, withWidths bool) []byte {
	t.Helper()
	fontObj := "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"
	if withWidths {
		widths := make([]string, 95)
		for i := range widths {
			widths[i] = "556"
		}
		fontObj = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding /FirstChar 32 /LastChar 126 /Widths [" + strings.Join(widths, " ") + "] >>"
	}
	return buildTestPDFWithFont(t, pageStreams, fontObj)
}

// buildTestPDFWithFont 用指定字体对象拼最小 PDF。
func buildTestPDFWithFont(t *testing.T, pageStreams []string, fontObj string) []byte {
	t.Helper()
	n := len(pageStreams)
	pageIDs := make([]int, n)
	contentIDs := make([]int, n)
	for i := 0; i < n; i++ {
		pageIDs[i] = 4 + i*2
		contentIDs[i] = 5 + i*2
	}
	kids := make([]string, n)
	for i, id := range pageIDs {
		kids[i] = fmt.Sprintf("%d 0 R", id)
	}
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), n),
		fontObj,
	}
	for i, stream := range pageStreams {
		objs = append(objs,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 400] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", contentIDs[i]),
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
		)
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, o := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objs)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return buf.Bytes()
}

func TestExtractPDFText(t *testing.T) {
	page1 := "BT\n/F1 14 Tf\n72 340 Td\n(Quarterly Report 2026) Tj\n0 -24 Td\n(Revenue: 1,234) Tj\nET"
	page2 := "BT\n/F1 14 Tf\n72 340 Td\n(Appendix: details) Tj\nET"
	pdf := buildTestPDF(t, []string{page1, page2}, true)

	out, ok := parseOfficeText("report.pdf", pdf)
	if !ok {
		t.Fatal("pdf should be dispatched")
	}
	for _, want := range []string{"## 第 1 页", "Quarterly Report 2026", "Revenue: 1,234", "## 第 2 页", "Appendix: details"} {
		if !strings.Contains(out, want) {
			t.Errorf("pdf output missing %q\n---\n%s", want, out)
		}
	}
	if strings.Index(out, "Quarterly Report 2026") > strings.Index(out, "Revenue: 1,234") {
		t.Errorf("pdf lines out of order:\n%s", out)
	}

	// 缺少 /Widths 的字体：字形停在同一坐标，也不能吞掉连续相同字符，
	// 空格字形本身要保留下来。
	noWidths := buildTestPDF(t, []string{page1}, false)
	out2, ok2 := parseOfficeText("report.pdf", noWidths)
	if !ok2 {
		t.Fatal("no-widths pdf should be dispatched")
	}
	for _, want := range []string{"Quarterly Report 2026", "Revenue: 1,234"} {
		if !strings.Contains(out2, want) {
			t.Errorf("no-widths pdf output missing %q\n---\n%s", want, out2)
		}
	}
}

func TestExtractPDFChinese(t *testing.T) {
	// Type0 字体 + UniGB-UCS2-H：内容用 UTF-16BE 十六进制串表示「中文报告」
	fontObj := "<< /Type /Font /Subtype /Type0 /BaseFont /SimSun /Encoding /UniGB-UCS2-H >>"
	stream := "BT\n/F1 14 Tf\n72 340 Td\n<4E2D658762A5544A> Tj\n0 -24 Td\n<7B2C4E8C884C> Tj\nET" // 中文报告 / 第二行
	pdf := buildTestPDFWithFont(t, []string{stream}, fontObj)
	out, ok := parseOfficeText("report.pdf", pdf)
	if !ok {
		t.Fatal("cjk pdf should be dispatched")
	}
	for _, want := range []string{"中文报告", "第二行"} {
		if !strings.Contains(out, want) {
			t.Errorf("cjk pdf output missing %q\n---\n%s", want, out)
		}
	}
	if strings.ContainsRune(out, '\uFFFD') {
		t.Errorf("cjk pdf output contains replacement chars:\n%s", out)
	}
}

func TestParsePDFEmptyAndBroken(t *testing.T) {
	// 无文字层的 PDF（扫描件）给可操作提示
	empty := buildTestPDF(t, []string{"q Q"}, true)
	if s, ok := parseOfficeText("scan.pdf", empty); !ok || !strings.Contains(s, "扫描件") {
		t.Errorf("scanned pdf should yield hint: ok=%v out=%q", ok, s)
	}
	// 有 %PDF- 头但结构损坏 → 提示，而不是静默回落
	broken := []byte("%PDF-1.4\nthis is not really a pdf\n%%EOF\n")
	if s, ok := parseOfficeText("broken.pdf", broken); !ok || !strings.Contains(s, "解析失败") {
		t.Errorf("broken pdf should yield hint: ok=%v out=%q", ok, s)
	}
	// 完全没有 PDF 头 → 不拦截
	if _, ok := parseOfficeText("notpdf.pdf", []byte("hello")); ok {
		t.Error("random bytes with .pdf ext should not be treated as pdf")
	}
}

// --- RTF ---

func TestExtractRTFText(t *testing.T) {
	// \'c4\'e3\'ba\'c3 为 GBK 的「你好」；\u19990 = 世，\u30028 = 界
	rtf := `{\rtf1\ansi\ansicpg936{\fonttbl{\f0\fnil SimSun;}}{\colortbl;\red0\green0\blue0;}` +
		`{\*\generator Riched20 10.0;}\pard\f0\fs24 Hello \'c4\'e3\'ba\'c3\par ` +
		`\u19990?\u30028!\par{\field{\*\fldinst HYPERLINK "https://example.com"}{\fldrslt Link Text}}\par}`
	out, err := extractRTFText([]byte(rtf))
	if err != nil {
		t.Fatalf("extractRTFText: %v", err)
	}
	for _, want := range []string{"Hello 你好", "世界!", "Link Text"} {
		if !strings.Contains(out, want) {
			t.Errorf("rtf output missing %q\n---\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"SimSun", "red0", "HYPERLINK", "generator"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("rtf output leaked destination %q\n---\n%s", unwanted, out)
		}
	}
	// 分发给 parseOfficeText
	if s, ok := parseOfficeText("说明.rtf", []byte(rtf)); !ok || !strings.Contains(s, "Hello 你好") {
		t.Errorf("rtf dispatch failed: ok=%v out=%q", ok, s)
	}
}

// --- ODF ---

const testODTContent = `<?xml version="1.0"?>
<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"
  xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0">
  <office:body><office:text>
    <text:h>年度总结</text:h>
    <text:p>正文<text:s c="2"/>续写段落<office:annotation><text:p>批注不应出现</text:p></office:annotation></text:p>
    <table:table table:name="预算">
      <table:table-row>
        <table:table-cell><text:p>项目</text:p></table:table-cell>
        <table:table-cell><text:p>金额</text:p></table:table-cell>
      </table:table-row>
      <table:table-row>
        <table:table-cell><text:p>差旅</text:p></table:table-cell>
        <table:table-cell><text:p>1200</text:p></table:table-cell>
      </table:table-row>
    </table:table>
    <text:p>结尾</text:p>
  </office:text></office:body>
</office:document-content>`

func TestExtractODFText(t *testing.T) {
	odt := buildTestZip(t, map[string]string{
		"mimetype":    "application/vnd.oasis.opendocument.text",
		"content.xml": testODTContent,
	})
	out, err := extractODFText(odt)
	if err != nil {
		t.Fatalf("extractODFText: %v", err)
	}
	for _, want := range []string{"年度总结", "正文", "续写段落", "## 表格: 预算", "项目\t金额", "差旅\t1200", "结尾"} {
		if !strings.Contains(out, want) {
			t.Errorf("odf output missing %q\n---\n%s", want, out)
		}
	}
	if strings.Contains(out, "批注不应出现") {
		t.Errorf("odt annotation leaked:\n%s", out)
	}
	if s, ok := parseOfficeText("年度总结.odt", odt); !ok || !strings.Contains(s, "年度总结") {
		t.Errorf("odt dispatch failed: ok=%v out=%q", ok, s)
	}
}

const testODPContent = `<?xml version="1.0"?>
<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"
  xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"
  xmlns:presentation="urn:oasis:names:tc:opendocument:xmlns:presentation:1.0">
  <office:body><office:presentation>
    <draw:page draw:name="封面"><draw:frame><draw:text-box><text:p>项目路演</text:p></draw:text-box></draw:frame></draw:page>
    <draw:page draw:name="第二页"><draw:frame><draw:text-box><text:p>市场空间</text:p></draw:text-box></draw:frame>
      <presentation:notes><draw:page draw:name="备注页"><draw:frame><draw:text-box><text:p>强调增速</text:p></draw:text-box></draw:frame></draw:page></presentation:notes>
    </draw:page>
  </office:presentation></office:body>
</office:document-content>`

func TestExtractODPText(t *testing.T) {
	odp := buildTestZip(t, map[string]string{"content.xml": testODPContent})
	out, err := extractODFText(odp)
	if err != nil {
		t.Fatalf("extractODFText(odp): %v", err)
	}
	for _, want := range []string{"## 幻灯片: 封面", "项目路演", "## 幻灯片: 第二页", "市场空间", "### 备注", "强调增速"} {
		if !strings.Contains(out, want) {
			t.Errorf("odp output missing %q\n---\n%s", want, out)
		}
	}
	// 备注页里的内部 draw:page 不应再起一个幻灯片标题
	if strings.Count(out, "## 幻灯片") != 2 {
		t.Errorf("expected 2 slide headers, got:\n%s", out)
	}
}

// --- 旧格式 / 错标扩展名 ---

func TestLegacyOfficeAttachments(t *testing.T) {
	// 1) 真正的 OLE 复合文档 → 可操作提示
	ole := append(append([]byte{}, oleMagic...), bytes.Repeat([]byte{0}, 512)...)
	if s, ok := parseOfficeText("旧文档.doc", ole); !ok || !strings.Contains(s, "旧版二进制") {
		t.Errorf("ole doc should yield hint: ok=%v out=%q", ok, s)
	}

	// 2) RTF 伪装成 .doc
	rtf := []byte(`{\rtf1\ansi fake word document\par}`)
	if s, ok := parseOfficeText("伪装.doc", rtf); !ok || !strings.Contains(s, "fake word document") {
		t.Errorf("rtf-as-doc not parsed: ok=%v out=%q", ok, s)
	}

	// 3) docx 改名成 .doc
	docx := buildTestZip(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>改名文档内容</w:t></w:r></w:p></w:body></w:document>`,
	})
	if s, ok := parseOfficeText("改名.doc", docx); !ok || !strings.Contains(s, "改名文档内容") {
		t.Errorf("docx-as-doc not parsed: ok=%v out=%q", ok, s)
	}

	// 4) HTML 导出伪装成 .doc
	htmlDoc := []byte(`<html><head><style>p{color:red}</style></head><body><p>导出的正文&nbsp;内容</p><table><tr><td>A</td><td>B</td></tr></table></body></html>`)
	if s, ok := parseOfficeText("导出.doc", htmlDoc); !ok || !strings.Contains(s, "导出的正文") || strings.Contains(s, "color:red") {
		t.Errorf("html-as-doc not parsed correctly: ok=%v out=%q", ok, s)
	}

	// 5) 真正的老 .xls 二进制（OLE 头）也要提示
	if s, ok := parseOfficeText("旧表.xls", ole); !ok || !strings.Contains(s, "旧版二进制") {
		t.Errorf("ole xls should yield hint: ok=%v out=%q", ok, s)
	}
}

// --- 截断上限 ---

func TestCapOfficeText(t *testing.T) {
	long := strings.Repeat("中", officeMaxOutBytes) // 3 字节/字，远超上限
	out := capOfficeText(long)
	if len(out) > officeMaxOutBytes+64 {
		t.Errorf("capOfficeText did not cap: %d bytes", len(out))
	}
	if !strings.Contains(out, "已截断") {
		t.Error("capOfficeText should append truncation marker")
	}
	if !utf8.ValidString(out) {
		t.Error("capOfficeText must not break UTF-8 sequences")
	}
}
