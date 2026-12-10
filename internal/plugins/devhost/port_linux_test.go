package devhost_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost/fakeplugin"
)

// TestAssignedPortStaysReservedForThePlugin pauses the child after exec and
// before it starts serving. A competing SO_REUSEADDR listener must get
// EADDRINUSE while the child is paused, and the child must serve on that port.
func TestAssignedPortStaysReservedForThePlugin(t *testing.T) {
	const gatedChild = "QUIVR_TEST_PORT_GATE"
	if gate := os.Getenv(gatedChild); gate != "" {
		conn, err := net.DialTimeout("tcp4", gate, 20*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, conn)
		conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(fakeplugin.EnvEnable, "1")
		fakeplugin.MaybeRun()
		t.Fatal("fake plugin returned without serving")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	gate, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	deadline, _ := ctx.Deadline()
	if err := gate.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	dir, _ := writePlugin(t)
	p, err := devhost.Start(devhost.Options{
		Dir: dir, Command: []string{os.Args[0], "-test.run=^TestAssignedPortStaysReservedForThePlugin$"},
		Manifest: filepath.Join(dir, plugins.ManifestFile), InheritListener: true,
		Env: []string{gatedChild + "=" + gate.Addr().String()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop(5 * time.Second)
	child, err := gate.Accept()
	if err != nil {
		t.Fatalf("wait for child on port %d: %v", p.Port, err)
	}
	defer child.Close()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(p.Port))
	if occupant, err := net.Listen("tcp4", addr); err == nil {
		defer occupant.Close()
		t.Errorf("competing SO_REUSEADDR listener took port %d before the plugin started serving", p.Port)
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("competing bind on port %d got %v, want EADDRINUSE", p.Port, err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.WaitHealthy(ctx); err != nil {
		t.Fatalf("plugin on port %d did not become healthy: %v", p.Port, err)
	}
}

// Legacy plugins rebind the port with SO_REUSEADDR. A plain bind must be
// refused while the kernel keeps the reservation.
func TestFreePortReservesPortForLegacyPlugin(t *testing.T) {
	port, err := devhost.FreePort("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	plain := net.ListenConfig{Control: func(_, _ string, conn syscall.RawConn) error {
		var sockErr error
		if err := conn.Control(func(fd uintptr) {
			sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 0)
		}); err != nil {
			return err
		}
		return sockErr
	}}
	other, err := plain.Listen(t.Context(), "tcp4", addr)
	if other != nil {
		_ = other.Close()
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("plain bind to %s: got %v, want EADDRINUSE", addr, err)
	}
	plugin, err := net.Listen("tcp4", addr)
	if err != nil {
		t.Fatalf("plugin bind to %s with SO_REUSEADDR: %v", addr, err)
	}
	defer plugin.Close()
}
