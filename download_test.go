package main

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func fetch(s *service, path, ip, part string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("CF-Connecting-IP", ip)
	if part != "" {
		r.Header.Set("Range", "bytes="+part)
	}
	w := httptest.NewRecorder()
	s.public().ServeHTTP(w, r)
	return w
}

func expectDownloads(t *testing.T, s *service, n int) {
	t.Helper()
	w := call(s.admin(), "GET", "/files", "")
	var items []share
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Downloads != n {
		t.Fatalf("want %d downloads, got %+v", n, items)
	}
}

type interrupted struct{ *httptest.ResponseRecorder }

func (w interrupted) Write(p []byte) (int, error) {
	n, _ := w.ResponseRecorder.Write(p[:2])
	return n, io.ErrUnexpectedEOF
}

func TestDownloadProgress(t *testing.T) {
	s := testService(t)
	item := upload(t, s, "")
	path := strings.TrimPrefix(item.URL, testConfig.PublicURL)
	const first = "192.0.2.1"
	const second = "192.0.2.2"
	call(s.public(), "HEAD", path, "")
	call(s.public(), "POST", "/pickup", "code="+item.Code)
	if fetch(s, path, first, "8-9").Code != 416 {
		t.Fatal("invalid range")
	}
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("If-None-Match", `"`+item.SHA256+`"`)
	w := httptest.NewRecorder()
	s.public().ServeHTTP(w, r)
	if w.Code != 304 {
		t.Fatal(w.Code)
	}
	r = httptest.NewRequest("GET", path, nil)
	r.Header.Set("CF-Connecting-IP", first)
	s.public().ServeHTTP(interrupted{httptest.NewRecorder()}, r)
	expectDownloads(t, s, 0)
	if fetch(s, path, second, "2-").Body.String() != "cdef" {
		t.Fatal("range")
	}
	expectDownloads(t, s, 0)
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openService(testConfig, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	fetch(s, path, first, "2-")
	expectDownloads(t, s, 1)
	fetch(s, path, second, "0-3")
	expectDownloads(t, s, 2)
	for _, part := range []string{"4-5", "4-5", "3-4", "0-1"} {
		fetch(s, path, first, part)
		expectDownloads(t, s, 2)
	}
	fetch(s, path, first, "2-2")
	expectDownloads(t, s, 3)
	if fetch(s, path, first, "0-1,4-5").Code != 206 {
		t.Fatal("multipart")
	}
	expectDownloads(t, s, 3)
	fetch(s, path, first, "2-3")
	expectDownloads(t, s, 4)
}

func TestTenthSegmentedDownload(t *testing.T) {
	s := testService(t)
	item := upload(t, s, "")
	path := strings.TrimPrefix(item.URL, testConfig.PublicURL)
	for i := 1; i < 10; i++ {
		if w := call(s.public(), "GET", path, ""); w.Code != 200 || w.Body.String() != "abcdef" {
			t.Fatal(w)
		}
		expectDownloads(t, s, i)
	}
	done := make(chan int, 3)
	for _, part := range []string{"0-1", "4-5", "2-3"} {
		go func() { done <- fetch(s, path, "192.0.2.1", part).Code }()
	}
	for range 3 {
		if code := <-done; code != 206 {
			t.Fatal(code)
		}
	}
	if call(s.public(), "GET", path, "").Code != 404 || call(s.public(), "HEAD", path, "").Code != 404 || call(s.public(), "POST", "/pickup", "code="+item.Code).Code != 404 {
		t.Fatal("share still active")
	}
	if w := call(s.admin(), "GET", "/files", ""); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatal(w.Body)
	}
	if err := s.cleanup(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow("SELECT (SELECT count(*) FROM shares)+(SELECT count(*) FROM downloads)+(SELECT count(*) FROM parts)").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestConcurrentDownloads(t *testing.T) {
	s := testService(t)
	f := upload(t, s, "&code=off")
	path := strings.TrimPrefix(f.URL, testConfig.PublicURL)
	const requests = 32
	done := make(chan int, requests)
	for range requests {
		go func() { done <- call(s.public(), "GET", path, "").Code }()
	}
	var ok int
	for range requests {
		switch status := <-done; status {
		case 200:
			ok++
		case 404:
		default:
			t.Fatal(status)
		}
	}
	if ok != 10 {
		t.Fatalf("got %d downloads", ok)
	}
	second := upload(t, s, "")
	if call(s.public(), "GET", strings.TrimPrefix(second.URL, testConfig.PublicURL), "").Code != 200 {
		t.Fatal("independent share blocked")
	}
	expectDownloads(t, s, 1)
}
