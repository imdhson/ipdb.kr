package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestExtractClientIP(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		want       string
	}{
		{
			name:       "loopback proxy trusts CF-Connecting-IP",
			remoteAddr: "127.0.0.1:54321",
			headers: map[string]string{
				"CF-Connecting-IP": "203.0.113.10",
				"X-Forwarded-For":  "198.51.100.1, 127.0.0.1",
			},
			want: "203.0.113.10",
		},
		{
			name:       "loopback proxy falls back to X-Forwarded-For",
			remoteAddr: "127.0.0.1:54321",
			headers: map[string]string{
				"X-Forwarded-For": "198.51.100.25, 10.0.0.1",
			},
			want: "198.51.100.25",
		},
		{
			name:       "loopback proxy ignores invalid CF-Connecting-IP injection",
			remoteAddr: "[::1]:54321",
			headers: map[string]string{
				"CF-Connecting-IP": "1.2.3.4\n2026-01-01|evil",
				"X-Forwarded-For":  "2001:db8::42",
			},
			want: "2001:db8::42",
		},
		{
			name:       "direct public client cannot spoof proxy headers",
			remoteAddr: "198.51.100.77:12345",
			headers: map[string]string{
				"CF-Connecting-IP": "8.8.8.8",
				"X-Forwarded-For":  "1.1.1.1",
			},
			want: "198.51.100.77",
		},
		{
			name:       "unmaps IPv4-mapped IPv6 address",
			remoteAddr: "[::ffff:203.0.113.5]:8080",
			want:       "203.0.113.5",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remoteAddr
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			got := extractClientIP(req)
			if got.String() != tc.want {
				t.Fatalf("extractClientIP() = %q, want %q", got.String(), tc.want)
			}
		})
	}
}

func TestIsCLIRequest(t *testing.T) {
	tests := []struct {
		name   string
		ua     string
		accept string
		want   bool
	}{
		{"curl", "curl/8.7.1", "*/*", true},
		{"wget", "Wget/1.21.4", "*/*", true},
		{"powershell", "Mozilla/5.0 (Windows NT; Windows NT 10.0; en-US) WindowsPowerShell/5.1.19041", "", true},
		{"accept text/plain", "CustomAgent/1.0", "text/plain", true},
		{"chrome browser", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/135.0.0.0", "text/html,application/xhtml+xml,*/*;q=0.8", false},
		{"browser accepting html and plain", "Mozilla/5.0", "text/html, text/plain", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("User-Agent", tc.ua)
			if tc.accept != "" {
				req.Header.Set("Accept", tc.accept)
			}
			if got := isCLIRequest(req); got != tc.want {
				t.Fatalf("isCLIRequest() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRootCLIResponseSkipsPTR(t *testing.T) {
	var ptrCalls atomic.Int32
	a := newApp(newPTRCache(func(ctx context.Context, addr string) ([]string, error) {
		ptrCalls.Add(1)
		return []string{"dns.example.test."}, nil
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set("CF-Connecting-IP", "8.8.8.8")
	req.Header.Set("User-Agent", "curl/8.5.0")

	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain", ct)
	}
	if body := rec.Body.String(); body != "8.8.8.8\n" {
		t.Fatalf("body = %q, want %q", body, "8.8.8.8\n")
	}
	if ptrCalls.Load() != 0 {
		t.Fatalf("expected 0 PTR calls on CLI request, got %d", ptrCalls.Load())
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unexpected CORS header on CLI response")
	}
}

func TestRootBrowserResponseAndSecurityHeaders(t *testing.T) {
	a := newApp(newPTRCache(func(ctx context.Context, addr string) ([]string, error) {
		return []string{"dns.google."}, nil
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set("CF-Connecting-IP", "8.8.8.8")
	req.Header.Set("CF-IPCountry", "US")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("User-Agent", "Mozilla/5.0 <script>alert(1)</script>")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}

	body := rec.Body.String()
	for _, want := range []string{
		"8.8.8.8",
		"IPv4",
		"dns.google",
		"US",
		"en-US,en;q=0.9",
		"https://github.com/imdhson/ipdb.kr",
		"https://cciicc.cc/",
		"← cciicc.cc",
		"https://ip.cciicc.cc/",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("HTML body missing expected substring %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatalf("HTML body failed to escape User-Agent script tag")
	}

	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'nonce-") || !strings.Contains(csp, "require-trusted-types-for 'script'") {
		t.Fatalf("unexpected CSP header: %q", csp)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing X-Content-Type-Options: nosniff")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("missing X-Frame-Options: DENY")
	}
	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Errorf("expected HSTS header when X-Forwarded-Proto is https from loopback")
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("unexpected CORS header on browser response")
	}
}

func TestJSONEndpointAndPTRCache(t *testing.T) {
	var ptrCalls atomic.Int32
	a := newApp(newPTRCache(func(ctx context.Context, addr string) ([]string, error) {
		ptrCalls.Add(1)
		return []string{"one.one.one.one."}, nil
	}))

	handler := a.routes()

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/json", nil)
		req.RemoteAddr = "127.0.0.1:41000"
		req.Header.Set("CF-Connecting-IP", "1.1.1.1")
		req.Header.Set("CF-IPCountry", "kr")
		req.Header.Set("User-Agent", "curl/8.6.0")
		req.Header.Set("Accept-Language", "ko-KR")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("unexpected CORS header on /json")
		}

		var got IPInfo
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("failed to decode JSON: %v", err)
		}
		if got.IP != "1.1.1.1" || got.Version != "IPv4" || got.Hostname != "one.one.one.one" || got.Country != "KR" {
			t.Fatalf("unexpected JSON payload: %+v", got)
		}
	}

	if ptrCalls.Load() != 1 {
		t.Fatalf("expected PTR cache hit (1 total lookup), got %d", ptrCalls.Load())
	}
}

func TestPTRSkipsPrivateAndLoopback(t *testing.T) {
	var ptrCalls atomic.Int32
	cache := newPTRCache(func(ctx context.Context, addr string) ([]string, error) {
		ptrCalls.Add(1)
		return []string{"should-not-run."}, nil
	})

	for _, raw := range []string{"127.0.0.1", "::1", "10.0.0.5", "192.168.1.1"} {
		addr := netip.MustParseAddr(raw)
		if got := cache.lookup(context.Background(), addr); got != "" {
			t.Fatalf("lookup(%s) = %q, want empty", raw, got)
		}
	}
	if ptrCalls.Load() != 0 {
		t.Fatalf("expected 0 PTR calls for private/loopback IPs, got %d", ptrCalls.Load())
	}
}

func TestMethodsAndAuxiliaryRoutes(t *testing.T) {
	a := newApp(newPTRCache(nil))
	handler := a.routes()

	t.Run("405 on POST root", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
	})

	t.Run("405 on POST json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/json", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
	})

	t.Run("404 on removed legacy routes", func(t *testing.T) {
		for _, path := range []string{"/terms", "/sendremove", "/accept", "/assets/"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s status = %d, want 404", path, rec.Code)
			}
		}
	})

	t.Run("robots.txt and favicon.ico", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/robots.txt", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Allow: /") {
			t.Fatalf("unexpected /robots.txt response: %d %q", rec.Code, rec.Body.String())
		}

		req2 := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusNoContent {
			t.Fatalf("GET /favicon.ico status = %d, want 204", rec2.Code)
		}
	})
}

func TestResolveListenAddr(t *testing.T) {
	t.Setenv("PORT", "")
	if got := resolveListenAddr(); got != defaultListenAddr || !strings.HasPrefix(got, ":") {
		t.Fatalf("default addr = %q, want %q", got, defaultListenAddr)
	}
	t.Setenv("PORT", "30004")
	if got := resolveListenAddr(); got != ":30004" {
		t.Fatalf("PORT=30004 addr = %q, want :30004", got)
	}
	t.Setenv("PORT", ":9090")
	if got := resolveListenAddr(); got != ":9090" {
		t.Fatalf("PORT=:9090 addr = %q, want :9090", got)
	}
}
