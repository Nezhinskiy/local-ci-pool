package main

import (
	"os"
	"path/filepath"
)

// dockerHost returns the host the pool talks to Docker at, or "" to leave the
// choice to the client's default: DOCKER_HOST, then the first of sockets that
// exists. Under launchd DOCKER_HOST is unset and /var/run/docker.sock may not
// be linked.
func dockerHost(getenv func(string) string, sockets []string) string {
	if h := getenv("DOCKER_HOST"); h != "" {
		return h
	}
	for _, s := range sockets {
		if _, err := os.Stat(s); err == nil {
			return "unix://" + s
		}
	}
	return ""
}

// knownSockets are the places a Docker Engine socket is usually found, in the
// order dockerHost tries them: the system link, then Docker Desktop, OrbStack
// and Colima under the home directory.
func knownSockets(home string) []string {
	return []string{
		"/var/run/docker.sock",
		filepath.Join(home, ".docker", "run", "docker.sock"),
		filepath.Join(home, ".orbstack", "run", "docker.sock"),
		filepath.Join(home, ".colima", "default", "docker.sock"),
	}
}
