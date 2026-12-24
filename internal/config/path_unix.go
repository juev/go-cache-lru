//go:build !windows

package config

import (
	"os"
	"path/filepath"
)

// systemPath is the configuration file for all users.
var systemPath = "/etc/" + fileName

// userPath returns the user's configuration file. It follows the XDG
// specification on macOS too, where command line tools keep their
// configuration in ~/.config rather than in ~/Library.
func userPath() string {
	// The specification says to ignore a relative path.
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, fileName)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", fileName)
}
