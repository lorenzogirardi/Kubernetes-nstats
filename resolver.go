package main

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	rdnsPosTTL  = time.Hour
	rdnsNegTTL  = 10 * time.Minute
	rdnsTimeout = 800 * time.Millisecond
)

type rdnsEntry struct {
	name string // "" = no PTR
	exp  time.Time
}

// resolver turns an IP into the best name available, in this order:
//  1. DNS answers sniffed on the wire (the FQDN the app actually asked for)
//  2. Kubernetes pod/service/node name
//  3. TLS SNI sniffed on outgoing connections
//  4. reverse DNS (PTR), cached, with timeout
//  5. the IP itself
type resolver struct {
	sniffed *nameCache
	k8s     *k8sNames
	rdns    bool
	mu      sync.Mutex
	cache   map[netip.Addr]rdnsEntry
}

func newResolver(sniffed *nameCache, k *k8sNames, rdns bool) *resolver {
	return &resolver{sniffed: sniffed, k8s: k, rdns: rdns, cache: map[netip.Addr]rdnsEntry{}}
}

func (r *resolver) resolve(ctx context.Context, ip netip.Addr, now time.Time) string {
	e, ok := r.sniffed.lookupSrc(ip, now)
	if ok && e.src == srcDNS {
		return e.name
	}
	if n, ok := r.k8s.lookup(ip); ok {
		return n
	}
	if ok {
		return e.name
	}
	if r.rdns {
		if n := r.reverse(ctx, ip, now); n != "" {
			return n
		}
	}
	return ip.String()
}

func (r *resolver) reverse(ctx context.Context, ip netip.Addr, now time.Time) string {
	r.mu.Lock()
	e, ok := r.cache[ip]
	r.mu.Unlock()
	if ok && now.Before(e.exp) {
		return e.name
	}
	ctx, cancel := context.WithTimeout(ctx, rdnsTimeout)
	defer cancel()
	var name string
	names, err := net.DefaultResolver.LookupAddr(ctx, ip.String())
	if err == nil && len(names) > 0 {
		name = cleanName(names[0])
	}
	ttl := rdnsPosTTL
	if name == "" {
		ttl = rdnsNegTTL
	}
	r.mu.Lock()
	r.cache[ip] = rdnsEntry{name: name, exp: now.Add(ttl)}
	r.mu.Unlock()
	return name
}

func (r *resolver) sweep(now time.Time) {
	r.sniffed.sweep(now)
	r.mu.Lock()
	defer r.mu.Unlock()
	for ip, e := range r.cache {
		if now.After(e.exp) {
			delete(r.cache, ip)
		}
	}
}
