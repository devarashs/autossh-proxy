package profile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// key returns an absolute path as ExpandPath gives it on this system.
func key(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func sample(t *testing.T, name string) Profile {
	return Profile{Name: name, Listen: DefaultListen, Servers: []Server{
		{Host: "vps.example.com", Port: 2222, User: "alice", Identity: key(t, "/keys/id")},
	}}
}

func TestParseListen(t *testing.T) {
	valid := map[string]string{
		"1080":           "127.0.0.1:1080",
		"127.0.0.1:1080": "127.0.0.1:1080",
		"localhost:1080": "localhost:1080",
		"0.0.0.0:1080":   "0.0.0.0:1080",
		"[::1]:1080":     "[::1]:1080",
	}
	for text, want := range valid {
		if got, err := ParseListen(text); err != nil || got != want {
			t.Errorf("ParseListen(%q) = %q, %v; want %q", text, got, err, want)
		}
	}
	for _, text := range []string{"", "0", "70000", "abc", ":1080", "*:1080", "example.com:1080", "::1:1080", "-1", "[fe80::1%a b]:1080"} {
		if got, err := ParseListen(text); err == nil {
			t.Errorf("ParseListen(%q) = %q, want an error", text, got)
		}
	}
}

func TestIsLoopback(t *testing.T) {
	for listen, want := range map[string]bool{
		"127.0.0.1:1": true, "127.0.0.2:1": true, "[::1]:1": true, "localhost:1": true,
		"0.0.0.0:1": false, "[::]:1": false, "192.168.1.5:1": false,
	} {
		if got := IsLoopback(listen); got != want {
			t.Errorf("IsLoopback(%q) = %v", listen, got)
		}
	}
}

func TestOverlaps(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want bool
	}{
		{"127.0.0.1:1", "127.0.0.1:1", true}, {"localhost:1", "127.0.0.1:1", true}, {"0.0.0.0:1", "127.0.0.1:1", true},
		{"127.0.0.1:1", "127.0.0.1:2", false}, {"127.0.0.1:1", "192.0.2.1:1", false},
	} {
		if Overlaps(test.a, test.b) != test.want || Overlaps(test.b, test.a) != test.want {
			t.Errorf("Overlaps(%q, %q) should be %v", test.a, test.b, test.want)
		}
	}
}

func TestValidateRejectsValuesThatSSHWouldMisread(t *testing.T) {
	for _, host := range []string{"", "-oProxyCommand=x", "a b", "a;b", "$(x)", "user@host", "fe80::1%a\nb", "fe80::1%$(x)", "fe80::1%"} {
		if ValidateHost(host) == nil {
			t.Errorf("host %q was accepted", host)
		}
	}
	for _, host := range []string{"vps", "vps.example.com", "192.0.2.1", "2001:db8::1", "fe80::1%eth0"} {
		if err := ValidateHost(host); err != nil {
			t.Error(err)
		}
	}
	for _, user := range []string{"", "-l", "a b", "a;b", "$(x)", "a\n"} {
		if ValidateUser(user) == nil {
			t.Errorf("user %q was accepted", user)
		}
	}
	for _, user := range []string{"alice", "first.last", `DOMAIN\alice`, "alice@corp"} {
		if err := ValidateUser(user); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{"", "../x", ".hidden", "-x", "a b", "a/b", strings.Repeat("a", 33)} {
		if ValidateName(name) == nil {
			t.Errorf("name %q was accepted", name)
		}
	}
}

func TestExpandPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for path, want := range map[string]string{
		"":              "",
		"~/.ssh/id_rsa": filepath.Join(home, ".ssh", "id_rsa"),
		"/keys/~/id":    key(t, "/keys/~/id"),
		"id":            key(t, "id"),
	} {
		if got, err := ExpandPath(path); err != nil || got != want {
			t.Errorf("ExpandPath(%q) = %q, %v; want %q", path, got, err, want)
		}
	}
}

func TestStoreSavesTheFirstProfilePrivately(t *testing.T) {
	store := Store{Dir: filepath.Join(t.TempDir(), "new", "dir")}
	want := sample(t, "home")
	err := store.Update(func(p []Profile) ([]Profile, error) { return append(p, want), nil })
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Get("home")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Get = %+v, %v; want %+v", got, err, want)
	}
	if _, err := store.Get("other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(other) = %v, want ErrNotFound", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	for path, mode := range map[string]os.FileMode{store.Dir: 0o700, store.path(): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s has mode %o, want %o", path, info.Mode().Perm(), mode)
		}
	}
}

func TestStoreKeepsTheFileWhenAChangeFails(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	add := func(p Profile) error {
		return store.Update(func(all []Profile) ([]Profile, error) { return append(all, p), nil })
	}
	if err := add(sample(t, "home")); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(store.path())
	if err := add(Profile{Name: "bad name"}); err == nil {
		t.Fatal("an invalid profile was saved")
	}
	after, _ := os.ReadFile(store.path())
	if string(before) != string(after) {
		t.Fatal("the file changed")
	}
	entries, _ := os.ReadDir(store.Dir)
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Errorf("left behind %s", entry.Name())
		}
	}
}

func TestStoreUpdatesOneAfterTheOther(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("locking is not supported on Windows")
	}
	store := Store{Dir: t.TempDir()}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			p := sample(t, "p"+strings.Repeat("x", i))
			if err := store.Update(func(all []Profile) ([]Profile, error) { return append(all, p), nil }); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if profiles, err := store.Load(); err != nil || len(profiles) != 20 {
		t.Fatalf("saved %d profiles, %v; want 20", len(profiles), err)
	}
}

func TestStoreRefusesFilesItWouldDamage(t *testing.T) {
	for name, content := range map[string]string{
		"newer version": `{"version": 2, "profiles": []}`,
		"unknown field": `{"version": 1, "profiles": [], "extra": true}`,
		"broken":        `{`,
	} {
		store := Store{Dir: t.TempDir()}
		if err := os.WriteFile(store.path(), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(func(p []Profile) ([]Profile, error) { return p, nil }); err == nil {
			t.Errorf("%s: the file was overwritten", name)
		}
	}
}

func TestMergeLegacy(t *testing.T) {
	keyPath := key(t, "/home/a/.ssh/id_rsa")
	profile := func(name, listen, user, host string, port int, identity string) Profile {
		return Profile{Name: name, Listen: listen, Servers: []Server{{Host: host, Port: port, User: user, Identity: identity}}}
	}
	content := strings.Join([]string{
		"home:1080:alice:vps.example.com:22:/home/a/.ssh/id_rsa",
		"my server:1081:bob:192.0.2.7:2200:/home/a/my key\r",
		"v6:1082:bob:2001:db8::1:22:/home/a/.ssh/id_rsa",
		"work: eu:1083:bob:eu.example.com:22:/home/a/a:b",
		"",
		"home:1084:carol:other.example.com:22:/home/a/.ssh/id_rsa",
		"home:1080:alice:vps.example.com:22:/home/a/.ssh/id_rsa",
		"garbage",
		"bad:99999:alice:vps:22:/key",
	}, "\n")
	got, results := MergeLegacy(nil, content)
	want := []Profile{
		profile("home", "127.0.0.1:1080", "alice", "vps.example.com", 22, keyPath),
		profile("my-server", "127.0.0.1:1081", "bob", "192.0.2.7", 2200, key(t, "/home/a/my key")),
		profile("v6", "127.0.0.1:1082", "bob", "2001:db8::1", 22, keyPath),
		profile("work--eu", "127.0.0.1:1083", "bob", "eu.example.com", 22, key(t, "/home/a/a:b")),
		profile("home-2", "127.0.0.1:1084", "carol", "other.example.com", 22, keyPath),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("profiles:\n%+v\nwant:\n%+v", got, want)
	}
	for _, p := range got {
		if err := p.Validate(); err != nil {
			t.Error(err)
		}
	}
	var failed []int
	for _, r := range results {
		if r.Err != nil {
			failed = append(failed, r.Line)
		}
	}
	if !reflect.DeepEqual(failed, []int{8, 9}) {
		t.Errorf("failed lines %v, want 8 and 9", failed)
	}
	if !results[5].Existed {
		t.Errorf("the repeated line was not recognised: %+v", results[5])
	}

	again, results := MergeLegacy(got, content)
	if !reflect.DeepEqual(again, want) {
		t.Errorf("a second import changed the profiles: %+v", again)
	}
	for _, r := range results {
		if r.Err == nil && !r.Existed {
			t.Errorf("a second import added %+v", r)
		}
	}
}

func TestMergeLegacyRefusesToGuess(t *testing.T) {
	// The title could be "a" or "a:1:b:c:2:/d".
	profiles, results := MergeLegacy(nil, "a:1:b:c:2:/d:3:e:f:4:/g")
	if len(profiles) != 0 || len(results) != 1 || results[0].Err == nil {
		t.Fatalf("got %+v, %+v", profiles, results)
	}
}
