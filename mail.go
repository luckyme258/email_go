package main

import (
	"crypto/tls"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const inboxName = "INBOX"

type MailSummary struct {
	UID     uint32    `json:"uid"`
	Subject string    `json:"subject"`
	From    string    `json:"from"`
	Date    time.Time `json:"date"`
	Seen    bool      `json:"seen"`
	Size    uint32    `json:"size"`
}

// timeoutConn 让每一次底层读写都带上截止时间。
// 没有这层，服务器不回包时 go-imap 会一直阻塞，用户看到的就是"程序卡住不说话"。
type timeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (t *timeoutConn) Read(b []byte) (int, error) {
	if t.timeout > 0 {
		_ = t.Conn.SetReadDeadline(time.Now().Add(t.timeout))
	}
	return t.Conn.Read(b)
}

func (t *timeoutConn) Write(b []byte) (int, error) {
	if t.timeout > 0 {
		_ = t.Conn.SetWriteDeadline(time.Now().Add(t.timeout))
	}
	return t.Conn.Write(b)
}

type MailClient struct {
	account LoginInfo
	config  GeneralConfig
	cache   *Cache

	mu         sync.Mutex
	conn       net.Conn
	cli        *client.Client
	mailbox    string   // 当前打开的文件夹，默认 INBOX
	uids       []uint32 // 收件箱全量 UID，升序
	uidsLoaded bool
	loaded     int // 已面向用户加载的封数（从最新往前）
	selected   bool
	stale      bool // 上次 fetch 可能没把流读完，下次操作前强制重连
}

func NewMailClient(account LoginInfo, cfg GeneralConfig) *MailClient {
	return &MailClient{
		account: account,
		config:  cfg,
		cache:   NewCache(cfg.CacheTimeout),
		mailbox: inboxName,
	}
}

// SetMailbox 切换文件夹。不同文件夹的 UID 会重号，所以索引与缓存必须一起清，
// 否则点开"垃圾箱第 12 号"可能拿到收件箱第 12 号的正文。
func (c *MailClient) SetMailbox(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = inboxName
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mailbox == name {
		return
	}
	c.mailbox = name
	c.resetViewLocked()
}

func (c *MailClient) Mailbox() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mailbox == "" {
		return inboxName
	}
	return c.mailbox
}

func (c *MailClient) resetViewLocked() {
	c.selected = false
	c.uidsLoaded = false
	c.uids = nil
	c.loaded = 0
	c.cache.Clear()
}

// Folders 列出账户下所有可选文件夹，用于 GUI 的切换菜单。
func (c *MailClient) Folders() ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var out []string
	err := c.doLocked(func() error {
		out = nil
		ch := make(chan *imap.MailboxInfo, 64)
		done := make(chan error, 1)
		go func() { done <- c.cli.List("", "*", ch) }()

		// 服务器若迟迟不关 channel，range 会永久阻塞，这里必须有兜底超时。
		limit := time.NewTimer(20 * time.Second)
		defer limit.Stop()
		for {
			select {
			case info, ok := <-ch:
				if !ok {
					return <-done
				}
				if info != nil && info.Name != "" {
					out = append(out, info.Name)
				}
			case <-limit.C:
				return fmt.Errorf("列举文件夹超时（20 秒）")
			}
		}
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

func (c *MailClient) opTimeout() time.Duration {
	return time.Duration(c.config.OpTimeoutSec) * time.Second
}

func (c *MailClient) dialTimeout() time.Duration {
	return time.Duration(c.config.DialTimeoutSec) * time.Second
}

// Connect 带重试地建立连接；每次都有超时，不会无限等待。
func (c *MailClient) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	attempts := c.config.ConnectionRetry
	if attempts < 0 {
		attempts = 0
	}
	var lastErr error
	for i := 0; i <= attempts; i++ {
		if i > 0 {
			fmt.Printf("重试连接 (%d/%d)...\n", i, attempts)
			time.Sleep(time.Duration(i) * time.Second)
		}
		if err := c.dialLocked(); err == nil {
			return nil
		} else {
			lastErr = err
			fmt.Printf("  连接失败: %v\n", err)
		}
	}
	return fmt.Errorf("连接失败: %w", lastErr)
}

func (c *MailClient) dialLocked() error {
	c.closeLocked()

	host := strings.TrimSpace(c.account.Server)
	port := c.account.Port
	if port == 0 {
		port = 993
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	dialer := &net.Dialer{Timeout: c.dialTimeout(), KeepAlive: 30 * time.Second}
	raw, err := dialer.Dial("tcp", addr)
	if err != nil {
		return fmt.Errorf("连接 %s 失败（%s）: %w", addr, c.dialTimeout(), err)
	}

	tc := &timeoutConn{Conn: raw, timeout: c.opTimeout()}
	var conn net.Conn = tc

	if port == 993 || port == 465 || port == 995 {
		tlsConn := tls.Client(tc, &tls.Config{
			ServerName: host,
			MinVersion: tls.VersionTLS12,
		})
		_ = tc.Conn.SetDeadline(time.Now().Add(c.dialTimeout()))
		if err := tlsConn.Handshake(); err != nil {
			_ = raw.Close()
			return fmt.Errorf("TLS 握手失败: %w", err)
		}
		_ = tc.Conn.SetDeadline(time.Time{})
		conn = tlsConn
	}

	c.conn = conn
	cli, cerr := client.New(conn)
	if cerr != nil {
		_ = conn.Close()
		return fmt.Errorf("初始化 IMAP 客户端失败: %w", cerr)
	}
	c.cli = cli
	c.stale = false

	if port == 143 {
		if err := c.cli.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			c.closeLocked()
			return fmt.Errorf("STARTTLS 失败: %w", err)
		}
	}

	password, err := c.account.ResolvePassword()
	if err != nil {
		c.closeLocked()
		return err
	}
	if err := c.cli.Login(c.account.Email, password); err != nil {
		c.closeLocked()
		return fmt.Errorf("登录被拒绝（检查邮箱地址/授权码/IMAP 是否开启）: %w", err)
	}

	c.selected = false
	c.uids = nil
	c.uidsLoaded = false
	c.loaded = 0
	return nil
}

func (c *MailClient) closeLocked() {
	if c.cli != nil {
		_ = c.cli.Terminate()
		c.cli = nil
	}
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.selected = false
	c.uids = nil
	c.uidsLoaded = false
	c.loaded = 0
}

func (c *MailClient) Disconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cli != nil {
		// 优雅退出，失败也无所谓，下一行会硬关。
		_ = c.cli.Logout()
		_ = c.conn.Close()
	}
	c.cli = nil
	c.conn = nil
}

func (c *MailClient) ensureLocked() error {
	if c.cli != nil && !c.stale {
		return nil
	}
	return c.dialLocked()
}

// doLocked 在锁内执行一次操作；命中连接类错误时重连并重试一次。
func (c *MailClient) doLocked(fn func() error) error {
	if err := c.ensureLocked(); err != nil {
		return err
	}
	err := fn()
	if err != nil && isConnectionError(err) {
		if derr := c.dialLocked(); derr == nil {
			return fn()
		}
	}
	return err
}

func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{
		"use of closed network connection", "connection reset", "broken pipe",
		"i/o timeout", "eof", "connection refused", "network is unreachable",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

func (c *MailClient) selectLocked() error {
	if c.selected {
		return nil
	}
	if _, err := c.cli.Select(c.mailbox, false); err != nil {
		return fmt.Errorf("打开文件夹 %s 失败: %w", c.mailbox, err)
	}
	c.selected = true
	return nil
}

func (c *MailClient) loadUIDsLocked() error {
	if err := c.selectLocked(); err != nil {
		return err
	}
	if c.uidsLoaded {
		return nil
	}
	uids, err := c.cli.UidSearch(&imap.SearchCriteria{})
	if err != nil {
		return fmt.Errorf("拉取邮件索引失败: %w", err)
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	if uids == nil {
		uids = []uint32{}
	}
	c.uids = uids
	c.uidsLoaded = true
	return nil
}

func (c *MailClient) fetchLocked(uids []uint32) ([]MailSummary, error) {
	if len(uids) == 0 {
		return []MailSummary{}, nil
	}
	seq := new(imap.SeqSet)
	for _, u := range uids {
		seq.AddNum(u)
	}
	items := []imap.FetchItem{
		imap.FetchEnvelope, imap.FetchFlags, imap.FetchInternalDate,
		imap.FetchUid, imap.FetchRFC822Size,
	}

	ch := make(chan *imap.Message, 16)
	done := make(chan error, 1)
	go func() { done <- c.cli.UidFetch(seq, items, ch) }()

	byUID := make(map[uint32]MailSummary, len(uids))
	for m := range ch {
		if m == nil {
			continue
		}
		s := MailSummary{UID: m.Uid, Size: m.Size}
		if m.Envelope != nil {
			s.Subject = DecodeHeader(m.Envelope.Subject)
			if len(m.Envelope.From) > 0 {
				s.From = formatAddress(m.Envelope.From[0])
			}
			if !m.Envelope.Date.IsZero() {
				s.Date = m.Envelope.Date
			}
		}
		if s.Date.IsZero() && !m.InternalDate.IsZero() {
			s.Date = m.InternalDate
		}
		for _, f := range m.Flags {
			if f == imap.SeenFlag {
				s.Seen = true
				break
			}
		}
		byUID[m.Uid] = s
	}
	if err := <-done; err != nil {
		return nil, fmt.Errorf("拉取邮件头失败: %w", err)
	}

	// 按传入 UID 逆序输出 = 最新的排最前，避免定稿时间为空的邮件把排序搞乱。
	out := make([]MailSummary, 0, len(uids))
	for i := len(uids) - 1; i >= 0; i-- {
		if s, ok := byUID[uids[i]]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

func formatAddress(a *imap.Address) string {
	if a == nil {
		return ""
	}
	addr := a.Address()
	name := DecodeHeader(a.PersonalName)
	if strings.TrimSpace(name) == "" {
		return addr
	}
	return fmt.Sprintf("%s <%s>", name, addr)
}

// List 返回最新的 limit 封邮件（按时间倒序）。
func (c *MailClient) List(limit int) ([]MailSummary, error) {
	if limit <= 0 {
		limit = c.config.DefaultLimit
	}
	key := fmt.Sprintf("list:%d", limit)
	if v, ok := c.cache.Get(key); ok {
		if s, ok2 := v.([]MailSummary); ok2 {
			return s, nil
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var out []MailSummary
	err := c.doLocked(func() error {
		if err := c.loadUIDsLocked(); err != nil {
			return err
		}
		n := len(c.uids)
		if n == 0 {
			out = []MailSummary{}
			c.loaded = 0
			return nil
		}
		want := limit
		if want > n {
			want = n
		}
		subset := c.uids[n-want:]
		msgs, ferr := c.fetchLocked(subset)
		if ferr != nil {
			return ferr
		}
		out = msgs
		c.loaded = want
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.cache.Set(key, out)
	c.cache.Set("list:loaded", c.loaded)
	return out, nil
}

// More 向后追加更早的邮件，返回新增的那一段。
func (c *MailClient) More(step int) ([]MailSummary, error) {
	if step <= 0 {
		step = c.config.DefaultLimit
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var add []MailSummary
	var reachedEnd bool
	err := c.doLocked(func() error {
		if err := c.loadUIDsLocked(); err != nil {
			return err
		}
		n := len(c.uids)
		if c.loaded >= n {
			reachedEnd = true
			return nil
		}
		newLoaded := c.loaded + step
		if newLoaded > n {
			newLoaded = n
		}
		end := n - c.loaded
		start := n - newLoaded
		subset := c.uids[start:end]
		msgs, ferr := c.fetchLocked(subset)
		if ferr != nil {
			return ferr
		}
		add = msgs
		c.loaded = newLoaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.cache.DeletePrefix("list:")
	if reachedEnd {
		return nil, nil
	}
	return add, nil
}

// Refresh 丢掉索引和缓存，下次操作重新拉取。
func (c *MailClient) Refresh() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache.Clear()
	c.uids = nil
	c.uidsLoaded = false
	c.loaded = 0
}

func (c *MailClient) Body(uid uint32) (*MailBody, error) {
	key := fmt.Sprintf("body:%d", uid)
	if v, ok := c.cache.Get(key); ok {
		if b, ok2 := v.(*MailBody); ok2 {
			return b, nil
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var body *MailBody
	err := c.doLocked(func() error {
		if err := c.loadUIDsLocked(); err != nil {
			return err
		}
		section := &imap.BodySectionName{Peek: true}
		seq := new(imap.SeqSet)
		seq.AddNum(uid)

		ch := make(chan *imap.Message, 4)
		done := make(chan error, 1)
		go func() { done <- c.cli.UidFetch(seq, []imap.FetchItem{section.FetchItem()}, ch) }()

		var parseErr error
		for m := range ch {
			if m == nil {
				continue
			}
			r := m.GetBody(section)
			if r == nil {
				continue
			}
			// 必须把 channel 读完，否则 IMAP 连接会失去同步。
			b, perr := ParseMail(r, c.config.MaxBodySize)
			if perr != nil {
				parseErr = perr
				continue
			}
			body = b
		}
		if err := <-done; err != nil {
			return fmt.Errorf("拉取正文失败: %w", err)
		}
		if parseErr != nil {
			return parseErr
		}
		if body == nil {
			body = &MailBody{Text: "[无正文内容]"}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if body.Truncated {
		// 只读到一半就停了，流的剩余数据还在路上，下次操作前必须重连。
		c.stale = true
	}
	c.cache.Set(key, body)
	return body, nil
}

func (c *MailClient) MarkRead(uid uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	err := c.doLocked(func() error {
		if err := c.loadUIDsLocked(); err != nil {
			return err
		}
		seq := new(imap.SeqSet)
		seq.AddNum(uid)
		if err := c.cli.UidStore(seq, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.SeenFlag}, nil); err != nil {
			return fmt.Errorf("标记已读失败: %w", err)
		}
		return nil
	})
	if err == nil {
		c.cache.DeletePrefix("list:")
	}
	return err
}

// Delete 标记删除；服务器支持 UIDPLUS 时只 expunge 这一封，
// 不再像原实现那样 Expunge(nil) 把整个邮箱所有 \Deleted 邮件一起清掉。
func (c *MailClient) Delete(uid uint32) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	expunged := false
	err := c.doLocked(func() error {
		if err := c.loadUIDsLocked(); err != nil {
			return err
		}
		seq := new(imap.SeqSet)
		seq.AddNum(uid)
		if err := c.cli.UidStore(seq, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.DeletedFlag}, nil); err != nil {
			return fmt.Errorf("标记删除失败: %w", err)
		}

		if c.hasUIDPlusLocked() {
			if err := c.uidExpungeLocked(uid); err != nil {
				return fmt.Errorf("彻底删除失败: %w", err)
			}
			expunged = true
		}

		c.removeUIDLocked(uid)
		c.cache.DeletePrefix("list:")
		c.cache.Delete(fmt.Sprintf("body:%d", uid))
		return nil
	})
	return expunged, err
}

// hasUIDPlusLocked 探测服务器是否支持 UIDPLUS（决定能不能只删指定 UID）。
func (c *MailClient) hasUIDPlusLocked() bool {
	caps, err := c.cli.Capability()
	if err != nil {
		return false
	}
	return caps["UIDPLUS"]
}

type uidExpungeCommand struct{ seq *imap.SeqSet }

func (c uidExpungeCommand) Command() *imap.Command {
	return &imap.Command{
		Name:      "UID",
		Arguments: []interface{}{imap.RawString("EXPUNGE"), c.seq},
	}
}

type ignoreResponses struct{}

func (ignoreResponses) Handle(imap.Resp) error { return nil }

// uidExpungeLocked 只把指定 UID 的 \Deleted 邮件真正移除。
// 不能用 Expunge(nil)：那会把邮箱里所有被标记删除的邮件一起清掉，包括别的客户端标记的。
func (c *MailClient) uidExpungeLocked(uid uint32) error {
	seq := new(imap.SeqSet)
	seq.AddNum(uid)
	// 读写超时由 timeoutConn 兜底，不会无限挂起。
	_, err := c.cli.Execute(uidExpungeCommand{seq: seq}, ignoreResponses{})
	if err != nil {
		c.stale = true
		return err
	}
	return nil
}

func (c *MailClient) removeUIDLocked(uid uint32) {
	for i, u := range c.uids {
		if u == uid {
			c.uids = append(c.uids[:i], c.uids[i+1:]...)
			break
		}
	}
	if c.loaded > len(c.uids) {
		c.loaded = len(c.uids)
	}
}

// SearchLocal 对已加载的邮件做本地过滤，不动网络。
func SearchLocal(messages []MailSummary, keyword string) []MailSummary {
	kw := strings.ToLower(strings.TrimSpace(keyword))
	if kw == "" {
		return messages
	}
	out := make([]MailSummary, 0, len(messages))
	for _, m := range messages {
		if strings.Contains(strings.ToLower(m.Subject), kw) ||
			strings.Contains(strings.ToLower(m.From), kw) {
			out = append(out, m)
		}
	}
	return out
}
