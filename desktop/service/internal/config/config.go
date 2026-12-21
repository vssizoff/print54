package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

type Paths struct {
	DataDir    string
	ConfigPath string
	FilesDir   string
	DBPath     string
	SocketPath string
}

func DefaultPaths() Paths {
	dataDir := os.Getenv("PRINT54_DATA_DIR")
	if dataDir == "" {
		if runtime.GOOS == "windows" {
			programData := os.Getenv("ProgramData")
			if programData == "" {
				programData = `C:\ProgramData`
			}
			dataDir = filepath.Join(programData, "Print54")
		} else {
			if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
				dataDir = filepath.Join(xdg, "print54")
			} else if home, err := os.UserHomeDir(); err == nil {
				dataDir = filepath.Join(home, ".local", "share", "print54")
			} else {
				dataDir = "/var/lib/print54"
			}
		}
	}
	socket := os.Getenv("PRINT54_SOCKET")
	if socket == "" {
		if runtime.GOOS == "windows" {
			socket = `\\.\pipe\print54-service`
		} else if _, err := os.Stat("/run/print54"); err == nil {
			socket = "/run/print54/printservice.sock"
		} else if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
			socket = filepath.Join(xdg, "print54", "printservice.sock")
		} else {
			socket = "/tmp/print54.sock"
		}
	}
	return Paths{
		DataDir:    dataDir,
		ConfigPath: filepath.Join(dataDir, "agent.json"),
		FilesDir:   filepath.Join(dataDir, "files"),
		DBPath:     filepath.Join(dataDir, "queue.db"),
		SocketPath: socket,
	}
}

// Config is persisted locally with 0600 permissions. The device credential is
// never exposed to the desktop GUI; only the service reads it.
type Config struct {
	ServerURL   string `json:"server_url"`
	PCID        string `json:"pc_id"`
	Credential  string `json:"credential"`
	Hostname    string `json:"hostname,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return Config{}, err
	}
	return c, nil
}

func Save(path string, c Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c Config) Enrolled() bool {
	return c.ServerURL != "" && c.PCID != "" && c.Credential != ""
}

func (c Config) Normalized() Config {
	out := c
	for len(out.ServerURL) > 0 && out.ServerURL[len(out.ServerURL)-1] == '/' {
		out.ServerURL = out.ServerURL[:len(out.ServerURL)-1]
	}
	return out
}
