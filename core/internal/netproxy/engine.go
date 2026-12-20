package netproxy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"gemini-cockpit/internal/config"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

const (
	nicID       tcpip.NICID = 1
	captureMTU              = 65535
	netstackMTU             = 1500
	maxLogs                 = 200
)

type ConnLog struct {
	ID        uint64 `json:"id"`
	Timestamp string `json:"timestamp"`
	Process   string `json:"process"`
	Host      string `json:"host"`
	Port      uint16 `json:"port"`
	Protocol  string `json:"protocol"`
	Upstream  string `json:"upstream"`
	Status    string `json:"status"` // "ok" | "error" | "blocked_quic" | "fake_dns"
	LatencyMs int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

type Status struct {
	Running         bool   `json:"running"`
	IsAdmin         bool   `json:"is_admin"`
	WinDivertReady  bool   `json:"windivert_ready"`
	WinDivertDir    string `json:"windivert_dir"`
	ActiveUpstream  string `json:"active_upstream"`
	ActiveConns     int64  `json:"active_conns"`
	TotalConns      uint64 `json:"total_conns"`
	DroppedQUIC     uint64 `json:"dropped_quic"`
	FakeDNSCount    uint64 `json:"fake_dns_count"`
	LastError       string `json:"last_error,omitempty"`
}

type flowMeta struct {
	ifIdx     uint32
	subIfIdx  uint32
	procName  string
	matched   bool
	updatedAt time.Time
}

type Engine struct {
	mu           sync.Mutex
	running      bool
	lastError    string
	store        *config.Store
	upstream     config.ProxyConfig
	upstreamMu   sync.RWMutex
	onEvent      func(event string, payload any)

	handle       *Handle
	ep           *channel.Endpoint
	stk          *stack.Stack
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	matcher      *PIDMatcher
	fakeIP       *FakeIPPool

	flowMu       sync.RWMutex
	flows        map[FlowKey]flowMeta

	logMu        sync.RWMutex
	logs         []ConnLog
	logSeq       atomic.Uint64
	activeConns  atomic.Int64
	totalConns   atomic.Uint64
	droppedQUIC  atomic.Uint64
	fakeDNSCount atomic.Uint64
}

func NewEngine(store *config.Store, onEvent func(event string, payload any)) *Engine {
	cfg := store.Get()
	return &Engine{
		store:    store,
		upstream: cfg.DefaultProxy,
		onEvent:  onEvent,
		matcher:  NewPIDMatcher(cfg.TargetProcesses),
		fakeIP:   NewFakeIPPool(),
		flows:    make(map[FlowKey]flowMeta),
		logs:     make([]ConnLog, 0, maxLogs),
	}
}

func (e *Engine) SetUpstream(p config.ProxyConfig) {
	e.upstreamMu.Lock()
	e.upstream = p
	e.upstreamMu.Unlock()
	e.emit("proxy_status", e.Status())
}

func (e *Engine) GetUpstream() config.ProxyConfig {
	e.upstreamMu.RLock()
	defer e.upstreamMu.RUnlock()
	return e.upstream
}

func (e *Engine) Status() Status {
	cfg := e.store.Get()
	_, _, wdReady := CheckWinDivertFiles(cfg.WinDivertDir)
	e.mu.Lock()
	running := e.running
	lastErr := e.lastError
	e.mu.Unlock()
	return Status{
		Running:        running,
		IsAdmin:        IsAdmin(),
		WinDivertReady: wdReady,
		WinDivertDir:   cfg.WinDivertDir,
		ActiveUpstream: e.GetUpstream().SafeURL(),
		ActiveConns:    e.activeConns.Load(),
		TotalConns:     e.totalConns.Load(),
		DroppedQUIC:    e.droppedQUIC.Load(),
		FakeDNSCount:   e.fakeDNSCount.Load(),
		LastError:      lastErr,
	}
}

func (e *Engine) Logs() []ConnLog {
	e.logMu.RLock()
	defer e.logMu.RUnlock()
	out := make([]ConnLog, len(e.logs))
	copy(out, e.logs)
	return out
}

func (e *Engine) ClearLogs() {
	e.logMu.Lock()
	e.logs = e.logs[:0]
	e.logMu.Unlock()
}

func (e *Engine) addLog(l ConnLog) {
	l.ID = e.logSeq.Add(1)
	l.Timestamp = time.Now().Format("15:04:05")
	e.logMu.Lock()
	if len(e.logs) >= maxLogs {
		copy(e.logs, e.logs[1:])
		e.logs[len(e.logs)-1] = l
	} else {
		e.logs = append(e.logs, l)
	}
	e.logMu.Unlock()
	e.emit("proxy_log", l)
}

func (e *Engine) emit(event string, payload any) {
	if e.onEvent != nil {
		e.onEvent(event, payload)
	}
}

func (e *Engine) Start() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running {
		return nil
	}
	cfg := e.store.Get()
	e.matcher.SetTargets(cfg.TargetProcesses)

	wd, err := LoadWinDivert(cfg.WinDivertDir)
	if err != nil {
		e.lastError = err.Error()
		e.emit("proxy_status", e.statusLocked(cfg))
		return err
	}
	// Only intercept outbound non-loopback TCP, UDP/443 (QUIC), and UDP/53 (DNS).
	filter := "outbound and !loopback and (tcp or (udp and (udp.DstPort == 443 or udp.DstPort == 53)))"
	h, err := wd.Open(filter, LayerNetwork, 0, FlagDefault)
	if err != nil {
		e.lastError = err.Error()
		e.emit("proxy_status", e.statusLocked(cfg))
		return err
	}
	_ = h.SetParam(ParamQueueLength, 8192)
	_ = h.SetParam(ParamQueueTime, 2000)
	_ = h.SetParam(ParamQueueSize, 8*1024*1024)

	ep := channel.New(2048, netstackMTU, "")
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	if tErr := s.CreateNIC(nicID, ep); tErr != nil {
		_ = h.Close()
		e.lastError = fmt.Sprintf("gVisor CreateNIC: %s", tErr)
		return errors.New(e.lastError)
	}
	_ = s.SetPromiscuousMode(nicID, true)
	_ = s.SetSpoofing(nicID, true)
	s.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: nicID},
		{Destination: header.IPv6EmptySubnet, NIC: nicID},
	})

	fwd := tcp.NewForwarder(s, 0, 1024, e.handleTCPForward)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, fwd.HandlePacket)

	ctx, cancel := context.WithCancel(context.Background())
	e.handle = h
	e.ep = ep
	e.stk = s
	e.cancel = cancel
	e.running = true
	e.lastError = ""

	e.wg.Add(3)
	go e.captureLoop(ctx)
	go e.injectLoop(ctx)
	go e.gcFlowsLoop(ctx)

	e.emit("proxy_status", e.statusLocked(cfg))
	return nil
}

func (e *Engine) statusLocked(cfg config.Config) Status {
	_, _, wdReady := CheckWinDivertFiles(cfg.WinDivertDir)
	return Status{
		Running:        e.running,
		IsAdmin:        IsAdmin(),
		WinDivertReady: wdReady,
		WinDivertDir:   cfg.WinDivertDir,
		ActiveUpstream: e.GetUpstream().SafeURL(),
		ActiveConns:    e.activeConns.Load(),
		TotalConns:     e.totalConns.Load(),
		DroppedQUIC:    e.droppedQUIC.Load(),
		FakeDNSCount:   e.fakeDNSCount.Load(),
		LastError:      e.lastError,
	}
}

func (e *Engine) Stop() error {
	e.mu.Lock()
	if !e.running {
		e.mu.Unlock()
		return nil
	}
	e.running = false
	cancel := e.cancel
	h := e.handle
	ep := e.ep
	stk := e.stk
	e.cancel = nil
	e.handle = nil
	e.ep = nil
	e.stk = nil
	e.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if h != nil {
		h.Shutdown(ShutdownBoth)
		_ = h.Close()
	}
	if ep != nil {
		ep.Close()
	}
	e.wg.Wait()
	if stk != nil {
		stk.Close()
	}
	e.flowMu.Lock()
	e.flows = make(map[FlowKey]flowMeta)
	e.flowMu.Unlock()
	e.emit("proxy_status", e.Status())
	return nil
}

func (e *Engine) captureLoop(ctx context.Context) {
	defer e.wg.Done()
	buf := make([]byte, captureMTU)
	var addr Address
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		n, err := e.handle.Recv(buf, &addr)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				continue
			}
		}
		if n < 20 {
			_, _ = e.handle.Send(buf[:n], &addr)
			continue
		}
		pkt := buf[:n]
		ver := pkt[0] >> 4
		if ver == 4 {
			e.handleOutboundV4(pkt, &addr)
		} else if ver == 6 {
			e.handleOutboundV6(pkt, &addr)
		} else {
			_, _ = e.handle.Send(pkt, &addr)
		}
	}
}

func (e *Engine) handleOutboundV4(pkt []byte, addr *Address) {
	ihl := int(pkt[0]&0x0F) * 4
	if ihl < 20 || len(pkt) < ihl {
		_, _ = e.handle.Send(pkt, addr)
		return
	}
	proto := pkt[9]
	srcIP := netip.AddrFrom4([4]byte(pkt[12:16]))
	dstIP := netip.AddrFrom4([4]byte(pkt[16:20]))
	if IsBypassIP(dstIP) {
		_, _ = e.handle.Send(pkt, addr)
		return
	}
	payload := pkt[ihl:]
	switch proto {
	case 6: // TCP
		if len(payload) < 20 {
			_, _ = e.handle.Send(pkt, addr)
			return
		}
		srcPort := binary.BigEndian.Uint16(payload[0:2])
		dstPort := binary.BigEndian.Uint16(payload[2:4])
		fk := FlowKey{IsV6: false, SrcIP: srcIP, SrcPort: srcPort, DstIP: dstIP, DstPort: dstPort}
		procName, matched := e.checkTCPFlow(fk)
		if !matched {
			_, _ = e.handle.Send(pkt, addr)
			return
		}
		e.saveFlow(fk, addr.IfIdx(), addr.SubIfIdx(), procName, true)
		pktCopy := append([]byte(nil), pkt...)
		e.handle.CalcChecksums(pktCopy, nil)
		pb := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData(pktCopy),
		})
		e.ep.InjectInbound(header.IPv4ProtocolNumber, pb)
		pb.DecRef()
	case 17: // UDP
		if len(payload) < 8 {
			_, _ = e.handle.Send(pkt, addr)
			return
		}
		srcPort := binary.BigEndian.Uint16(payload[0:2])
		dstPort := binary.BigEndian.Uint16(payload[2:4])
		procName, matched := e.matcher.MatchUDP(false, srcIP, srcPort)
		if !matched {
			_, _ = e.handle.Send(pkt, addr)
			return
		}
		if dstPort == 443 {
			// Drop QUIC so Chromium falls back to TCP/TLS 443 where SNI is readable
			e.droppedQUIC.Add(1)
			return
		}
		if dstPort == 53 && len(payload) > 8 {
			if dnsResp, domain, ok := BuildFakeDNSResponse(payload[8:], e.fakeIP); ok {
				respPkt := buildIPv4UDPResponse(pkt[:ihl], srcIP, dstIP, srcPort, dstPort, dnsResp)
				var inAddr Address
				inAddr.SetNetwork(addr.IfIdx(), addr.SubIfIdx())
				inAddr.SetOutbound(false)
				e.handle.CalcChecksums(respPkt, &inAddr)
				_, _ = e.handle.Send(respPkt, &inAddr)
				e.fakeDNSCount.Add(1)
				e.addLog(ConnLog{Process: procName, Host: domain, Port: 53, Protocol: "dns", Upstream: "fake-ip", Status: "fake_dns"})
				return
			}
		}
		_, _ = e.handle.Send(pkt, addr)
	default:
		_, _ = e.handle.Send(pkt, addr)
	}
}

func (e *Engine) handleOutboundV6(pkt []byte, addr *Address) {
	if len(pkt) < 40 {
		_, _ = e.handle.Send(pkt, addr)
		return
	}
	nextHdr := pkt[6]
	srcIP := netip.AddrFrom16([16]byte(pkt[8:24]))
	dstIP := netip.AddrFrom16([16]byte(pkt[24:40]))
	if IsBypassIP(dstIP) {
		_, _ = e.handle.Send(pkt, addr)
		return
	}
	payload := pkt[40:]
	switch nextHdr {
	case 6: // TCP
		if len(payload) < 20 {
			_, _ = e.handle.Send(pkt, addr)
			return
		}
		srcPort := binary.BigEndian.Uint16(payload[0:2])
		dstPort := binary.BigEndian.Uint16(payload[2:4])
		fk := FlowKey{IsV6: true, SrcIP: srcIP, SrcPort: srcPort, DstIP: dstIP, DstPort: dstPort}
		procName, matched := e.checkTCPFlow(fk)
		if !matched {
			_, _ = e.handle.Send(pkt, addr)
			return
		}
		e.saveFlow(fk, addr.IfIdx(), addr.SubIfIdx(), procName, true)
		pktCopy := append([]byte(nil), pkt...)
		e.handle.CalcChecksums(pktCopy, nil)
		pb := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData(pktCopy),
		})
		e.ep.InjectInbound(header.IPv6ProtocolNumber, pb)
		pb.DecRef()
	case 17: // UDP
		if len(payload) < 8 {
			_, _ = e.handle.Send(pkt, addr)
			return
		}
		srcPort := binary.BigEndian.Uint16(payload[0:2])
		dstPort := binary.BigEndian.Uint16(payload[2:4])
		procName, matched := e.matcher.MatchUDP(true, srcIP, srcPort)
		if !matched {
			_, _ = e.handle.Send(pkt, addr)
			return
		}
		if dstPort == 443 {
			e.droppedQUIC.Add(1)
			return
		}
		if dstPort == 53 && len(payload) > 8 {
			if dnsResp, domain, ok := BuildFakeDNSResponse(payload[8:], e.fakeIP); ok {
				respPkt := buildIPv6UDPResponse(srcIP, dstIP, srcPort, dstPort, dnsResp)
				var inAddr Address
				inAddr.SetNetwork(addr.IfIdx(), addr.SubIfIdx())
				inAddr.SetIPv6(true)
				inAddr.SetOutbound(false)
				e.handle.CalcChecksums(respPkt, &inAddr)
				_, _ = e.handle.Send(respPkt, &inAddr)
				e.fakeDNSCount.Add(1)
				e.addLog(ConnLog{Process: procName, Host: domain, Port: 53, Protocol: "dns", Upstream: "fake-ip", Status: "fake_dns"})
				return
			}
		}
		_, _ = e.handle.Send(pkt, addr)
	default:
		_, _ = e.handle.Send(pkt, addr)
	}
}

func (e *Engine) checkTCPFlow(fk FlowKey) (string, bool) {
	now := time.Now()
	e.flowMu.RLock()
	fm, ok := e.flows[fk]
	e.flowMu.RUnlock()
	if ok && now.Sub(fm.updatedAt) < 90*time.Second {
		return fm.procName, fm.matched
	}
	procName, matched := e.matcher.MatchTCP(fk.IsV6, fk.SrcIP, fk.SrcPort, fk.DstIP, fk.DstPort)
	e.flowMu.Lock()
	if len(e.flows) > 16384 {
		e.flows = make(map[FlowKey]flowMeta)
	}
	e.flows[fk] = flowMeta{procName: procName, matched: matched, updatedAt: now}
	e.flowMu.Unlock()
	return procName, matched
}

func (e *Engine) saveFlow(fk FlowKey, ifIdx, subIfIdx uint32, procName string, matched bool) {
	e.flowMu.Lock()
	e.flows[fk] = flowMeta{ifIdx: ifIdx, subIfIdx: subIfIdx, procName: procName, matched: matched, updatedAt: time.Now()}
	e.flowMu.Unlock()
}

func (e *Engine) lookupFlow(fk FlowKey) (flowMeta, bool) {
	e.flowMu.RLock()
	fm, ok := e.flows[fk]
	e.flowMu.RUnlock()
	return fm, ok
}

func (e *Engine) injectLoop(ctx context.Context) {
	defer e.wg.Done()
	for {
		pkt := e.ep.ReadContext(ctx)
		if pkt == nil {
			return
		}
		v := pkt.ToView()
		raw := v.AsSlice()
		data := append([]byte(nil), raw...)
		v.Release()
		pkt.DecRef()
		if len(data) < 20 {
			continue
		}
		ver := data[0] >> 4
		var addr Address
		if ver == 4 && len(data) >= 40 {
			ihl := int(data[0]&0x0F) * 4
			if len(data) >= ihl+4 {
				srcIP := netip.AddrFrom4([4]byte(data[12:16]))
				dstIP := netip.AddrFrom4([4]byte(data[16:20]))
				srcPort := binary.BigEndian.Uint16(data[ihl : ihl+2])
				dstPort := binary.BigEndian.Uint16(data[ihl+2 : ihl+4])
				// Reverse tuple to find original outbound interface indices
				if fm, ok := e.lookupFlow(FlowKey{IsV6: false, SrcIP: dstIP, SrcPort: dstPort, DstIP: srcIP, DstPort: srcPort}); ok {
					addr.SetNetwork(fm.ifIdx, fm.subIfIdx)
				}
			}
			addr.SetOutbound(false)
			e.handle.CalcChecksums(data, &addr)
			_, _ = e.handle.Send(data, &addr)
		} else if ver == 6 && len(data) >= 44 {
			srcIP := netip.AddrFrom16([16]byte(data[8:24]))
			dstIP := netip.AddrFrom16([16]byte(data[24:40]))
			srcPort := binary.BigEndian.Uint16(data[40:42])
			dstPort := binary.BigEndian.Uint16(data[42:44])
			if fm, ok := e.lookupFlow(FlowKey{IsV6: true, SrcIP: dstIP, SrcPort: dstPort, DstIP: srcIP, DstPort: srcPort}); ok {
				addr.SetNetwork(fm.ifIdx, fm.subIfIdx)
			}
			addr.SetIPv6(true)
			addr.SetOutbound(false)
			e.handle.CalcChecksums(data, &addr)
			_, _ = e.handle.Send(data, &addr)
		}
	}
}

func (e *Engine) gcFlowsLoop(ctx context.Context) {
	defer e.wg.Done()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cutoff := time.Now().Add(-3 * time.Minute)
			e.flowMu.Lock()
			for k, v := range e.flows {
				if v.updatedAt.Before(cutoff) {
					delete(e.flows, k)
				}
			}
			e.flowMu.Unlock()
		}
	}
}

func (e *Engine) handleTCPForward(r *tcp.ForwarderRequest) {
	id := r.ID()
	var wq waiter.Queue
	ep, tErr := r.CreateEndpoint(&wq)
	if tErr != nil {
		r.Complete(true)
		return
	}
	r.Complete(false)
	clientConn := gonet.NewTCPConn(&wq, ep)

	dstIP := id.Local.Addr().Unmap()
	dstPort := id.Local.Port()
	clientIP := id.Remote.Addr().Unmap()
	clientPort := id.Remote.Port()
	isV6 := dstIP.Is6()
	procName := "Gemini"
	if fm, ok := e.lookupFlow(FlowKey{IsV6: isV6, SrcIP: clientIP, SrcPort: clientPort, DstIP: dstIP, DstPort: dstPort}); ok && fm.procName != "" {
		procName = fm.procName
	}

	go e.relayTCP(clientConn, dstIP, dstPort, procName)
}

func (e *Engine) relayTCP(client *gonet.TCPConn, dstIP netip.Addr, dstPort uint16, procName string) {
	defer client.Close()
	e.activeConns.Add(1)
	e.totalConns.Add(1)
	defer e.activeConns.Add(-1)

	host := dstIP.String()
	proto := "tcp"
	if fakeHost, ok := e.fakeIP.Lookup(dstIP); ok {
		host = fakeHost
		proto = "fake-ip"
	}

	// Peek initial bytes for TLS SNI / HTTP Host extraction
	peekBuf := make([]byte, 0, 2048)
	tmp := make([]byte, 4096)
	_ = client.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	for len(peekBuf) < 16384 {
		n, err := client.Read(tmp)
		if n > 0 {
			peekBuf = append(peekBuf, tmp[:n]...)
			if proto != "fake-ip" {
				if sni, needMore, ok := ParseTLSClientHelloSNI(peekBuf); ok {
					host = sni
					proto = "tls-sni"
					break
				} else if !needMore {
					if h, ok := ParseHTTPHost(peekBuf); ok {
						host = h
						proto = "http"
					}
					break
				}
			} else {
				// Already have domain from FakeIP, check if TLS/HTTP label makes log nicer
				if _, _, ok := ParseTLSClientHelloSNI(peekBuf); ok {
					proto = "tls+fakeip"
				}
				break
			}
		}
		if err != nil {
			break
		}
	}
	_ = client.SetReadDeadline(time.Time{})

	upstreamCfg := e.GetUpstream()
	start := time.Now()
	dialCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	upstreamConn, err := DialUpstream(dialCtx, upstreamCfg, host, dstPort)
	cancel()
	latency := time.Since(start).Milliseconds()

	if err != nil {
		e.addLog(ConnLog{
			Process:   procName,
			Host:      host,
			Port:      dstPort,
			Protocol:  proto,
			Upstream:  upstreamCfg.SafeURL(),
			Status:    "error",
			LatencyMs: latency,
			Error:     err.Error(),
		})
		return
	}
	defer upstreamConn.Close()

	e.addLog(ConnLog{
		Process:   procName,
		Host:      host,
		Port:      dstPort,
		Protocol:  proto,
		Upstream:  upstreamCfg.SafeURL(),
		Status:    "ok",
		LatencyMs: latency,
	})

	if len(peekBuf) > 0 {
		if _, err := upstreamConn.Write(peekBuf); err != nil {
			return
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstreamConn, client)
		if cw, ok := upstreamConn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, upstreamConn)
		_ = client.CloseWrite()
	}()
	wg.Wait()
}

func buildIPv4UDPResponse(origIPHdr []byte, clientIP, serverIP netip.Addr, clientPort, serverPort uint16, dnsPayload []byte) []byte {
	ipLen := 20 + 8 + len(dnsPayload)
	out := make([]byte, ipLen)
	out[0] = 0x45 // IPv4, IHL=5
	binary.BigEndian.PutUint16(out[2:4], uint16(ipLen))
	out[8] = 64 // TTL
	out[9] = 17 // UDP
	s := serverIP.As4()
	d := clientIP.As4()
	copy(out[12:16], s[:])
	copy(out[16:20], d[:])
	binary.BigEndian.PutUint16(out[20:22], serverPort)
	binary.BigEndian.PutUint16(out[22:24], clientPort)
	binary.BigEndian.PutUint16(out[24:26], uint16(8+len(dnsPayload)))
	copy(out[28:], dnsPayload)
	return out
}

func buildIPv6UDPResponse(clientIP, serverIP netip.Addr, clientPort, serverPort uint16, dnsPayload []byte) []byte {
	udpLen := 8 + len(dnsPayload)
	out := make([]byte, 40+udpLen)
	out[0] = 0x60 // IPv6
	binary.BigEndian.PutUint16(out[4:6], uint16(udpLen))
	out[6] = 17 // UDP
	out[7] = 64 // HopLimit
	s := serverIP.As16()
	d := clientIP.As16()
	copy(out[8:24], s[:])
	copy(out[24:40], d[:])
	binary.BigEndian.PutUint16(out[40:42], serverPort)
	binary.BigEndian.PutUint16(out[42:44], clientPort)
	binary.BigEndian.PutUint16(out[44:46], uint16(udpLen))
	copy(out[48:], dnsPayload)
	return out
}
