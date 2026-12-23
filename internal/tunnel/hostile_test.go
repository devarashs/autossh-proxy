package tunnel

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

// A server can make ssh print any text, for example as its login banner.
func TestServerTextIsNeverPartOfACommand(t *testing.T) {
	explain := func(output string) string {
		o := &sshOutput{log: slog.New(slog.DiscardHandler)}
		io.WriteString(o, output)
		kind, reason := o.explain(nil, "127.0.0.1:1080")
		if kind != failureServerKey {
			t.Errorf("output %q gives kind %d", output, kind)
		}
		return reason
	}
	const end = " has changed and you have requested strict checking.\r\nHost key verification failed.\r\n"
	for _, name := range []string{"x';echo${IFS}INJECTED;'", "x`id`", "$(id)", "x\u202ey"} {
		if got := explain("Offending ED25519 key in /k:1\r\nHost key for " + name + end); strings.Contains(got, "ssh-keygen") || strings.Contains(got, name) {
			t.Errorf("the name %q leads to the advice %q", name, got)
		}
	}
	got := explain("Offending ED25519 key in /a'; echo INJECTED; ':1\r\nHost key for [vps]:22" + end)
	if want := `-f '/a'\''; echo INJECTED; '\''' -R '[vps]:22'`; !strings.HasSuffix(got, want) {
		t.Errorf("the path is not quoted: %q", got)
	}
}

func TestNoCommandWithAJumpHost(t *testing.T) {
	o := &sshOutput{log: slog.New(slog.DiscardHandler)}
	io.WriteString(o, "Offending ED25519 key in /x' ; echo INJECTED ; ':1\r\n"+
		"Host key for y has changed and you have requested strict checking.\r\n"+
		"Host key verification failed.\r\nConnection closed by UNKNOWN port 65535\r\n")
	kind, reason := o.explain(nil, "127.0.0.1:1080")
	if kind != failureServerKey || strings.Contains(reason, "ssh-keygen") || strings.Contains(reason, "INJECTED") {
		t.Errorf("a jump host's banner leads to kind %d, %q", kind, reason)
	}
}

func TestPrintableRemovesWhatSteersATerminal(t *testing.T) {
	for _, r := range printable("a\x1b]0;t\x07\x9b2J\u009b\u202e\u200b\u2028\r\nb é 漢") {
		if r != ' ' && r != '\ufffd' && !strings.ContainsRune("ab]0;t2Jé漢", r) {
			t.Errorf("%U is left", r)
		}
	}
}
