package netproxy

import (
	"encoding/binary"
	"net/netip"
	"strings"
	"sync"
)

// FakeIPPool allocates synthetic IPv4 addresses from 198.18.0.0/15 (RFC 2544)
// and tracks domain <-> IP mappings in memory.
type FakeIPPool struct {
	mu       sync.RWMutex
	next     uint32
	ipToHost map[netip.Addr]string
	hostToIP map[string]netip.Addr
}

const (
	fakeIPBase uint32 = (198 << 24) | (18 << 16) | 1
	fakeIPMax  uint32 = (198 << 24) | (19 << 16) | 0xFFFE
)

func NewFakeIPPool() *FakeIPPool {
	return &FakeIPPool{
		next:     fakeIPBase,
		ipToHost: make(map[netip.Addr]string),
		hostToIP: make(map[string]netip.Addr),
	}
}

func (p *FakeIPPool) Allocate(host string) netip.Addr {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	p.mu.Lock()
	defer p.mu.Unlock()
	if ip, ok := p.hostToIP[h]; ok {
		return ip
	}
	v := p.next
	p.next++
	if p.next > fakeIPMax {
		p.next = fakeIPBase
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	ip := netip.AddrFrom4(b)
	if old, existed := p.ipToHost[ip]; existed {
		delete(p.hostToIP, old)
	}
	p.ipToHost[ip] = h
	p.hostToIP[h] = ip
	return ip
}

func (p *FakeIPPool) Lookup(ip netip.Addr) (string, bool) {
	if !IsFakeIP(ip) {
		return "", false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	h, ok := p.ipToHost[ip]
	return h, ok
}

func IsFakeIP(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 198 && (b[1] == 18 || b[1] == 19)
}

// ParseDNSQuestion parses the first question from a standard DNS query payload.
func ParseDNSQuestion(msg []byte) (name string, qtype uint16, qclass uint16, endOff int, ok bool) {
	if len(msg) < 12 {
		return "", 0, 0, 0, false
	}
	// Must be a standard query (QR == 0, OPCODE == 0) with at least 1 question
	flags := binary.BigEndian.Uint16(msg[2:4])
	if flags&0x8000 != 0 || (flags>>11)&0x0F != 0 {
		return "", 0, 0, 0, false
	}
	qdcount := binary.BigEndian.Uint16(msg[4:6])
	if qdcount == 0 {
		return "", 0, 0, 0, false
	}
	pos := 12
	var labels []string
	for {
		if pos >= len(msg) {
			return "", 0, 0, 0, false
		}
		l := int(msg[pos])
		pos++
		if l == 0 {
			break
		}
		if l&0xC0 != 0 || pos+l > len(msg) {
			return "", 0, 0, 0, false
		}
		labels = append(labels, string(msg[pos:pos+l]))
		pos += l
	}
	if pos+4 > len(msg) {
		return "", 0, 0, 0, false
	}
	qtype = binary.BigEndian.Uint16(msg[pos : pos+2])
	qclass = binary.BigEndian.Uint16(msg[pos+2 : pos+4])
	return strings.Join(labels, "."), qtype, qclass, pos + 4, true
}

// BuildFakeDNSResponse crafts a DNS response for an intercepted UDP 53 query.
// A queries get a synthetic FakeIP; AAAA/HTTPS queries get an empty NOERROR response.
func BuildFakeDNSResponse(query []byte, pool *FakeIPPool) ([]byte, string, bool) {
	name, qtype, qclass, endOff, ok := ParseDNSQuestion(query)
	if !ok || name == "" || qclass != 1 {
		return nil, "", false
	}
	// Only intercept A (1), AAAA (28), and HTTPS (65)
	if qtype != 1 && qtype != 28 && qtype != 65 {
		return nil, name, false
	}
	resp := make([]byte, 0, endOff+16)
	resp = append(resp, query[:endOff]...)
	// Flags: QR=1, RD copied, RA=1, RCODE=0
	flags := binary.BigEndian.Uint16(query[2:4])
	respFlags := uint16(0x8080) | (flags & 0x0100)
	binary.BigEndian.PutUint16(resp[2:4], respFlags)
	binary.BigEndian.PutUint16(resp[4:6], 1) // QDCOUNT=1
	binary.BigEndian.PutUint16(resp[8:10], 0)
	binary.BigEndian.PutUint16(resp[10:12], 0)

	if qtype == 1 {
		ip := pool.Allocate(name)
		b4 := ip.As4()
		binary.BigEndian.PutUint16(resp[6:8], 1) // ANCOUNT=1
		// Pointer to name at offset 12 (0xC00C)
		ans := []byte{
			0xC0, 0x0C,
			0x00, 0x01, // TYPE A
			0x00, 0x01, // CLASS IN
			0x00, 0x00, 0x00, 0x1E, // TTL 30s
			0x00, 0x04, // RDLENGTH 4
			b4[0], b4[1], b4[2], b4[3],
		}
		resp = append(resp, ans...)
	} else {
		binary.BigEndian.PutUint16(resp[6:8], 0) // ANCOUNT=0 NOERROR
	}
	return resp, name, true
}
