//go:build !linux

package net

import (
	"errors"
	"syscall"
)

func reuseUDPPort(_, _ string, _ syscall.RawConn) error {
	return errors.New("golem/net: multiple WebTransport sockets require Linux")
}
