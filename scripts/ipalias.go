//go:build ignore

// ipalias adds an IPv4 address to a network interface via raw netlink
// (RTM_NEWADDR). Test fixture only: builds with the stdlib alone via
// `go build ipalias.go`. Usage: ipalias <dev> <ip/prefixlen>
package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	rtmNewAddr   = 20
	nlmFRequest  = 0x1
	nlmFAck      = 0x4
	nlmFExcl     = 0x200
	nlmFCreate   = 0x400
	rtaAddress   = 1
	rtaLocal     = 2
	rtScopeHost  = 254
	nlmsgError   = 2
	sizeofNlmsgh = 16
	sizeofIfaddr = 8
)

type nlmsghdr struct {
	Len   uint32
	Type  uint16
	Flags uint16
	Seq   uint32
	Pid   uint32
}

type ifaddrmsg struct {
	Family    uint8
	Prefixlen uint8
	Flags     uint8
	Scope     uint8
	Index     uint32
}

func align4(n int) int { return (n + 3) &^ 3 }

func putAttr(buf []byte, off int, typ uint16, data []byte) int {
	l := 4 + len(data)
	binary.LittleEndian.PutUint16(buf[off:], uint16(l))
	binary.LittleEndian.PutUint16(buf[off+2:], typ)
	copy(buf[off+4:], data)
	return off + align4(l)
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: ipalias <dev> <ip/prefixlen>")
		os.Exit(2)
	}
	dev, cidr := os.Args[1], os.Args[2]
	ipStr, pfxStr, ok := strings.Cut(cidr, "/")
	if !ok {
		fmt.Fprintln(os.Stderr, "want ip/prefixlen")
		os.Exit(2)
	}
	ip := net.ParseIP(ipStr).To4()
	if ip == nil {
		fmt.Fprintln(os.Stderr, "bad IPv4:", ipStr)
		os.Exit(2)
	}
	pfx, err := strconv.Atoi(pfxStr)
	if err != nil || pfx < 0 || pfx > 32 {
		fmt.Fprintln(os.Stderr, "bad prefixlen:", pfxStr)
		os.Exit(2)
	}
	idxBytes, err := os.ReadFile("/sys/class/net/" + dev + "/ifindex")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read ifindex:", err)
		os.Exit(1)
	}
	idx, err := strconv.Atoi(strings.TrimSpace(string(idxBytes)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "parse ifindex:", err)
		os.Exit(1)
	}

	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, syscall.NETLINK_ROUTE)
	if err != nil {
		fmt.Fprintln(os.Stderr, "socket:", err)
		os.Exit(1)
	}
	defer syscall.Close(fd)

	buf := make([]byte, sizeofNlmsgh+sizeofIfaddr+2*align4(4+4))
	hdr := (*nlmsghdr)(unsafe.Pointer(&buf[0]))
	hdr.Type = rtmNewAddr
	hdr.Flags = nlmFRequest | nlmFAck | nlmFCreate | nlmFExcl
	hdr.Seq = 1
	msgOff := sizeofNlmsgh
	ifa := (*ifaddrmsg)(unsafe.Pointer(&buf[msgOff]))
	ifa.Family = syscall.AF_INET
	ifa.Prefixlen = uint8(pfx)
	ifa.Scope = rtScopeHost
	ifa.Index = uint32(idx)
	off := msgOff + sizeofIfaddr
	off = putAttr(buf, off, rtaAddress, ip)
	off = putAttr(buf, off, rtaLocal, ip)
	hdr.Len = uint32(off)

	sa := &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}
	if err := syscall.Sendto(fd, buf[:off], 0, sa); err != nil {
		fmt.Fprintln(os.Stderr, "sendto:", err)
		os.Exit(1)
	}
	resp := make([]byte, 4096)
	n, _, err := syscall.Recvfrom(fd, resp, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "recvfrom:", err)
		os.Exit(1)
	}
	if n < sizeofNlmsgh {
		fmt.Fprintln(os.Stderr, "short response:", n)
		os.Exit(1)
	}
	rhdr := (*nlmsghdr)(unsafe.Pointer(&resp[0]))
	if rhdr.Type == nlmsgError {
		errno := int32(binary.LittleEndian.Uint32(resp[sizeofNlmsgh:]))
		if errno != 0 {
			fmt.Fprintln(os.Stderr, "netlink error:", syscall.Errno(-errno))
			os.Exit(1)
		}
	}
	fmt.Printf("added %s to %s (index %d)\n", cidr, dev, idx)
}
