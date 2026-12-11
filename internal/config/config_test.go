//go:build unix

package config

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// logRecorder is a slog handler that keeps every record, for asserting exact log lines.
type logRecorder struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler       { return r }
func (r *logRecorder) WithGroup(string) slog.Handler            { return r }

func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, rec.Clone())
	return nil
}

func (r *logRecorder) logger() *slog.Logger { return slog.New(r) }

// lines returns the attributes of every record with msg, as "k=v k=v", in order.
func (r *logRecorder) lines(msg string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, rec := range r.recs {
		if rec.Message == msg {
			out = append(out, attrLine(rec))
		}
	}
	return out
}

func attrLine(rec slog.Record) string {
	var parts []string
	rec.Attrs(func(a slog.Attr) bool {
		parts = append(parts, a.Key+"="+a.Value.String())
		return true
	})
	return strings.Join(parts, " ")
}

// fileAt returns a File reading p, and its log.
func fileAt(p string) (*File, *logRecorder) {
	rec := &logRecorder{}
	return NewFile(func() (string, error) { return p, nil }, rec.logger()), rec
}

func write(t *testing.T, p, body string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkLoad(t *testing.T, f *File, want Settings, wantInvalid bool) {
	t.Helper()
	got, invalid := f.Load()
	if got != want || invalid != wantInvalid {
		t.Fatalf("Load() = %+v, invalid %v; want %+v, invalid %v", got, invalid, want, wantInvalid)
	}
}

func TestAbsentIsNoCap(t *testing.T) {
	dir := t.TempDir()
	f, _ := fileAt(filepath.Join(dir, "config.toml"))
	checkLoad(t, f, Settings{}, false)

	link := filepath.Join(dir, "link.toml")
	if err := os.Symlink(filepath.Join(dir, "missing.toml"), link); err != nil {
		t.Fatal(err)
	}
	f, _ = fileAt(link)
	checkLoad(t, f, Settings{}, false)
}

// parse takes [jobs] max, a whole number of at least 1, and [docker] vms, from 1 to
// MaxDockerVMs, and ignores other tables. Any other key under either table, either table in
// another case, and any other value are invalid.
func TestParse(t *testing.T) {
	valid := map[string]Settings{
		"":                                    {},
		"[other]\nx = 1\n":                    {},
		"[Other]\nmax = 1\n":                  {},
		"[jobs]\n":                            {},
		"[docker]\n":                          {},
		"[jobs]\nmax = 3\n":                   {JobsMax: 3},
		"[other]\nx = 1\n\n[jobs]\nmax = 4\n": {JobsMax: 4},
	}
	for n := 1; n <= MaxDockerVMs; n++ {
		valid[fmt.Sprintf("[jobs]\nmax = 5\n\n[docker]\nvms = %d\n", n)] = Settings{JobsMax: 5, DockerVMs: n}
	}
	for body, want := range valid {
		if got, err := parse([]byte(body)); got != want || err != nil {
			t.Errorf("%q: %+v, %v; want %+v", body, got, err, want)
		}
	}
	for _, body := range []string{
		"[jobs]\nmax = 0\n",
		"[jobs]\nmax = -2\n",
		"[jobs]\nmax = 2.5\n",
		"[jobs]\nmax = 4.0\n",
		"[jobs]\nmax = \"4\"\n",
		"[jobs]\nmax = 04\n",
		"[jobs]\nmax = true\n",
		"[jobs]\nmax = 99999999999999999999\n",
		"[jobs]\nmax = 4\nmin = 1\n",
		"[jobs]\nMax = 4\n",
		"not toml\n",
		"[Jobs]\nmax = 4\n",
		"[jobs]\nmax = 4\n[JOBS]\nmax = 7\n",
		"Jobs.max = 4\n",
		"[docker]\nvms = 0\n",
		"[docker]\nvms = -1\n",
		"[docker]\nvms = 5\n",
		"[docker]\nvms = 1.5\n",
		"[docker]\nvms = \"2\"\n",
		"[docker]\nvms = 2\nmax = 1\n",
		"[docker]\nVMs = 2\n",
		"[Docker]\nvms = 2\n",
		"Docker.vms = 2\n",
		"[docker]\nvms = 2\n[jobs]\nvms = 2\n",
	} {
		if got, err := parse([]byte(body)); err == nil {
			t.Errorf("%q: %+v, nil; want an error", body, got)
		}
	}
}

func TestBadKinds(t *testing.T) {
	dir := t.TempDir()

	t.Run("directory", func(t *testing.T) {
		p := filepath.Join(dir, "a directory")
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		f, _ := fileAt(p)
		checkLoad(t, f, Settings{}, true)
	})

	t.Run("fifo", func(t *testing.T) {
		p := filepath.Join(dir, "fifo")
		if err := unix.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
		f, _ := fileAt(p)
		done := make(chan struct{})
		var got Settings
		var invalid bool
		go func() {
			got, invalid = f.Load()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("Load on a FIFO did not return within 1 s")
		}
		if got != (Settings{}) || !invalid {
			t.Fatalf("FIFO: Load() = %+v, invalid %v; want no cap, invalid", got, invalid)
		}
	})

	t.Run("mode 000", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode 000 file")
		}
		p := filepath.Join(dir, "unreadable.toml")
		write(t, p, "[jobs]\nmax = 3\n")
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		f, _ := fileAt(p)
		checkLoad(t, f, Settings{}, true)
	})

	t.Run("larger than 64 KiB", func(t *testing.T) {
		p := filepath.Join(dir, "large.toml")
		body := "[jobs]\nmax = 3\n" + strings.Repeat("# padding padding padding padding\n", 2000)
		if len(body) <= 64<<10 {
			t.Fatalf("padded body is %d bytes, not past 64 KiB", len(body))
		}
		write(t, p, body)
		f, _ := fileAt(p)
		checkLoad(t, f, Settings{}, true)
	})
}

func TestLastValidKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	f, rec := fileAt(p)
	invalidLines := func() int { return len(rec.lines("config invalid; keeping the last valid settings")) }

	write(t, p, "[jobs]\nmax = 3\n")
	checkLoad(t, f, Settings{JobsMax: 3}, false)

	write(t, p, "not toml\n")
	checkLoad(t, f, Settings{JobsMax: 3}, true)
	if n := invalidLines(); n != 1 {
		t.Fatalf("after the first invalid read: %d invalid lines, want 1", n)
	}
	checkLoad(t, f, Settings{JobsMax: 3}, true)
	if n := invalidLines(); n != 1 {
		t.Fatalf("after the same invalid read again: %d invalid lines, want 1", n)
	}

	write(t, p, "[jobs]\nmax = 0\n")
	checkLoad(t, f, Settings{JobsMax: 3}, true)
	if n := invalidLines(); n != 2 {
		t.Fatalf("after another invalid text: %d invalid lines, want 2", n)
	}

	write(t, p, "[jobs]\nmax = 5\n")
	checkLoad(t, f, Settings{JobsMax: 5}, false)

	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	checkLoad(t, f, Settings{}, false)

	write(t, p, "not toml\n")
	checkLoad(t, f, Settings{}, true)
	if n := invalidLines(); n != 3 {
		t.Fatalf("after a recurrence: %d invalid lines, want 3", n)
	}
}

func TestPathLogged(t *testing.T) {
	dir := t.TempDir()
	p1, p2 := filepath.Join(dir, "one.toml"), filepath.Join(dir, "two.toml")
	paths := []string{p1, p1, p2}
	i := 0
	rec := &logRecorder{}
	f := NewFile(func() (string, error) {
		p := paths[i]
		i++
		return p, nil
	}, rec.logger())
	for range paths {
		f.Load()
	}
	got := rec.lines("config file")
	want := []string{"path=" + p1, "path=" + p2}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("config file lines = %q, want %q", got, want)
	}
}
