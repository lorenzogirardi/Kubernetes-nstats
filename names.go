package main

import (
	"net/netip"
	"sync"
	"time"
)

const (
	srcDNS = iota + 1 // learned from a DNS response seen on the wire
	srcSNI            // learned from a TLS ClientHello
)

const (
	minDNSTTL  = 5 * time.Minute // flows outlive short TTLs
	sniTTL     = 30 * time.Minute
	maxEntries = 20000
)

type nameEntry struct {
	name string
	src  int
	exp  time.Time
}

// nameCache maps IPs to names learned passively from traffic.
type nameCache struct {
	mu sync.Mutex
	m  map[netip.Addr]nameEntry
}

func newNameCache() *nameCache { return &nameCache{m: map[netip.Addr]nameEntry{}} }

func (c *nameCache) learn(ip netip.Addr, name string, src int, ttl time.Duration, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.m[ip]; ok && old.src < src && now.Before(old.exp) {
		return // a live DNS answer beats SNI
	}
	if _, ok := c.m[ip]; !ok && len(c.m) >= maxEntries {
		return
	}
	c.m[ip] = nameEntry{name: name, src: src, exp: now.Add(ttl)}
}

func (c *nameCache) lookupSrc(ip netip.Addr, now time.Time) (nameEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[ip]
	if !ok || now.After(e.exp) {
		return nameEntry{}, false
	}
	return e, true
}

func (c *nameCache) sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for ip, e := range c.m {
		if now.After(e.exp) {
			delete(c.m, ip)
		}
	}
}
