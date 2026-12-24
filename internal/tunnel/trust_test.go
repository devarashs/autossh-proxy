package tunnel

import (
	"io"
	"log/slog"
	"os"
	"slices"
	"testing"

	"github.com/devarashs/autossh-proxy/internal/fakessh"
	"github.com/devarashs/autossh-proxy/internal/profile"
)

func TestTrustReportsKeysThatNobodyConfirmed(t *testing.T) {
	fake := fakessh.Install(t)
	server := profile.Server{Host: "vps", Port: 22, User: "alice"}
	trust := func(terminal *os.File) (string, error) {
		return Trust(t.Context(), fake.Path, "/k", server, terminal, io.Discard)
	}

	fake.SetMode(fakessh.NewKey)
	if got, err := trust(nil); got != "SHA256:abc+/1" || err != nil {
		t.Errorf("without a terminal: %q, %v", got, err)
	}
	// ssh has asked the user.
	input, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if got, err := trust(input); got != "" || err != nil {
		t.Errorf("with a terminal: %q, %v", got, err)
	}
	calls := fake.Calls()
	if args := calls[len(calls)-1].Args; !slices.Contains(args, "StrictHostKeyChecking=ask") || slices.Contains(args, "BatchMode=yes") {
		t.Errorf("ssh cannot ask: %q", args)
	}

	fake.SetMode(fakessh.NewKeyLogin)
	if got, err := trust(nil); got != "SHA256:abc+/1" || err == nil {
		t.Errorf("with a refused login: %q, %v", got, err)
	}
}

func TestAForgedFingerprintIsNotShown(t *testing.T) {
	o := &sshOutput{log: slog.New(slog.DiscardHandler)}
	io.WriteString(o, "debug1: Server host key: ssh-ed25519 SHA256:forged\n"+
		"debug1: Server host key: ssh-ed25519 SHA256:real\nWarning: Permanently added 'x' (ED25519) to the list of known hosts.\n")
	if got := o.unconfirmedKey(); got != ambiguous {
		t.Errorf("the fingerprint is %q", got)
	}
}
