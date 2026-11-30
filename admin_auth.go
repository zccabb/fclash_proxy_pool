package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"net/http"
	"sync"
	"time"
)

const sessionCookie = "flclash_admin_session"
const sessionLifetime = 12 * time.Hour

// Only opaque session IDs go to the browser. Restarting the service invalidates them.
type adminSessions struct {
	mu      sync.Mutex
	expires map[string]time.Time
}

func (s *adminSessions) valid(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.expires[c.Value])
}

func (s *adminSessions) login(w http.ResponseWriter, r *http.Request, secret string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	if err != nil {
		http.Error(w, "密码输入过长或请求无效", http.StatusBadRequest)
		return
	}
	hash, want := sha256.Sum256(body), sha256.Sum256([]byte(secret))
	if secret == "" || subtle.ConstantTimeCompare(hash[:], want[:]) != 1 {
		http.Error(w, "密码错误", http.StatusUnauthorized)
		return
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		http.Error(w, "创建会话失败", http.StatusInternalServerError)
		return
	}
	id := hex.EncodeToString(nonce[:])
	now := time.Now()
	s.mu.Lock()
	for key, deadline := range s.expires {
		if !now.Before(deadline) {
			delete(s.expires, key)
		}
	}
	if old, err := r.Cookie(sessionCookie); err == nil {
		delete(s.expires, old.Value)
	}
	s.expires[id] = now.Add(sessionLifetime)
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil})
	w.WriteHeader(http.StatusNoContent)
}

func (s *adminSessions) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		delete(s.expires, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil})
	w.WriteHeader(http.StatusNoContent)
}
