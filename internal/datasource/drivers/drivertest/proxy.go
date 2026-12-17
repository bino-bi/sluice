// SPDX-License-Identifier: AGPL-3.0-or-later

// Package drivertest holds helpers for the driver integration tests.
package drivertest

import (
	"io"
	"net"
	"sync"
	"testing"
)

// Proxy forwards local TCP connections to an upstream server. Stop cuts
// every connection, so a test can take a database down without stopping
// the server.
type Proxy struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

// StartProxy listens on a free local port and forwards to upstream
// (host:port). It stops when the test ends.
func StartProxy(t testing.TB, upstream string) *Proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{ln: ln}
	t.Cleanup(p.Stop)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", upstream)
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, up)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
			go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
		}
	}()
	return p
}

// Addr is the local host:port to connect to.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// Stop closes the listener and every open connection, so new and
// existing connections fail.
func (p *Proxy) Stop() {
	_ = p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}
