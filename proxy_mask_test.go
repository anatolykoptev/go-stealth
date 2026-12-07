package stealth

import (
	"strings"
	"testing"
)

// Mutation: with the old body (return proxyURL on a parse error, otherwise
// u.User = url.User("***")), every credential-bearing row below fails the
// !strings.Contains assertion, because either the input comes back verbatim
// or the credential survives in the fragment/path/opaque part.
func TestMaskProxy(t *testing.T) {
	rows := []struct {
		in      string
		want    string
		secrets []string
	}{
		{"socks5://alice:s3cret@host:1080", "socks5://host:1080", []string{"alice", "s3cret"}},
		{"http://host:8080", "http://host:8080", nil},
		{"http://alice:s3cret@[2001:db8::1]:8080", "http://[2001:db8::1]:8080", []string{"alice", "s3cret"}},
		{"http://alice:12#34@h:80", invalidProxy, []string{"alice"}},
		{"http://alice:12/s3cret@h:80", invalidProxy, []string{"alice", "s3cret"}},
		{"http:alice:s3cret@h", invalidProxy, []string{"alice", "s3cret"}},
		{"alice:s3cret@host:80", invalidProxy, []string{"alice", "s3cret"}},
		{"socks5://1.2.3.4:80:user:pass", invalidProxy, []string{"user", "pass"}},
		{"http://alice:s3cret@[::1", invalidProxy, []string{"alice", "s3cret"}},
		{"://alice:s3cret@h", invalidProxy, []string{"alice", "s3cret"}},
		{"", "", nil},
	}
	for _, row := range rows {
		got := MaskProxy(row.in)
		if got != row.want {
			t.Errorf("MaskProxy(%q) = %q, want %q", row.in, got, row.want)
		}
		for _, secret := range row.secrets {
			if strings.Contains(got, secret) {
				t.Errorf("MaskProxy(%q) = %q echoes secret %q", row.in, got, secret)
			}
		}
	}
}
