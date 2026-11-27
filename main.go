// nstats: sidecar that samples a pod's network flows and ships the rate per
// remote peer (FQDN when it can be found) as InfluxDB line protocol, which
// VictoriaMetrics accepts on /write.
package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func logf(format string, a ...any) { log.Printf(format, a...) }

type config struct {
	iface    string
	influx   string
	db       string
	interval time.Duration
	top      int
	k8s      bool
	rdns     bool
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envBool(k string, def bool) bool {
	if b, err := strconv.ParseBool(envOr(k, "")); err == nil {
		return b
	}
	return def
}

func loadConfig() config {
	c := config{
		iface:  envOr("IFACE", "eth0"),
		influx: envOr("INFLUX", ""),
		db:     envOr("IDB", ""),
		top:    15,
		k8s:    envBool("K8S_RESOLVE", false),
		rdns:   envBool("RDNS", true),
	}
	if d, err := time.ParseDuration(envOr("INTERVAL", "60s")); err == nil && d >= 5*time.Second {
		c.interval = d
	} else {
		c.interval = 60 * time.Second
	}
	if n, err := strconv.Atoi(envOr("TOP", "")); err == nil && n > 0 {
		c.top = n
	}
	return c
}

type flow struct{ out, in uint64 } // bytes, from the pod's point of view

type aggregator struct {
	mu    sync.Mutex
	flows map[netip.Addr]*flow
	local map[netip.Addr]bool
}

func (a *aggregator) setLocal(iface string) {
	m := map[netip.Addr]bool{}
	if ifi, err := net.InterfaceByName(iface); err == nil {
		addrs, _ := ifi.Addrs()
		for _, ad := range addrs {
			if p, err := netip.ParsePrefix(ad.String()); err == nil {
				m[p.Addr().Unmap()] = true
			}
		}
	}
	a.mu.Lock()
	a.local = m
	a.mu.Unlock()
}

func (a *aggregator) add(p packet) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var remote netip.Addr
	var out bool
	switch {
	case a.local[p.src]:
		remote, out = p.dst, true
	case a.local[p.dst]:
		remote = p.src
	default:
		return
	}
	if remote.IsMulticast() || remote.IsUnspecified() || remote.IsLoopback() {
		return
	}
	f := a.flows[remote]
	if f == nil {
		f = &flow{}
		a.flows[remote] = f
	}
	if out {
		f.out += uint64(p.ipLen)
	} else {
		f.in += uint64(p.ipLen)
	}
}

func (a *aggregator) swap() (map[netip.Addr]*flow, map[netip.Addr]bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.flows
	a.flows = map[netip.Addr]*flow{}
	return f, a.local
}

func (a *aggregator) isLocal(ip netip.Addr) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.local[ip]
}

// sniff feeds the passive name cache from DNS responses and TLS ClientHellos.
func sniff(p packet, local bool, names *nameCache, now time.Time) {
	if p.proto == protoUDP && p.sport == 53 && !local { // response to us
		if name, ips, ttl, ok := parseDNSResponse(p.payload); ok {
			d := max(time.Duration(ttl)*time.Second, minDNSTTL)
			for _, ip := range ips {
				names.learn(ip, name, srcDNS, d, now)
			}
		}
		return
	}
	if p.proto == protoTCP && local && len(p.payload) > 9 && p.payload[0] == 0x16 {
		if name := parseSNI(p.payload); name != "" {
			names.learn(p.dst, name, srcSNI, sniTTL, now)
		}
	}
}

func readLoop(ctx context.Context, cap *capture, agg *aggregator, names *nameCache) {
	buf := make([]byte, 65536)
	for ctx.Err() == nil {
		frame, err := cap.read(buf)
		if err != nil {
			logf("capture: %v", err)
			time.Sleep(time.Second)
			continue
		}
		if frame == nil {
			continue
		}
		p, ok := decodeEthernet(frame)
		if !ok {
			continue
		}
		sniff(p, agg.isLocal(p.src), names, time.Now())
		agg.add(p)
	}
}

type result struct {
	name    string
	out, in uint64
}

// flush resolves names, merges peers that share a name, keeps the top N.
func flush(ctx context.Context, cfg config, agg *aggregator, res *resolver, hc *http.Client, host string, secs float64) {
	flows, _ := agg.swap()
	agg.setLocal(cfg.iface)
	now := time.Now()
	if len(flows) == 0 {
		return
	}

	names := make(map[netip.Addr]string, len(flows))
	var mu sync.Mutex
	var wg sync.WaitGroup
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sem := make(chan struct{}, 16)
	for ip := range flows {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			n := res.resolve(rctx, ip, now)
			mu.Lock()
			names[ip] = n
			mu.Unlock()
		}()
	}
	wg.Wait()

	merged := map[string]*result{}
	for ip, f := range flows {
		r := merged[names[ip]]
		if r == nil {
			r = &result{name: names[ip]}
			merged[names[ip]] = r
		}
		r.out += f.out
		r.in += f.in
	}
	list := make([]*result, 0, len(merged))
	for _, r := range merged {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].out+list[i].in > list[j].out+list[j].in })
	if len(list) > cfg.top {
		other := &result{name: "other"}
		for _, r := range list[cfg.top:] {
			other.out += r.out
			other.in += r.in
		}
		list = append(list[:cfg.top], other)
	}

	var sb strings.Builder
	for _, r := range list {
		sb.WriteString(line(host, host, r.name, float64(r.out)*8/secs, float64(r.in)*8/secs, now))
		sb.WriteByte('\n')
	}
	if cfg.influx == "" {
		os.Stdout.WriteString(sb.String())
		return
	}
	if err := post(hc, writeURL(cfg.influx, cfg.db), sb.String()); err != nil {
		logf("write failed: %v", err)
		return
	}
	logf("wrote %d points", len(list))
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	cfg := loadConfig()
	host, _ := os.Hostname()

	cap, err := openCapture(cfg.iface)
	if err != nil {
		log.Fatalf("iface %s: %v", cfg.iface, err)
	}
	defer cap.close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var k *k8sNames
	if cfg.k8s {
		if k, err = newK8sNames(); err != nil {
			logf("K8S_RESOLVE disabled: %v", err)
			k = nil
		} else {
			go k.run(ctx, time.Minute)
		}
	}
	names := newNameCache()
	res := newResolver(names, k, cfg.rdns)
	agg := &aggregator{flows: map[netip.Addr]*flow{}}
	agg.setLocal(cfg.iface)
	hc := &http.Client{Timeout: 10 * time.Second}

	logf("iface=%s interval=%s top=%d k8s=%v rdns=%v influx=%q", cfg.iface, cfg.interval, cfg.top, cfg.k8s, cfg.rdns, cfg.influx)
	go readLoop(ctx, cap, agg, names)

	t := time.NewTicker(cfg.interval)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			flush(ctx, cfg, agg, res, hc, host, now.Sub(last).Seconds())
			last = now
			res.sweep(now)
		}
	}
}
