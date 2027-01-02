//go:build !linux

package network

import "net"

func tuneControlSocket(net.Conn) {}
