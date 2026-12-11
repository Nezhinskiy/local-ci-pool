//go:build unix

package config

import (
	"os"
	"path/filepath"
)

// DefaultPath resolves the settings file's path from the process environment, on every
// call: $XDG_CONFIG_HOME/shuntman/config.toml when XDG_CONFIG_HOME is absolute, otherwise
// ~/.config/shuntman/config.toml.
func DefaultPath() (string, error) {
	return settingsPath(os.Getenv, os.UserHomeDir)
}

// settingsPath is DefaultPath over its sources; the home directory is asked for only when
// XDG_CONFIG_HOME is not absolute.
func settingsPath(getenv func(string) string, home func() (string, error)) (string, error) {
	base := getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		h, err := home()
		if err != nil {
			return "", err
		}
		base = filepath.Join(h, ".config")
	}
	return filepath.Join(base, "shuntman", "config.toml"), nil
}
