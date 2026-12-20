package netproxy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	LayerNetwork = 0

	FlagDefault  = 0
	FlagSniff    = 0x0001
	FlagDrop     = 0x0002
	FlagRecvOnly = 0x0004
	FlagSendOnly = 0x0008

	ParamQueueLength = 0
	ParamQueueTime   = 1
	ParamQueueSize   = 2

	ShutdownRecv = 0x1
	ShutdownSend = 0x2
	ShutdownBoth = 0x3

	addrBitSniffed     = 1 << 0
	addrBitOutbound    = 1 << 1
	addrBitLoopback    = 1 << 2
	addrBitImpostor    = 1 << 3
	addrBitIPv6        = 1 << 4
	addrBitIPChecksum  = 1 << 5
	addrBitTCPChecksum = 1 << 6
	addrBitUDPChecksum = 1 << 7
)

// Address matches WINDIVERT_ADDRESS from WinDivert 2.2.2 x64 (80 bytes exact).
type Address struct {
	Timestamp int64
	Layer     uint8
	Event     uint8
	Flags     uint8 // Sniffed:1, Outbound:1, Loopback:1, Impostor:1, IPv6:1, IPChecksum:1, TCPChecksum:1, UDPChecksum:1
	Reserved1 uint8
	Reserved2 uint32
	Data      [64]byte
}

func (a *Address) Outbound() bool { return a.Flags&addrBitOutbound != 0 }
func (a *Address) SetOutbound(v bool) {
	if v {
		a.Flags |= addrBitOutbound
	} else {
		a.Flags &^= addrBitOutbound
	}
}
func (a *Address) IPv6() bool { return a.Flags&addrBitIPv6 != 0 }
func (a *Address) SetIPv6(v bool) {
	if v {
		a.Flags |= addrBitIPv6
	} else {
		a.Flags &^= addrBitIPv6
	}
}
func (a *Address) SetImpostor(v bool) {
	if v {
		a.Flags |= addrBitImpostor
	} else {
		a.Flags &^= addrBitImpostor
	}
}
func (a *Address) IfIdx() uint32    { return *(*uint32)(unsafe.Pointer(&a.Data[0])) }
func (a *Address) SubIfIdx() uint32 { return *(*uint32)(unsafe.Pointer(&a.Data[4])) }
func (a *Address) SetNetwork(ifIdx, subIfIdx uint32) {
	*(*uint32)(unsafe.Pointer(&a.Data[0])) = ifIdx
	*(*uint32)(unsafe.Pointer(&a.Data[4])) = subIfIdx
}

type WinDivertDLL struct {
	dll              *windows.LazyDLL
	open             *windows.LazyProc
	recv             *windows.LazyProc
	send             *windows.LazyProc
	shutdown         *windows.LazyProc
	close            *windows.LazyProc
	setParam         *windows.LazyProc
	helperChecksums  *windows.LazyProc
	dir              string
}

var (
	ErrAdminRequired  = errors.New("administrator privileges (UAC) are required to start WinDivert per-app proxy")
	ErrWinDivertNotOK = errors.New("WinDivert.dll or WinDivert64.sys not found")
)

func IsAdmin() bool {
	var sid *windows.SID
	err := windows.AllocateAndInitializeSid(
		&windows.SECURITY_NT_AUTHORITY,
		2,
		windows.SECURITY_BUILTIN_DOMAIN_RID,
		windows.DOMAIN_ALIAS_RID_ADMINS,
		0, 0, 0, 0, 0, 0,
		&sid,
	)
	if err != nil {
		return false
	}
	defer windows.FreeSid(sid)
	token := windows.Token(0)
	member, err := token.IsMember(sid)
	return err == nil && member
}

func CheckWinDivertFiles(dir string) (dllPath, sysPath string, ok bool) {
	if dir == "" {
		return "", "", false
	}
	dllPath = filepath.Join(dir, "WinDivert.dll")
	sysPath = filepath.Join(dir, "WinDivert64.sys")
	st1, err1 := os.Stat(dllPath)
	st2, err2 := os.Stat(sysPath)
	if err1 == nil && !st1.IsDir() && err2 == nil && !st2.IsDir() {
		return dllPath, sysPath, true
	}
	return dllPath, sysPath, false
}

func LoadWinDivert(dir string) (*WinDivertDLL, error) {
	dllPath, _, ok := CheckWinDivertFiles(dir)
	if !ok {
		return nil, fmt.Errorf("%w (checked: %s)", ErrWinDivertNotOK, dir)
	}
	// Ensure LoadLibrary finds WinDivert64.sys next to WinDivert.dll
	dll := windows.NewLazyDLL(dllPath)
	if err := dll.Load(); err != nil {
		return nil, fmt.Errorf("load %s: %w", dllPath, err)
	}
	w := &WinDivertDLL{
		dll:             dll,
		open:            dll.NewProc("WinDivertOpen"),
		recv:            dll.NewProc("WinDivertRecv"),
		send:            dll.NewProc("WinDivertSend"),
		shutdown:        dll.NewProc("WinDivertShutdown"),
		close:           dll.NewProc("WinDivertClose"),
		setParam:        dll.NewProc("WinDivertSetParam"),
		helperChecksums: dll.NewProc("WinDivertHelperCalcChecksums"),
		dir:             dir,
	}
	return w, nil
}

type Handle struct {
	w *WinDivertDLL
	h uintptr
}

func (w *WinDivertDLL) Open(filter string, layer int, priority int16, flags uint64) (*Handle, error) {
	if !IsAdmin() {
		return nil, ErrAdminRequired
	}
	fPtr, err := syscall.BytePtrFromString(filter)
	if err != nil {
		return nil, err
	}
	r, _, callErr := w.open.Call(
		uintptr(unsafe.Pointer(fPtr)),
		uintptr(layer),
		uintptr(int32(priority)),
		uintptr(flags),
	)
	if r == uintptr(windows.InvalidHandle) || r == 0 {
		if callErr == windows.ERROR_ACCESS_DENIED {
			return nil, ErrAdminRequired
		}
		return nil, fmt.Errorf("WinDivertOpen failed: %w", callErr)
	}
	runtime.KeepAlive(fPtr)
	return &Handle{w: w, h: r}, nil
}

func (h *Handle) SetParam(param int, value uint64) error {
	r, _, err := h.w.setParam.Call(h.h, uintptr(param), uintptr(value))
	if r == 0 {
		return fmt.Errorf("WinDivertSetParam(%d) failed: %w", param, err)
	}
	return nil
}

func (h *Handle) Recv(buf []byte, addr *Address) (int, error) {
	var recvLen uint32
	r, _, err := h.w.recv.Call(
		h.h,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(unsafe.Pointer(&recvLen)),
		uintptr(unsafe.Pointer(addr)),
	)
	if r == 0 {
		return 0, err
	}
	return int(recvLen), nil
}

func (h *Handle) Send(pkt []byte, addr *Address) (int, error) {
	var sendLen uint32
	r, _, err := h.w.send.Call(
		h.h,
		uintptr(unsafe.Pointer(&pkt[0])),
		uintptr(len(pkt)),
		uintptr(unsafe.Pointer(&sendLen)),
		uintptr(unsafe.Pointer(addr)),
	)
	if r == 0 {
		return 0, err
	}
	return int(sendLen), nil
}

func (h *Handle) CalcChecksums(pkt []byte, addr *Address) {
	if len(pkt) == 0 {
		return
	}
	_, _, _ = h.w.helperChecksums.Call(
		uintptr(unsafe.Pointer(&pkt[0])),
		uintptr(len(pkt)),
		uintptr(unsafe.Pointer(addr)),
		0,
	)
}

func (h *Handle) Shutdown(how int) {
	if h == nil || h.h == 0 {
		return
	}
	_, _, _ = h.w.shutdown.Call(h.h, uintptr(how))
}

func (h *Handle) Close() error {
	if h == nil || h.h == 0 {
		return nil
	}
	r, _, err := h.w.close.Call(h.h)
	h.h = 0
	if r == 0 {
		return err
	}
	return nil
}
