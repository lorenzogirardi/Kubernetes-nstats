package main

import (
	"encoding/binary"
	"net/netip"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	protoTCP = 6
	protoUDP = 17
)

// packet is the minimum we need from a decoded frame.
type packet struct {
	src, dst     netip.Addr
	proto        uint8
	sport, dport uint16
	ipLen        int    // IP datagram length, used as byte count
	payload      []byte // L4 payload (TCP/UDP only, first fragment only)
}

// decodeEthernet decodes an Ethernet frame carrying IPv4 or IPv6.
func decodeEthernet(b []byte) (packet, bool) {
	var p packet
	if len(b) < 14 {
		return p, false
	}
	et := binary.BigEndian.Uint16(b[12:14])
	b = b[14:]
	if et == 0x8100 || et == 0x88a8 { // VLAN
		if len(b) < 4 {
			return p, false
		}
		et = binary.BigEndian.Uint16(b[2:4])
		b = b[4:]
	}
	var l4 []byte
	switch et {
	case 0x0800:
		if len(b) < 20 || b[0]>>4 != 4 {
			return p, false
		}
		ihl := int(b[0]&0x0f) * 4
		total := int(binary.BigEndian.Uint16(b[2:4]))
		if ihl < 20 || total < ihl {
			return p, false
		}
		if total > len(b) {
			total = len(b)
		}
		p.src = netip.AddrFrom4([4]byte(b[12:16]))
		p.dst = netip.AddrFrom4([4]byte(b[16:20]))
		p.proto = b[9]
		p.ipLen = total
		if binary.BigEndian.Uint16(b[6:8])&0x1fff == 0 { // not a later fragment
			l4 = b[ihl:total]
		}
	case 0x86dd:
		if len(b) < 40 || b[0]>>4 != 6 {
			return p, false
		}
		plen := int(binary.BigEndian.Uint16(b[4:6]))
		p.src = netip.AddrFrom16([16]byte(b[8:24]))
		p.dst = netip.AddrFrom16([16]byte(b[24:40]))
		p.proto = b[6]
		p.ipLen = 40 + plen
		end := min(p.ipLen, len(b))
		l4 = b[40:end]
	default:
		return p, false
	}
	p.src, p.dst = p.src.Unmap(), p.dst.Unmap()

	switch p.proto {
	case protoUDP:
		if len(l4) >= 8 {
			p.sport = binary.BigEndian.Uint16(l4[0:2])
			p.dport = binary.BigEndian.Uint16(l4[2:4])
			p.payload = l4[8:]
		}
	case protoTCP:
		if len(l4) >= 20 {
			p.sport = binary.BigEndian.Uint16(l4[0:2])
			p.dport = binary.BigEndian.Uint16(l4[2:4])
			if off := int(l4[12]>>4) * 4; off >= 20 && off <= len(l4) {
				p.payload = l4[off:]
			}
		}
	}
	return p, true
}

// parseDNSResponse returns the queried name and the A/AAAA addresses of a DNS
// response. The queried name (not the CNAME target) is what the application
// asked for, so that is the FQDN we want to show.
func parseDNSResponse(payload []byte) (name string, ips []netip.Addr, ttl uint32, ok bool) {
	var p dnsmessage.Parser
	h, err := p.Start(payload)
	if err != nil || !h.Response || h.RCode != dnsmessage.RCodeSuccess {
		return "", nil, 0, false
	}
	q, err := p.Question()
	if err != nil {
		return "", nil, 0, false
	}
	if err := p.SkipAllQuestions(); err != nil {
		return "", nil, 0, false
	}
	ttl = ^uint32(0)
	for {
		ah, err := p.AnswerHeader()
		if err != nil {
			break
		}
		switch ah.Type {
		case dnsmessage.TypeA:
			r, err := p.AResource()
			if err != nil {
				return "", nil, 0, false
			}
			ips = append(ips, netip.AddrFrom4(r.A))
		case dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err != nil {
				return "", nil, 0, false
			}
			ips = append(ips, netip.AddrFrom16(r.AAAA))
		default:
			if err := p.SkipAnswer(); err != nil {
				return "", nil, 0, false
			}
			continue
		}
		ttl = min(ttl, ah.TTL)
	}
	if len(ips) == 0 {
		return "", nil, 0, false
	}
	name = cleanName(q.Name.String())
	return name, ips, ttl, name != ""
}

// parseSNI extracts the server_name from a TLS ClientHello record.
func parseSNI(b []byte) string {
	skip := func(n int) bool {
		if n < 0 || n > len(b) {
			return false
		}
		b = b[n:]
		return true
	}
	u16 := func() (int, bool) {
		if len(b) < 2 {
			return 0, false
		}
		v := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		return v, true
	}

	if len(b) < 9 || b[0] != 0x16 || b[5] != 0x01 { // handshake / ClientHello
		return ""
	}
	recLen := int(binary.BigEndian.Uint16(b[3:5]))
	b = b[5:]
	if recLen < len(b) {
		b = b[:recLen]
	}
	if !skip(4 + 2 + 32) { // handshake hdr, version, random
		return ""
	}
	if len(b) < 1 || !skip(1+int(b[0])) { // session id
		return ""
	}
	n, ok := u16() // cipher suites
	if !ok || !skip(n) {
		return ""
	}
	if len(b) < 1 || !skip(1+int(b[0])) { // compression
		return ""
	}
	extLen, ok := u16()
	if !ok {
		return ""
	}
	if extLen < len(b) {
		b = b[:extLen]
	}
	for {
		typ, ok1 := u16()
		l, ok2 := u16()
		if !ok1 || !ok2 || l > len(b) {
			return ""
		}
		ext := b[:l]
		b = b[l:]
		if typ != 0 { // server_name
			continue
		}
		// list len(2) | type(1) | name len(2) | name
		if len(ext) < 5 || ext[2] != 0 {
			return ""
		}
		nl := int(binary.BigEndian.Uint16(ext[3:5]))
		if 5+nl > len(ext) {
			return ""
		}
		return cleanName(string(ext[5 : 5+nl]))
	}
}

// cleanName lowercases, strips the trailing dot and rejects anything that is
// not a plausible hostname (the value ends up in a metric label).
func cleanName(s string) string {
	s = strings.ToLower(strings.TrimSuffix(s, "."))
	if s == "" || len(s) > 253 {
		return ""
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_') {
			return ""
		}
	}
	return s
}
