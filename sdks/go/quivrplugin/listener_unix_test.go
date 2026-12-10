//go:build unix

package quivrplugin

import (
	"net"
	"os"
	"strconv"
	"syscall"
	"testing"
)

func TestListenFromEnvConsumesInheritedDescriptor(t *testing.T) {
	for _, value := range []string{"not-a-descriptor", "-1", "2"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(EnvListenFD, value)
			if listener, err := listenFromEnv(); err == nil {
				listener.Close()
				t.Fatalf("accepted invalid %s=%q", EnvListenFD, value)
			}
			if _, present := os.LookupEnv(EnvListenFD); present {
				t.Fatalf("%s still set after descriptor rejection", EnvListenFD)
			}
		})
	}

	bound, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer bound.Close()
	file, err := bound.File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	// Give the SDK an independently owned descriptor, as exec does.
	inherited, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvListenFD, strconv.Itoa(inherited))
	listener, err := listenFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if got, want := listener.Addr().String(), bound.Addr().String(); got != want {
		t.Fatalf("serving on %s, want inherited address %s", got, want)
	}
	if _, present := os.LookupEnv(EnvListenFD); present {
		t.Fatalf("%s still set after descriptor adoption", EnvListenFD)
	}
}
