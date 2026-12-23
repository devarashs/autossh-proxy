package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/devarashs/autossh-proxy/internal/osutil"
)

// fileVersion is raised when the format changes in a way that an older
// program would misread.
const fileVersion = 1

// ErrNotFound means that no profile has the requested name.
var ErrNotFound = errors.New("no such profile")

// Store keeps the profiles in one JSON file inside Dir.
type Store struct{ Dir string }

type storedFile struct {
	Version  int       `json:"version"`
	Profiles []Profile `json:"profiles"`
}

func (s Store) path() string { return filepath.Join(s.Dir, "profiles.json") }

// Load returns all profiles in the order they were added.
func (s Store) Load() ([]Profile, error) {
	data, err := os.ReadFile(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Unknown fields are refused: saving would silently drop them.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var file storedFile
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path(), err)
	}
	if file.Version != fileVersion {
		return nil, fmt.Errorf("%s has format version %d, but this program reads version %d", s.path(), file.Version, fileVersion)
	}
	seen := map[string]bool{}
	for _, p := range file.Profiles {
		if err := p.Validate(); err != nil {
			return nil, fmt.Errorf("%s: profile %q: %w", s.path(), p.Name, err)
		}
		if seen[p.Name] {
			return nil, fmt.Errorf("%s: profile %q appears twice", s.path(), p.Name)
		}
		seen[p.Name] = true
	}
	return file.Profiles, nil
}

// Get returns the profile with the given name.
func (s Store) Get(name string) (Profile, error) {
	profiles, err := s.Load()
	if err != nil {
		return Profile{}, err
	}
	if i := Index(profiles, name); i >= 0 {
		return profiles[i], nil
	}
	return Profile{}, fmt.Errorf("%w: %q", ErrNotFound, name)
}

// Update loads the profiles, lets change modify them, and saves the result.
// Two programs that update at the same time do so one after the other. If
// change returns an error, nothing is saved.
func (s Store) Update(change func([]Profile) ([]Profile, error)) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	unlock, err := osutil.Lock(filepath.Join(s.Dir, "profiles.lock"), true)
	if err != nil {
		return err
	}
	defer unlock()

	profiles, err := s.Load()
	if err != nil {
		return err
	}
	if profiles, err = change(profiles); err != nil {
		return err
	}
	for _, p := range profiles {
		if err := p.Validate(); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(storedFile{Version: fileVersion, Profiles: profiles}, "", "  ")
	if err != nil {
		return err
	}
	return osutil.WriteFileAtomic(s.path(), append(data, '\n'))
}

// Index returns the position of the named profile, or -1.
func Index(profiles []Profile, name string) int {
	return slices.IndexFunc(profiles, func(p Profile) bool { return p.Name == name })
}
