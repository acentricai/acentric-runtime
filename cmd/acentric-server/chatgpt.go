package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/acentricai/acentric-runtime/internal/providers/chatgpt"
)

// The server already holds the SQLite data directory lock. Never rotate a
// registration's host identity because an existing file could not be read.
func chatGPTHostID(dir string) (string, error) {
	path := filepath.Join(dir, "chatgpt-host-id")
	b, err := os.ReadFile(path)
	if err == nil {
		if !regexp.MustCompile(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).Match(b) {
			return "", fmt.Errorf("invalid ChatGPT host ID in %s", path)
		}
		return string(b), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	id := chatgpt.NewHostID()
	f, err := os.CreateTemp(dir, ".chatgpt-host-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(id)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	return id, os.Rename(f.Name(), path)
}
