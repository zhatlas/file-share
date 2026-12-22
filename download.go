package main

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

var errDownloadBusy = errors.New("download queue full")

// Reserve one possible completion per response. Limit the queue while
// waiting for in-flight ranges to finish on the last download.
type transfers struct {
	active  int
	waiting int
	changed chan struct{}
}

func (s *service) beginDownload(r *http.Request, token string) (name, digest string, size int64, err error) {
	for {
		s.transferMu.Lock()
		var completed int
		err = s.db.QueryRow(`SELECT name,digest,size,coalesce(completed,0)
            FROM shares LEFT JOIN downloads USING(token)
            WHERE token=? AND expires>?`, token, time.Now().Unix()).Scan(&name, &digest, &size, &completed)
		if err != nil || r.Method == "HEAD" {
			s.transferMu.Unlock()
			return
		}
		t := s.active[token]
		if t == nil {
			t = &transfers{changed: make(chan struct{})}
			s.active[token] = t
		}
		if completed+t.active < maxDownloads {
			t.active++
			s.transferMu.Unlock()
			return
		}
		if t.waiting >= 32 {
			s.transferMu.Unlock()
			return "", "", 0, errDownloadBusy
		}
		t.waiting++
		changed := t.changed
		s.transferMu.Unlock()
		select {
		case <-changed:
		case <-r.Context().Done():
		}
		s.transferMu.Lock()
		t.waiting--
		s.transferMu.Unlock()
		if r.Context().Err() != nil {
			return "", "", 0, r.Context().Err()
		}
	}
}

func (s *service) releaseDownload(token string) {
	s.transferMu.Lock()
	defer s.transferMu.Unlock()
	t := s.active[token]
	close(t.changed)
	t.active--
	if t.active == 0 {
		delete(s.active, token)
	} else {
		t.changed = make(chan struct{})
	}
}

func clientID(r *http.Request) []byte {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip, err := netip.ParseAddr(r.Header.Get("CF-Connecting-IP")); err == nil {
		host = ip.Unmap().String()
	}
	id := sha256.Sum256([]byte(host + "\x00" + r.UserAgent()))
	return id[:]
}

type span struct{ start, end int64 } // half-open file offsets

type downloadWriter struct {
	http.ResponseWriter
	status  int
	written int64
	failed  bool
}

func (w *downloadWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *downloadWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	w.failed = err != nil || n != len(p)
	return n, err
}

// ServeContent builds multipart responses in a pipe. Record file offsets,
// excluding MIME headers and boundaries, and use them only on success.
type rangeReader struct {
	src    io.ReadSeeker
	offset int64
	parts  []span
}

func (f *rangeReader) Seek(offset int64, whence int) (int64, error) {
	pos, err := f.src.Seek(offset, whence)
	f.offset = pos
	return pos, err
}

func (f *rangeReader) Read(p []byte) (int, error) {
	n, err := f.src.Read(p)
	if n > 0 {
		if last := len(f.parts) - 1; last >= 0 && f.parts[last].end == f.offset {
			f.parts[last].end += int64(n)
		} else {
			f.parts = append(f.parts, span{f.offset, f.offset + int64(n)})
		}
		f.offset += int64(n)
	}
	return n, err
}

func serveDownload(w http.ResponseWriter, r *http.Request, name string, size int64, f *os.File) []span {
	out := &downloadWriter{ResponseWriter: w}
	reader := &rangeReader{src: f}
	http.ServeContent(out, r, name, time.Time{}, reader)
	if out.status != http.StatusOK && out.status != http.StatusPartialContent {
		return nil
	}
	expected, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
	if err != nil {
		return nil
	}
	if out.written == expected {
		if out.failed || r.Context().Err() != nil {
			return nil
		}
		if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		if out.status == http.StatusOK {
			return []span{{0, size}}
		}
		return reader.parts
	}
	// Preserve the prefix actually written before a single-range disconnect.
	if out.written > 0 && !strings.HasPrefix(w.Header().Get("Content-Type"), "multipart/") {
		start := int64(0)
		if out.status == http.StatusPartialContent {
			first, _, _ := strings.Cut(strings.TrimPrefix(w.Header().Get("Content-Range"), "bytes "), "-")
			start, err = strconv.ParseInt(first, 10, 64)
			if err != nil {
				return nil
			}
		}
		return []span{{start, start + out.written}}
	}
	return nil
}

// Store only merged intervals. The single SQLite connection serializes
// concurrent commits, including the final increment and revocation.
func (s *service) recordDownload(token string, client []byte, size int64, parts []span) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRow("SELECT 1 FROM shares WHERE token=? AND expires>?", token, time.Now().Unix()).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	for _, p := range parts {
		if p.start != 0 || p.end != size {
			rows, err := tx.Query(`DELETE FROM parts WHERE token=? AND client=? AND start<=? AND end>=?
                RETURNING start,end`, token, client, p.end, p.start)
			if err != nil {
				return err
			}
			for rows.Next() {
				var a, b int64
				if err := rows.Scan(&a, &b); err != nil {
					rows.Close()
					return err
				}
				p.start = min(a, p.start)
				p.end = max(b, p.end)
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		if p.start == 0 && p.end == size {
			if _, err := tx.Exec("DELETE FROM parts WHERE token=? AND client=?", token, client); err != nil {
				return err
			}
			var completed int
			err := tx.QueryRow(`INSERT INTO downloads(token,completed) VALUES (?,1)
                ON CONFLICT(token) DO UPDATE SET completed=completed+1 RETURNING completed`, token).Scan(&completed)
			if err != nil {
				return err
			}
			if completed >= maxDownloads {
				if _, err := tx.Exec("UPDATE shares SET expires=0 WHERE token=?", token); err != nil {
					return err
				}
			}
			break
		}
		if _, err := tx.Exec("INSERT INTO parts(token,client,start,end) VALUES(?,?,?,?)", token, client, p.start, p.end); err != nil {
			return err
		}
	}
	return tx.Commit()
}
