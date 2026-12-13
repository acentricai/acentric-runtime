package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestChatGPTHostIdentity(t *testing.T) {
	dir := t.TempDir()
	first, err := chatGPTHostID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := chatGPTHostID(dir); err != nil || first != next {
		t.Fatalf("host identity changed on restart: %v", err)
	}
	if other, err := chatGPTHostID(t.TempDir()); err != nil || first == other {
		t.Fatalf("separate installations need distinct identities: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chatgpt-host-id"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := chatGPTHostID(dir); err == nil {
		t.Fatal("silently replaced corrupt identity")
	}
}
