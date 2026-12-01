package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"mime"
	"regexp"
	"strings"
	"unicode/utf8"

	md "github.com/JohannesKaufmann/html-to-markdown"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html/charset"
)

func init() {
	// go-message 默认不认 gbk/big5，遇到这类邮件会整封解析失败。
	// 注册后 CTE 解码和字符集转码都由库统一处理，正文出来就是 UTF-8。
	message.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		return charset.NewReaderLabel(label, input)
	}
	buildDangerRegexps()
}

const (
	// hardCap 是单封邮件正文的硬上限：超过就标记截断并丢弃连接，避免半读导致 IMAP 流错位。
	hardCap = 32 << 20
	// 单个附件内存上限与全部附件总上限。
	maxOneAttachment  = 25 << 20
	maxAllAttachments = 60 << 20
)

type Attachment struct {
	Name string
	Size int
	Data []byte
}

type MailBody struct {
	Text string
	// HTML 是净化后的原始 HTML 正文（GUI 用它保留邮件原始排版）。
	// 没有 HTML 版本时为空字符串，由调用方回退到 Text。
	HTML        string
	Inline      map[string]string // Content-ID -> data URI，供 HTML 内联图片使用
	Attachments []Attachment
	Truncated   bool
}

// DecodeHeader 解码 =?UTF-8?B?...?= 之类的编码头，并兼容服务器给的 GBK/GB2312 字集声明。
func DecodeHeader(s string) string {
	if s == "" {
		return ""
	}
	dec := new(mime.WordDecoder)
	dec.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		return charset.NewReaderLabel(label, input)
	}
	out, err := dec.DecodeHeader(s)
	if err != nil {
		if out != "" {
			return CleanText(out)
		}
		return CleanText(s)
	}
	return CleanText(out)
}

// ParseMail 把一个 message/rfc822 流解析成正文与附件。
// r 必须是完整可读的：这里不做网络截断，只做解析上限，截断时会打 Truncated 标记让上层重连。
func ParseMail(r io.Reader, maxBodyKB int) (*MailBody, error) {
	data, err := io.ReadAll(io.LimitReader(r, hardCap+1))
	if err != nil {
		return nil, err
	}
	body := &MailBody{}
	if len(data) > hardCap {
		data = data[:hardCap]
		body.Truncated = true
	}

	mr, err := mail.CreateReader(bytes.NewReader(data))
	if err != nil {
		// 不是合法 MIME 的邮件：退化成纯文本，总比报错丢掉内容强。
		body.Text = CleanBody(string(data))
		return body, nil
	}
	defer mr.Close()

	var plainText, htmlText string
	maxBody := 0
	if maxBodyKB > 0 {
		maxBody = maxBodyKB * 1024
	}
	attTotal := 0
	inlineTotal := 0
	const maxInlineOne = 512 << 10
	const maxInlineTotal = 4 << 20

	for {
		p, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			// 关键修复：原来的 continue 在解析器持续报错时会原地打转，造成"卡住"。
			break
		}

		switch h := p.Header.(type) {
		case *mail.InlineHeader:
			ct := h.Get("Content-Type")
			mediaType, _, _ := mime.ParseMediaType(ct)

			// 内嵌图片（正文里用 cid: 引用的那张图）转成 data URI，
			// 这样 GUI 不联网也能把邮件原图显示出来，同时避免外链追踪像素。
			if strings.HasPrefix(mediaType, "image/") {
				cid := strings.Trim(h.Get("Content-ID"), "<> \t\"")
				if cid != "" && inlineTotal < maxInlineTotal {
					blob, _ := io.ReadAll(io.LimitReader(p.Body, maxInlineOne))
					inlineTotal += len(blob)
					if len(blob) > 0 {
						if body.Inline == nil {
							body.Inline = make(map[string]string)
						}
						body.Inline[cid] = "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(blob)
					}
				}
				continue
			}

			if !strings.HasPrefix(mediaType, "text/") {
				continue
			}
			text := readPartText(p.Body, maxBody)
			switch {
			case mediaType == "text/plain" && plainText == "":
				plainText = text
			case mediaType == "text/html" && htmlText == "":
				htmlText = text
			}

		case *mail.AttachmentHeader:
			name, ferr := h.Filename()
			if ferr != nil || name == "" {
				name = "attachment"
			}
			limit := int64(maxOneAttachment)
			if attTotal >= maxAllAttachments {
				body.Attachments = append(body.Attachments, Attachment{Name: name, Size: -1})
				continue
			}
			if rem := maxAllAttachments - attTotal; rem < int(limit) {
				limit = int64(rem)
			}
			blob, _ := io.ReadAll(io.LimitReader(p.Body, limit))
			attTotal += len(blob)
			body.Attachments = append(body.Attachments, Attachment{Name: name, Size: len(blob), Data: blob})
		}
	}

	body.Text = pickBody(plainText, htmlText)
	if strings.TrimSpace(body.Text) == "" {
		body.Text = "[无正文内容]"
	}
	if htmlText != "" {
		body.HTML = sanitizeMailHTML(htmlText, body.Inline)
	}
	return body, nil
}

// 危险标签整块剥掉（含内容），避免邮件里的脚本/表单影响外层界面。
// Go 的正则不支持反向引用，所以按标签逐个编译。
var (
	reDangerBlock []*regexp.Regexp
	reVoidTag     = regexp.MustCompile(`(?is)<(meta|link|base|input|button|source)\b[^>/]*/?>`)
	reEventAttr   = regexp.MustCompile(`(?is)\son[a-z]+\s*=\s*("[^"]*"|'[^']*'|[^\s>]+)`)
	reJsURL       = regexp.MustCompile(`(?is)javascript:`)
	reCidRef      = regexp.MustCompile(`(?i)cid:([^"'\s)>]+)`)
)

func buildDangerRegexps() {
	for _, tag := range []string{"script", "iframe", "object", "embed", "form", "textarea", "noscript", "svg"} {
		reDangerBlock = append(reDangerBlock,
			regexp.MustCompile(`(?is)<`+tag+`\b[^>]*>.*?</`+tag+`\s*>`),
			regexp.MustCompile(`(?is)<`+tag+`\b[^>]*/?>`),
		)
	}
}

// sanitizeMailHTML 去掉会破坏外层页面的部分，并把 cid: 图片换成内嵌 data URI。
// 注意：样式一定要保留，HTML 邮件失去 CSS 就退化成一堆乱序文字。
func sanitizeMailHTML(raw string, inline map[string]string) string {
	out := raw
	for _, re := range reDangerBlock {
		out = re.ReplaceAllString(out, "")
	}
	out = reVoidTag.ReplaceAllString(out, "")
	out = reEventAttr.ReplaceAllString(out, "")
	out = reJsURL.ReplaceAllString(out, "#")
	if len(inline) > 0 {
		out = reCidRef.ReplaceAllStringFunc(out, func(m string) string {
			cid := m[len("cid:"):]
			if uri, ok := inline[cid]; ok {
				return uri
			}
			if uri, ok := inline[strings.Trim(cid, "<>")]; ok {
				return uri
			}
			return m
		})
	}
	return out
}

func pickBody(plain, htmlPart string) string {
	plain = strings.TrimSpace(plain)
	if plain == "" {
		return CleanBody(convertHTMLToMarkdown(htmlPart))
	}
	// 很多邮件只给一句"请用 HTML 查看"，这种 plain 部分没有价值。
	if htmlPart != "" && utf8.RuneCountInString(plain) < 60 && utf8.RuneCountInString(htmlPart) > 200 {
		return CleanBody(convertHTMLToMarkdown(htmlPart))
	}
	return CleanBody(plain)
}

func readPartText(r io.Reader, maxBytes int) string {
	// p.Body 已由 go-message 完成 CTE 解码与字符集转换，这里只做限额与清理。
	b, _ := io.ReadAll(r)
	out := CleanText(string(b))
	if maxBytes > 0 && len(out) > maxBytes {
		text := safeByteCut(out, maxBytes)
		return text + "\n\n[正文超过上限，已截断]"
	}
	return out
}

func mustCompile(expr string) *regexp.Regexp { return regexp.MustCompile(expr) }

var (
	reScript  = mustCompile(`(?is)<script[^>]*>.*?</script>`)
	reStyle   = mustCompile(`(?is)<style[^>]*>.*?</style>`)
	reHead    = mustCompile(`(?is)<head[^>]*>.*?</head>`)
	reMetaTag = mustCompile(`(?is)<(meta|link|base)[^>]*>`)
	reComment = mustCompile(`(?s)<!--.*?-->`)
	reDataURI = mustCompile(`(?is)data:[a-z]+/[a-z0-9.+-]+;base64,[a-z0-9+/=\s]{80,}`)
	reAnyTag  = mustCompile(`(?s)<[^>]*>`)
	reCID     = mustCompile(`(?i)cid:[^)\s"'<>]+`)
	reBlank3  = mustCompile(`\n{3,}`)
)

// convertHTMLToMarkdown 先把样式/脚本/标题栏这些会污染正文的块剥掉，再转 Markdown。
// 这是"html 源码影响可读性"的直接对症处理。
func convertHTMLToMarkdown(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	s := reComment.ReplaceAllString(raw, "")
	s = reScript.ReplaceAllString(s, "")
	s = reStyle.ReplaceAllString(s, "")
	s = reHead.ReplaceAllString(s, "")
	s = reMetaTag.ReplaceAllString(s, "")
	s = reDataURI.ReplaceAllString(s, "![内联图片已省略]")
	s = reCID.ReplaceAllString(s, "")

	conv := md.NewConverter("", true, nil)
	out, err := conv.ConvertString(s)
	if err != nil || strings.TrimSpace(out) == "" {
		return CleanText(html.UnescapeString(reAnyTag.ReplaceAllString(s, "\n")))
	}
	return CleanText(out)
}

// CleanBody 做正文级清理：统一换行、去行尾空白、压缩空行。
func CleanBody(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = CleanText(s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\u00a0")
	}
	s = strings.Join(lines, "\n")
	s = reBlank3.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// CleanText 去掉零宽字符、控制字符，并把不换行空格折成普通空格。
func CleanText(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\ufeff', '\u2060':
			return -1
		case '\u00a0':
			return ' '
		case '\u3000':
			return ' '
		}
		if r < 32 && r != '\n' && r != '\t' && r != '\r' {
			return -1
		}
		if r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// safeByteCut 按字节上限截断但保证不切断 UTF-8 字符（原来 body[:800] 会直接切出乱码）。
func safeByteCut(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	b := []byte(s[:maxBytes])
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

// Ellipsis 是给列表用的按显示宽度截断，返回纯文本（不带补位）。
func Ellipsis(s string, maxWidth int) string {
	if maxWidth <= 0 {
		return s
	}
	if DisplayWidth(s) <= maxWidth {
		return s
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := RuneWidth(r)
		if w+rw > maxWidth-1 {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	b.WriteString("…")
	return b.String()
}

func fmtSize(n uint32) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0fK", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}
