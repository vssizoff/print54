//go:build !windows

package ipc

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func socketMode() os.FileMode {
	mode := os.FileMode(0o660)
	if raw := strings.TrimSpace(os.Getenv("PRINT54_SOCKET_MODE")); raw != "" {
		if v, err := strconv.ParseUint(raw, 8, 32); err == nil && v <= 0o777 {
			mode = os.FileMode(v)
		}
	}
	return mode
}

func listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("создать каталог сокета: %w", err)
	}
	if st, err := os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("путь IPC занят не сокетом: %s", path)
		}
		_ = os.Remove(path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(path, socketMode())
	return ln, nil
}

func cleanupListen(path string) {
	_ = os.Remove(path)
}
