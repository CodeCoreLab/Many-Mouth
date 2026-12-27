package oneclick

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func TestBuildBatEmptyHelper(t *testing.T) {
	if _, err := BuildBat("http://relay", "CODE", nil); err == nil || err.Error() != "helper source is empty" {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildBat(t *testing.T) {
	helper := bytes.Repeat([]byte("print('hello world')\n"), 20)
	bat, err := BuildBat("http://127.0.0.1:18792", "ABC123", helper)
	if err != nil {
		t.Fatalf("BuildBat: %v", err)
	}
	text := string(bat)
	if !strings.HasPrefix(text, "@echo off\r\nchcp 65001 >nul\r\n") {
		t.Fatalf("开头不正确: %q", text[:40])
	}
	if !strings.HasSuffix(text, "exit /b %RC%\r\n") {
		t.Fatalf("结尾不正确")
	}
	if strings.Contains(strings.ReplaceAll(text, "\r\n", ""), "\n") {
		t.Fatalf("应全部为 CRLF 换行")
	}
	if !strings.Contains(text, "set \"RELAY=http://127.0.0.1:18792\"\r\n") {
		t.Fatalf("缺少 RELAY 设置")
	}
	if !strings.Contains(text, "set \"CODE=ABC123\"\r\n") {
		t.Fatalf("缺少 CODE 设置")
	}
	if !strings.Contains(text, `certutil -decode "%TMPDIR%\helper.b64" "%TMPDIR%\login_helper.py" >nul 2>nul`) {
		t.Fatalf("缺少 certutil 解码行")
	}
	if !strings.Contains(text, `%PY% "%TMPDIR%\login_helper.py" --relay "%RELAY%" --code "%CODE%"`) {
		t.Fatalf("缺少 helper 调用行")
	}

	const startMarker = "> \"%TMPDIR%\\helper.b64\" (\r\n"
	const endMarker = "\r\n)\r\n"
	start := strings.Index(text, startMarker)
	if start < 0 {
		t.Fatalf("缺少 payload 起始标记")
	}
	rest := text[start+len(startMarker):]
	end := strings.Index(rest, endMarker)
	if end < 0 {
		t.Fatalf("缺少 payload 结束标记")
	}
	payload := rest[:end]
	lines := strings.Split(payload, "\r\n")
	encoded := base64.StdEncoding.EncodeToString(helper)
	wantLines := (len(encoded) + 75) / 76
	if len(lines) != wantLines {
		t.Fatalf("payload 行数 = %d, want %d", len(lines), wantLines)
	}
	var joined strings.Builder
	for _, line := range lines {
		if !strings.HasPrefix(line, "echo ") {
			t.Fatalf("payload 行应以 echo 开头: %q", line)
		}
		chunk := strings.TrimPrefix(line, "echo ")
		if len(chunk) > 76 {
			t.Fatalf("base64 行超过 76 字符: %d", len(chunk))
		}
		joined.WriteString(chunk)
	}
	decoded, err := base64.StdEncoding.DecodeString(joined.String())
	if err != nil {
		t.Fatalf("base64 解码失败: %v", err)
	}
	if !bytes.Equal(decoded, helper) {
		t.Fatalf("payload 解码后与 helper 不一致")
	}
}
