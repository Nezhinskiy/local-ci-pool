//go:build unix

package config

import (
	"errors"
	"testing"
)

func TestSettingsPath(t *testing.T) {
	noHome := func() (string, error) { return "", errors.New("no home") }
	home := func() (string, error) { return "/home/alpha", nil }
	for _, tc := range []struct {
		xdg  string
		home func() (string, error)
		want string // "" for an error
	}{
		{"/x", noHome, "/x/shuntman/config.toml"},
		{"", noHome, ""},
		{"rel", noHome, ""},
		{"", home, "/home/alpha/.config/shuntman/config.toml"},
		{"rel", home, "/home/alpha/.config/shuntman/config.toml"},
	} {
		getenv := func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return tc.xdg
			}
			return ""
		}
		got, err := settingsPath(getenv, tc.home)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("XDG_CONFIG_HOME=%q: %q, %v; want %q", tc.xdg, got, err, tc.want)
		}
	}
}
