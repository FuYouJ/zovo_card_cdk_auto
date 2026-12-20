package handler

import (
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const maxTrackedRateLimitIPs = 10000

type ipRateLimiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	hits    map[string][]time.Time
	lastGC  time.Time
}

func newIPRateLimiter(max int, window time.Duration) *ipRateLimiter {
	return &ipRateLimiter{
		max:    max,
		window: window,
		hits:   make(map[string][]time.Time),
	}
}

func (l *ipRateLimiter) allow(ip string, now time.Time) bool {
	if ip == "" {
		ip = "unknown"
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	cut := now.Add(-l.window)
	if len(l.hits) >= maxTrackedRateLimitIPs || now.Sub(l.lastGC) > l.window {
		for k, times := range l.hits {
			kept := times[:0]
			for _, t := range times {
				if t.After(cut) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(l.hits, k)
			} else {
				l.hits[k] = kept
			}
		}
		l.lastGC = now
	}

	existing := l.hits[ip]
	kept := existing[:0]
	for _, t := range existing {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		l.hits[ip] = kept
		return false
	}
	l.hits[ip] = append(kept, now)
	return true
}

func (l *ipRateLimiter) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits = make(map[string][]time.Time)
	l.lastGC = time.Time{}
}

var (
	previewRateLimiter     = newIPRateLimiter(30, time.Minute)
	preflightRateLimiter   = newIPRateLimiter(20, time.Minute)
	redeemRateLimiter      = newIPRateLimiter(20, time.Minute)
	lookupRateLimiter      = newIPRateLimiter(30, time.Minute)
	lookupBatchRateLimiter = newIPRateLimiter(10, time.Minute)
	billingRateLimiter     = newIPRateLimiter(15, time.Minute)
)

func enforcePublicRateLimit(c *gin.Context, limiter *ipRateLimiter) bool {
	if limiter.allow(c.ClientIP(), time.Now()) {
		return true
	}
	c.Header("Retry-After", "60")
	c.JSON(http.StatusTooManyRequests, gin.H{
		"error_code": "RATE_LIMITED",
		"error":      "请求过于频繁，请稍后再试",
	})
	return false
}

func resetPublicRateLimitersForTest() {
	previewRateLimiter.reset()
	preflightRateLimiter.reset()
	redeemRateLimiter.reset()
	lookupRateLimiter.reset()
	lookupBatchRateLimiter.reset()
	billingRateLimiter.reset()
}
