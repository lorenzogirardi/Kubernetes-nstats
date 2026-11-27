//go:build linux

package main

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

func htons(v uint16) uint16 { return v<<8 | v>>8 }

type capture struct{ fd int }

// openCapture opens an AF_PACKET raw socket on iface. Needs CAP_NET_RAW.
func openCapture(iface string) (*capture, error) {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, err
	}
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, int(htons(syscall.ETH_P_ALL)))
	if err != nil {
		return nil, fmt.Errorf("socket AF_PACKET (needs CAP_NET_RAW): %w", err)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: htons(syscall.ETH_P_ALL), Ifindex: ifi.Index}); err != nil {
		syscall.Close(fd)
		return nil, err
	}
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<20)
	// wake up every second so the read loop can notice shutdown
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Sec: 1})
	return &capture{fd: fd}, nil
}

// read returns the next frame; (nil, nil) on timeout.
func (c *capture) read(buf []byte) ([]byte, error) {
	n, _, err := syscall.Recvfrom(c.fd, buf, 0)
	if err != nil {
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
			return nil, nil
		}
		return nil, err
	}
	return buf[:n], nil
}

func (c *capture) close() { syscall.Close(c.fd) }
