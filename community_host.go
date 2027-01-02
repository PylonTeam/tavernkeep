package main

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// The API and the eight games share a host. Only vouch for DNS records
// assigned to this machine, never a request header or a caller-supplied IP.
func localGameAddresses(ctx context.Context) []netip.Addr {
	records, err := net.DefaultResolver.LookupNetIP(ctx, "ip", publicGameHost)
	if err != nil {
		return nil
	}
	interfaces, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var local []netip.Addr
	for _, entry := range interfaces {
		if network, ok := entry.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(network.IP); ok {
				local = append(local, ip.Unmap())
			}
		}
	}
	return matchingGameAddresses(records, local)
}

func matchingGameAddresses(records, local []netip.Addr) []netip.Addr {
	var addresses []netip.Addr
	for _, ip := range records {
		ip = ip.Unmap()
		if ip.IsGlobalUnicast() && !ip.IsPrivate() && slices.Contains(local, ip) && !slices.Contains(addresses, ip) {
			addresses = append(addresses, ip)
		}
	}
	return addresses
}

// Share a bounded refresh across joins and command polls. Never extend a
// previous address's authorization after a failed refresh.
type communityHost struct {
	lookup    func(context.Context) []netip.Addr
	mu        sync.Mutex
	addresses []netip.Addr
	expires   time.Time
}

func (h *communityHost) current() []netip.Addr {
	h.mu.Lock()
	defer h.mu.Unlock()
	if time.Now().Before(h.expires) {
		return h.addresses
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h.addresses = h.lookup(ctx)
	h.expires = time.Now().Add(30 * time.Second)
	if len(h.addresses) == 0 {
		h.expires = time.Now().Add(2 * time.Second)
	}
	return h.addresses
}

func (h *communityHost) allowsWorker(remote string) bool {
	ip, err := netip.ParseAddr(remote)
	return err == nil && (ip.IsLoopback() || slices.Contains(h.current(), ip.Unmap()))
}

func (h *communityHost) serve(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	addresses := h.current()
	if len(addresses) == 0 {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.JSON(http.StatusOK, gin.H{"host": publicGameHost, "addresses": addresses})
}
