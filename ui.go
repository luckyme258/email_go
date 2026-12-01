package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"unicode"
)

type UI struct {
	reader *bufio.Reader
}

// NewUI 全程序只创建一个，避免多个 bufio 抢同一个 stdin 导致输入被吞掉。
func NewUI() *UI {
	return &UI{reader: bufio.NewReaderSize(os.Stdin, 1<<20)}
}

func (ui *UI) ReadLine(prompt string) string {
	fmt.Print(prompt)
	if ui.reader == nil {
		return "q"
	}
	line, err := ui.reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		// stdin 已关闭（管道/重定向），直接按退出处理，避免空输入把主循环刷成死循环。
		return "q"
	}
	return strings.TrimSpace(line)
}

func (ui *UI) Confirm(prompt string) bool {
	in := strings.ToLower(ui.ReadLine(prompt + " (y/N): "))
	return in == "y" || in == "yes"
}

func (ui *UI) Header(title string) {
	fmt.Println()
	fmt.Println(strings.Repeat("=", 78))
	fmt.Printf("  %s\n", title)
	fmt.Println(strings.Repeat("=", 78))
}

func (ui *UI) Error(err error) {
	fmt.Printf("\n❌ %v\n", err)
}

func (ui *UI) Success(msg string) {
	fmt.Printf("\n✓ %s\n", msg)
}

func (ui *UI) Info(msg string) {
	fmt.Printf("• %s\n", msg)
}

// RuneWidth 粗略计算终端显示宽度：CJK 与常见 emoji 记 2 列。
func RuneWidth(r rune) int {
	switch {
	case r == 0:
		return 0
	case r < 32:
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F,
		r >= 0x2E80 && r <= 0x303E,
		r >= 0x3041 && r <= 0x33FF,
		r >= 0x3400 && r <= 0x4DBF,
		r >= 0x4E00 && r <= 0x9FFF,
		r >= 0xA000 && r <= 0xA4CF,
		r >= 0xAC00 && r <= 0xD7A3,
		r >= 0xF900 && r <= 0xFAFF,
		r >= 0xFE10 && r <= 0xFE19,
		r >= 0xFE30 && r <= 0xFE6F,
		r >= 0xFF00 && r <= 0xFF60,
		r >= 0xFFE0 && r <= 0xFFE6,
		r >= 0x1F300 && r <= 0x1F64F,
		r >= 0x1F680 && r <= 0x1F6FF,
		r >= 0x1F900 && r <= 0x1F9FF,
		r >= 0x20000 && r <= 0x3FFFD:
		return true
	}
	return false
}

func DisplayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += RuneWidth(r)
	}
	return w
}

// pad 按显示宽度右侧补空格，中文表格才不会错位。
func pad(s string, width int) string {
	w := DisplayWidth(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func clip(s string, width int) string {
	if DisplayWidth(s) <= width {
		return s
	}
	return Ellipsis(s, width)
}

func (ui *UI) MailTable(messages []MailSummary, page, pageSize int) {
	if len(messages) == 0 {
		fmt.Println("\n📭 没有可显示的邮件")
		return
	}
	total := len(messages)
	start := page * pageSize
	if start >= total {
		fmt.Println("\n已经翻到底了")
		return
	}
	end := start + pageSize
	if end > total {
		end = total
	}

	fmt.Printf("\n第 %d/%d 页 ｜ 已加载 %d 封\n",
		page+1, (total+pageSize-1)/pageSize, total)
	fmt.Println(strings.Repeat("-", 96))
	fmt.Println(pad("", 3) + pad("序", 5) + pad("状态", 7) + pad("发件人", 26) + pad("主题", 40) + pad("日期", 13) + "大小")
	fmt.Println(strings.Repeat("-", 96))

	for i := start; i < end; i++ {
		msg := messages[i]
		state := "●未读"
		if msg.Seen {
			state = " 已读"
		}
		date := ""
		if !msg.Date.IsZero() {
			date = msg.Date.Local().Format("01-02 15:04")
		}
		fmt.Println(
			pad("", 3) +
				pad(fmt.Sprintf("%d", i+1), 5) +
				pad(state, 7) +
				pad(clip(msg.From, 26), 26) +
				pad(clip(subjectOrPlaceholder(msg.Subject), 40), 40) +
				pad(date, 13) +
				fmtSize(msg.Size))
	}
	fmt.Println(strings.Repeat("-", 96))
}

func (ui *UI) MailDetail(msg MailSummary, body *MailBody) {
	ui.Header("📧 邮件详情")
	fmt.Printf("发件人 : %s\n", msg.From)
	fmt.Printf("主题   : %s\n", subjectOrPlaceholder(msg.Subject))
	fmt.Printf("日期   : %s\n", msg.Date.Local().Format("2006-01-02 15:04:05"))
	fmt.Printf("大小   : %s ｜ 状态: %s\n", fmtSize(msg.Size), seenText(msg.Seen))
	if body.Truncated {
		fmt.Println("提示   : 邮件体量过大，仅显示前 32MB")
	}
	fmt.Println(strings.Repeat("-", 78))
	fmt.Println(body.Text)
	fmt.Println(strings.Repeat("-", 78))

	if len(body.Attachments) > 0 {
		fmt.Printf("\n📎 附件 %d 个：\n", len(body.Attachments))
		for i, a := range body.Attachments {
			size := "超过上限未载入"
			if a.Size >= 0 {
				size = fmtSize(uint32(a.Size))
			}
			fmt.Printf("   %d) %s (%s)\n", i+1, a.Name, size)
		}
		fmt.Println("   输入 w<序号> 保存该邮件的全部附件")
	}
}

func seenText(seen bool) string {
	if seen {
		return "已读"
	}
	return "未读"
}

func subjectOrPlaceholder(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(无主题)"
	}
	return s
}
