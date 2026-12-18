package probe

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestPublicAddresses(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true, "127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false,
		"192.168.1.1": false, "169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false,
		"fd00::1": false, "fe80::1": false, "::ffff:127.0.0.1": false, "::ffff:8.8.8.8": true, "fd00:ec2::254": false,
	} {
		if got := Public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Public(%s) = %v", addr, got)
		}
	}
}

func TestPublicClientRefusesLocalServers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	_, err := PublicClient(time.Second).Get(srv.URL)
	if !errors.Is(err, ErrPrivateAddress) {
		t.Errorf("get %s: %v, want refused", srv.URL, err)
	}
	if _, err := PublicClient(time.Second).Get("http://localhost:1/"); !errors.Is(err, ErrPrivateAddress) {
		t.Errorf("localhost: %v", err)
	}
}
