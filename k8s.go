package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// k8sNames maps pod, service and node IPs to "<name>.<namespace>" using the
// in-cluster API. Needs list on pods, services and nodes (see README).
type k8sNames struct {
	client *http.Client
	base   string
	mu     sync.RWMutex
	m      map[netip.Addr]string
}

func newK8sNames() (*k8sNames, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("not running in a cluster")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	return &k8sNames{
		base: "https://" + net.JoinHostPort(host, port),
		client: &http.Client{
			Timeout:   15 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
		},
		m: map[netip.Addr]string{},
	}, nil
}

type k8sList struct {
	Items []struct {
		Metadata struct{ Name, Namespace string }
		Spec     struct{ ClusterIP string }
		Status   struct {
			PodIP     string
			PodIPs    []struct{ IP string }
			Addresses []struct{ Address string }
		}
	}
}

func (k *k8sNames) fetch(ctx context.Context, path string) (*k8sList, error) {
	tok, err := os.ReadFile(saDir + "/token") // re-read: projected tokens rotate
	if err != nil {
		return nil, err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, k.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+string(tok))
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	var l k8sList
	return &l, json.NewDecoder(resp.Body).Decode(&l)
}

func (k *k8sNames) refresh(ctx context.Context) error {
	m := map[netip.Addr]string{}
	add := func(ip, name string) {
		if a, err := netip.ParseAddr(ip); err == nil && !a.IsUnspecified() {
			m[a.Unmap()] = name
		}
	}
	pods, err := k.fetch(ctx, "/api/v1/pods")
	if err != nil {
		return err
	}
	for _, i := range pods.Items {
		n := cleanName(i.Metadata.Name + "." + i.Metadata.Namespace)
		if n == "" {
			continue
		}
		add(i.Status.PodIP, n)
		for _, ip := range i.Status.PodIPs {
			add(ip.IP, n)
		}
	}
	// hostNetwork pods share the node IP: services and nodes go last so they win
	if svcs, err := k.fetch(ctx, "/api/v1/services"); err == nil {
		for _, i := range svcs.Items {
			if n := cleanName(i.Metadata.Name + "." + i.Metadata.Namespace + ".svc"); n != "" {
				add(i.Spec.ClusterIP, n)
			}
		}
	}
	if nodes, err := k.fetch(ctx, "/api/v1/nodes"); err == nil {
		for _, i := range nodes.Items {
			for _, a := range i.Status.Addresses {
				add(a.Address, cleanName("node."+i.Metadata.Name))
			}
		}
	}
	k.mu.Lock()
	k.m = m
	k.mu.Unlock()
	return nil
}

func (k *k8sNames) run(ctx context.Context, every time.Duration) {
	for {
		if err := k.refresh(ctx); err != nil {
			logf("k8s refresh: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (k *k8sNames) lookup(ip netip.Addr) (string, bool) {
	if k == nil {
		return "", false
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	n, ok := k.m[ip]
	return n, ok
}
