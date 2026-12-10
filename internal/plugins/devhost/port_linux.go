//go:build linux

package devhost

import (
	"io"
	"net"
	"time"
)

// reserve leaves the listener's port in TIME_WAIT for 60 seconds: it connects
// to itself, and the accepted side closes first. Until then the kernel hands
// the port to no other listen on port 0 and no outgoing connection, while a
// listener with SO_REUSEADDR (Go's net.Listen, Python's http.server and most
// servers on Unix) can still bind it. This only reduces collisions for legacy
// plugins. If the handshake fails, the port is unreserved.
func reserve(l *net.TCPListener) {
	// Bound the loopback handshake.
	deadline := time.Now().Add(time.Second)
	_ = l.SetDeadline(deadline)
	conn, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
	if err != nil {
		return
	}
	client := conn.(*net.TCPConn)
	defer client.Close()
	_ = client.SetDeadline(deadline)
	server, err := l.AcceptTCP()
	if err != nil {
		return
	}
	defer server.Close()
	// A connection from another process cannot reserve this port for us.
	if server.RemoteAddr().String() != client.LocalAddr().String() {
		return
	}
	_ = server.SetDeadline(deadline)
	// The server sends the first FIN so its port enters TIME_WAIT. Read EOF
	// on both ends to observe the handshake before dropping the listener.
	if server.CloseWrite() != nil {
		return
	}
	if _, err := io.Copy(io.Discard, client); err != nil {
		return
	}
	if client.CloseWrite() != nil {
		return
	}
	_, _ = io.Copy(io.Discard, server)
}
