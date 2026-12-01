package main

import (
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func TestDecodeHeaderChinese(t *testing.T) {
	got := DecodeHeader("=?UTF-8?B?5L2g5aW9?=")
	if got != "你好" {
		t.Fatalf("期望 你好，实际 %q", got)
	}
}

func TestParseMailGBKPlainText(t *testing.T) {
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("中文编码测试"))
	if err != nil {
		t.Fatal(err)
	}
	raw := "From: a@example.com\r\n" +
		"Subject: =?UTF-8?B?5L2g5aW9?=\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=gbk\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n" + string(gbk)

	body, err := ParseMail(strings.NewReader(raw), 64)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.Text, "中文编码测试") {
		t.Fatalf("GBK 正文没解码出来: %q", body.Text)
	}
}

func TestParseMailBase64PlainText(t *testing.T) {
	raw := "From: a@example.com\r\n" +
		"Subject: test\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		"5L2g5aW977yM5LiW55WM\r\n"

	body, err := ParseMail(strings.NewReader(raw), 64)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.Text, "你好，世界") {
		t.Fatalf("base64 正文没解码出来: %q", body.Text)
	}
}

func TestHTMLCleanupStripsStyleAndScript(t *testing.T) {
	raw := "<html><head><style>.x{color:red}</style><title>t</title></head>" +
		"<body><p>第一段</p><script>alert('x')</script><p>第二段</p></body></html>"
	out := convertHTMLToMarkdown(raw)
	for _, bad := range []string{"color:red", "alert", "<style", "<script"} {
		if strings.Contains(out, bad) {
			t.Fatalf("清洗后仍残留 %q: %q", bad, out)
		}
	}
	if !strings.Contains(out, "第一段") || !strings.Contains(out, "第二段") {
		t.Fatalf("正文内容丢了: %q", out)
	}
}

func TestSafeByteCutKeepsUTF8(t *testing.T) {
	s := "中文截断测试"
	cut := safeByteCut(s, 7)
	if !strings.HasPrefix("中文截断测试", cut) {
		t.Fatalf("截断结果不是原文前缀: %q", cut)
	}
	if len(cut) > 7 {
		t.Fatalf("截断超长: %q", cut)
	}
}

func TestEllipsisByDisplayWidth(t *testing.T) {
	if got := Ellipsis("abcdef", 4); DisplayWidth(got) > 4 {
		t.Fatalf("超宽: %q", got)
	}
	if got := Ellipsis("中文中文中文", 6); DisplayWidth(got) > 6 {
		t.Fatalf("中文超宽: %q", got)
	}
}
