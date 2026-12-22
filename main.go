package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"math/big"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
)

const (
	maxFile      = 100 << 20
	maxTotal     = 5 << 30
	maxDownloads = 10
)

//go:embed pickup.html
var pickupHTML string

//go:embed admin.html
var adminHTML string

//go:embed logo.svg
var logo []byte

//go:embed favicon.ico
var favicon []byte

var (
	pickupPage = template.Must(template.New("pickup").Parse(pickupHTML))
	validToken = regexp.MustCompile("^[a-zA-Z0-9_-]{22}$")
)

type config struct {
	PublicURL string       `json:"public_url"`
	AdminAddr string       `json:"admin_addr"`
	LAN       netip.Prefix `json:"lan_cidr"`
}

func readConfig(path string) (config, error) {
	var cfg config
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	cfg.PublicURL = strings.TrimSuffix(cfg.PublicURL, "/")
	u, err := url.Parse(cfg.PublicURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || cfg.PublicURL != "https://"+u.Host {
		return cfg, errors.New("public_url must be an HTTPS origin without a path or credentials")
	}
	addr, err := netip.ParseAddrPort(cfg.AdminAddr)
	if err != nil || addr.Port() == 0 || !addr.Addr().Is4() || !(addr.Addr().IsPrivate() || addr.Addr().IsLoopback()) {
		return cfg, errors.New("admin_addr must be a private or loopback IPv4 address and port")
	}
	network := cfg.LAN.Masked().Addr()
	if !cfg.LAN.Contains(addr.Addr()) || !(network.IsPrivate() || network.IsLoopback()) {
		return cfg, errors.New("lan_cidr must be a private or loopback network containing admin_addr")
	}
	return cfg, nil
}

type share struct {
	Name, URL, Code, SHA256    string
	Size, Expires, CodeExpires int64
	Downloads                  int
}

type service struct {
	cfg        config
	db         *sql.DB
	password   string
	upload     sync.Mutex
	limit      sync.Mutex
	minute     int64
	attempts   map[netip.Addr]int
	total      int
	transferMu sync.Mutex
	active     map[string]*transfers
}

func openService(cfg config, password string) (*service, error) {
	if utf8.RuneCountInString(password) < 8 {
		return nil, errors.New("missing or weak admin password")
	}
	if err := os.MkdirAll("objects", 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", "shares.db?_foreign_keys=on")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec("CREATE TABLE IF NOT EXISTS shares (token TEXT PRIMARY KEY, name TEXT, size INTEGER, digest TEXT, expires INTEGER, code TEXT UNIQUE, code_expires INTEGER)")
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS downloads (
			token TEXT PRIMARY KEY REFERENCES shares(token) ON DELETE CASCADE,
			completed INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS parts (
			token TEXT REFERENCES shares(token) ON DELETE CASCADE,
			client BLOB, start INTEGER, end INTEGER,
			PRIMARY KEY (token,client,start)
		);`)
	if err != nil {
		return nil, err
	}
	s := &service{cfg: cfg, db: db, password: password, active: make(map[string]*transfers)}
	// Only at startup, remove interrupted uploads without a committed row.
	files, err := os.ReadDir("objects")
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if !validToken.MatchString(f.Name()) {
			continue
		}
		var count int
		if err = db.QueryRow("SELECT count(*) FROM shares WHERE token=?", f.Name()).Scan(&count); err != nil {
			return nil, err
		}
		if count == 0 {
			if err = os.Remove(filepath.Join("objects", f.Name())); err != nil {
				return nil, err
			}
		}
	}
	return s, s.cleanup()
}

func (s *service) remove(token string) error {
	if !validToken.MatchString(token) {
		return sql.ErrNoRows
	}
	if err := os.Remove(filepath.Join("objects", token)); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err := s.db.Exec("DELETE FROM shares WHERE token=?", token)
	return err
}

func (s *service) cleanup() error {
	rows, err := s.db.Query("SELECT token FROM shares WHERE expires<=?", time.Now().Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	var tokens []string
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			return err
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, token := range tokens {
		if err := s.remove(token); err != nil {
			return err
		}
	}
	return nil
}

func internal(w http.ResponseWriter, err error) {
	log.Print(err)
	http.Error(w, "服务暂时不可用", 500)
}

func (s *service) newCode() (string, error) {
	var letters [4]byte
	for {
		for i := range letters {
			n, err := rand.Int(rand.Reader, big.NewInt(26))
			if err != nil {
				return "", err
			}
			letters[i] = 'a' + byte(n.Int64())
		}
		code := string(letters[:])
		var count int
		if err := s.db.QueryRow("SELECT count(*) FROM shares WHERE code=?", code).Scan(&count); err != nil {
			return "", err
		}
		if count == 0 {
			return code, nil
		}
	}
}

func (s *service) put(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("name")
	ttl := map[string]time.Duration{"": 24 * time.Hour, "1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}[q.Get("ttl")]
	if ttl == 0 || strings.TrimSpace(name) == "" || len(name) > 255 || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 || name == "." || name == ".." {
		http.Error(w, "请检查文件名和有效期", 400)
		return
	}
	if !s.upload.TryLock() {
		http.Error(w, "有文件正在上传，请稍后再试", 409)
		return
	}
	defer s.upload.Unlock()
	var used int64
	if err := s.db.QueryRow("SELECT coalesce(sum(size),0) FROM shares").Scan(&used); err != nil {
		internal(w, err)
		return
	}
	limit := min(int64(maxFile), maxTotal-used)
	if r.ContentLength > limit {
		http.Error(w, "超过单文件或总容量限制", 413)
		return
	}
	var random [16]byte
	rand.Read(random[:])
	token := base64.RawURLEncoding.EncodeToString(random[:])
	path := filepath.Join("objects", token)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		internal(w, err)
		return
	}
	saved := false
	defer func() {
		if !saved {
			os.Remove(path)
		}
	}()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(f, hash), http.MaxBytesReader(w, r.Body, limit))
	closeErr := f.Close()
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "超过单文件或总容量限制", 413)
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	if closeErr != nil {
		internal(w, closeErr)
		return
	}
	now := time.Now()
	item := share{Name: name, Size: size, URL: s.cfg.PublicURL + "/" + token, SHA256: fmt.Sprintf("%x", hash.Sum(nil)), Expires: now.Add(ttl).Unix()}
	if q.Get("code") != "off" {
		item.Code, err = s.newCode()
		if err != nil {
			internal(w, err)
			return
		}
		item.CodeExpires = now.Add(30 * time.Minute).Unix()
	}
	_, err = s.db.Exec("INSERT INTO shares VALUES (?,?,?,?,?,NULLIF(?,''),?)", token, name, size, item.SHA256, item.Expires, item.Code, item.CodeExpires)
	if err != nil {
		internal(w, err)
		return
	}
	saved = true
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(item)
}

func (s *service) list(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Unix()
	rows, err := s.db.Query("SELECT token,name,size,digest,expires,coalesce(code,''),code_expires,coalesce(completed,0) FROM shares LEFT JOIN downloads USING(token) WHERE expires>? ORDER BY shares.rowid DESC", now)
	if err != nil {
		internal(w, err)
		return
	}
	defer rows.Close()
	items := []share{}
	for rows.Next() {
		var item share
		var token string
		if err := rows.Scan(&token, &item.Name, &item.Size, &item.SHA256, &item.Expires, &item.Code, &item.CodeExpires, &item.Downloads); err != nil {
			internal(w, err)
			return
		}
		item.URL = s.cfg.PublicURL + "/" + token
		if item.CodeExpires <= now {
			item.Code = ""
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		internal(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

func registerIcons(mux *http.ServeMux) {
	mux.HandleFunc("GET /logo.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Write(logo)
	})
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/x-icon")
		w.Write(favicon)
	})
}

func (s *service) admin() http.Handler {
	mux := http.NewServeMux()
	registerIcons(mux)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, adminHTML)
	})
	mux.HandleFunc("GET /files", s.list)
	mux.HandleFunc("PUT /files", s.put)
	mux.HandleFunc("DELETE /files/{token}", func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if !validToken.MatchString(token) {
			http.NotFound(w, r)
			return
		}
		if err := s.remove(token); err != nil {
			internal(w, err)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /qr/{token}", func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if !validToken.MatchString(token) {
			http.NotFound(w, r)
			return
		}
		png, err := exec.CommandContext(r.Context(), "/usr/bin/qrencode", "-o", "-", "-s", "6", s.cfg.PublicURL+"/"+token).Output()
		if err != nil {
			internal(w, err)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(png)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers(w)
		addr, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !s.cfg.LAN.Contains(addr.Addr()) || r.Host != s.cfg.AdminAddr || r.Header.Get("CF-Connecting-IP") != "" || r.Header.Get("X-Forwarded-For") != "" {
			http.Error(w, "仅限局域网访问", 403)
			return
		}
		user, password, ok := r.BasicAuth()
		if !ok || user != "admin" || subtle.ConstantTimeCompare([]byte(password), []byte(s.password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="File Share", charset="UTF-8"`)
			http.Error(w, "请登录", 401)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *service) allowed(r *http.Request) bool {
	ip, err := netip.ParseAddr(r.Header.Get("CF-Connecting-IP"))
	if err != nil {
		ip = netip.IPv4Unspecified()
	}
	if ip.Is6() {
		ip = netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	s.limit.Lock()
	defer s.limit.Unlock()
	minute := time.Now().Unix() / 60
	if s.minute != minute {
		s.minute = minute
		s.attempts = make(map[netip.Addr]int)
		s.total = 0
	}
	if s.total >= 60 || s.attempts[ip] >= 5 {
		return false
	}
	s.attempts[ip]++
	s.total++
	return true
}

func (s *service) pickup(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(r) {
		w.WriteHeader(429)
		pickupPage.Execute(w, "尝试次数过多，请稍后再试")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	code := r.PostFormValue("code")
	var token string
	now := time.Now().Unix()
	err := s.db.QueryRow("SELECT token FROM shares WHERE code=? AND code_expires>? AND expires>?", code, now, now).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		w.WriteHeader(404)
		pickupPage.Execute(w, "取件码无效或已过期")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	http.Redirect(w, r, "/"+token, http.StatusSeeOther)
}

func (s *service) download(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if !validToken.MatchString(token) {
		http.NotFound(w, r)
		return
	}
	name, digest, size, err := s.beginDownload(r, token)
	if errors.Is(err, errDownloadBusy) {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "下载繁忙，请稍后重试", http.StatusTooManyRequests)
		return
	}
	if r.Context().Err() != nil && err != nil {
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	if r.Method == "GET" {
		defer s.releaseDownload(token)
	}
	f, err := os.Open(filepath.Join("objects", token))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Type", "application/octet-stream")
	if strings.EqualFold(filepath.Ext(name), ".apk") {
		w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	}
	w.Header().Set("ETag", `"`+digest+`"`)
	if r.Method == "HEAD" {
		http.ServeContent(w, r, name, time.Time{}, f)
		return
	}
	parts := serveDownload(w, r, name, size, f)
	if len(parts) > 0 {
		if err := s.recordDownload(token, clientID(r), size, parts); err != nil {
			log.Print(err)
		}
	}
}

func headers(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
}

func (s *service) public() http.Handler {
	mux := http.NewServeMux()
	registerIcons(mux)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { pickupPage.Execute(w, "") })
	mux.HandleFunc("POST /pickup", s.pickup)
	mux.HandleFunc("GET /{token}", s.download)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers(w)
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'sha256-caBBB0wSi5HjdOi1VaaVbSRHI6L6Ggqy+A11XiqmrbI='; img-src 'self'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
		if r.URL.Path == "/" || r.URL.Path == "/pickup" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		}
		mux.ServeHTTP(w, r)
	})
}

func serve(addr string, h http.Handler) {
	server := http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Minute, WriteTimeout: 20 * time.Minute, IdleTimeout: time.Minute}
	log.Fatal(server.ListenAndServe())
}

func main() {
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	cfg, err := readConfig(filepath.Join(dir, "config.json"))
	if err != nil {
		log.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "password"))
	if err != nil {
		log.Fatal(err)
	}
	s, err := openService(cfg, strings.TrimSpace(string(data)))
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for range time.Tick(10 * time.Minute) {
			if err := s.cleanup(); err != nil {
				log.Print(err)
			}
		}
	}()
	go serve(cfg.AdminAddr, s.admin())
	serve("127.0.0.1:4100", s.public())
}
