package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// 临时诊断：真实连接并列出文件夹，确认 LIST 是否卡住。
// 只在 EMAIL_GO_LIVE=1 时运行。
func TestLiveList(t *testing.T) {
	if os.Getenv("EMAIL_GO_LIVE") == "" {
		t.Skip("set EMAIL_GO_LIVE=1 to run")
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}

	for name, acc := range cfg.Accounts {
		if _, err := acc.ResolvePassword(); err != nil {
			t.Logf("[%s] 无法解析授权码: %v", name, err)
			continue
		}
		c := NewMailClient(acc, cfg.General)
		start := time.Now()
		if err := c.Connect(); err != nil {
			t.Logf("[%s] 连接失败(%s): %v", name, time.Since(start).Round(time.Millisecond), err)
			continue
		}
		start = time.Now()
		folders, ferr := c.Folders()
		t.Logf("[%s] Folders 用时 %s，结果 %d 个: %v，err=%v",
			name, time.Since(start).Round(time.Millisecond), len(folders), folders, ferr)

		// 切到一个非收件箱的文件夹，确认索引与缓存都被重置、列表仍然能拉出来
		if ferr == nil {
			target := ""
			for _, f := range folders {
				if f != "INBOX" && f != inboxName && !strings.Contains(f, "/") {
					target = f
					break
				}
			}
			if target != "" {
				start = time.Now()
				c.SetMailbox(target)
				msgs, lerr := c.List(5)
				if len(msgs) > 0 {
					b, berr := c.Body(msgs[0].UID)
					t.Logf("[%s] 切到 %q：用时 %s，拉到 %d 封，首封正文 err=%v 长度=%d",
						name, target, time.Since(start).Round(time.Millisecond), len(msgs), berr, len(b.Text))
				} else {
					t.Logf("[%s] 切到 %q：用时 %s，%d 封，err=%v",
						name, target, time.Since(start).Round(time.Millisecond), len(msgs), lerr)
				}
			}
		}
		c.Disconnect()
	}
}
