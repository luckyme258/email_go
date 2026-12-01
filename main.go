package main

import (
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
)

// activeClient 让 Ctrl+C 也能先把 IMAP 连接收干净，而不是直接撕掉。
var activeClient atomic.Pointer[MailClient]

func main() {
	// GUI 模式：窗口和界面全在 WebView2 里跑，CLI 逻辑保持不变。
	if wantsGUI(os.Args[1:]) {
		runGUI()
		return
	}

	cfg, err := loadConfig()
	if err != nil {
		fmt.Printf("❌ %v\n\n", err)
		fmt.Println("请复制 login.example.json 为 login.json 并填好账户信息：")
		fmt.Println("  copy login.example.json login.json")
		fmt.Printf("\n当前工作目录: %s\n", mustCwd())
		return
	}

	ui := NewUI()
	installSignalHandler()

	names := make([]string, 0, len(cfg.Accounts))
	for n := range cfg.Accounts {
		names = append(names, n)
	}
	sort.Strings(names)

	plainWarned := false
	for {
		ui.Header("📧 轻量邮件阅读器")
		for i, name := range names {
			acc := cfg.Accounts[name]
			tag := ""
			if acc.HasPlaintextPassword() && !plainWarned {
				tag = "  ⚠️明文密码"
			}
			fmt.Printf("  %d. %-12s %s%s\n", i+1, name, acc.Email, tag)
		}
		fmt.Println("  0. 退出")

		in := ui.ReadLine("\n选择账户: ")
		if in == "0" || in == "q" {
			fmt.Println("再见 👋")
			return
		}
		idx, perr := strconv.Atoi(in)
		if perr != nil || idx < 1 || idx > len(names) {
			fmt.Println("无效的选择")
			continue
		}

		acc := cfg.Accounts[names[idx-1]]
		if acc.HasPlaintextPassword() && !plainWarned {
			plainWarned = true
			fmt.Println("\n⚠️ 该账户密码以明文写在 login.json 里。")
			fmt.Println("   建议改用 password_env 指向环境变量，并把 login.json 加入 .gitignore。")
		}
		runSession(ui, names[idx-1], acc, cfg.General)
	}
}

func installSignalHandler() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		<-sig
		fmt.Println("\n正在断开连接...")
		if c := activeClient.Load(); c != nil {
			c.Disconnect()
		}
		os.Exit(0)
	}()
}

func mustCwd() string {
	d, err := os.Getwd()
	if err != nil {
		return "."
	}
	return d
}

func runSession(ui *UI, name string, acc LoginInfo, g GeneralConfig) {
	ui.Header(fmt.Sprintf("连接 %s — %s", name, acc.Email))
	fmt.Println("正在连接（超时会直接报错，不会静默等待）...")

	cli := NewMailClient(acc, g)
	activeClient.Store(cli)
	defer func() {
		cli.Disconnect()
		activeClient.Store(nil)
	}()

	if err := cli.Connect(); err != nil {
		ui.Error(err)
		if isAuthError(err) {
			fmt.Println("\n⚠️ 服务器拒绝了这个账户的授权码（可能已过期或被重置）。")
			fmt.Println("   更新方式二选一：")
			fmt.Printf("   1. 编辑 %s，把 accounts.%s.password 换成新授权码\n", ConfigPath, name)
			fmt.Printf("   2. 设置环境变量并把 password_env 指向它（推荐）\n")
			fmt.Println("   图形界面下也可以直接点「授权码」按钮在程序里更新。")
		}
		ui.ReadLine("\n按回车返回账户列表...")
		return
	}
	ui.Success("连接成功")

	fmt.Println("\n正在拉取邮件列表...")
	all, err := cli.List(g.DefaultLimit)
	if err != nil {
		ui.Error(err)
		ui.ReadLine("\n按回车返回账户列表...")
		return
	}
	if len(all) == 0 {
		fmt.Println("\n📭 收件箱是空的")
		ui.ReadLine("\n按回车返回账户列表...")
		return
	}
	fmt.Printf("✓ 已加载 %d 封\n", len(all))

	page := 0
	pageSize := g.PageSize
	filter := ""
	view := all

	applyFilter := func() {
		if filter == "" {
			view = all
		} else {
			view = SearchLocal(all, filter)
		}
		if page > 0 && page*pageSize >= len(view) {
			page = 0
		}
	}

	reload := func(n int) bool {
		if n <= 0 {
			n = g.DefaultLimit
		}
		cli.Refresh()
		list, lerr := cli.List(n)
		if lerr != nil {
			ui.Error(lerr)
			return false
		}
		all = list
		applyFilter()
		return true
	}

	markSeen := func(uid uint32) {
		for i := range all {
			if all[i].UID == uid {
				all[i].Seen = true
			}
		}
		for i := range view {
			if view[i].UID == uid {
				view[i].Seen = true
			}
		}
	}

	for {
		ui.MailTable(view, page, pageSize)
		if filter != "" {
			fmt.Printf("🔎 当前搜索: %q，命中 %d 封（输入 c 清除）\n", filter, len(view))
		}
		fmt.Println("命令: [序号]阅读 | d[序号]删除 | w[序号]存附件 | n下一页 | p上一页 | m加载更多 | r刷新 | /关键词 搜索 | c清除 | q退出")

		cmd := ui.ReadLine("\n> ")
		if cmd == "" {
			continue
		}

		switch {
		case cmd == "q":
			fmt.Println("再见 👋")
			return

		case cmd == "n":
			if (page+1)*pageSize < len(view) {
				page++
			} else {
				fmt.Println("已经是最后一页，输入 m 加载更多")
			}

		case cmd == "p":
			if page > 0 {
				page--
			} else {
				fmt.Println("已经是第一页")
			}

		case cmd == "r":
			fmt.Print("刷新中...")
			if reload(len(all)) {
				fmt.Println(" ✓")
			}

		case cmd == "m":
			if filter != "" {
				fmt.Println("搜索状态下不能加载更多，先按 c 清除搜索")
				continue
			}
			fmt.Print("加载更多...")
			add, merr := cli.More(g.DefaultLimit)
			if merr != nil {
				fmt.Println()
				ui.Error(merr)
				continue
			}
			if len(add) == 0 {
				fmt.Println(" 已经到底了")
				continue
			}
			all = append(all, add...)
			applyFilter()
			fmt.Printf(" ✓ 新增 %d 封\n", len(add))

		case cmd == "c":
			filter = ""
			page = 0
			applyFilter()
			fmt.Println("已清除搜索")

		case strings.HasPrefix(cmd, "/"):
			filter = strings.TrimSpace(strings.TrimPrefix(cmd, "/"))
			page = 0
			applyFilter()
			fmt.Printf("搜索 %q：命中 %d 封\n", filter, len(view))

		case strings.HasPrefix(cmd, "d"):
			msg, ok := pickMail(view, strings.TrimPrefix(cmd, "d"))
			if !ok {
				fmt.Println("用法: d<序号>")
				continue
			}
			if g.ConfirmDeleteEnabled() &&
				!ui.Confirm(fmt.Sprintf("删除「%s」", clip(subjectOrPlaceholder(msg.Subject), 40))) {
				fmt.Println("已取消")
				continue
			}
			expunged, derr := cli.Delete(msg.UID)
			if derr != nil {
				ui.Error(derr)
				continue
			}
			if expunged {
				ui.Success("已彻底删除")
			} else {
				ui.Success("已标记删除（服务器不支持 UID EXPUNGE，未彻底移除）")
			}
			reload(len(all))

		case strings.HasPrefix(cmd, "w"):
			msg, ok := pickMail(view, strings.TrimPrefix(cmd, "w"))
			if !ok {
				fmt.Println("用法: w<序号>")
				continue
			}
			body, berr := cli.Body(msg.UID)
			if berr != nil {
				ui.Error(berr)
				continue
			}
			if len(body.Attachments) == 0 {
				fmt.Println("这封邮件没有附件")
				continue
			}
			saved, serr := SaveAttachments(msg, body, g.ResolveDownloadDir())
			if serr != nil {
				ui.Error(serr)
				continue
			}
			ui.Success(fmt.Sprintf("已保存 %d 个附件", saved))

		default:
			msg, ok := pickMail(view, cmd)
			if !ok {
				fmt.Println("无效命令")
				continue
			}

			fmt.Print("拉取正文...")
			body, berr := cli.Body(msg.UID)
			if berr != nil {
				fmt.Println()
				ui.Error(berr)
				continue
			}
			fmt.Println(" ✓")

			if g.Reading.Mode == "typora" {
				if _, serr := os.Stat(g.Reading.TyporaPath); serr != nil {
					fmt.Printf("⚠️ Typora 路径不存在（%s），改用终端显示\n", g.Reading.TyporaPath)
					ui.MailDetail(msg, body)
				} else if oerr := openMailInTypora(msg, body, g.Reading); oerr != nil {
					ui.Error(oerr)
					fmt.Println("改用终端显示")
					ui.MailDetail(msg, body)
				} else {
					ui.Header("📧 " + subjectOrPlaceholder(msg.Subject))
					fmt.Printf("发件人: %s\n已用 Typora 打开，文件在 downloads/ 目录\n", msg.From)
					printAttachmentHint(body)
				}
			} else {
				ui.MailDetail(msg, body)
			}

			if g.AutoMarkReadEnabled() && !msg.Seen {
				if merr := cli.MarkRead(msg.UID); merr != nil {
					ui.Error(merr)
				} else {
					markSeen(msg.UID)
				}
			}
		}
	}
}

// pickMail 把列表上显示的全局序号换算成消息；序号越界或非数字都返回 false。
func pickMail(view []MailSummary, numStr string) (MailSummary, bool) {
	idx, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil || idx < 1 || idx > len(view) {
		return MailSummary{}, false
	}
	return view[idx-1], true
}

func printAttachmentHint(body *MailBody) {
	if len(body.Attachments) == 0 {
		return
	}
	fmt.Printf("\n📎 附件 %d 个：\n", len(body.Attachments))
	for i, a := range body.Attachments {
		size := "超过上限未载入"
		if a.Size >= 0 {
			size = fmtSize(uint32(a.Size))
		}
		fmt.Printf("   %d) %s (%s)\n", i+1, a.Name, size)
	}
	fmt.Println("   用 w<邮件序号> 保存附件")
}
