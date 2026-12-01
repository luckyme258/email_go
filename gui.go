package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"
)

//go:embed frontend/index.html frontend/style.css frontend/app.js
var frontendFS embed.FS

type apiReq struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Args   json.RawMessage `json:"args"`
}

type accountView struct {
	Name      string `json:"name"`
	Email     string `json:"email"`
	Plaintext bool   `json:"plaintext"`
}

type attachView struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Size  int    `json:"size"`
}

type bodyView struct {
	Text        string       `json:"text"`
	HTML        string       `json:"html"`
	Truncated   bool         `json:"truncated"`
	Attachments []attachView `json:"attachments"`
}

type guiApp struct {
	cfg     *Config
	w       webview2.WebView
	mu      sync.Mutex
	clients map[string]*MailClient

	fullscreen bool
	savedRect  [4]int32
}

func wantsGUI(args []string) bool {
	for _, a := range args {
		if a == "-gui" || a == "--gui" {
			return true
		}
	}
	return false
}

func runGUI() {
	runtime.LockOSThread()

	app := &guiApp{clients: make(map[string]*MailClient)}

	cfg, err := loadConfig()
	if err != nil {
		page := errorPage(err)
		w := newWindow("email_go")
		if w == nil {
			fmt.Printf("❌ 无法创建窗口: %v\n", err)
			return
		}
		defer w.Destroy()
		w.SetHtml(page)
		w.Run()
		return
	}
	app.cfg = cfg

	page, perr := buildPage()
	if perr != nil {
		fmt.Printf("❌ 界面资源缺失: %v\n", perr)
		return
	}

	w := newWindow("email_go")
	if w == nil {
		fmt.Println("❌ WebView2 运行时不可用，请安装 Microsoft Edge WebView2 Runtime")
		return
	}
	defer w.Destroy()
	app.w = w
	defer app.closeAll()

	if err := w.Bind("bridge", app.onMessage); err != nil {
		fmt.Printf("❌ 桥接绑定失败: %v\n", err)
		return
	}

	w.SetHtml(page)
	w.Run()
}

func newWindow(title string) webview2.WebView {
	screenW, screenH := screenSize()
	width, height := 1180, 760
	if screenW > 0 && width > screenW-40 {
		width = screenW - 40
	}
	if screenH > 0 && height > screenH-80 {
		height = screenH - 80
	}
	if width < 900 {
		width = 900
	}
	if height < 600 {
		height = 600
	}
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title:  title,
			Width:  uint(width),
			Height: uint(height),
			Center: true,
		},
	})
	if w != nil {
		setDarkTitleBar(w.Window())
	}
	return w
}

func screenSize() (int, int) {
	u := syscall.NewLazyDLL("user32.dll")
	p := u.NewProc("GetSystemMetrics")
	cw, _, _ := p.Call(0) // SM_CXSCREEN
	ch, _, _ := p.Call(1) // SM_CYSCREEN
	return int(cw), int(ch)
}

// 系统标题栏默认是白的，和深色界面拼在一起很割裂，改成沉浸式深色。
func setDarkTitleBar(hwnd unsafe.Pointer) {
	if hwnd == nil {
		return
	}
	dwm := syscall.NewLazyDLL("dwmapi.dll")
	p := dwm.NewProc("DwmSetWindowAttribute")
	on := int32(1)
	if r, _, _ := p.Call(uintptr(hwnd), 20, uintptr(unsafe.Pointer(&on)), unsafe.Sizeof(on)); r != 0 {
		_, _, _ = p.Call(uintptr(hwnd), 19, uintptr(unsafe.Pointer(&on)), unsafe.Sizeof(on))
	}
}

func buildPage() (string, error) {
	html, err := frontendFS.ReadFile("frontend/index.html")
	if err != nil {
		return "", err
	}
	css, err := frontendFS.ReadFile("frontend/style.css")
	if err != nil {
		return "", err
	}
	js, err := frontendFS.ReadFile("frontend/app.js")
	if err != nil {
		return "", err
	}
	page := strings.Replace(string(html), "/*__CSS__*/", string(css), 1)
	page = strings.Replace(page, "/*__JS__*/", string(js), 1)
	return page, nil
}

func errorPage(err error) string {
	msg, _ := json.Marshal(err.Error())
	msgStr := string(msg)
	return `<!doctype html><meta charset="utf-8"><body style="background:#0f1115;color:#e6e9ef;
	font:14px/1.7 'Microsoft YaHei UI',sans-serif;padding:40px">
	<h2 style="color:#ff6b6b">启动失败</h2><pre id="m" style="color:#8b95a5;white-space:pre-wrap"></pre>
	<p style="color:#8b95a5">请把 login.example.json 复制为 login.json 并填写账户信息。</p>
	<script>document.getElementById('m').textContent=` + msgStr + `</script></body>`
}

// onMessage 只负责收包：真正的 IMAP 操作必须离开 UI 线程，否则窗口会假死。
func (a *guiApp) onMessage(payload string) string {
	var req apiReq
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return ""
	}
	go a.dispatch(req)
	return ""
}

func (a *guiApp) dispatch(req apiReq) {
	var v interface{}
	var err error
	start := time.Now()
	switch req.Method {
	case "accounts":
		v = a.accounts()
	case "list":
		v, err = a.doList(req.Args, false)
	case "more":
		v, err = a.doList(req.Args, true)
	case "body":
		v, err = a.doBody(req.Args)
	case "mark":
		err = a.doMark(req.Args)
	case "delete":
		err = a.doDelete(req.Args)
	case "save":
		v, err = a.doSave(req.Args)
	case "updatePwd":
		v, err = a.doUpdatePwd(req.Args)
	case "fullscreen":
		v, err = a.doFullscreen()
	case "folders":
		v, err = a.doFolders(req.Args)
	default:
		err = fmt.Errorf("未知方法: %s", req.Method)
	}
	a.reply(req.ID, v, wrapAuth(err))

	// 只记失败和明显变慢的操作，避免日志把磁盘写满
	if dur := time.Since(start); err != nil || dur > 3*time.Second {
		debugLog("%s 耗时=%s err=%v", req.Method, dur.Round(time.Millisecond), err)
	}
}

// debugLog 写一份运行日志，便于排查"点了没反应"这类只在窗口里才出现的问题。
// 日志只记方法名和错误，不记邮件内容与凭据。
func debugLog(format string, args ...interface{}) {
	dir := ConfigDir
	if dir == "" {
		dir, _ = os.UserCacheDir()
	}
	path := filepath.Join(dir, "gui-debug.log")
	// 只做诊断用，超过 1MB 就从头写，避免长期运行把磁盘占满
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		_ = os.Truncate(path, 0)
	}
	f, ferr := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if ferr != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s "+format+"\n", append([]interface{}{time.Now().Format("15:04:05.000")}, args...)...)
}

type codedError struct {
	Code string
	Err  error
}

func (e *codedError) Error() string { return e.Err.Error() }
func (e *codedError) Unwrap() error { return e.Err }

// isAuthError 判断服务器是不是拒绝了这个账号的凭据。
// 各家的措辞不完全一样（QQ/163 常见 AUTHENTICATIONFAILED，Gmail 用 Invalid credentials）。
func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{
		"authenticationfailed", "authentication failed", "authenticate failed",
		"invalid credentials", "invalid login", "login failed", "not authorized",
		"auth failed", "authfailed", "用户名或密码", "授权码",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

func wrapAuth(err error) error {
	if err == nil {
		return nil
	}
	if isAuthError(err) {
		return &codedError{Code: "auth", Err: err}
	}
	return err
}

type pwdArgs struct {
	Account  string `json:"account"`
	Password string `json:"password"`
}

// doUpdatePwd 把新授权码写回 login.json，并丢弃旧连接，让下次请求用新凭据重连。
// 若该账户原先依赖 password_env，这里会清掉它，否则环境变量会继续覆盖新值。
func (a *guiApp) doUpdatePwd(raw json.RawMessage) (interface{}, error) {
	var args pwdArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("参数错误: %w", err)
	}
	pwd := strings.TrimSpace(args.Password)
	if pwd == "" {
		return nil, fmt.Errorf("授权码不能为空")
	}
	acc, ok := a.cfg.Accounts[args.Account]
	if !ok {
		return nil, fmt.Errorf("账户不存在: %s", args.Account)
	}

	acc.Password = pwd
	acc.PasswordEnv = ""
	a.cfg.Accounts[args.Account] = acc

	if err := saveConfig(a.cfg); err != nil {
		return nil, err
	}

	a.mu.Lock()
	old := a.clients[args.Account]
	delete(a.clients, args.Account)
	a.mu.Unlock()
	if old != nil {
		old.Disconnect()
	}
	return map[string]string{"ok": "1", "path": ConfigPath}, nil
}

func (a *guiApp) reply(id int, v interface{}, err error) {
	var ok bool
	var body string
	if err != nil {
		ok = false
		var ce *codedError
		code := "err"
		if errors.As(err, &ce) {
			code = ce.Code
		}
		inner, _ := json.Marshal(map[string]string{"code": code, "message": err.Error()})
		// 错误体要以字符串形式传给前端（前端自己 JSON.parse），
		// 不能直接拼 JSON 对象，否则 new Error(msg) 会变成 "[object Object]"。
		wrapped, _ := json.Marshal(string(inner))
		body = string(wrapped)
	} else {
		ok = true
		b, merr := json.Marshal(v)
		if merr != nil {
			ok = false
			e, _ := json.Marshal("结果序列化失败: " + merr.Error())
			body = string(e)
		} else {
			body = string(b)
		}
	}
	idStr := strconv.Itoa(id)
	res := body
	a.w.Dispatch(func() {
		a.w.Eval("window.__resp(" + idStr + "," + strconv.FormatBool(ok) + "," + res + ")")
	})
}

func (a *guiApp) accounts() []accountView {
	names := make([]string, 0, len(a.cfg.Accounts))
	for n := range a.cfg.Accounts {
		names = append(names, n)
	}
	sort.Strings(names)

	out := make([]accountView, 0, len(names))
	for _, n := range names {
		acc := a.cfg.Accounts[n]
		out = append(out, accountView{Name: n, Email: acc.Email, Plaintext: acc.HasPlaintextPassword()})
	}
	return out
}

type actArgs struct {
	Account string `json:"account"`
	Mailbox string `json:"mailbox"`
	UID     uint32 `json:"uid"`
	Index   int    `json:"index"`
}

func (a *guiApp) client(name string) (*MailClient, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	acc, ok := a.cfg.Accounts[name]
	if !ok {
		return nil, fmt.Errorf("账户不存在: %s", name)
	}
	if c := a.clients[name]; c != nil {
		return c, nil
	}
	c := NewMailClient(acc, a.cfg.General)
	a.clients[name] = c
	return c, nil
}

func (a *guiApp) doFolders(raw json.RawMessage) (interface{}, error) {
	var args actArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("参数错误: %w", err)
	}
	c, err := a.client(args.Account)
	if err != nil {
		return nil, err
	}
	return c.Folders()
}

func (a *guiApp) doList(raw json.RawMessage, more bool) (interface{}, error) {
	var args actArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("参数错误: %w", err)
	}
	c, err := a.client(args.Account)
	if err == nil {
		// 切换文件夹是幂等的：与当前一致时不会清缓存
		c.SetMailbox(args.Mailbox)
	}
	if err != nil {
		return nil, err
	}
	if more {
		return c.More(a.cfg.General.PageSize)
	}
	return c.List(a.cfg.General.DefaultLimit)
}

func (a *guiApp) doBody(raw json.RawMessage) (interface{}, error) {
	var args actArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("参数错误: %w", err)
	}
	c, err := a.client(args.Account)
	if err == nil {
		// 切换文件夹是幂等的：与当前一致时不会清缓存
		c.SetMailbox(args.Mailbox)
	}
	if err != nil {
		return nil, err
	}
	b, err := c.Body(args.UID)
	if err != nil {
		return nil, err
	}
	bv := bodyView{Text: b.Text, HTML: b.HTML, Truncated: b.Truncated}
	for i, at := range b.Attachments {
		bv.Attachments = append(bv.Attachments, attachView{Index: i, Name: at.Name, Size: at.Size})
	}
	return bv, nil
}

func (a *guiApp) doMark(raw json.RawMessage) error {
	var args actArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return err
	}
	c, err := a.client(args.Account)
	if err == nil {
		// 切换文件夹是幂等的：与当前一致时不会清缓存
		c.SetMailbox(args.Mailbox)
	}
	if err != nil {
		return err
	}
	return c.MarkRead(args.UID)
}

func (a *guiApp) doDelete(raw json.RawMessage) error {
	var args actArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return err
	}
	c, err := a.client(args.Account)
	if err == nil {
		// 切换文件夹是幂等的：与当前一致时不会清缓存
		c.SetMailbox(args.Mailbox)
	}
	if err != nil {
		return err
	}
	if _, err := c.Delete(args.UID); err != nil {
		return err
	}
	return nil
}

func (a *guiApp) doSave(raw json.RawMessage) (interface{}, error) {
	var args actArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("参数错误: %w", err)
	}
	c, err := a.client(args.Account)
	if err == nil {
		// 切换文件夹是幂等的：与当前一致时不会清缓存
		c.SetMailbox(args.Mailbox)
	}
	if err != nil {
		return nil, err
	}
	b, err := c.Body(args.UID)
	if err != nil {
		return nil, err
	}
	if args.Index < 0 || args.Index >= len(b.Attachments) {
		return nil, fmt.Errorf("附件不存在")
	}
	att := b.Attachments[args.Index]
	if len(att.Data) == 0 {
		return nil, fmt.Errorf("附件为空或已被服务端截断")
	}

	dir := a.cfg.General.ResolveDownloadDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建下载目录失败: %w", err)
	}
	name := filepath.Base(strings.TrimSpace(att.Name))
	if name == "" || name == "." || name == "/" || name == `\` {
		name = "attachment"
	}
	target := filepath.Join(dir, name)
	if _, statErr := os.Stat(target); statErr == nil {
		ext := filepath.Ext(name)
		base := strings.TrimSuffix(name, ext)
		target = filepath.Join(dir, fmt.Sprintf("%s_%s%s", base, time.Now().Format("20060102_150405"), ext))
	}
	if err := os.WriteFile(target, att.Data, 0o644); err != nil {
		return nil, fmt.Errorf("写入失败: %w", err)
	}
	return map[string]string{"path": target}, nil
}

// doFullscreen 进入"专注"模式：窗口置顶铺满屏幕。
// 外部浮窗（监控面板、聊天小窗）经常压在正文上，置顶全屏是唯一可靠的办法。
func (a *guiApp) doFullscreen() (interface{}, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	hwnd := uintptr(a.w.Window())
	if hwnd == 0 {
		return nil, fmt.Errorf("窗口句柄不可用")
	}
	sw, sh := screenSize()

	if !a.fullscreen {
		a.savedRect = getWindowRect(hwnd)
		// 窗口若处于最大化状态，SetWindowPos 不会生效，必须先还原
		showWindow(hwnd, swRestore)
		time.Sleep(80 * time.Millisecond)
		setWindowPos(hwnd, hwndTopmost, 0, 0, int32(sw), int32(sh))
		a.fullscreen = true
	} else {
		r := a.savedRect
		setWindowPos(hwnd, hwndNotTopmost, r[0], r[1], r[2]-r[0], r[3]-r[1])
		a.fullscreen = false
	}
	return map[string]bool{"fullscreen": a.fullscreen}, nil
}

func getWindowRect(hwnd uintptr) [4]int32 {
	var r struct {
		Left   int32
		Top    int32
		Right  int32
		Bottom int32
	}
	u := syscall.NewLazyDLL("user32.dll")
	p := u.NewProc("GetWindowRect")
	_, _, _ = p.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	return [4]int32{r.Left, r.Top, r.Right, r.Bottom}
}

func setWindowPos(hwnd, insertAfter uintptr, x, y, w, h int32) {
	u := syscall.NewLazyDLL("user32.dll")
	p := u.NewProc("SetWindowPos")
	_, _, _ = p.Call(hwnd, insertAfter,
		uintptr(uint32(x)), uintptr(uint32(y)), uintptr(uint32(w)), uintptr(uint32(h)),
		uintptr(0x0040)) // SWP_SHOWWINDOW
}

func showWindow(hwnd uintptr, cmd int32) {
	u := syscall.NewLazyDLL("user32.dll")
	p := u.NewProc("ShowWindow")
	_, _, _ = p.Call(hwnd, uintptr(uint32(cmd)))
}

const swRestore = 9

var (
	hwndTopmost    = ^uintptr(0) // -1
	hwndNotTopmost = ^uintptr(1) // -2
)

func (a *guiApp) closeAll() {
	a.mu.Lock()
	clients := make([]*MailClient, 0, len(a.clients))
	for _, c := range a.clients {
		clients = append(clients, c)
	}
	a.mu.Unlock()
	for _, c := range clients {
		c.Disconnect()
	}
}
