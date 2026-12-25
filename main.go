package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed templates/index.html
var templateFS embed.FS

var indexTmpl = template.Must(template.ParseFS(templateFS, "templates/index.html"))

const (
	ptrLookupTimeout = 600 * time.Millisecond
	ptrCacheTTL      = 5 * time.Minute
	ptrCacheMaxSize  = 1024
	maxHeaderValue   = 512
)

type IPInfo struct {
	IP             string `json:"ip"`
	Version        string `json:"version"`
	Hostname       string `json:"hostname,omitempty"`
	Country        string `json:"country,omitempty"`
	UserAgent      string `json:"user_agent,omitempty"`
	AcceptLanguage string `json:"accept_language,omitempty"`
}

type pageData struct {
	IPInfo
	JSONPreview string
	Nonce       string
}

type ptrEntry struct {
	hostname  string
	expiresAt time.Time
}

type ptrCache struct {
	mu       sync.RWMutex
	entries  map[string]ptrEntry
	lookupFn func(ctx context.Context, addr string) ([]string, error)
}

func newPTRCache(lookupFn func(ctx context.Context, addr string) ([]string, error)) *ptrCache {
	if lookupFn == nil {
		lookupFn = net.DefaultResolver.LookupAddr
	}
	return &ptrCache{
		entries:  make(map[string]ptrEntry),
		lookupFn: lookupFn,
	}
}

func (c *ptrCache) lookup(ctx context.Context, addr netip.Addr) string {
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return ""
	}

	key := addr.String()
	now := time.Now()

	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.hostname
	}

	lookupCtx, cancel := context.WithTimeout(ctx, ptrLookupTimeout)
	defer cancel()

	var hostname string
	names, err := c.lookupFn(lookupCtx, key)
	if err == nil && len(names) > 0 {
		hostname = strings.TrimSuffix(strings.TrimSpace(names[0]), ".")
	}

	c.mu.Lock()
	if len(c.entries) >= ptrCacheMaxSize {
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= ptrCacheMaxSize {
			c.entries = make(map[string]ptrEntry)
		}
	}
	c.entries[key] = ptrEntry{
		hostname:  hostname,
		expiresAt: now.Add(ptrCacheTTL),
	}
	c.mu.Unlock()

	return hostname
}

func parseAddr(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap(), true
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		if addr, err := netip.ParseAddr(host); err == nil {
			return addr.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

func isTrustedProxy(r *http.Request) bool {
	remoteAddr, ok := parseAddr(r.RemoteAddr)
	return ok && remoteAddr.IsLoopback()
}

func extractClientIP(r *http.Request) netip.Addr {
	remoteAddr, remoteOK := parseAddr(r.RemoteAddr)
	if remoteOK && remoteAddr.IsLoopback() {
		if addr, ok := parseAddr(r.Header.Get("CF-Connecting-IP")); ok {
			return addr
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			for _, part := range strings.Split(xff, ",") {
				if addr, ok := parseAddr(part); ok {
					return addr
				}
			}
		}
	}
	return remoteAddr
}

func ipVersion(addr netip.Addr) string {
	if !addr.IsValid() {
		return "Unknown"
	}
	if addr.Is4() {
		return "IPv4"
	}
	if addr.Is6() {
		return "IPv6"
	}
	return "Unknown"
}

func sanitizeHeader(val string) string {
	s := strings.TrimSpace(val)
	if len(s) > maxHeaderValue {
		s = s[:maxHeaderValue]
	}
	return s
}

func parseCountry(r *http.Request) string {
	if !isTrustedProxy(r) {
		return ""
	}
	code := strings.ToUpper(strings.TrimSpace(r.Header.Get("CF-IPCountry")))
	if len(code) != 2 || code == "XX" || code == "T1" {
		return ""
	}
	for i := 0; i < 2; i++ {
		if code[i] < 'A' || code[i] > 'Z' {
			return ""
		}
	}
	return code
}

var cliUserAgents = []string{
	"curl/",
	"wget/",
	"httpie/",
	"xh/",
	"fetch/",
	"lynx/",
	"w3m/",
	"powershell/",
	"windowspowershell/",
	"python-requests/",
	"python-urllib/",
	"go-http-client/",
	"libcurl/",
	"aria2/",
	"lwp-request/",
	"http.rb/",
	"node-fetch",
	"undici",
}

func isCLIRequest(r *http.Request) bool {
	ua := strings.ToLower(strings.TrimSpace(r.UserAgent()))
	for _, prefix := range cliUserAgents {
		if strings.Contains(ua, prefix) {
			return true
		}
	}

	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "text/plain") && !strings.Contains(accept, "text/html") {
		return true
	}

	return false
}

func generateNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

func setCommonSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Permissions-Policy", "camera=(), geolocation=(), microphone=()")
	h.Set("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
	if isTrustedProxy(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		h.Set("Strict-Transport-Security", "max-age=300")
	}
}

type app struct {
	ptr *ptrCache
}

func newApp(ptr *ptrCache) *app {
	if ptr == nil {
		ptr = newPTRCache(nil)
	}
	return &app{ptr: ptr}
}

func (a *app) buildIPInfo(r *http.Request, addr netip.Addr) IPInfo {
	ipStr := "unknown"
	if addr.IsValid() {
		ipStr = addr.String()
	}

	return IPInfo{
		IP:             ipStr,
		Version:        ipVersion(addr),
		Hostname:       a.ptr.lookup(r.Context(), addr),
		Country:        parseCountry(r),
		UserAgent:      sanitizeHeader(r.UserAgent()),
		AcceptLanguage: sanitizeHeader(r.Header.Get("Accept-Language")),
	}
}

func (a *app) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		setCommonSecurityHeaders(w, r)
		http.NotFound(w, r)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		setCommonSecurityHeaders(w, r)
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	setCommonSecurityHeaders(w, r)
	w.Header().Add("Vary", "User-Agent")
	w.Header().Add("Vary", "Accept")

	addr := extractClientIP(r)
	ipStr := "unknown"
	if addr.IsValid() {
		ipStr = addr.String()
	}

	if isCLIRequest(r) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write([]byte(ipStr + "\n"))
		return
	}

	info := a.buildIPInfo(r, addr)
	var jsonBuf bytes.Buffer
	jsonEnc := json.NewEncoder(&jsonBuf)
	jsonEnc.SetEscapeHTML(false)
	jsonEnc.SetIndent("", "  ")
	if err := jsonEnc.Encode(info); err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	nonce := generateNonce()
	csp := strings.Join([]string{
		"default-src 'none'",
		"style-src 'nonce-" + nonce + "'",
		"script-src 'nonce-" + nonce + "' 'strict-dynamic'",
		"img-src 'self' data:",
		"base-uri 'none'",
		"object-src 'none'",
		"frame-ancestors 'none'",
		"form-action 'none'",
		"require-trusted-types-for 'script'",
	}, "; ")

	data := pageData{
		IPInfo:      info,
		JSONPreview: strings.TrimSpace(jsonBuf.String()),
		Nonce:       nonce,
	}

	var buf bytes.Buffer
	if err := indexTmpl.Execute(&buf, data); err != nil {
		log.Printf("Template execution failed: %v", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = buf.WriteTo(w)
}

func (a *app) handleJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		setCommonSecurityHeaders(w, r)
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	setCommonSecurityHeaders(w, r)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	addr := extractClientIP(r)
	info := a.buildIPInfo(r, addr)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(info); err != nil {
		log.Printf("JSON encoding failed: %v", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	_, _ = buf.WriteTo(w)
}

func (a *app) handleRobots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		setCommonSecurityHeaders(w, r)
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	setCommonSecurityHeaders(w, r)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
}

func (a *app) handleFavicon(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		setCommonSecurityHeaders(w, r)
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	setCommonSecurityHeaders(w, r)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleRoot)
	mux.HandleFunc("/json", a.handleJSON)
	mux.HandleFunc("/robots.txt", a.handleRobots)
	mux.HandleFunc("/favicon.ico", a.handleFavicon)
	return mux
}

const defaultListenAddr = ":8080"

func resolveListenAddr() string {
	if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
		if strings.HasPrefix(port, ":") {
			return port
		}
		return ":" + port
	}
	return defaultListenAddr
}

func main() {
	application := newApp(nil)
	addr := resolveListenAddr()

	srv := &http.Server{
		Addr:              addr,
		Handler:           application.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("Graceful shutdown error: %v", err)
		}
	}()

	log.Printf("Server started on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("Server failed: %v", err)
	}
}
