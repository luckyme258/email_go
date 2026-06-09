package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-message/mail"
)

// ========== 配置结构 ==========

type Config struct {
	Accounts map[string]LoginInfo `json:"accounts"`
	General  GeneralConfig        `json:"general"`
}

type LoginInfo struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Server   string `json:"server"`
	Port     int    `json:"port"`
}

type GeneralConfig struct {
	DefaultLimit    int  `json:"default_limit"`    // 默认加载邮件数量
	CacheTimeout    int  `json:"cache_timeout"`    // 缓存超时（秒）
	AutoMarkRead    bool `json:"auto_mark_read"`   // 自动标记已读
	ConfirmDelete   bool `json:"confirm_delete"`   // 删除前确认
	MaxBodySize     int  `json:"max_body_size"`    // 最大正文大小（KB）
	ConnectionRetry int  `json:"connection_retry"` // 连接重试次数
	PreloadCount    int  `json:"preload_count"`    // 预加载邮件数量
	EnablePreload   bool `json:"enable_preload"`   // 启用预加载
}

// ========== 缓存管理器 ==========

type Cache struct {
	data map[string]interface{}
	mu   sync.RWMutex
	ttl  time.Duration
}

func NewCache(ttlSeconds int) *Cache {
	return &Cache{
		data: make(map[string]interface{}),
		ttl:  time.Duration(ttlSeconds) * time.Second,
	}
}

func (c *Cache) Get(key string) (interface{}, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	val, ok := c.data[key]
	return val, ok
}

func (c *Cache) Set(key string, val interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = val

	// 自动过期
	go func() {
		time.Sleep(c.ttl)
		c.mu.Lock()
		delete(c.data, key)
		c.mu.Unlock()
	}()
}

func (c *Cache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.data, key)
}

func (c *Cache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = make(map[string]interface{})
}

// ========== 邮件客户端 ==========

type MailClient struct {
	conn    *client.Client
	account LoginInfo
	config  GeneralConfig
	cache   *Cache
	mu      sync.Mutex
}

type MailSummary struct {
	UID     uint32
	Subject string
	From    string
	Date    time.Time
	Seen    bool
	Size    uint32
}

func NewMailClient(account LoginInfo, config GeneralConfig) *MailClient {
	return &MailClient{
		account: account,
		config:  config,
		cache:   NewCache(config.CacheTimeout),
	}
}

// 连接邮箱
func (c *MailClient) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	addr := fmt.Sprintf("%s:%d", c.account.Server, c.account.Port)

	var lastErr error
	for i := 0; i <= c.config.ConnectionRetry; i++ {
		if i > 0 {
			fmt.Printf("\r重试连接 (%d/%d)...", i, c.config.ConnectionRetry)
			time.Sleep(time.Duration(i) * time.Second)
		}

		var err error
		if c.account.Port == 993 {
			c.conn, err = client.DialTLS(addr, nil)
		} else {
			c.conn, err = client.Dial(addr)
			if err == nil && c.account.Port == 143 {
				err = c.conn.StartTLS(nil)
			}
		}

		if err == nil {
			err = c.conn.Login(c.account.Email, c.account.Password)
			if err == nil {
				return nil
			}
		}
		lastErr = err
	}
	return fmt.Errorf("连接失败: %v", lastErr)
}

// 断开连接
func (c *MailClient) Disconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		c.conn.Logout()
	}
}

// 获取邮件列表
func (c *MailClient) GetMessages(limit int) ([]MailSummary, error) {
	cacheKey := fmt.Sprintf("msgs_%d", limit)

	// 检查缓存
	if cached, ok := c.cache.Get(cacheKey); ok {
		return cached.([]MailSummary), nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return nil, fmt.Errorf("未连接")
	}

	// 选择收件箱
	mbox, err := c.conn.Select("INBOX", false)
	if err != nil {
		return nil, fmt.Errorf("选择收件箱失败: %v", err)
	}

	if mbox.Messages == 0 {
		return []MailSummary{}, nil
	}

	// 计算范围
	start := uint32(1)
	if mbox.Messages > uint32(limit) {
		start = mbox.Messages - uint32(limit) + 1
	}

	seqSet := new(imap.SeqSet)
	seqSet.AddRange(start, mbox.Messages)

	items := []imap.FetchItem{
		imap.FetchEnvelope,
		imap.FetchFlags,
		imap.FetchInternalDate,
		imap.FetchUid,
		imap.FetchRFC822Size,
	}

	messages := make([]MailSummary, 0)
	ch := make(chan *imap.Message)
	done := make(chan error, 1)

	go func() {
		done <- c.conn.Fetch(seqSet, items, ch)
	}()

	for msg := range ch {
		summary := MailSummary{
			UID:  msg.Uid,
			Seen: false,
			Size: msg.Size,
		}

		if msg.Envelope != nil {
			summary.Subject = decodeMIME(msg.Envelope.Subject)
			if len(msg.Envelope.From) > 0 {
				summary.From = decodeMIME(msg.Envelope.From[0].Address())
			}
			summary.Date = msg.Envelope.Date
		}

		for _, flag := range msg.Flags {
			if flag == imap.SeenFlag {
				summary.Seen = true
				break
			}
		}

		messages = append(messages, summary)
	}

	if err := <-done; err != nil {
		return nil, err
	}

	// 排序（最新的在前）
	sort.Slice(messages, func(i, j int) bool {
		return messages[i].Date.After(messages[j].Date)
	})

	// 存入缓存
	c.cache.Set(cacheKey, messages)

	// 触发预加载
	if c.config.EnablePreload && c.config.PreloadCount > 0 && len(messages) > 0 {
		go c.preloadBodies(messages)
	}

	return messages, nil
}

// 预加载正文（异步）
func (c *MailClient) preloadBodies(messages []MailSummary) {
	preloadCount := c.config.PreloadCount
	if preloadCount > len(messages) {
		preloadCount = len(messages)
	}

	for i := 0; i < preloadCount; i++ {
		c.GetBody(messages[i].UID)
		time.Sleep(200 * time.Millisecond) // 避免请求过快
	}
}

// 获取邮件正文
func (c *MailClient) GetBody(uid uint32) (string, error) {
	cacheKey := fmt.Sprintf("body_%d", uid)

	// 检查缓存
	if cached, ok := c.cache.Get(cacheKey); ok {
		return cached.(string), nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return "", fmt.Errorf("未连接")
	}

	seqSet := new(imap.SeqSet)
	seqSet.AddNum(uid)

	section := &imap.BodySectionName{}
	items := []imap.FetchItem{section.FetchItem()}

	ch := make(chan *imap.Message)
	done := make(chan error, 1)

	go func() {
		done <- c.conn.UidFetch(seqSet, items, ch)
	}()

	var body string
	maxBytes := c.config.MaxBodySize * 1024

	for msg := range ch {
		r := msg.GetBody(section)
		if r == nil {
			continue
		}

		limitedReader := io.LimitReader(r, int64(maxBytes))
		mr, err := mail.CreateReader(limitedReader)
		if err != nil {
			data, _ := io.ReadAll(limitedReader)
			body = string(data)
			break
		}

		body = extractTextFromMail(mr)
		mr.Close()
		break
	}

	if err := <-done; err != nil {
		return "", err
	}

	if body == "" {
		body = "[无正文内容]"
	}

	// 存入缓存
	c.cache.Set(cacheKey, body)

	return body, nil
}

// 标记已读
func (c *MailClient) MarkAsRead(uid uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return fmt.Errorf("未连接")
	}

	seqSet := new(imap.SeqSet)
	seqSet.AddNum(uid)

	item := imap.FormatFlagsOp(imap.AddFlags, true)
	flags := []interface{}{imap.SeenFlag}

	err := c.conn.UidStore(seqSet, item, flags, nil)
	if err == nil {
		// 清除列表缓存，下次刷新会重新获取
		c.cache.Delete(fmt.Sprintf("msgs_%d", c.config.DefaultLimit))
	}
	return err
}

// 删除邮件
func (c *MailClient) DeleteMessage(uid uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return fmt.Errorf("未连接")
	}

	seqSet := new(imap.SeqSet)
	seqSet.AddNum(uid)

	item := imap.FormatFlagsOp(imap.AddFlags, true)
	flags := []interface{}{imap.DeletedFlag}

	err := c.conn.UidStore(seqSet, item, flags, nil)
	if err != nil {
		return err
	}

	err = c.conn.Expunge(nil)
	if err == nil {
		c.cache.Clear() // 删除后清空所有缓存
	}
	return err
}

// ========== 辅助函数 ==========

func decodeMIME(s string) string {
	if s == "" {
		return ""
	}
	dec := new(mime.WordDecoder)
	decoded, err := dec.Decode(s)
	if err != nil {
		return s
	}
	return decoded
}

func extractTextFromMail(mr *mail.Reader) string {
	var body string

	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue
		}

		switch h := p.Header.(type) {
		case *mail.InlineHeader:
			contentType := h.Get("Content-Type")
			encoding := h.Get("Content-Transfer-Encoding")

			var b []byte
			if strings.Contains(encoding, "quoted-printable") {
				qp := quotedprintable.NewReader(p.Body)
				b, _ = io.ReadAll(qp)
			} else {
				b, _ = io.ReadAll(p.Body)
			}

			if strings.Contains(contentType, "text/plain") {
				return string(b)
			}
			if strings.Contains(contentType, "text/html") && body == "" {
				body = stripHTML(string(b))
			}
		}
	}

	return body
}

func stripHTML(html string) string {
	result := strings.ReplaceAll(html, "<br>", "\n")
	result = strings.ReplaceAll(result, "<br/>", "\n")
	result = strings.ReplaceAll(result, "<br />", "\n")
	result = strings.ReplaceAll(result, "</p>", "\n")

	inTag := false
	var output strings.Builder
	for _, c := range result {
		if c == '<' {
			inTag = true
			continue
		}
		if c == '>' {
			inTag = false
			continue
		}
		if !inTag {
			output.WriteRune(c)
		}
	}

	return output.String()
}

func truncate(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen-3]) + "..."
}

// ========== UI 交互 ==========

type UI struct {
	reader *bufio.Reader
}

func NewUI() *UI {
	return &UI{
		reader: bufio.NewReader(os.Stdin),
	}
}

func (ui *UI) PrintHeader(title string) {
	fmt.Println("\n" + strings.Repeat("=", 80))
	fmt.Printf("  %s\n", title)
	fmt.Println(strings.Repeat("=", 80))
}

func (ui *UI) PrintMailList(messages []MailSummary, page, pageSize int) {
	if len(messages) == 0 {
		fmt.Println("\n📭 收件箱为空")
		return
	}

	total := len(messages)
	start := page * pageSize
	end := start + pageSize
	if end > total {
		end = total
	}

	if start >= total {
		fmt.Println("没有更多邮件了")
		return
	}

	pageMessages := messages[start:end]

	fmt.Printf("\n第 %d/%d 页 | 共 %d 封邮件\n", page+1, (total+pageSize-1)/pageSize, total)
	fmt.Println(strings.Repeat("-", 90))
	fmt.Printf("%-4s %-28s %-38s %-16s %-6s\n", "No.", "发件人", "主题", "日期", "大小")
	fmt.Println(strings.Repeat("-", 90))

	for i, msg := range pageMessages {
		globalIdx := start + i + 1

		from := truncate(msg.From, 26)
		subject := truncate(msg.Subject, 36)
		if subject == "" {
			subject = "(无主题)"
		}

		marker := " "
		if !msg.Seen {
			marker = "📩"
		}

		sizeStr := fmt.Sprintf("%dKB", msg.Size/1024)
		if msg.Size < 1024 {
			sizeStr = fmt.Sprintf("%dB", msg.Size)
		}

		fmt.Printf("%s%-4d %-28s %-38s %-16s %-6s\n",
			marker, globalIdx, from, subject, msg.Date.Format("01-02 15:04"), sizeStr)
	}
	fmt.Println(strings.Repeat("-", 90))
	fmt.Println("命令: [序号]阅读 | d[序号]删除 | n下一页 | p上一页 | r刷新 | q退出")
}

func (ui *UI) PrintMailDetail(msg MailSummary, body string) {
	ui.PrintHeader("📧 邮件详情")
	fmt.Printf("发件人: %s\n", msg.From)
	fmt.Printf("主题: %s\n", msg.Subject)
	fmt.Printf("日期: %s\n", msg.Date.Format("2006-01-02 15:04:05"))
	fmt.Printf("大小: %dKB\n", msg.Size/1024)
	fmt.Printf("状态: ")
	if msg.Seen {
		fmt.Println("已读 ✓")
	} else {
		fmt.Println("未读 ○")
	}
	fmt.Println(strings.Repeat("-", 80))

	// 显示正文（最多800字符）
	bodyPreview := body
	if len(body) > 800 {
		bodyPreview = body[:800] + "\n... (内容过长，已截断)"
	}
	fmt.Printf("\n%s\n", bodyPreview)
	fmt.Println(strings.Repeat("=", 80))
}

func (ui *UI) PrintError(err error) {
	fmt.Printf("\n❌ 错误: %v\n", err)
}

func (ui *UI) PrintSuccess(msg string) {
	fmt.Printf("\n✓ %s\n", msg)
}

func (ui *UI) Confirm(prompt string) bool {
	fmt.Printf("%s (y/N): ", prompt)
	input, _ := ui.reader.ReadString('\n')
	input = strings.ToLower(strings.TrimSpace(input))
	return input == "y" || input == "yes"
}

func (ui *UI) ReadLine(prompt string) string {
	fmt.Print(prompt)
	input, _ := ui.reader.ReadString('\n')
	return strings.TrimSpace(input)
}

// ========== 主程序 ==========

func loadConfig(filename string) (*Config, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}

	// 设置默认值
	if config.General.DefaultLimit == 0 {
		config.General.DefaultLimit = 20
	}
	if config.General.CacheTimeout == 0 {
		config.General.CacheTimeout = 60
	}
	if config.General.MaxBodySize == 0 {
		config.General.MaxBodySize = 100
	}
	if config.General.ConnectionRetry == 0 {
		config.General.ConnectionRetry = 2
	}
	if config.General.PreloadCount == 0 {
		config.General.PreloadCount = 3
	}

	return &config, nil
}

func showAccountMenu(accounts map[string]LoginInfo, sortedNames []string) {
	fmt.Println("\n" + strings.Repeat("=", 50))
	fmt.Println("         📧 邮件查看系统")
	fmt.Println(strings.Repeat("=", 50))

	for i, name := range sortedNames {
		email := accounts[name].Email
		icon := "📧"
		if strings.Contains(email, "@qq.com") {
			icon = "🐧"
		} else if strings.Contains(email, "@163.com") {
			icon = "📮"
		}
		fmt.Printf("  %d. %s %s (%s)\n", i+1, icon, name, email)
	}
	fmt.Println("  0. 退出")
	fmt.Println(strings.Repeat("-", 50))
}

func runMailSession(accountName string, account LoginInfo, config GeneralConfig) {
	ui := NewUI()
	ui.PrintHeader(fmt.Sprintf("正在连接 %s", accountName))

	client := NewMailClient(account, config)

	if err := client.Connect(); err != nil {
		ui.PrintError(err)
		return
	}
	defer client.Disconnect()

	ui.PrintSuccess("连接成功")

	// 加载邮件列表
	fmt.Println("\n📋 加载邮件列表中...")
	messages, err := client.GetMessages(config.DefaultLimit)
	if err != nil {
		ui.PrintError(err)
		return
	}

	if len(messages) == 0 {
		fmt.Println("\n📭 收件箱为空")
		return
	}

	fmt.Printf("✓ 加载完成，共 %d 封邮件\n", len(messages))
	if config.EnablePreload {
		fmt.Printf("📥 正在后台预加载前 %d 封邮件正文...\n", config.PreloadCount)
	}

	// 交互循环
	currentPage := 0
	pageSize := 10

	for {
		ui.PrintMailList(messages, currentPage, pageSize)

		input := ui.ReadLine("\n请输入命令: ")
		if input == "" {
			continue
		}

		switch {
		case input == "q":
			fmt.Println("再见！👋")
			return

		case input == "r":
			fmt.Println("🔄 刷新中...")
			messages, err = client.GetMessages(config.DefaultLimit)
			if err != nil {
				ui.PrintError(err)
			} else {
				currentPage = 0
				ui.PrintSuccess("刷新成功")
			}

		case input == "n":
			if (currentPage+1)*pageSize < len(messages) {
				currentPage++
			} else {
				fmt.Println("已经是最后一页")
			}

		case input == "p":
			if currentPage > 0 {
				currentPage--
			} else {
				fmt.Println("已经是第一页")
			}

		case strings.HasPrefix(input, "d"):
			numStr := strings.TrimSpace(strings.TrimPrefix(input, "d"))
			idx, err := strconv.Atoi(numStr)
			if err != nil || idx < 1 || idx > len(messages) {
				fmt.Println("无效的序号")
				continue
			}

			msg := messages[idx-1]
			if config.ConfirmDelete {
				if !ui.Confirm(fmt.Sprintf("删除邮件 \"%s\"", truncate(msg.Subject, 40))) {
					continue
				}
			}

			if err := client.DeleteMessage(msg.UID); err != nil {
				ui.PrintError(err)
			} else {
				ui.PrintSuccess("删除成功")
				// 刷新列表
				messages, _ = client.GetMessages(config.DefaultLimit)
				if currentPage > 0 && currentPage*pageSize >= len(messages) {
					currentPage--
				}
			}

		default:
			idx, err := strconv.Atoi(input)
			if err != nil || idx < 1 || idx > len(messages) {
				fmt.Println("无效的命令")
				continue
			}

			msg := messages[idx-1]

			// 获取正文
			body, err := client.GetBody(msg.UID)
			if err != nil {
				ui.PrintError(err)
				continue
			}

			ui.PrintMailDetail(msg, body)

			if config.AutoMarkRead && !msg.Seen {
				client.MarkAsRead(msg.UID)
				messages[idx-1].Seen = true
			}

			ui.ReadLine("\n按回车键继续...")
		}
	}
}

func main() {
	config, err := loadConfig("login.json")
	if err != nil {
		fmt.Printf("读取配置失败: %v\n", err)
		fmt.Println("\n请创建 login.json 文件:")
		fmt.Println(`{
  "accounts": {
    "网易邮箱": {
      "email": "your@163.com",
      "password": "授权码",
      "server": "imap.163.com",
      "port": 993
    }
  },
  "general": {
    "default_limit": 20,
    "cache_timeout": 60,
    "auto_mark_read": true,
    "confirm_delete": true,
    "max_body_size": 100,
    "connection_retry": 2,
    "preload_count": 3,
    "enable_preload": true
  }
}`)
		return
	}

	if len(config.Accounts) == 0 {
		fmt.Println("配置文件中没有邮箱账户")
		return
	}

	// 排序账户
	sortedNames := make([]string, 0, len(config.Accounts))
	for name := range config.Accounts {
		sortedNames = append(sortedNames, name)
	}
	sort.Strings(sortedNames)

	// 信号处理
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		fmt.Println("\n\n正在退出...")
		os.Exit(0)
	}()

	ui := NewUI()

	for {
		showAccountMenu(config.Accounts, sortedNames)
		input := ui.ReadLine("请选择邮箱: ")

		if input == "0" {
			fmt.Println("再见！👋")
			break
		}

		idx, err := strconv.Atoi(input)
		if err != nil || idx < 1 || idx > len(sortedNames) {
			fmt.Println("无效的选择")
			continue
		}

		selectedName := sortedNames[idx-1]
		selectedAccount := config.Accounts[selectedName]

		runMailSession(selectedName, selectedAccount, config.General)
	}
}
