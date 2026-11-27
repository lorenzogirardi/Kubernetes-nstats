package main

import (
	"encoding/binary"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// eth+ipv4+udp/tcp frame builder
func frame(proto byte, src, dst [4]byte, sport, dport uint16, payload []byte) []byte {
	var l4 []byte
	if proto == protoUDP {
		l4 = make([]byte, 8)
		binary.BigEndian.PutUint16(l4[0:], sport)
		binary.BigEndian.PutUint16(l4[2:], dport)
		binary.BigEndian.PutUint16(l4[4:], uint16(8+len(payload)))
	} else {
		l4 = make([]byte, 20)
		binary.BigEndian.PutUint16(l4[0:], sport)
		binary.BigEndian.PutUint16(l4[2:], dport)
		l4[12] = 5 << 4
	}
	l4 = append(l4, payload...)
	ip := make([]byte, 20)
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:], uint16(20+len(l4)))
	ip[9] = proto
	copy(ip[12:], src[:])
	copy(ip[16:], dst[:])
	eth := make([]byte, 14)
	binary.BigEndian.PutUint16(eth[12:], 0x0800)
	return append(append(eth, ip...), l4...)
}

func dnsResponse(t *testing.T) []byte {
	t.Helper()
	n := dnsmessage.MustNewName("www.Example.com.")
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: true})
	b.EnableCompression()
	must(t, b.StartQuestions())
	must(t, b.Question(dnsmessage.Question{Name: n, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}))
	must(t, b.StartAnswers())
	must(t, b.CNAMEResource(dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET, TTL: 30},
		dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("edge.cdn.net.")}))
	must(t, b.AResource(dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("edge.cdn.net."), Class: dnsmessage.ClassINET, TTL: 60},
		dnsmessage.AResource{A: [4]byte{93, 184, 216, 34}}))
	out, err := b.Finish()
	must(t, err)
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDNSSniff(t *testing.T) {
	f := frame(protoUDP, [4]byte{10, 43, 0, 10}, [4]byte{10, 42, 0, 27}, 53, 40000, dnsResponse(t))
	p, ok := decodeEthernet(f)
	if !ok || p.sport != 53 {
		t.Fatalf("decode: %+v %v", p, ok)
	}
	c := newNameCache()
	sniff(p, false, c, time.Now())
	e, ok := c.lookupSrc(netip.MustParseAddr("93.184.216.34"), time.Now())
	if !ok || e.name != "www.example.com" || e.src != srcDNS {
		t.Fatalf("got %+v %v", e, ok)
	}
}

func clientHello(host string) []byte {
	name := append([]byte{0, byte(len(host) >> 8), byte(len(host))}, host...)
	list := append([]byte{byte((len(name)) >> 8), byte(len(name))}, name...)
	ext := append([]byte{0, 0, byte(len(list) >> 8), byte(len(list))}, list...)
	body := []byte{3, 3}
	body = append(body, make([]byte, 32)...)
	body = append(body, 0)                // session id
	body = append(body, 0, 2, 0x13, 0x01) // ciphers
	body = append(body, 1, 0)             // compression
	body = append(body, byte(len(ext)>>8), byte(len(ext)))
	body = append(body, ext...)
	hs := append([]byte{1, 0, byte(len(body) >> 8), byte(len(body))}, body...)
	return append([]byte{0x16, 3, 1, byte(len(hs) >> 8), byte(len(hs))}, hs...)
}

func TestSNI(t *testing.T) {
	if got := parseSNI(clientHello("API.Example.org")); got != "api.example.org" {
		t.Fatalf("got %q", got)
	}
	ch := clientHello("a.b")
	for i := range ch { // truncated input must never panic
		parseSNI(ch[:i])
	}
}

func TestAggregateDirection(t *testing.T) {
	a := &aggregator{flows: map[netip.Addr]*flow{}, local: map[netip.Addr]bool{netip.MustParseAddr("10.42.0.27"): true}}
	out, _ := decodeEthernet(frame(protoTCP, [4]byte{10, 42, 0, 27}, [4]byte{1, 1, 1, 1}, 5000, 443, make([]byte, 100)))
	in, _ := decodeEthernet(frame(protoTCP, [4]byte{1, 1, 1, 1}, [4]byte{10, 42, 0, 27}, 443, 5000, make([]byte, 400)))
	a.add(out)
	a.add(in)
	f := a.flows[netip.MustParseAddr("1.1.1.1")]
	if f == nil || f.out != 140 || f.in != 440 {
		t.Fatalf("got %+v", f)
	}
}

func TestInflux(t *testing.T) {
	ts := time.Unix(1, 2)
	got := line("pod-1", "pod-1", "a b,c=d", 1000.4, 2000, ts)
	want := `nstat,hosts=pod-1,sender=pod-1,receiver=a\ b\,c\=d sendRate=1000,receiveRate=2000 1000000002`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if !strings.Contains(line("", "x", "y", 0, 0, ts), "hosts=unknown") {
		t.Fatal("empty tag not replaced")
	}
	if u := writeURL("vm.monitoring.svc:8428", "test"); u != "http://vm.monitoring.svc:8428/write?db=test" {
		t.Fatal(u)
	}
}
