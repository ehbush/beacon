package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	cookieName = "beacon_session"
	sessionTTL = 30 * 24 * time.Hour
)

// AuthFile lives in the data dir, not the config, so config.yaml can be
// committed to git without secrets.
type AuthFile struct {
	PasswordHash  string `json:"password_hash"`
	SessionSecret string `json:"session_secret"`
}

func authPath(dataDir string) string { return filepath.Join(dataDir, "auth.json") }

func LoadAuthFile(dataDir string) (*AuthFile, error) {
	b, err := os.ReadFile(authPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return &AuthFile{}, nil
	}
	if err != nil {
		return nil, err
	}
	var a AuthFile
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, fmt.Errorf("%s: %w", authPath(dataDir), err)
	}
	return &a, nil
}

// SetPassword stores a new bcrypt hash and rotates the session secret,
// which signs everyone out.
func SetPassword(dataDir, password string) error {
	if len(password) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return err
	}
	a := &AuthFile{PasswordHash: string(h), SessionSecret: randHex(32)}
	b, _ := json.MarshalIndent(a, "", "  ")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(authPath(dataDir), b, 0o600)
}

type Auth struct {
	dataDir       string
	envPassword   bool
	fileMod       time.Time
	lastStat      time.Time
	credMu        sync.RWMutex
	hash          []byte
	secret        []byte
	trustedHeader string
	trusted       []netip.Prefix

	mu       sync.Mutex
	failures map[string]*failure
}

type failure struct {
	n     int
	until time.Time
}

func NewAuth(dataDir string) (*Auth, error) {
	a := &Auth{dataDir: dataDir, failures: map[string]*failure{}}
	if pw := os.Getenv("BEACON_ADMIN_PASSWORD"); pw != "" {
		h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
		if err != nil {
			return nil, err
		}
		a.hash, a.envPassword = h, true
	}
	if err := a.loadFile(); err != nil {
		return nil, err
	}
	if len(a.secret) == 0 {
		// Sessions then last until restart; `beacon passwd` persists a secret.
		a.secret = []byte(randHex(32))
	}

	a.trustedHeader = os.Getenv("BEACON_TRUSTED_HEADER")
	for _, c := range strings.FieldsFunc(os.Getenv("BEACON_TRUSTED_PROXIES"), func(r rune) bool { return r == ',' || r == ' ' }) {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			if addr, err2 := netip.ParseAddr(c); err2 == nil {
				p = netip.PrefixFrom(addr, addr.BitLen())
			} else {
				return nil, fmt.Errorf("BEACON_TRUSTED_PROXIES: %q is not an IP or CIDR", c)
			}
		}
		a.trusted = append(a.trusted, p)
	}
	if a.trustedHeader != "" && len(a.trusted) == 0 {
		return nil, errors.New("BEACON_TRUSTED_HEADER needs BEACON_TRUSTED_PROXIES, or anyone could send the header")
	}
	return a, nil
}

// loadFile reads auth.json, so `beacon passwd` applies without a restart.
func (a *Auth) loadFile() error {
	a.credMu.Lock()
	defer a.credMu.Unlock()
	st, err := os.Stat(authPath(a.dataDir))
	if err != nil {
		return nil // no file yet
	}
	if st.ModTime().Equal(a.fileMod) {
		return nil
	}
	af, err := LoadAuthFile(a.dataDir)
	if err != nil {
		return err
	}
	a.fileMod = st.ModTime()
	if af.PasswordHash != "" && !a.envPassword {
		a.hash = []byte(af.PasswordHash)
	}
	if af.SessionSecret != "" {
		a.secret = []byte(af.SessionSecret)
	}
	return nil
}

// creds returns the current hash and secret, re-reading auth.json at most
// every few seconds.
func (a *Auth) creds() ([]byte, []byte) {
	a.mu.Lock()
	stale := time.Since(a.lastStat) > 3*time.Second
	if stale {
		a.lastStat = time.Now()
	}
	a.mu.Unlock()
	if stale {
		a.loadFile()
	}
	a.credMu.RLock()
	defer a.credMu.RUnlock()
	return a.hash, a.secret
}

func (a *Auth) Enabled() bool {
	h, _ := a.creds()
	return len(h) > 0 || a.trustedHeader != ""
}

func (a *Auth) PasswordEnabled() bool {
	h, _ := a.creds()
	return len(h) > 0
}

func (a *Auth) fromTrustedProxy(r *http.Request) bool {
	addr := peerAddr(r)
	for _, p := range a.trusted {
		if addr.IsValid() && p.Contains(addr) {
			return true
		}
	}
	return false
}

// ClientAddr is the real client, honouring X-Forwarded-For only from
// trusted proxies.
func (a *Auth) ClientAddr(r *http.Request) netip.Addr {
	addr := peerAddr(r)
	if a.fromTrustedProxy(r) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if fwd, err := netip.ParseAddr(strings.TrimSpace(parts[0])); err == nil {
				return fwd.Unmap()
			}
		}
	}
	return addr
}

func peerAddr(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, _ := netip.ParseAddr(host)
	return addr.Unmap()
}

// User returns who is signed in, or "".
func (a *Auth) User(r *http.Request) string {
	if a.trustedHeader != "" && a.fromTrustedProxy(r) {
		if u := r.Header.Get(a.trustedHeader); u != "" {
			return u
		}
	}
	hash, secret := a.creds()
	c, err := r.Cookie(cookieName)
	if err != nil || len(hash) == 0 {
		return ""
	}
	exp, mac, ok := strings.Cut(c.Value, ".")
	if !ok {
		return ""
	}
	if !hmac.Equal([]byte(mac), []byte(sign(secret, exp))) {
		return ""
	}
	ts, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || time.Now().Unix() > ts {
		return ""
	}
	return "admin"
}

func sign(secret []byte, s string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(s))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Login checks the password with a per-client lockout after repeated failures.
func (a *Auth) Login(w http.ResponseWriter, r *http.Request, password string) error {
	hash, secret := a.creds()
	if len(hash) == 0 {
		return errors.New("password login is not enabled; run `beacon passwd`")
	}
	key := a.ClientAddr(r).String()
	a.mu.Lock()
	f := a.failures[key]
	if f != nil && time.Now().Before(f.until) {
		a.mu.Unlock()
		return fmt.Errorf("too many attempts; try again in %ds", int(time.Until(f.until).Seconds())+1)
	}
	a.mu.Unlock()

	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
		a.mu.Lock()
		if f == nil {
			f = &failure{}
			a.failures[key] = f
		}
		f.n++
		if f.n >= 5 {
			f.until = time.Now().Add(time.Duration(f.n-4) * time.Minute)
		}
		a.mu.Unlock()
		return errors.New("wrong password")
	}
	a.mu.Lock()
	delete(a.failures, key)
	a.mu.Unlock()

	exp := strconv.FormatInt(time.Now().Add(sessionTTL).Unix(), 10)
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: exp + "." + sign(secret, exp), Path: "/",
		MaxAge: int(sessionTTL.Seconds()), HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: isHTTPS(r),
	})
	return nil
}

func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r)})
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
