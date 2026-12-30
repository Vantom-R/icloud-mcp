package main

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// limiter counts requests in fixed windows.
type limiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	key    func(*http.Request) string
	hits   map[string]*hit
	swept  time.Time
}

type hit struct {
	n     int
	reset time.Time
}

func perIP(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, key: clientIP, hits: map[string]*hit{}}
}

func global(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, key: func(*http.Request) string { return "" }, hits: map[string]*hit{}}
}

func (l *limiter) allow(r *http.Request) bool {
	k, now := l.key(r), time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.swept) > l.window {
		for k, h := range l.hits {
			if now.After(h.reset) {
				delete(l.hits, k)
			}
		}
		l.swept = now
	}
	h := l.hits[k]
	if h == nil || now.After(h.reset) {
		h = &hit{reset: now.Add(l.window)}
		l.hits[k] = h
	}
	h.n++
	return h.n <= l.max
}

func limit(next http.HandlerFunc, limiters ...*limiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, l := range limiters {
			if !l.allow(r) {
				http.Error(w, "Too many attempts. Please wait and try again.", http.StatusTooManyRequests)
				return
			}
		}
		next(w, r)
	}
}

// clientIP trusts X-Forwarded-For only from a proxy on this machine, and only the entry that proxy wrote.
func clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if f := r.Header.Get("X-Forwarded-For"); f != "" {
			return strings.TrimSpace(f[strings.LastIndex(f, ",")+1:])
		}
	}
	return host
}
