//go:build windows

package usbip

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Who may talk to the USB/IP port. An imported adapter is raw HCI access as
// SYSTEM, so only usbip-win2 may connect. Its virtual host controller (a UDE
// kernel driver) connects through WSK, and kernel sockets are owned by the System
// process, PID 4.
//
// This is an assumption about usbip-win2: every refused connection is logged with
// its owner's PID. There is deliberately no switch to turn the check off: anyone
// able to create such a switch could take the adapter.

const (
	pidSystem = 4

	soExclusiveAddrUse  = ^4 // SO_EXCLUSIVEADDRUSE = ~SO_REUSEADDR (0xfffffffb)
	afINET              = 2
	tcpTableOwnerPIDAll = 5
	tcpRowOwnerPIDSize  = 24 // MIB_TCPROW_OWNER_PID: state, local addr/port, remote addr/port, pid
)

var (
	modiphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = modiphlpapi.NewProc("GetExtendedTcpTable")

	refusedLog = rateLog{every: time.Minute}
	lookupLog  = rateLog{every: 10 * time.Minute}
)

// admit decides whether an accepted connection may speak USB/IP. It returns the
// owner's PID (0 if unknown).
func admit(conn net.Conn) (uint32, bool) {
	pid, err := clientPID(conn)
	if err != nil {
		lookupLog.Printf("usbip: refusing %s: owner of the connection unknown: %v", conn.RemoteAddr(), err)
		return 0, false
	}
	if pid != pidSystem {
		refusedLog.Printf("usbip: refusing connection from %s: owned by PID %d, not System (%d)",
			conn.RemoteAddr(), pid, pidSystem)
		return pid, false
	}
	return pid, true
}

// clientPID finds the process that owns the client end of an accepted connection:
// the TCP table row whose local end is our remote end and vice versa.
func clientPID(conn net.Conn) (uint32, error) {
	ra, ok1 := conn.RemoteAddr().(*net.TCPAddr)
	la, ok2 := conn.LocalAddr().(*net.TCPAddr)
	if !ok1 || !ok2 {
		return 0, errors.New("not a TCP connection")
	}
	table, err := tcpTable()
	if err != nil {
		return 0, err
	}
	return findOwner(table, ra, la)
}

// tcpTable returns GetExtendedTcpTable(AF_INET, TCP_TABLE_OWNER_PID_ALL).
func tcpTable() ([]byte, error) {
	if err := procGetExtendedTcpTable.Find(); err != nil {
		return nil, err
	}
	size := uint32(4 + 64*tcpRowOwnerPIDSize)
	for range 5 {
		buf := make([]byte, size)
		r, _, _ := procGetExtendedTcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)),
			0, afINET, tcpTableOwnerPIDAll, 0)
		switch windows.Errno(r) {
		case 0:
			return buf[:min(int(size), len(buf))], nil
		case windows.ERROR_INSUFFICIENT_BUFFER:
			size += 16 * tcpRowOwnerPIDSize // connections come and go between calls
			if size > 64<<20 {
				return nil, errors.New("TCP table too large")
			}
		default:
			return nil, fmt.Errorf("GetExtendedTcpTable: %w", windows.Errno(r))
		}
	}
	return nil, errors.New("GetExtendedTcpTable: the table keeps growing")
}

// findOwner looks up the row local -> remote in a MIB_TCPTABLE_OWNER_PID.
// Addresses are in network order as stored; a port is the low 16 bits of its
// DWORD, in network order.
func findOwner(table []byte, local, remote *net.TCPAddr) (uint32, error) {
	l4, r4 := local.IP.To4(), remote.IP.To4()
	if l4 == nil || r4 == nil {
		return 0, errors.New("not an IPv4 connection")
	}
	if len(table) < 4 {
		return 0, errors.New("TCP table truncated")
	}
	n := int(binary.LittleEndian.Uint32(table))
	n = min(n, (len(table)-4)/tcpRowOwnerPIDSize)
	for i := range n {
		row := table[4+i*tcpRowOwnerPIDSize:][:tcpRowOwnerPIDSize]
		if net.IP(row[4:8]).Equal(l4) && int(binary.BigEndian.Uint16(row[8:])) == local.Port &&
			net.IP(row[12:16]).Equal(r4) && int(binary.BigEndian.Uint16(row[16:])) == remote.Port {
			return binary.LittleEndian.Uint32(row[20:]), nil
		}
	}
	return 0, fmt.Errorf("no TCP table entry for %s -> %s", local, remote)
}

// listenerPID finds the process listening on 127.0.0.1:port or 0.0.0.0:port.
func listenerPID(port int) (uint32, bool) {
	const stateListen = 2
	table, err := tcpTable()
	if err != nil || len(table) < 4 {
		return 0, false
	}
	n := min(int(binary.LittleEndian.Uint32(table)), (len(table)-4)/tcpRowOwnerPIDSize)
	for i := range n {
		row := table[4+i*tcpRowOwnerPIDSize:][:tcpRowOwnerPIDSize]
		if binary.LittleEndian.Uint32(row) == stateListen && int(binary.BigEndian.Uint16(row[8:])) == port {
			if ip := net.IP(row[4:8]); ip.IsLoopback() || ip.IsUnspecified() {
				return binary.LittleEndian.Uint32(row[20:]), true
			}
		}
	}
	return 0, false
}

// listen binds the port exclusively (SO_EXCLUSIVEADDRUSE): no other process can
// bind it alongside and take connections meant for the service.
func listen(addr string) (*net.TCPListener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, soExclusiveAddrUse, 1)
		}); err != nil {
			return err
		}
		if serr != nil {
			return fmt.Errorf("SO_EXCLUSIVEADDRUSE: %w", serr)
		}
		return nil
	}}
	ln, err := lc.Listen(context.Background(), "tcp4", addr)
	if err != nil {
		return nil, err
	}
	return ln.(*net.TCPListener), nil
}
