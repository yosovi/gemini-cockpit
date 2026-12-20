package netproxy

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi                = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = iphlpapi.NewProc("GetExtendedTcpTable")
	procGetExtendedUdpTable = iphlpapi.NewProc("GetExtendedUdpTable")
)

const (
	tcpTableOwnerPIDAll = 5
	udpTableOwnerPID    = 1
)

type mibTCPRowOwnerPID struct {
	State      uint32
	LocalAddr  [4]byte
	LocalPort  uint32
	RemoteAddr [4]byte
	RemotePort uint32
	OwningPID  uint32
}

type mibTCP6RowOwnerPID struct {
	LocalAddr     [16]byte
	LocalScopeID  uint32
	LocalPort     uint32
	RemoteAddr    [16]byte
	RemoteScopeID uint32
	RemotePort    uint32
	State         uint32
	OwningPID     uint32
}

type mibUDPRowOwnerPID struct {
	LocalAddr [4]byte
	LocalPort uint32
	OwningPID uint32
}

type mibUDP6RowOwnerPID struct {
	LocalAddr    [16]byte
	LocalScopeID uint32
	LocalPort    uint32
	OwningPID    uint32
}

func netPort(dw uint32) uint16 {
	return uint16((dw&0xFF)<<8 | (dw>>8)&0xFF)
}

type FlowKey struct {
	IsV6    bool
	SrcIP   netip.Addr
	SrcPort uint16
	DstIP   netip.Addr
	DstPort uint16
}

type PIDMatcher struct {
	mu          sync.RWMutex
	targets     map[string]struct{}
	selfPID     uint32
	pidCache    map[uint32]pidCacheEntry
	tcpFlowPID  map[FlowKey]uint32
	lastRefresh time.Time
}

type pidCacheEntry struct {
	name      string
	matched   bool
	checkedAt time.Time
}

func NewPIDMatcher(targetNames []string) *PIDMatcher {
	m := &PIDMatcher{
		targets:    make(map[string]struct{}),
		selfPID:    uint32(os.Getpid()),
		pidCache:   make(map[uint32]pidCacheEntry),
		tcpFlowPID: make(map[FlowKey]uint32),
	}
	m.SetTargets(targetNames)
	return m
}

func (m *PIDMatcher) SetTargets(names []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.targets = make(map[string]struct{}, len(names))
	for _, n := range names {
		if t := strings.ToLower(strings.TrimSpace(n)); t != "" {
			m.targets[t] = struct{}{}
		}
	}
	m.pidCache = make(map[uint32]pidCacheEntry)
}

// MatchTCP returns (processName, matched) for an outbound TCP 5-tuple.
func (m *PIDMatcher) MatchTCP(isV6 bool, srcIP netip.Addr, srcPort uint16, dstIP netip.Addr, dstPort uint16) (string, bool) {
	pid := lookupTCPPID(isV6, srcIP, srcPort, dstIP, dstPort)
	if pid == 0 {
		// Fallback to matching local ephemeral port only (handles SYN race if table updates slightly late)
		pid = lookupTCPPIDByLocalPort(isV6, srcPort)
	}
	if pid == 0 || pid == m.selfPID {
		return "", false
	}
	return m.matchPID(pid)
}

// MatchUDP returns (processName, matched) for an outbound UDP local port.
func (m *PIDMatcher) MatchUDP(isV6 bool, srcIP netip.Addr, srcPort uint16) (string, bool) {
	pid := lookupUDPPID(isV6, srcIP, srcPort)
	if pid == 0 || pid == m.selfPID {
		return "", false
	}
	return m.matchPID(pid)
}

func (m *PIDMatcher) matchPID(pid uint32) (string, bool) {
	now := time.Now()
	m.mu.RLock()
	if ent, ok := m.pidCache[pid]; ok && now.Sub(ent.checkedAt) < 10*time.Second {
		m.mu.RUnlock()
		return ent.name, ent.matched
	}
	m.mu.RUnlock()

	name := processBaseName(pid)
	matched := false
	if name != "" {
		m.mu.RLock()
		_, matched = m.targets[strings.ToLower(name)]
		m.mu.RUnlock()
		if !matched {
			// Check if parent is a target process (e.g., Electron GPU/Network utility child)
			if pname, ok := m.matchParentIfTarget(pid); ok {
				name = pname + " > " + name
				matched = true
			}
		}
	}

	m.mu.Lock()
	if len(m.pidCache) > 4096 {
		m.pidCache = make(map[uint32]pidCacheEntry)
	}
	m.pidCache[pid] = pidCacheEntry{name: name, matched: matched, checkedAt: now}
	m.mu.Unlock()
	return name, matched
}

func (m *PIDMatcher) matchParentIfTarget(pid uint32) (string, bool) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	if err := windows.Process32First(snap, &e); err != nil {
		return "", false
	}
	parents := make(map[uint32]uint32, 256)
	names := make(map[uint32]string, 256)
	for {
		parents[e.ProcessID] = e.ParentProcessID
		names[e.ProcessID] = windows.UTF16ToString(e.ExeFile[:])
		if err := windows.Process32Next(snap, &e); err != nil {
			break
		}
	}
	cur := parents[pid]
	for depth := 0; depth < 4 && cur != 0 && cur != m.selfPID; depth++ {
		n := names[cur]
		m.mu.RLock()
		_, ok := m.targets[strings.ToLower(n)]
		m.mu.RUnlock()
		if ok {
			return n, true
		}
		next := parents[cur]
		if next == cur {
			break
		}
		cur = next
	}
	return "", false
}

func processBaseName(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 1024)
	sz := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &sz); err != nil {
		return ""
	}
	return filepath.Base(windows.UTF16ToString(buf[:sz]))
}

func lookupTCPPID(isV6 bool, srcIP netip.Addr, srcPort uint16, dstIP netip.Addr, dstPort uint16) uint32 {
	if !isV6 {
		buf := getExtendedTable(procGetExtendedTcpTable, windows.AF_INET, tcpTableOwnerPIDAll)
		if len(buf) < 4 {
			return 0
		}
		count := *(*uint32)(unsafe.Pointer(&buf[0]))
		rowSize := int(unsafe.Sizeof(mibTCPRowOwnerPID{}))
		if 4+int(count)*rowSize > len(buf) {
			count = uint32((len(buf) - 4) / rowSize)
		}
		rows := unsafe.Slice((*mibTCPRowOwnerPID)(unsafe.Pointer(&buf[4])), count)
		for _, r := range rows {
			if netPort(r.LocalPort) == srcPort && netPort(r.RemotePort) == dstPort &&
				netip.AddrFrom4(r.RemoteAddr) == dstIP &&
				(netip.AddrFrom4(r.LocalAddr) == srcIP || netip.AddrFrom4(r.LocalAddr).IsUnspecified()) {
				return r.OwningPID
			}
		}
		return 0
	}
	buf := getExtendedTable(procGetExtendedTcpTable, windows.AF_INET6, tcpTableOwnerPIDAll)
	if len(buf) < 4 {
		return 0
	}
	count := *(*uint32)(unsafe.Pointer(&buf[0]))
	rowSize := int(unsafe.Sizeof(mibTCP6RowOwnerPID{}))
	if 4+int(count)*rowSize > len(buf) {
		count = uint32((len(buf) - 4) / rowSize)
	}
	rows := unsafe.Slice((*mibTCP6RowOwnerPID)(unsafe.Pointer(&buf[4])), count)
	for _, r := range rows {
		if netPort(r.LocalPort) == srcPort && netPort(r.RemotePort) == dstPort &&
			netip.AddrFrom16(r.RemoteAddr) == dstIP {
			return r.OwningPID
		}
	}
	return 0
}

func lookupTCPPIDByLocalPort(isV6 bool, srcPort uint16) uint32 {
	if !isV6 {
		buf := getExtendedTable(procGetExtendedTcpTable, windows.AF_INET, tcpTableOwnerPIDAll)
		if len(buf) < 4 {
			return 0
		}
		count := *(*uint32)(unsafe.Pointer(&buf[0]))
		rowSize := int(unsafe.Sizeof(mibTCPRowOwnerPID{}))
		if 4+int(count)*rowSize > len(buf) {
			count = uint32((len(buf) - 4) / rowSize)
		}
		rows := unsafe.Slice((*mibTCPRowOwnerPID)(unsafe.Pointer(&buf[4])), count)
		for _, r := range rows {
			if netPort(r.LocalPort) == srcPort {
				return r.OwningPID
			}
		}
		return 0
	}
	buf := getExtendedTable(procGetExtendedTcpTable, windows.AF_INET6, tcpTableOwnerPIDAll)
	if len(buf) < 4 {
		return 0
	}
	count := *(*uint32)(unsafe.Pointer(&buf[0]))
	rowSize := int(unsafe.Sizeof(mibTCP6RowOwnerPID{}))
	if 4+int(count)*rowSize > len(buf) {
		count = uint32((len(buf) - 4) / rowSize)
	}
	rows := unsafe.Slice((*mibTCP6RowOwnerPID)(unsafe.Pointer(&buf[4])), count)
	for _, r := range rows {
		if netPort(r.LocalPort) == srcPort {
			return r.OwningPID
		}
	}
	return 0
}

func lookupUDPPID(isV6 bool, srcIP netip.Addr, srcPort uint16) uint32 {
	if !isV6 {
		buf := getExtendedTable(procGetExtendedUdpTable, windows.AF_INET, udpTableOwnerPID)
		if len(buf) < 4 {
			return 0
		}
		count := *(*uint32)(unsafe.Pointer(&buf[0]))
		rowSize := int(unsafe.Sizeof(mibUDPRowOwnerPID{}))
		if 4+int(count)*rowSize > len(buf) {
			count = uint32((len(buf) - 4) / rowSize)
		}
		rows := unsafe.Slice((*mibUDPRowOwnerPID)(unsafe.Pointer(&buf[4])), count)
		for _, r := range rows {
			if netPort(r.LocalPort) == srcPort {
				lip := netip.AddrFrom4(r.LocalAddr)
				if lip == srcIP || lip.IsUnspecified() {
					return r.OwningPID
				}
			}
		}
		return 0
	}
	buf := getExtendedTable(procGetExtendedUdpTable, windows.AF_INET6, udpTableOwnerPID)
	if len(buf) < 4 {
		return 0
	}
	count := *(*uint32)(unsafe.Pointer(&buf[0]))
	rowSize := int(unsafe.Sizeof(mibUDP6RowOwnerPID{}))
	if 4+int(count)*rowSize > len(buf) {
		count = uint32((len(buf) - 4) / rowSize)
	}
	rows := unsafe.Slice((*mibUDP6RowOwnerPID)(unsafe.Pointer(&buf[4])), count)
	for _, r := range rows {
		if netPort(r.LocalPort) == srcPort {
			lip := netip.AddrFrom16(r.LocalAddr)
			if lip == srcIP || lip.IsUnspecified() {
				return r.OwningPID
			}
		}
	}
	return 0
}

func getExtendedTable(proc *windows.LazyProc, af uint32, tableClass uint32) []byte {
	var size uint32 = 16384
	for attempt := 0; attempt < 4; attempt++ {
		buf := make([]byte, size)
		var r uintptr
		if proc == procGetExtendedTcpTable {
			r, _, _ = proc.Call(
				uintptr(unsafe.Pointer(&buf[0])),
				uintptr(unsafe.Pointer(&size)),
				0,
				uintptr(af),
				uintptr(tableClass),
				0,
			)
		} else {
			r, _, _ = proc.Call(
				uintptr(unsafe.Pointer(&buf[0])),
				uintptr(unsafe.Pointer(&size)),
				0,
				uintptr(af),
				uintptr(tableClass),
				0,
			)
		}
		if r == 0 {
			return buf[:size]
		}
		if r != uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			return nil
		}
		size += 4096
	}
	return nil
}

// IsBypassIP returns true for loopback, link-local, private LAN, multicast, and broadcast addresses.
// FakeIP (198.18.0.0/15) is intentionally NOT bypassed so intercepted DNS FakeIP traffic routes to the proxy.
func IsBypassIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	if IsFakeIP(ip) {
		return false
	}
	if ip.IsPrivate() {
		return true
	}
	if ip.Is4() {
		b := ip.As4()
		if b == [4]byte{255, 255, 255, 255} {
			return true
		}
	}
	return false
}
