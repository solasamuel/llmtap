package probe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/solasamuel/llmtap/internal/statedir"
)

// hashCacheFile holds the hashes of model files, in the state directory.
const hashCacheFile = "model-hashes.json"

// cacheKey stands for a file as it was when it was hashed: its path, size
// and modification time. It is itself a hash, so the cache file never
// holds a path.
func cacheKey(path string, info os.FileInfo) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%d", path, info.Size(), info.ModTime().UnixNano()))
	return hex.EncodeToString(sum[:])
}

// HashFile returns the SHA-256 of the file at path, in hex. The result is
// cached in stateDir under the file's path, size and modification time,
// so a model of several gigabytes is read once.
func HashFile(stateDir, path string) (string, error) {
	if path == "" {
		return "", errors.New("no model file")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("the model file is not a regular file")
	}
	key := cacheKey(abs, info)
	cachePath := filepath.Join(stateDir, hashCacheFile)
	cache := map[string]string{}
	if data, err := os.ReadFile(cachePath); err == nil {
		_ = json.Unmarshal(data, &cache) // a damaged cache is rebuilt
	}
	if sum, ok := cache[key]; ok && len(sum) == hex.EncodedLen(sha256.Size) {
		return sum, nil
	}

	f, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))

	// The cache is a convenience: failing to write it costs a second
	// reading of the file, not the hash.
	if stateDir != "" && statedir.Ensure(stateDir) == nil {
		cache[key] = sum
		if data, err := json.Marshal(cache); err == nil {
			tmp := cachePath + ".tmp"
			if os.WriteFile(tmp, data, 0o600) == nil {
				_ = os.Rename(tmp, cachePath)
			}
		}
	}
	return sum, nil
}
