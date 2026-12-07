package ops

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/core"
)

// ResealMasterKey atomically re-encrypts every sealed database value under newKeyHex
// (decrypting with currentKeyHex + any fallback oldKeysHex) and writes newKeyHex to keyPath ([SRV-027]).
func ResealMasterKey(ctx context.Context, store core.Store, keyPath string, newKeyHex string, oldKeysHex ...string) (int, error) {
	newKey, err := hex.DecodeString(strings.TrimSpace(newKeyHex))
	if err != nil {
		return 0, fmt.Errorf("decode new master key hex: %w", err)
	}
	newSealer, err := core.NewAESGCMSealer(newKey)
	if err != nil {
		return 0, fmt.Errorf("invalid new master key: %w", err)
	}

	rawCurrent, err := os.ReadFile(keyPath)
	if err != nil {
		return 0, fmt.Errorf("read current master key: %w", err)
	}
	curKey, err := hex.DecodeString(strings.TrimSpace(string(rawCurrent)))
	if err != nil {
		return 0, fmt.Errorf("decode current master key: %w", err)
	}
	oldKeys := make([][]byte, 0, len(oldKeysHex))
	for _, h := range oldKeysHex {
		if strings.TrimSpace(h) == "" {
			continue
		}
		k, err := hex.DecodeString(strings.TrimSpace(h))
		if err != nil {
			return 0, fmt.Errorf("decode old key: %w", err)
		}
		oldKeys = append(oldKeys, k)
	}
	oldSealer, err := core.NewMultiKeySealer(curKey, oldKeys...)
	if err != nil {
		return 0, err
	}

	count, err := store.ResealAll(ctx, oldSealer, newSealer)
	if err != nil {
		return 0, err
	}

	tmpPath := keyPath + ".new"
	if err := os.WriteFile(tmpPath, []byte(hex.EncodeToString(newKey)+"\n"), 0o600); err != nil {
		return count, fmt.Errorf("write new master key: %w", err)
	}
	if err := os.Rename(tmpPath, keyPath); err != nil {
		_ = os.Remove(tmpPath)
		return count, fmt.Errorf("replace master key: %w", err)
	}
	return count, nil
}
