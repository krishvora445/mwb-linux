//go:build linux

package network

import (
	"net"
	"syscall"
)

const (
	// DSCP EF (46 << 2 = 0xB8) maps to Wi-Fi WMM AC_VO (Voice / highest priority)
	// in Linux mac80211, letting tiny mouse/keyboard packets jump ahead of bulk
	// LAN file transfers (AC_BE) on shared Wi-Fi links.
	controlIPTOS = 0xB8

	// Highest socket priority available without CAP_NET_ADMIN (0..6).
	controlSocketPriority = 6

	// Cap unsent kernel TCP queue on the interactive control channel so stale
	// pointer moves don't pile up behind bulk traffic during Wi-Fi congestion.
	controlNotSentLowat = 16 * 1024

	tcpNotSentLowatOpt = 25 // TCP_NOTSENT_LOWAT on Linux
)

func tuneControlSocket(raw net.Conn) {
	sc, ok := raw.(syscall.Conn)
	if !ok {
		return
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_PRIORITY, controlSocketPriority)
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TOS, controlIPTOS)
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_TCLASS, controlIPTOS)
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpNotSentLowatOpt, controlNotSentLowat)
	})
}
