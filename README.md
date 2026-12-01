# email_go

一个轻量的命令行 IMAP 邮件阅读器：列表 + 分页阅读 + Typora/Markdown 导出，单 Go 模块，不依赖浏览器和数据库。

## 快速开始

```powershell
copy login.example.json login.json
# 编辑 login.json，填邮箱、IMAP 服务器、授权码（或用 password_env 指向环境变量）
go build -o email_go.exe .
.\email_go.exe
```

`login.json` 与 `email_go.exe` 放在同一目录即可；也支持用 `EMAIL_GO_CONFIG` 指定配置文件路径。

## 交互命令

| 命令 | 作用 |
| --- | --- |
| `序号` | 阅读该封邮件 |
| `d<序号>` | 删除（默认二次确认） |
| `w<序号>` | 保存该邮件全部附件 |
| `n` / `p` | 下一页 / 上一页 |
| `m` | 向更早邮件加载更多 |
| `r` | 刷新列表 |
| `/关键词` | 在已加载邮件里按主题/发件人搜索 |
| `c` | 清除搜索 |
| `q` | 返回账户列表（在账户列表输入 `0` 退出） |

## 配置要点

| 字段 | 说明 |
| --- | --- |
| `password_env` | 推荐。指向存放授权码的环境变量名，避免明文落盘 |
| `password` | 明文授权码，仅本机自用；程序启动会提示风险 |
| `cache_timeout` | 列表/正文内存缓存秒数，`0` 关闭缓存 |
| `max_body_size` | 正文显示上限（KB），超出会标注截断 |
| `dial_timeout_sec` | 建连超时，默认 10 秒 |
| `op_timeout_sec` | 单次 IMAP 读写超时，默认 60 秒 |
| `download_dir` | 导出目录，留空则用配置文件旁的 `downloads/` |
| `reading.mode` | `inline` 终端内阅读，`typora` 保存 Markdown 并拉起 Typora |
| `confirm_delete` | 删除前二次确认，默认开 |

QQ 邮箱 / 网易邮箱需要先在网页端开启 IMAP 并使用「授权码」而非登录密码。

## 与初版的差别

初版能跑但有几处硬伤，这一版做了直接修复：

- **构建失败**：`test.go` 与 `main.go` 重复定义 `main()`，已移除并换成 `mime_test.go` 单元测试。
- **凭据进库**：`login.json` 曾被提交，已从索引移除并加入 `.gitignore`。历史提交里的旧 blob 仍在，需要轮换授权码。
- **正文乱码**：GBK/GB2312 邮件整封解析失败，base64 正文未解码，quoted-printable 被重复解码。现在由 go-message 统一解码，并注册了 `message.CharsetReader`。
- **HTML 源码污染**：`<style>`/`<script>`/`<head>` 和 `<!-- -->` 先剥离再转 Markdown，`data:` 内联图会折叠成占位符。
- **会卡死**：`NextPart` 报错时 `continue` 导致死循环；网络连接无超时会在服务器无响应时无限等待。现在解析错误即跳出，连接读写都带截止时间。
- **误删风险**：`Expunge(nil)` 会清掉整个邮箱所有 `\Deleted` 标记的邮件，包括其他客户端标记的。改为 `UID EXPUNGE` 只删当前这一封，服务器不支持时只标记不 expunge。
- **正文截断乱码**：`body[:800]` 按字节切 UTF-8 会切出半个汉字，改为按字符安全截断。
- **表格错位**：`%-28s` 按字节补位，中文对不齐。改为按显示宽度补齐。
- **输入被吞**：主菜单和会话各自 `bufio.NewReader(os.Stdin)`，预读的字符会丢。改为全局复用单个 reader。
- **缓存失效不可靠**：用 goroutine `Sleep` 删 key，重复写入会互相抵消。改为带时间戳的 TTL，并支持按前缀失效。
- **预加载抢锁**：后台预取正文与前台操作争同一把锁，点开邮件要等。已移除该机制，正文按需拉取。

## 测试

```powershell
go test .
```

覆盖：MIME 头部解码、GBK 正文、base64 正文、HTML 清洗、UTF-8 安全截断、中文宽度截断。
