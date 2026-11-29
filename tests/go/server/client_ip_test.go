package main

import (
	"net/http/httptest"
	"testing"
)

// Browsers reach the server through the Cloudflare tunnel, so their peer is
// 127.0.0.1; the gate must count each by its own address (CF-Connecting-IP), or
// one browser's wrong password holds the login cooldown on everyone. The header
// is trusted only on a loopback peer.
func TestClientIPBehindCloudflare(t *testing.T) {
	cases := []struct {
		remote, header, want string
	}{
		{"127.0.0.1:51234", "203.0.113.7", "203.0.113.7"},
		{"127.0.0.1:51234", " 2001:db8::1 ", "2001:db8::1"},
		{"127.0.0.1:51234", "", "127.0.0.1"},
		{"127.0.0.1:51234", "not an ip", "127.0.0.1"},
		{"[::1]:51234", "198.51.100.9", "198.51.100.9"},
		{"198.51.100.20:4444", "203.0.113.7", "198.51.100.20"}, // a direct client cannot pick its address
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "/v2", nil)
		r.RemoteAddr = tc.remote
		if tc.header != "" {
			r.Header.Set("Cf-Connecting-Ip", tc.header)
		}
		if got := clientIP(r, true); got != tc.want {
			t.Errorf("remote %s, header %q: got %s, want %s", tc.remote, tc.header, got, tc.want)
		}
	}
}
