// Package domain holds the value types shared by scoring, routing and storage:
// proxy addresses, their per-source reputation record, and leases.
package domain

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Supported protocol names. The database column is VARCHAR(10).
var protocols = map[string]bool{"http": true, "https": true, "socks4": true, "socks5": true}

// Proxy is one row's identity.
type Proxy struct {
	Protocol string
	IP       string
	Port     int
}

// URL renders the canonical "protocol://ip:port" form. A bare IPv6 address
// is bracketed, so values read from older rows and test fixtures render
// correctly too.
func (p Proxy) URL() string {
	host := p.IP
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s:%d", p.Protocol, host, p.Port)
}

// HostPort returns the address in net.Dial-compatible host:port form. The
// database stores IPv6 literals bracketed; JoinHostPort adds the brackets
// itself, so strip them first.
func (p Proxy) HostPort() string {
	host := p.IP
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return net.JoinHostPort(host, strconv.Itoa(p.Port))
}

// ParseProxyLine parses one proxy-list line. It accepts an explicit
// scheme or uses defaultProtocol, and validates every value the database
// column accepts before it can reach an INSERT.
func ParseProxyLine(line, defaultProtocol string) (Proxy, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return Proxy{}, false
	}
	var protocol, rest string
	if before, after, ok := strings.Cut(line, "://"); ok {
		protocol, rest = before, after
	} else if defaultProtocol != "" {
		protocol, rest = defaultProtocol, line
	} else {
		return Proxy{}, false
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	if !protocols[protocol] || len(protocol) > 10 {
		return Proxy{}, false
	}
	hostPort := strings.TrimSpace(rest)
	if strings.Contains(hostPort, "@") {
		return Proxy{}, false // credentials are not supported
	}
	host, portRaw, ok := splitHostPort(hostPort)
	if !ok {
		return Proxy{}, false
	}
	canonical, ok := canonicalIP(host)
	if !ok {
		return Proxy{}, false
	}
	port, err := strconv.Atoi(strings.TrimSpace(portRaw))
	if err != nil || port < 1 || port > 65535 {
		return Proxy{}, false
	}
	return Proxy{Protocol: protocol, IP: canonical, Port: port}, true
}

// SplitProxyURL parses "protocol://ip:port" into its parts.
func SplitProxyURL(raw string) (Proxy, bool) {
	protocol, rest, ok := strings.Cut(raw, "://")
	if !ok || protocol == "" {
		return Proxy{}, false
	}
	host, portRaw, ok := splitHostPort(rest)
	if !ok {
		return Proxy{}, false
	}
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		return Proxy{}, false
	}
	canonical, ok := canonicalIP(host)
	if !ok {
		return Proxy{}, false
	}
	return Proxy{Protocol: protocol, IP: canonical, Port: port}, true
}

// canonicalIP validates one address literal and returns the form the proxies
// table stores: plain IPv4, bracketed IPv6.
func canonicalIP(host string) (string, bool) {
	host = strings.TrimSpace(host)
	if host == "" || strings.ContainsAny(host, "\x00\n\r\t @") {
		return "", false
	}
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	ip := net.ParseIP(host)
	if ip == nil {
		return "", false
	}
	canonical := ip.String()
	if ip.To4() == nil {
		canonical = "[" + canonical + "]"
	}
	if len(canonical) > 45 {
		return "", false
	}
	return canonical, true
}

// splitHostPort splits "host:port" and "[v6]:port" without the net package's
// name-resolution behaviour.
func splitHostPort(value string) (string, string, bool) {
	if strings.HasPrefix(value, "[") {
		end := strings.Index(value, "]")
		if end < 0 || end+1 >= len(value) || value[end+1] != ':' {
			return "", "", false
		}
		return value[1:end], value[end+2:], true
	}
	index := strings.LastIndex(value, ":")
	if index < 0 {
		return "", "", false
	}
	return value[:index], value[index+1:], true
}

// Result is one normalized feedback observation: [timestamp, success, latency].
type Result struct {
	TS      float64  `json:"ts"`
	Success bool     `json:"success"`
	Latency *float64 `json:"latency"`
}

// ProxyStat is one proxy's reputation within one source.
type ProxyStat struct {
	Score            float64
	QualitySlow      float64
	QualityFast      float64
	QualityUpdatedTS *float64
	SuccessCount     int64
	FailureCount     int64
	RecentResults    []Result
	AvgLatencyMS     *float64
	LastFeedbackTS   *float64
	HandoutCount     int64
	LastHandedOutTS  *float64

	// Leases are runtime state. They are never persisted.
	Leases []*Lease
}

// Clone returns a value copy with its own result window and lease slice.
func (s ProxyStat) Clone() ProxyStat {
	copyStat := s
	if s.RecentResults != nil {
		copyStat.RecentResults = append([]Result(nil), s.RecentResults...)
	}
	if s.Leases != nil {
		copyStat.Leases = append([]*Lease(nil), s.Leases...)
	}
	return copyStat
}

// CloneWithoutLeases copies the persisted fields only. Backups and restores
// never carry leases, so they must not allocate a lease slice.
func (s ProxyStat) CloneWithoutLeases() ProxyStat {
	copyStat := s
	copyStat.Leases = nil
	if s.RecentResults != nil {
		copyStat.RecentResults = append([]Result(nil), s.RecentResults...)
	}
	return copyStat
}

// Lease is one outstanding handout. Its id binds a feedback report to exactly
// one handout; the queue on the stat is maintained in expiry order.
type Lease struct {
	ID      string
	Source  string
	Proxy   string
	Expires float64
	Closed  bool
}
