package main

import (
	"os"
	"path/filepath"
	"testing"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDockerHostPrefersDockerHost(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "docker.sock")
	touch(t, sock)
	if got := dockerHost(envOf(map[string]string{"DOCKER_HOST": "tcp://x:2375"}), []string{sock}); got != "tcp://x:2375" {
		t.Fatalf("got %q, want tcp://x:2375", got)
	}
}

func TestDockerHostKnownSockets(t *testing.T) {
	for _, tc := range []struct {
		name  string
		exist []int // indexes into the four candidate sockets
		want  int   // index of the expected one, -1 for none
	}{
		{"only the first", []int{0}, 0},
		{"only the second", []int{1}, 1},
		{"only the third", []int{2}, 2},
		{"only the fourth", []int{3}, 3},
		{"the first existing wins", []int{2, 3}, 2},
		{"none", nil, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			socks := []string{
				filepath.Join(home, "var-run", "docker.sock"),
				filepath.Join(home, ".docker", "run", "docker.sock"),
				filepath.Join(home, ".orbstack", "run", "docker.sock"),
				filepath.Join(home, ".colima", "default", "docker.sock"),
			}
			for _, i := range tc.exist {
				touch(t, socks[i])
			}
			want := ""
			if tc.want >= 0 {
				want = "unix://" + socks[tc.want]
			}
			if got := dockerHost(envOf(nil), socks); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
