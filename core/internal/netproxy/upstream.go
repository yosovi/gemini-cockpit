package netproxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"gemini-cockpit/internal/config"
)

type TestResult struct {
	Target    string `json:"target"`
	OK        bool   `json:"ok"`
	Status    int    `json:"status,omitempty"`
	LatencyMs int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

func DialUpstream(ctx context.Context, proxy config.ProxyConfig, targetHost string, targetPort uint16) (net.Conn, error) {
	if err := proxy.Validate(); err != nil {
		return nil, err
	}
	proxyAddr := net.JoinHostPort(strings.TrimSpace(proxy.Host), strconv.Itoa(proxy.Port))
	dialer := &net.Dialer{Timeout: 8 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("connect proxy %s: %w", proxyAddr, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	scheme := strings.ToLower(strings.TrimSpace(proxy.Scheme))
	if scheme == "socks5" {
		err = handshakeSOCKS5(conn, proxy.Username, proxy.Password, targetHost, targetPort)
	} else {
		err = handshakeHTTPConnect(conn, proxy.Username, proxy.Password, targetHost, targetPort)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func handshakeHTTPConnect(conn net.Conn, user, pass, host string, port uint16) error {
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	var b strings.Builder
	b.WriteString("CONNECT ")
	b.WriteString(target)
	b.WriteString(" HTTP/1.1\r\nHost: ")
	b.WriteString(target)
	b.WriteString("\r\nProxy-Connection: Keep-Alive\r\n")
	if user != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		b.WriteString("Proxy-Authorization: Basic ")
		b.WriteString(cred)
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(conn, b.String()); err != nil {
		return err
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("HTTP CONNECT read status: %w", err)
	}
	parts := strings.Fields(line)
	if len(parts) < 2 || parts[1] != "200" {
		return fmt.Errorf("HTTP CONNECT rejected: %s", strings.TrimSpace(line))
	}
	for {
		hdr, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		if hdr == "\r\n" || hdr == "\n" {
			break
		}
	}
	return nil
}

func handshakeSOCKS5(conn net.Conn, user, pass, host string, port uint16) error {
	// Greeting
	if user != "" {
		if _, err := conn.Write([]byte{0x05, 0x02, 0x00, 0x02}); err != nil {
			return err
		}
	} else {
		if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
			return err
		}
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return fmt.Errorf("SOCKS5 greeting: %w", err)
	}
	if resp[0] != 0x05 {
		return fmt.Errorf("SOCKS5 bad version: %d", resp[0])
	}
	switch resp[1] {
	case 0x00:
		// no auth
	case 0x02:
		if len(user) > 255 || len(pass) > 255 {
			return errors.New("SOCKS5 credentials too long")
		}
		auth := make([]byte, 0, 3+len(user)+len(pass))
		auth = append(auth, 0x01, byte(len(user)))
		auth = append(auth, user...)
		auth = append(auth, byte(len(pass)))
		auth = append(auth, pass...)
		if _, err := conn.Write(auth); err != nil {
			return err
		}
		if _, err := io.ReadFull(conn, resp[:]); err != nil {
			return err
		}
		if resp[1] != 0x00 {
			return errors.New("SOCKS5 auth failed")
		}
	default:
		return fmt.Errorf("SOCKS5 unsupported auth method: %d", resp[1])
	}

	// CONNECT request
	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00)
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4() {
			req = append(req, 0x01)
			b := ip.As4()
			req = append(req, b[:]...)
		} else {
			req = append(req, 0x04)
			b := ip.As16()
			req = append(req, b[:]...)
		}
	} else {
		if len(host) > 255 {
			return errors.New("SOCKS5 hostname too long")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], port)
	req = append(req, portBuf[:]...)
	if _, err := conn.Write(req); err != nil {
		return err
	}

	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return fmt.Errorf("SOCKS5 connect reply: %w", err)
	}
	if head[0] != 0x05 || head[1] != 0x00 {
		return fmt.Errorf("SOCKS5 connect failed (rep=0x%02x)", head[1])
	}
	// Drain BND.ADDR + BND.PORT
	var skip int
	switch head[3] {
	case 0x01:
		skip = 4 + 2
	case 0x04:
		skip = 16 + 2
	case 0x03:
		var ln [1]byte
		if _, err := io.ReadFull(conn, ln[:]); err != nil {
			return err
		}
		skip = int(ln[0]) + 2
	default:
		return fmt.Errorf("SOCKS5 unknown atyp: 0x%02x", head[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(skip)); err != nil {
		return err
	}
	return nil
}

func TestProxy(ctx context.Context, proxy config.ProxyConfig, targets []string) []TestResult {
	if len(targets) == 0 {
		targets = []string{
			"https://gemini.google.com/app",
			"https://accounts.google.com",
		}
	}
	tr := &http.Transport{
		DialContext: func(c context.Context, network, addr string) (net.Conn, error) {
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			p, err := strconv.Atoi(portStr)
			if err != nil {
				return nil, err
			}
			return DialUpstream(c, proxy, host, uint16(p))
		},
		DisableKeepAlives: true,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	results := make([]TestResult, 0, len(targets))
	for _, tgt := range targets {
		start := time.Now()
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, tgt, nil)
		if err != nil {
			results = append(results, TestResult{Target: tgt, OK: false, Error: err.Error()})
			continue
		}
		resp, err := client.Do(req)
		elapsed := time.Since(start).Milliseconds()
		if err != nil {
			results = append(results, TestResult{Target: tgt, OK: false, LatencyMs: elapsed, Error: err.Error()})
			continue
		}
		_ = resp.Body.Close()
		results = append(results, TestResult{
			Target:    tgt,
			OK:        resp.StatusCode >= 200 && resp.StatusCode < 500,
			Status:    resp.StatusCode,
			LatencyMs: elapsed,
		})
	}
	return results
}
