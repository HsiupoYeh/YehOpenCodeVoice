package tunnel

import "testing"

func TestProxyV1Header(t *testing.T) {
	cases := []struct {
		name   string
		peer   string
		target string
		want   string
	}{
		{
			name:   "IPv4 loopback target",
			peer:   "203.0.113.7:4567",
			target: "127.0.0.1:8099",
			want:   "PROXY TCP4 203.0.113.7 127.0.0.1 4567 8099\r\n",
		},
		{
			name:   "IPv4 peer without port",
			peer:   "203.0.113.9",
			target: "localhost:8099",
			want:   "PROXY TCP4 203.0.113.9 127.0.0.1 0 8099\r\n",
		},
		{
			name:   "IPv6 loopback target",
			peer:   "[2001:db8::1]:4567",
			target: "[::1]:8099",
			want:   "PROXY TCP6 2001:db8::1 ::1 4567 8099\r\n",
		},
		{name: "non-loopback target", peer: "203.0.113.7:4567", target: "192.0.2.10:8099", want: ""},
		{name: "loopback peer but non-loopback target", peer: "127.0.0.1:4567", target: "192.0.2.10:8099", want: ""},
		{name: "missing peer", peer: "", target: "127.0.0.1:8099", want: ""},
		{name: "invalid peer", peer: "not-an-ip:1", target: "127.0.0.1:8099", want: ""},
		{name: "family mismatch", peer: "[2001:db8::1]:4567", target: "127.0.0.1:8099", want: ""},
		{name: "invalid target port", peer: "203.0.113.7:4567", target: "127.0.0.1:99999", want: ""},
		{name: "invalid target host", peer: "203.0.113.7:4567", target: "127.0.0.1", want: ""},
	}
	for _, tc := range cases {
		if got := proxyV1Header(tc.peer, tc.target); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}
