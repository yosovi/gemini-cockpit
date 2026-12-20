package netproxy

import (
	"bytes"
	"strings"
)

// ParseTLSClientHelloSNI extracts the Server Name Indication (SNI) hostname from
// a TLS ClientHello record. Returns (host, needMore, ok).
func ParseTLSClientHelloSNI(data []byte) (string, bool, bool) {
	if len(data) < 5 {
		return "", true, false
	}
	// TLS Handshake record (0x16), major version 0x03 (SSL 3.0 / TLS 1.x)
	if data[0] != 0x16 || data[1] != 0x03 {
		return "", false, false
	}
	recordLen := int(data[3])<<8 | int(data[4])
	if recordLen == 0 || recordLen > 16384+256 {
		return "", false, false
	}
	if len(data) < 5+recordLen {
		return "", true, false
	}
	payload := data[5 : 5+recordLen]
	// Handshake type 0x01 == ClientHello
	if len(payload) < 4 || payload[0] != 0x01 {
		return "", false, false
	}
	hsLen := int(payload[1])<<16 | int(payload[2])<<8 | int(payload[3])
	if len(payload) < 4+hsLen {
		return "", true, false
	}
	p := payload[4 : 4+hsLen]
	// legacy_version (2) + random (32)
	if len(p) < 34 {
		return "", false, false
	}
	p = p[34:]

	// legacy_session_id
	if len(p) < 1 {
		return "", false, false
	}
	sessLen := int(p[0])
	p = p[1:]
	if len(p) < sessLen {
		return "", false, false
	}
	p = p[sessLen:]

	// cipher_suites
	if len(p) < 2 {
		return "", false, false
	}
	csLen := int(p[0])<<8 | int(p[1])
	p = p[2:]
	if len(p) < csLen {
		return "", false, false
	}
	p = p[csLen:]

	// legacy_compression_methods
	if len(p) < 1 {
		return "", false, false
	}
	cmLen := int(p[0])
	p = p[1:]
	if len(p) < cmLen {
		return "", false, false
	}
	p = p[cmLen:]

	// extensions
	if len(p) < 2 {
		return "", false, false
	}
	extTotal := int(p[0])<<8 | int(p[1])
	p = p[2:]
	if len(p) < extTotal {
		return "", false, false
	}
	exts := p[:extTotal]
	for len(exts) >= 4 {
		extType := int(exts[0])<<8 | int(exts[1])
		extLen := int(exts[2])<<8 | int(exts[3])
		exts = exts[4:]
		if len(exts) < extLen {
			return "", false, false
		}
		body := exts[:extLen]
		exts = exts[extLen:]
		if extType == 0x0000 { // server_name
			if len(body) < 2 {
				return "", false, false
			}
			listLen := int(body[0])<<8 | int(body[1])
			list := body[2:]
			if len(list) < listLen {
				return "", false, false
			}
			list = list[:listLen]
			for len(list) >= 3 {
				nameType := list[0]
				nameLen := int(list[1])<<8 | int(list[2])
				list = list[3:]
				if len(list) < nameLen {
					return "", false, false
				}
				if nameType == 0x00 { // host_name
					host := strings.TrimSpace(string(list[:nameLen]))
					if host != "" {
						return host, false, true
					}
				}
				list = list[nameLen:]
			}
		}
	}
	return "", false, false
}

var httpMethods = [][]byte{
	[]byte("GET "), []byte("POST "), []byte("HEAD "),
	[]byte("PUT "), []byte("DELETE "), []byte("OPTIONS "),
	[]byte("PATCH "), []byte("CONNECT "),
}

// ParseHTTPHost extracts the Host header hostname from an initial plaintext HTTP request.
func ParseHTTPHost(data []byte) (string, bool) {
	isHTTP := false
	for _, m := range httpMethods {
		if bytes.HasPrefix(data, m) {
			isHTTP = true
			break
		}
	}
	if !isHTTP {
		return "", false
	}
	lines := bytes.Split(data, []byte("\n"))
	for _, line := range lines[1:] {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			break
		}
		if len(line) > 5 && strings.EqualFold(string(line[:5]), "host:") {
			host := strings.TrimSpace(string(line[5:]))
			if idx := strings.LastIndex(host, ":"); idx > 0 && !strings.Contains(host, "]") {
				host = host[:idx]
			}
			host = strings.Trim(host, "[]")
			if host != "" {
				return host, true
			}
		}
	}
	return "", false
}
