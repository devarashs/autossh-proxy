package tunnel

import (
	"errors"
	"io/fs"
	"os"
	"strings"
)

// maxLogSize is when a log file is set aside. One older file is kept.
const maxLogSize = 1 << 20

// rotatingFile is a log file with a limited size. slog calls Write for one
// record at a time.
type rotatingFile struct {
	path string
	file *os.File
	size int64
}

func (f *rotatingFile) Write(data []byte) (int, error) {
	if f.file != nil && f.size+int64(len(data)) > maxLogSize {
		f.file.Close()
		f.file = nil
		if err := os.Rename(f.path, f.path+".1"); err != nil {
			return 0, err
		}
	}
	if f.file == nil {
		file, err := os.OpenFile(f.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return 0, err
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return 0, err
		}
		f.file, f.size = file, info.Size()
	}
	n, err := f.file.Write(data)
	f.size += int64(n)
	return n, err
}

func (f *rotatingFile) Close() error {
	if f.file == nil {
		return nil
	}
	return f.file.Close()
}

// LogLines returns up to count of the latest log lines of a profile.
func (r Runtime) LogLines(name string, count int) ([]string, error) {
	var lines []string
	for _, path := range []string{r.LogPath(name) + ".1", r.LogPath(name)} {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if text := strings.TrimSuffix(string(data), "\n"); text != "" {
			lines = append(lines, strings.Split(text, "\n")...)
		}
	}
	return lines[max(0, len(lines)-count):], nil
}
