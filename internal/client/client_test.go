package client

import (
	"slices"
	"testing"

	"github.com/juev/go-cache-lru/internal/config"
)

// Without the ID the daemon would miss an edit of the configuration file
// made while it starts.
func TestDaemonGetsFilesID(t *testing.T) {
	t.Setenv(config.EnvFilesID, "")
	cmd := daemonCommand("go-cache-lru", config.Config{FilesID: "abc"})
	if !slices.Contains(cmd.Environ(), config.EnvFilesID+"=abc") {
		t.Error("the daemon does not get the ID of the configuration files")
	}
}
