# ip.cciicc.cc (`ipdb.kr`)

A fast, zero-dependency Go service for checking your public IP address, reverse DNS (PTR), and request metadata via browser, CLI (`curl`), or JSON API.

## Endpoints

| Endpoint | Client | Response |
| --- | --- | --- |
| `GET /` | Browser | Lightweight Stellar-inspired web UI with one-click copy, connection details, reverse DNS (PTR), and live JSON preview |
| `GET /` | CLI (`curl`, `wget`, `HTTPie`, `PowerShell`, etc. or `Accept: text/plain`) | Plain-text IP address (`<ip>\n`) with no DNS lookup latency |
| `GET /json` | Any | Structured JSON (`ip`, `version`, `hostname`, `country`, `user_agent`, `accept_language`) |
| `GET /robots.txt` | Any | Crawler rules |

### Examples

```bash
# Plain-text public IP
curl https://ip.cciicc.cc

# Structured JSON metadata
curl https://ip.cciicc.cc/json
```

## Development

Requirements: Go 1.24+

```bash
# Run tests
go test -v ./...

# Build single binary (HTML template is embedded via //go:embed)
go build -trimpath -o ipdb main.go

# Run locally (defaults to :8080, overridable via PORT)
./ipdb
```

## Proxy & Security Notes

- Proxy headers (`CF-Connecting-IP`, `X-Forwarded-For`, `CF-IPCountry`, `X-Forwarded-Proto`) are trusted only when the direct connection comes from a loopback reverse proxy (e.g., Caddy on `127.0.0.1`).
- All IP addresses are strictly parsed and normalized via `net/netip.ParseAddr`.
- HTML responses enforce per-request cryptographic nonce CSP, Trusted Types, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy`, `Permissions-Policy`, COOP, CORP, and `Cache-Control: no-store`.
