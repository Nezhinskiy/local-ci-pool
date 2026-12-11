//go:build unix

// Package config reads the pool's settings file, config.toml (DefaultPath). The pool writes no
// configuration: the file is the owner's, and the pool reads it again on every Load, so an edit
// takes effect without a restart.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"sync"
	"syscall"

	"github.com/BurntSushi/toml"
)

// maxSize bounds the settings file: a larger one is invalid.
const maxSize = 64 << 10

// MaxDockerVMs bounds [docker] vms: each docker VM has its own CPUs, memory and disk.
const MaxDockerVMs = 4

// Settings is what the settings file says.
type Settings struct {
	// JobsMax is [jobs] max: the most pool jobs, container jobs and docker VMs together, that run
	// on the machine at once. 0: no cap beyond the slots.
	JobsMax int
	// DockerVMs is [docker] vms: the most docker-class VMs, base builds included, that run on the
	// machine at once, from 1 to MaxDockerVMs. 0: not set, which is 1.
	DockerVMs int
}

// File reads the settings file on every Load (no cache) and keeps the last valid settings.
type File struct {
	path func() (string, error)
	log  *slog.Logger

	mu         sync.Mutex
	last       Settings // the settings in force: the last valid read, the zero Settings when there is none
	lastPath   string   // the path last logged, "" before the first
	lastLogged string   // the error text last logged as invalid, "" when none
}

// NewFile returns a File at the path that path resolves on every Load; nil is DefaultPath.
func NewFile(path func() (string, error), log *slog.Logger) *File {
	if path == nil {
		path = DefaultPath
	}
	return &File{path: path, log: log}
}

// Load returns the settings in force and whether the last read was invalid. An absent file is the
// zero Settings and forgets the last valid ones; an invalid one keeps them. Each new path and each
// new invalid text are logged once.
func (f *File) Load() (s Settings, invalid bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.path()
	if err == nil {
		if p != f.lastPath {
			f.lastPath = p
			f.log.Info("config file", slog.String("path", p))
		}
		var present bool
		if s, present, err = read(p); err == nil {
			f.lastLogged = ""
			if !present {
				s = Settings{}
			}
			f.last = s
			return s, false
		}
	}
	if msg := err.Error(); msg != f.lastLogged {
		f.lastLogged = msg
		f.log.Warn("config invalid; keeping the last valid settings", slog.String("error", msg))
	}
	return f.last, true
}

// read reads and checks the file at p. An absent file, a dangling symlink included, is not
// present and not an error.
func read(p string) (s Settings, present bool, err error) {
	// O_NONBLOCK: a FIFO at the path is opened at once and refused below, never waited on.
	fh, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return Settings{}, false, nil
	}
	if err != nil {
		return Settings{}, false, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return Settings{}, false, err
	}
	if !fi.Mode().IsRegular() {
		return Settings{}, false, fmt.Errorf("%s is not a regular file", p)
	}
	data, err := io.ReadAll(io.LimitReader(fh, maxSize+1))
	if err != nil {
		return Settings{}, false, err
	}
	if len(data) > maxSize {
		return Settings{}, false, fmt.Errorf("%s is larger than %d bytes", p, maxSize)
	}
	s, err = parse(data)
	return s, true, err
}

// parse checks the [jobs] table, only the key max, a whole number of at least 1, and the [docker]
// table, only the key vms, from 1 to MaxDockerVMs; names are case-sensitive. Other tables are
// ignored, and a table named jobs or docker in another case is refused.
func parse(data []byte) (Settings, error) {
	var doc struct {
		Jobs *struct {
			Max *int `toml:"max"`
		} `toml:"jobs"`
		Docker *struct {
			VMs *int `toml:"vms"`
		} `toml:"docker"`
	}
	known := map[string]string{"jobs": "max", "docker": "vms"}
	md, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&doc)
	if err != nil {
		return Settings{}, err
	}
	var s Settings
	// The decoder matches table and key names to fields case-insensitively and reports nothing
	// undecoded for a miscased one, so the names are checked here: a table that is [jobs] or
	// [docker] but for its case, and any name under one but its key, are refused.
	for _, k := range md.Keys() {
		if len(k) == 0 {
			continue
		}
		for _, table := range []string{"jobs", "docker"} {
			if k[0] != table && strings.EqualFold(k[0], table) {
				return Settings{}, fmt.Errorf("unknown table %q: the table is [%s]", k[0], table)
			}
		}
		key, ok := known[k[0]]
		if len(k) < 2 || !ok {
			continue
		}
		if len(k) != 2 || k[1] != key {
			return Settings{}, fmt.Errorf("unknown key %q in [%s]: want %s", k.String(), k[0], key)
		}
	}
	if doc.Jobs != nil && doc.Jobs.Max != nil {
		if *doc.Jobs.Max < 1 {
			return Settings{}, fmt.Errorf("jobs.max = %d: want a whole number of at least 1", *doc.Jobs.Max)
		}
		s.JobsMax = *doc.Jobs.Max
	}
	if doc.Docker != nil && doc.Docker.VMs != nil {
		if n := *doc.Docker.VMs; n < 1 || n > MaxDockerVMs {
			return Settings{}, fmt.Errorf("docker.vms = %d: want a whole number from 1 to %d", n, MaxDockerVMs)
		}
		s.DockerVMs = *doc.Docker.VMs
	}
	return s, nil
}
