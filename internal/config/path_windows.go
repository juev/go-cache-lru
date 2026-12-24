package config

import (
	"os"
	"path/filepath"
)

// systemPath is the configuration file for all users; Windows has none.
var systemPath string

// userPath returns the user's configuration file in %AppData%.
func userPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, fileName)
}
