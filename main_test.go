package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testPassword = "test1234"

var testConfig = config{
	PublicURL: "https://files.example.com",
	AdminAddr: "10.0.0.10:4101",
	LAN:       netip.MustParsePrefix("10.0.0.0/24"),
}

func TestConfig(t *testing.T) {
	cfg, err := readConfig("config.example.json")
	if err != nil || cfg != testConfig {
		t.Fatal(cfg, err)
	}
	path := t.TempDir() + "/config.json"
	for _, bad := range []config{
		{PublicURL: "http://files.example.com", AdminAddr: cfg.AdminAddr, LAN: cfg.LAN},
		{PublicURL: cfg.PublicURL, AdminAddr: "0.0.0.0:4101", LAN: cfg.LAN},
		{PublicURL: cfg.PublicURL, AdminAddr: cfg.AdminAddr, LAN: netip.MustParsePrefix("0.0.0.0/0")},
		{PublicURL: cfg.PublicURL, AdminAddr: cfg.AdminAddr},
	} {
		data, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readConfig(path); err == nil {
			t.Fatalf("accepted invalid configuration %v", bad)
		}
	}
}

func TestShortPassword(t *testing.T) {
	t.Chdir(t.TempDir())
	if s, err := openService(testConfig, "密码12345"); err == nil {
		s.db.Close()
		t.Fatal("accepted a seven-character password")
	}
}

func testService(t *testing.T) *service {
	t.Helper()
	t.Chdir(t.TempDir())
	s, err := openService(testConfig, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	return s
}

func call(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = testConfig.AdminAddr
	r.RemoteAddr = "10.0.0.15:1234"
	r.SetBasicAuth("admin", testPassword)
	if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if method == "HEAD" {
		r.Header.Set("Range", "bytes=1-3")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func upload(t *testing.T, s *service, query string) share {
	t.Helper()
	w := call(s.admin(), "PUT", "/files?name=测试.apk"+query, "abcdef")
	var f share
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &f) != nil || f.Size != 6 || f.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("abcdef"))) {
		t.Fatal(w.Code, w.Body)
	}
	return f
}

func TestPickupErrorScript(t *testing.T) {
	w := call(testService(t).public(), "POST", "/pickup", "code=abcd")
	match := regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindStringSubmatch(w.Body.String())
	if w.Code != 404 || match == nil || !strings.Contains(match[1], "addEventListener('input'") {
		t.Fatal("missing input handler on pickup error")
	}
	sum := sha256.Sum256([]byte(match[1]))
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
		t.Fatal("pickup error script blocked by Content-Security-Policy")
	}
}

func TestShare(t *testing.T) {
	s := testService(t)
	f := upload(t, s, "")
	path := strings.TrimPrefix(f.URL, testConfig.PublicURL)
	now := time.Now().Unix()
	if !regexp.MustCompile("^[a-z]{4}$").MatchString(f.Code) || f.Expires-now < 86398 || f.CodeExpires-now < 1798 {
		t.Fatal(f)
	}
	if call(s.public(), "POST", "/pickup", "code="+strings.ToUpper(f.Code)).Code != 404 {
		t.Fatal("uppercase code accepted")
	}
	w := call(s.public(), "POST", "/pickup", "code="+f.Code)
	if w.Code != 303 || w.Header().Get("Location") != path {
		t.Fatal(w)
	}
	w = call(s.public(), "GET", path, "")
	if w.Body.String() != "abcdef" || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatal(w)
	}
	w = call(s.public(), "HEAD", path, "")
	if w.Code != 206 || w.Header().Get("Content-Range") != "bytes 1-3/6" {
		t.Fatal(w)
	}
	if _, err := s.db.Exec("UPDATE shares SET code_expires=?", now); err != nil {
		t.Fatal(err)
	}
	if call(s.public(), "POST", "/pickup", "code="+f.Code).Code != 404 || call(s.public(), "GET", path, "").Code != 200 {
		t.Fatal("code expiration")
	}
	if call(s.admin(), "DELETE", "/files"+path, "").Code != 204 || call(s.public(), "GET", path, "").Code != 404 {
		t.Fatal("revocation")
	}
}

func TestExpiry(t *testing.T) {
	s := testService(t)
	f := upload(t, s, "&ttl=1h&code=off")
	if f.Code != "" || f.Expires-time.Now().Unix() > 3600 {
		t.Fatal(f)
	}
	path := strings.TrimPrefix(f.URL, testConfig.PublicURL)
	if _, err := s.db.Exec("UPDATE shares SET expires=?", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if call(s.public(), "GET", path, "").Code != 404 {
		t.Fatal("expired link")
	}
	if err := s.cleanup(); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir("objects"); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM shares").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestBoundaries(t *testing.T) {
	s := testService(t)
	for _, method := range []string{"PUT", "DELETE", "GET"} {
		if w := call(s.public(), method, "/files", ""); w.Code < 400 {
			t.Fatal(w)
		}
	}
	for _, addr := range []string{"10.0.0.42:12", "127.0.0.1:22", "192.0.2.1:12"} {
		r := httptest.NewRequest("GET", "/files", nil)
		r.Host = testConfig.AdminAddr
		r.RemoteAddr = addr
		want := 401
		if addr != "10.0.0.42:12" {
			r.SetBasicAuth("admin", testPassword)
			want = 403
		}
		w := httptest.NewRecorder()
		s.admin().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatal(w)
		}
	}
	for _, q := range []string{"name=../secret", "name=a&ttl=0", "name=%0A"} {
		if call(s.admin(), "PUT", "/files?"+q, "abc").Code != 400 {
			t.Fatal(q)
		}
	}
	if _, err := s.db.Exec("INSERT INTO shares(token,size) VALUES ('fixture',?)", maxTotal-2); err != nil {
		t.Fatal(err)
	}
	if call(s.admin(), "PUT", "/files?name=test", "abc").Code != 413 {
		t.Fatal("quota")
	}
	for i := 0; i < 6; i++ {
		w := call(s.public(), "POST", "/pickup", "code=qmfz")
		if i == 5 && w.Code != 429 {
			t.Fatal(w)
		}
	}
}
