package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func sanitizeFilename(name string) string {
	bad := []string{`/`, `\`, `:`, `*`, `?`, `"`, `<`, `>`, `|`}
	for _, b := range bad {
		name = strings.ReplaceAll(name, b, "_")
	}
	name = CleanText(name)
	name = strings.TrimSpace(strings.Trim(name, "."))
	if name == "" {
		name = "未命名"
	}
	if runes := []rune(name); len(runes) > 60 {
		name = string(runes[:60])
	}
	return name
}

func mailFilePath(msg MailSummary, cfg ReadingConfig) string {
	dir := filepath.Join(ConfigDir, "downloads")
	_ = os.MkdirAll(dir, 0o755)

	date := time.Time{}.Format("2006-01-02")
	if !msg.Date.IsZero() {
		date = msg.Date.Local().Format("2006-01-02")
	}
	name := fmt.Sprintf("%s_%s_%s_%d.md", date, sanitizeFilename(msg.From), sanitizeFilename(subjectOrPlaceholder(msg.Subject)), msg.UID)
	return filepath.Join(dir, name)
}

func saveToMarkdown(path string, msg MailSummary, body *MailBody) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", subjectOrPlaceholder(msg.Subject))
	fmt.Fprintf(&b, "**发件人:** %s\n\n", msg.From)
	fmt.Fprintf(&b, "**日期:** %s\n\n", msg.Date.Local().Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "**UID:** %d\n\n", msg.UID)
	if len(body.Attachments) > 0 {
		b.WriteString("**附件:**\n\n")
		for _, a := range body.Attachments {
			size := "超过上限未载入"
			if a.Size >= 0 {
				size = fmtSize(uint32(a.Size))
			}
			fmt.Fprintf(&b, "- %s (%s)\n", a.Name, size)
		}
		b.WriteString("\n")
	}
	b.WriteString("---\n\n")
	b.WriteString(body.Text)
	b.WriteString("\n")
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func openWithTypora(path, typoraPath string) error {
	if strings.TrimSpace(typoraPath) == "" {
		return fmt.Errorf("未配置 typora_path")
	}
	return exec.Command(typoraPath, path).Start()
}

// openMailInTypora 按配置决定复用已有文件还是覆盖重写。
func openMailInTypora(msg MailSummary, body *MailBody, cfg ReadingConfig) error {
	path := mailFilePath(msg, cfg)

	if cfg.Reuse() {
		if st, err := os.Stat(path); err == nil {
			fresh := true
			if cfg.CacheTTLHours > 0 {
				fresh = time.Since(st.ModTime()) < time.Duration(cfg.CacheTTLHours)*time.Hour
			}
			if !fresh {
				if err := saveToMarkdown(path, msg, body); err != nil {
					return err
				}
				fmt.Printf("📝 已刷新过期文件: %s\n", path)
			}
			return openWithTypora(path, cfg.TyporaPath)
		}
	}

	if err := saveToMarkdown(path, msg, body); err != nil {
		return err
	}
	fmt.Printf("📁 已保存: %s\n", path)
	return openWithTypora(path, cfg.TyporaPath)
}

func SaveAttachments(msg MailSummary, body *MailBody, dir string) (int, error) {
	if len(body.Attachments) == 0 {
		return 0, nil
	}
	attDir := filepath.Join(dir, "attachments", sanitizeFilename(subjectOrPlaceholder(msg.Subject)))
	if err := os.MkdirAll(attDir, 0o755); err != nil {
		return 0, err
	}
	saved := 0
	for _, a := range body.Attachments {
		if len(a.Data) == 0 {
			continue
		}
		target := filepath.Join(attDir, sanitizeFilename(a.Name))
		if err := os.WriteFile(target, a.Data, 0o644); err != nil {
			return saved, err
		}
		fmt.Printf("📎 %s → %s\n", a.Name, target)
		saved++
	}
	return saved, nil
}
