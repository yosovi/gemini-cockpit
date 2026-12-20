package netproxy

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"unsafe"
)

func TestAddressStructSize(t *testing.T) {
	if sz := unsafe.Sizeof(Address{}); sz != 80 {
		t.Fatalf("WINDIVERT_ADDRESS size mismatch: got %d, want 80", sz)
	}
	var a Address
	a.SetOutbound(true)
	a.SetIPv6(true)
	a.SetNetwork(12, 34)
	if !a.Outbound() || !a.IPv6() || a.IfIdx() != 12 || a.SubIfIdx() != 34 {
		t.Fatalf("Address bitfield/network helpers failed")
	}
	a.SetOutbound(false)
	if a.Outbound() || !a.IPv6() {
		t.Fatalf("SetOutbound(false) corrupted IPv6 flag")
	}
}

func TestParseTLSClientHelloSNI(t *testing.T) {
	host := "gemini.google.com"
	// Build minimal valid TLS 1.2/1.3 ClientHello with SNI extension
	sniEntry := append([]byte{0x00, 0x00, byte(len(host))}, []byte(host)...)
	sniList := append([]byte{0x00, byte(len(sniEntry))}, sniEntry...)
	ext := append([]byte{0x00, 0x00, 0x00, byte(len(sniList))}, sniList...)
	exts := append([]byte{0x00, byte(len(ext))}, ext...)

	body := make([]byte, 0, 128)
	body = append(body, 0x03, 0x03)              // legacy_version
	body = append(body, make([]byte, 32)...)     // random
	body = append(body, 0x00)                    // session_id len
	body = append(body, 0x00, 0x02, 0x13, 0x01)  // cipher_suites
	body = append(body, 0x01, 0x00)              // compression
	body = append(body, exts...)

	hs := make([]byte, 0, 4+len(body))
	hs = append(hs, 0x01, 0x00, byte(len(body)>>8), byte(len(body)))
	hs = append(hs, body...)

	rec := make([]byte, 0, 5+len(hs))
	rec = append(rec, 0x16, 0x03, 0x01, byte(len(hs)>>8), byte(len(hs)))
	rec = append(rec, hs...)

	// Partial record -> needMore=true
	if _, needMore, ok := ParseTLSClientHelloSNI(rec[:10]); ok || !needMore {
		t.Fatalf("expected needMore=true for partial ClientHello")
	}
	got, needMore, ok := ParseTLSClientHelloSNI(rec)
	if !ok || needMore || got != host {
		t.Fatalf("got (%q, needMore=%v, ok=%v), want (%q, false, true)", got, needMore, ok, host)
	}
}

func TestParseHTTPHost(t *testing.T) {
	req := []byte("GET /app HTTP/1.1\r\nHost: gemini.google.com:443\r\nUser-Agent: test\r\n\r\n")
	got, ok := ParseHTTPHost(req)
	if !ok || got != "gemini.google.com" {
		t.Fatalf("got (%q, %v), want (gemini.google.com, true)", got, ok)
	}
	if _, ok := ParseHTTPHost([]byte{0x16, 0x03, 0x01}); ok {
		t.Fatalf("TLS bytes must not match HTTP Host")
	}
}

func TestFakeIPAndDNS(t *testing.T) {
	pool := NewFakeIPPool()
	ip1 := pool.Allocate("gemini.google.com.")
	ip2 := pool.Allocate("GEMINI.GOOGLE.COM")
	if ip1 != ip2 || !IsFakeIP(ip1) {
		t.Fatalf("expected stable FakeIP, got %v / %v", ip1, ip2)
	}
	if IsBypassIP(ip1) {
		t.Fatalf("FakeIP %v must not be bypassed", ip1)
	}
	if !IsBypassIP(netip.MustParseAddr("127.0.0.1")) || !IsBypassIP(netip.MustParseAddr("192.168.1.5")) {
		t.Fatalf("expected loopback/private IP to be bypassed")
	}
	host, ok := pool.Lookup(ip1)
	if !ok || host != "gemini.google.com" {
		t.Fatalf("Lookup failed: (%q, %v)", host, ok)
	}

	// Build DNS A query for accounts.google.com
	q := []byte{
		0xAB, 0xCD, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		8, 'a', 'c', 'c', 'o', 'u', 'n', 't', 's',
		6, 'g', 'o', 'o', 'g', 'l', 'e',
		3, 'c', 'o', 'm', 0,
		0x00, 0x01, 0x00, 0x01,
	}
	resp, domain, ok := BuildFakeDNSResponse(q, pool)
	if !ok || domain != "accounts.google.com" {
		t.Fatalf("BuildFakeDNSResponse failed: domain=%q ok=%v", domain, ok)
	}
	if binary.BigEndian.Uint16(resp[0:2]) != 0xABCD || binary.BigEndian.Uint16(resp[6:8]) != 1 {
		t.Fatalf("bad DNS response header")
	}
	gotIP := netip.AddrFrom4([4]byte(resp[len(resp)-4:]))
	if h, ok := pool.Lookup(gotIP); !ok || h != "accounts.google.com" {
		t.Fatalf("returned DNS FakeIP %v did not map back, got (%q, %v)", gotIP, h, ok)
	}
}
