<p align="center"><img src="logo.svg" width="88" height="88" alt=""></p>

# File Share

**English** · [简体中文](README.zh-CN.md)

File Share is a self-hosted service for sharing files that expire. Upload a file from the admin page on your local network or over SSH. Send the recipient a download link, show them a QR code, or give them a four-letter pickup code to enter in a browser. They don't need an account.

Use it for app builds, archives, and everyday documents. Anyone with the link can download the file. Keep signing keys, passwords, and other sensitive data off the service.

The web interface and command-line prompts are in Simplified Chinese.

## Sharing limits

| Setting | Behavior |
| --- | --- |
| Lifetime | 24 hours by default. Choose 1 hour or 7 days instead. |
| Pickup code | Four lowercase letters, valid for 30 minutes. Optional. |
| Downloads | Up to 10 complete downloads per share across all access methods. |
| Storage | 100 MiB per file, 5 GiB total. One upload at a time. |
| Cleanup | New downloads stop as soon as a share expires or reaches its limit. The service removes expired files at startup and every 10 minutes. You can delete a share immediately from the admin page. |

For each share, the server merges overlapping byte ranges from the same IP address and user agent. It counts one download when it has successfully written every byte of the file. Switching networks or download clients can prevent the server from matching resumed requests. The download limit does not cap bandwidth used by repeated requests for partial content.

## Deployment

File Share runs on a single Linux host using Go, SQLite, and systemd. The binary includes the web pages and icons.

You need Go 1.26 with CGO enabled, a C compiler, `/usr/bin/qrencode`, Python 3, and a version of systemd that supports `LoadCredential`. Run the following commands from the repository root.

### 1. Build and install

```sh
go mod verify
go test ./...
go build -trimpath -o file-share .
sudo install -m 0755 file-share file-send file-share-passwd /usr/local/bin/
sudo install -m 0644 file-share.service /etc/systemd/system/
```

### 2. Configure the first installation

Run this step once. Keep your existing configuration and password when upgrading.

```sh
sudo install -d -m 0700 /etc/file-share
sudo install -m 0600 config.example.json /etc/file-share/config.json
sudoedit /etc/file-share/config.json
```

Replace the values in the [example configuration](config.example.json) with your deployment settings.

| Key | Example | Description |
| --- | --- | --- |
| `public_url` | `https://files.example.com` | Public HTTPS origin for downloads, without a path. |
| `admin_addr` | `10.0.0.10:4101` | Private or loopback IPv4 address and port on the server. Use this exact address and port in your browser. |
| `lan_cidr` | `10.0.0.0/24` | Trusted network allowed to access the admin page. It must include the admin address. |

Set a password for the `admin` account. The `file-share-passwd` command prompts twice without echoing your input, saves the password, and starts or restarts the service.

```sh
sudo systemctl daemon-reload
sudo systemctl enable file-share.service
sudo /usr/local/bin/file-share-passwd
sudo systemctl status file-share.service
```

### 3. Connect your download domain

On the same host, point a Cloudflare Tunnel or reverse proxy at `http://127.0.0.1:4100`. Redirect HTTP to HTTPS and preserve paths, query strings, and Range requests. Disable caching for downloads. Keep the admin endpoint off the public internet.

The pickup page accepts up to five code submissions per IP address per minute and 60 per minute across the site. IPv6 clients share a limit per /64. The service trusts the `CF-Connecting-IP` header from the local proxy. If you run your own proxy, overwrite that header with the verified client IP. Without the header, all clients share a single per-IP allowance.

### 4. Verify the deployment

From the trusted network, open the admin address, for example `http://10.0.0.10:4101/`. Sign in as `admin` and upload a test file. On another device, open the download site, enter the pickup code, and verify the downloaded file. Delete the share from the admin page and confirm that the original link returns HTTP 404.

The admin page uses HTTP Basic authentication over an unencrypted connection. Use it only on a trusted network, or bind it to loopback and access it over SSH.

## Command-line uploads

On the server, run `sudo /usr/local/bin/file-send ./example.zip`. Remote clients need Python 3 and OpenSSH. The SSH account on the server must be able to read the configuration and password in `/etc/file-share/` and run the upload command.

On the client, install `file-send` on your path. Set `FILE_SHARE_SSH` to an existing SSH alias or `user@host`. The admin password stays on the server.

```sh
mkdir -p "$HOME/.local/bin"
install -m 0755 file-send "$HOME/.local/bin/file-send"
export PATH="$HOME/.local/bin:$PATH"
export FILE_SHARE_SSH=share-server

file-send ./example.apk
file-send ./example.zip --ttl 1h --no-code
file-send ./document.pdf --ttl 7d
```

The command prints the file name, size, download URL, expiration time, optional pickup code, and SHA-256 checksum. To reuse the SSH target in future sessions, add the `FILE_SHARE_SSH` export to your shell configuration.

## Maintenance and data

- **Change the password** with `sudo /usr/local/bin/file-share-passwd`. Use at least eight characters with no leading or trailing whitespace.
- **Upgrade** by rebuilding and installing the files, then running `sudo systemctl daemon-reload` and `sudo systemctl restart file-share`. Restarting can interrupt active transfers.
- **Protect your data.** Uploaded files live in `/var/lib/file-share/objects/`. The SQLite database at `/var/lib/file-share/shares.db` contains link tokens, pickup codes, checksums, download counts, and partial download progress. Protect the configuration, database, and backups.
- **Before contributing**, run `go test ./...` and `go vet ./...`. Keep deployment addresses, credentials, download links, and pickup codes out of commits, issues, and logs.

## License

[MIT](LICENSE). See [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES) for the license of the [go-sqlite3](https://github.com/mattn/go-sqlite3) driver.
