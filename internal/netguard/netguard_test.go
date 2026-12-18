package netguard

import (
	"strings"
	"testing"
)

// The address table itself is tested through webfetch.GuardedControl and IsPublicIP.
func TestControl(t *testing.T) {
	for _, tc := range []struct{ network, addr, want string }{
		{"tcp4", "1.1.1.1:443", ""},
		{"tcp6", "[2606:4700::1111]:443", ""},
		{"udp4", "1.1.1.1:443", "non-tcp"},
		{"tcp", "1.1.1.1", "cannot parse"},
		{"tcp", "feed.example:443", "unresolved host"},
		{"tcp", "169.254.169.254:443", "non-public"},
		{"tcp", "[::ffff:127.0.0.1]:443", "non-public"},
		{"tcp", "[fe80::1%en0]:443", "unresolved host"}, // a zoned address is link-local at best
	} {
		err := Control(tc.network, tc.addr, nil)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s %s: err %v, want %q", tc.network, tc.addr, err, tc.want)
		}
	}
}
