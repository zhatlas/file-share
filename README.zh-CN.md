<p align="center"><img src="logo.svg" width="88" height="88" alt=""></p>

# File Share · 文件分享

[English](README.md) · **简体中文**

自托管的临时文件分享服务。通过内网管理页或 SSH 上传一个文件，得到下载链接、二维码和可选的四位取件码。收件人使用浏览器即可下载，无需注册。

适合临时传递安装包、压缩包和普通文档。持有链接的人都能下载文件，请勿上传签名密钥、密码或其他敏感资料。

## 分享规则

| 项目 | 规则 |
| --- | --- |
| 有效期 | 默认 24 小时，可选 1 小时或 7 天 |
| 取件码 | 4 位小写英文字母，30 分钟有效，可禁用 |
| 下载次数 | 每份分享最多完整下载 10 次，所有入口共用 |
| 存储 | 单文件最多 100 MiB，合计 5 GiB，同时接受一个上传 |
| 清理 | 到期或用完次数即停止新下载，启动时及每 10 分钟清理一次。管理页可立即删除 |

服务合并同一分享、相同来源 IP 和浏览器标识的分段请求，去除重叠区间。成功写出覆盖整个文件的数据才计一次。切换网络或下载工具可能导致进度无法合并。下载次数无法限制重复请求部分内容产生的带宽消耗。

## 部署

单台 Linux 主机即可运行。服务使用 Go、SQLite 和 systemd，网页和图标编译进可执行文件。需要 Go 1.26、启用 CGO 的 C 编译器、`/usr/bin/qrencode`、Python 3 和支持 `LoadCredential` 的 systemd。以下命令在项目根目录运行。

### 1. 构建并安装

```sh
go mod verify
go test ./...
go build -trimpath -o file-share .
sudo install -m 0755 file-share file-send file-share-passwd /usr/local/bin/
sudo install -m 0644 file-share.service /etc/systemd/system/
```

### 2. 首次配置

以下步骤只需在首次安装时执行。升级时保留已有配置和密码。

```sh
sudo install -d -m 0700 /etc/file-share
sudo install -m 0600 config.example.json /etc/file-share/config.json
sudoedit /etc/file-share/config.json
```

将 [示例配置](config.example.json) 中的值换成自己的部署信息。

| 配置项 | 示例 | 说明 |
| --- | --- | --- |
| `public_url` | `https://files.example.com` | 对外下载站的 HTTPS 地址，不带子路径 |
| `admin_addr` | `10.0.0.10:4101` | 本机私有 IPv4 或回环地址和端口。浏览器必须使用配置中的地址访问 |
| `lan_cidr` | `10.0.0.0/24` | 允许访问管理端的可信网段，须包含管理端地址 |

设置管理密码并启动服务。用户名为 `admin`，交互输入密码时不会回显。`file-share-passwd` 会保存密码并自动启动或重启服务。

```sh
sudo systemctl daemon-reload
sudo systemctl enable file-share.service
sudo /usr/local/bin/file-share-passwd
sudo systemctl status file-share.service
```

### 3. 接入下载域名

把下载域名通过同机 Cloudflare Tunnel 或反向代理指向 `http://127.0.0.1:4100`，开启 HTTP 到 HTTPS 跳转，保留路径、查询参数和 Range 请求。不要缓存下载响应，也不要向公网发布管理端。

取件码提交限制为每个 IP 每分钟 5 次、全站每分钟 60 次。IPv6 按 /64 统计。服务信任本机代理传入的 `CF-Connecting-IP`。自建代理需覆盖此头并填写可信客户端 IP，不能直接转发用户提供的值。缺少此头时，取件请求会共用一个限流额度。

### 4. 验证部署

在可信局域网用浏览器打开管理地址，例如 `http://10.0.0.10:4101/`。使用 `admin` 登录并上传测试文件。用另一台设备访问下载域名，输入取件码，确认文件内容一致。管理页删除分享后，原链接应返回 HTTP 404。

管理页使用 HTTP Basic 认证，局域网内传输未加密。仅在可信网络使用，或绑定回环地址并通过 SSH 访问。

## 命令行上传

服务器上可用 `sudo /usr/local/bin/file-send ./example.zip`。远程客户端需要 Python 3 和 OpenSSH，服务端 SSH 账号须有权读取 `/etc/file-share/` 中的配置和密码并运行上传命令。

在客户端将 `file-send` 放进命令搜索路径。设置 `FILE_SHARE_SSH` 为已配置的 SSH 别名或 `user@host`，无需把服务端密码复制到客户端。

```sh
mkdir -p "$HOME/.local/bin"
install -m 0755 file-send "$HOME/.local/bin/file-send"
export PATH="$HOME/.local/bin:$PATH"
export FILE_SHARE_SSH=share-server

file-send ./example.apk
file-send ./example.zip --ttl 1h --no-code
file-send ./document.pdf --ttl 7d
```

命令输出文件名、大小、下载地址、到期时间、可选取件码和 SHA-256 校验值。要长期使用 SSH 别名，可在本机的 Shell 配置中保存环境变量。

## 维护与数据

- 修改密码用 `sudo /usr/local/bin/file-share-passwd`。密码至少 8 个字符，首尾不能有空白。
- 升级时重新构建和安装，执行 `sudo systemctl daemon-reload` 和 `sudo systemctl restart file-share`。重启可能中断传输。
- 上传文件在 `/var/lib/file-share/objects/`，SQLite 数据库在 `/var/lib/file-share/shares.db`。数据库含访问链接标识、取件码、校验值、计数和分段进度。保护好配置、数据库和备份。
- 提交代码前运行 `go test ./...` 和 `go vet ./...`。请勿在提交、Issue 或日志中包含真实地址、凭据、下载链接和取件码。

## 许可证

[MIT](LICENSE)。SQLite 驱动 [go-sqlite3](https://github.com/mattn/go-sqlite3) 的许可声明见 [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES)。
