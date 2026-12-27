package upstream

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func makeDataURL(mime string, raw []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw)
}

func makeZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry: %v", err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("write zip entry: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestAttachmentTextPlainAndMissing(t *testing.T) {
	part := model.ContentPart{
		Type: "file", FileName: "note.txt", MimeType: "text/plain",
		Data: base64.StdEncoding.EncodeToString([]byte("hello attachment")),
	}
	text := AttachmentText(part, AttachmentTextLimit)
	if text != "[附件 note.txt 的内容]\nhello attachment" {
		t.Fatalf("unexpected text: %q", text)
	}
	missing := AttachmentText(model.ContentPart{Type: "file", FileName: "x.bin"}, AttachmentTextLimit)
	if missing != "[附件 x.bin：内容未内联，无法读取]" {
		t.Fatalf("unexpected missing text: %q", missing)
	}
	video := AttachmentText(model.ContentPart{
		Type: "file", FileName: "a.mp4", MimeType: "video/mp4",
		Data: base64.StdEncoding.EncodeToString([]byte("1234")),
	}, AttachmentTextLimit)
	if !strings.Contains(video, "当前通道不支持音视频输入") {
		t.Fatalf("unexpected video text: %q", video)
	}
}

func TestAttachmentTextDocx(t *testing.T) {
	docx := makeZip(t, map[string]string{
		"word/document.xml": `<w:document><w:body><w:p><w:r><w:t>你好</w:t></w:r></w:p><w:p><w:r><w:t>世界</w:t></w:r></w:p></w:body></w:document>`,
	})
	part := model.ContentPart{
		Type: "file", FileName: "demo.docx",
		MimeType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		Data:     base64.StdEncoding.EncodeToString(docx),
	}
	text := AttachmentText(part, AttachmentTextLimit)
	if !strings.HasPrefix(text, "[附件 demo.docx 的文字内容]\n") {
		t.Fatalf("unexpected docx text: %q", text)
	}
	if !strings.Contains(text, "你好") || !strings.Contains(text, "世界") {
		t.Fatalf("docx text missing content: %q", text)
	}
}

func TestAttachmentTextXlsx(t *testing.T) {
	xlsx := makeZip(t, map[string]string{
		"xl/sharedStrings.xml":     `<sst><si><t>名称</t></si><si><t>数值</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData><row><c t="s"><v>0</v></c><c t="s"><v>1</v></c></row><row><c><v>42</v></c></row></sheetData></worksheet>`,
	})
	part := model.ContentPart{
		Type: "file", FileName: "demo.xlsx",
		MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		Data:     base64.StdEncoding.EncodeToString(xlsx),
	}
	text := AttachmentText(part, AttachmentTextLimit)
	if !strings.Contains(text, "名称\t数值") || !strings.Contains(text, "42") {
		t.Fatalf("unexpected xlsx text: %q", text)
	}
}

func TestAttachmentTextPDF(t *testing.T) {
	raw := []byte("%PDF-1.4\nstream\nBT (Hello PDF) Tj ET\nendstream\n%%EOF")
	part := model.ContentPart{
		Type: "file", FileName: "demo.pdf", MimeType: "application/pdf",
		Data: base64.StdEncoding.EncodeToString(raw),
	}
	text := AttachmentText(part, AttachmentTextLimit)
	if !strings.Contains(text, "Hello PDF") {
		t.Fatalf("unexpected pdf text: %q", text)
	}
}

func TestConvertMessagesFileAttachment(t *testing.T) {
	messages := []model.Message{{
		Role: model.RoleUser,
		Content: []model.ContentPart{
			{Type: "text", Text: "see file"},
			{Type: "file", FileName: "note.txt", MimeType: "text/plain", Data: base64.StdEncoding.EncodeToString([]byte("body"))},
		},
	}}
	converted := ConvertMessages(messages)
	if len(converted) != 1 || converted[0]["role"] != "user" {
		t.Fatalf("unexpected converted: %+v", converted)
	}
	content, _ := converted[0]["content"].([]map[string]any)
	joined := ""
	for _, block := range content {
		if text, ok := block["text"].(string); ok {
			joined += text
		}
	}
	if !strings.Contains(joined, "[附件 note.txt 的内容]") {
		t.Fatalf("attachment not converted: %q", joined)
	}
}
