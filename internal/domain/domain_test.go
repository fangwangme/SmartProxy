package domain

import (
	"strconv"
	"testing"
)

func TestIPv6ProxyForms(t *testing.T) {
	cases := []struct {
		raw  string
		port int
	}{
		{raw: "http://[2001:db8::1]:8080", port: 8080},
		{raw: "socks5://2001:db8::1:1080", port: 1080},
	}
	for _, test := range cases {
		proxy, ok := ParseProxyLine(test.raw, "")
		if !ok {
			t.Fatalf("ParseProxyLine(%q) rejected a valid IPv6 line", test.raw)
		}
		if proxy.IP != "[2001:db8::1]" {
			t.Fatalf("ParseProxyLine(%q).IP = %q", test.raw, proxy.IP)
		}
		if got, want := proxy.HostPort(), "[2001:db8::1]:"+strconv.Itoa(test.port); got != want {
			t.Fatalf("HostPort(%q) = %q, want %q", test.raw, got, want)
		}
		split, ok := SplitProxyURL(proxy.URL())
		if !ok || split.IP != "[2001:db8::1]" || split.Port != test.port {
			t.Fatalf("SplitProxyURL(%q) = %+v, %v", proxy.URL(), split, ok)
		}
	}
}
