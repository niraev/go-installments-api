package dashboard

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cookieName  = "session"
	sessionTTL  = 8 * time.Hour
	maxFailures = 5 // wrong passwords allowed per minute, for everyone together
)

// A session is "<expiry>.<signature>". The server keeps no session list: if
// the signature is right, we wrote it. That works with several API replicas,
// but it means one session can't be cancelled before it expires.
func newSession(key []byte, now time.Time) string {
	expires := strconv.FormatInt(now.Add(sessionTTL).Unix(), 10)
	return expires + "." + sign(key, expires)
}

func validSession(key []byte, value string, now time.Time) bool {
	expires, sig, ok := strings.Cut(value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(sign(key, expires))) {
		return false
	}
	// Only read the date after the signature was checked.
	n, err := strconv.ParseInt(expires, 10, 64)
	return err == nil && now.Unix() < n
}

func sign(key []byte, msg string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

// equal compares two secrets in constant time. Hashing first also hides
// whether the lengths matched.
func equal(a, b string) bool {
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

// limiter slows down password guessing. It counts failures in fixed windows
// of one minute.
type limiter struct {
	mu       sync.Mutex
	window   time.Time
	failures int
}

func (l *limiter) blocked(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := now.Truncate(time.Minute); !w.Equal(l.window) {
		l.window, l.failures = w, 0
	}
	return l.failures >= maxFailures
}

func (l *limiter) fail() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failures++
}
