package osutil

import (
	"net"
	"os"
	"runtime"
	"testing"
)

func TestListenerOwner(t *testing.T) {
	want := map[bool]Ownership{true: Owned, false: NotOwned}
	if runtime.GOOS != "linux" {
		want = map[bool]Ownership{true: Unconfirmed, false: Unconfirmed}
	}
	for _, address := range []string{"127.0.0.1:0", "[::1]:0", "0.0.0.0:0"} {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			t.Logf("skipping %s: %v", address, err)
			continue
		}
		port := listener.Addr().(*net.TCPAddr).Port
		if got := ListenerOwner(os.Getpid(), port); got != want[true] {
			t.Errorf("%s: our own listener gives %v", address, got)
		}
		if got := ListenerOwner(os.Getppid(), port); got != want[false] && got != Unconfirmed {
			t.Errorf("%s: another process gives %v", address, got)
		}
		listener.Close()
		if got := ListenerOwner(os.Getpid(), port); got != want[false] {
			t.Errorf("%s: a closed listener gives %v", address, got)
		}
	}
}
