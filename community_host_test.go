package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
)

func TestGameAddressesRequireDNSAndLocalInterface(t *testing.T) {
	addr := netip.MustParseAddr
	local := []netip.Addr{addr("192.0.2.2"), addr("2001:db8::2"), addr("192.0.2.3"), addr("127.0.0.1"), addr("10.0.0.2")}
	records := []netip.Addr{addr("::ffff:192.0.2.2"), addr("192.0.2.2"), addr("2001:db8::2"),
		addr("203.0.113.1"), addr("10.0.0.2"), addr("127.0.0.1")}
	if got := matchingGameAddresses(records, local); !slices.Equal(got, local[:2]) {
		t.Fatalf("unexpected trusted addresses %v", got)
	}
}

func TestGameHostMigration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var current = []netip.Addr{netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8::2")}
		lookups := 0
		host := &communityHost{lookup: func(context.Context) []netip.Addr {
			lookups++
			return current
		}}
		r := gin.New()
		r.GET("/servers/:v/addresses", requireVersionHandler, host.serve)
		check := func(status int) {
			t.Helper()
			w := httptest.NewRecorder()
			req := httptest.NewRequest("GET", "/servers/v1/addresses", nil)
			req.Header.Set("X-Forwarded-For", "203.0.113.19")
			r.ServeHTTP(w, req)
			if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected response %d %v", w.Code, w.Header())
			}
			if status == http.StatusOK {
				var body struct {
					Host      string
					Addresses []netip.Addr
				}
				if json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Host != "tpvpa.terraria.sh" || !slices.Equal(body.Addresses, current) {
					t.Fatalf("wrong community addresses %s", w.Body)
				}
			}
		}
		check(200)
		if !host.allowsWorker("::ffff:192.0.2.2") || !host.allowsWorker("2001:db8::2") || host.allowsWorker(publicGameHost) || lookups != 1 {
			t.Fatal("expected one shared lookup for verified workers")
		}
		current = []netip.Addr{netip.MustParseAddr("198.51.100.10")}
		time.Sleep(31 * time.Second)
		check(200)
		if host.allowsWorker("192.0.2.2") || host.allowsWorker("2001:db8::2") || !host.allowsWorker("198.51.100.10") {
			t.Fatal("worker access did not follow migration")
		}
		current = nil
		time.Sleep(31 * time.Second)
		check(503)
		if host.allowsWorker("198.51.100.10") || !host.allowsWorker("127.0.0.1") {
			t.Fatal("lookup failure retained an expired public address or blocked loopback")
		}
	})
}
