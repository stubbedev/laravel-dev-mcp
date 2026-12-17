package devconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// Cache keeps the result of Load per root and environment while none of the
// files Load would read, or refuse as misnamed, changes. Errors are not
// kept. Safe for concurrent use; the Config it returns MUST be treated as
// read-only.
type Cache struct {
	mu      sync.Mutex
	entries map[cacheKey]cacheEntry
}

type cacheKey struct {
	root    string
	envName string
}

type cacheEntry struct {
	stamps []fileStamp
	cfg    Config
	files  []string
}

type fileStamp struct {
	exists  bool
	modNano int64
	size    int64
}

// NewCache returns an empty Cache.
func NewCache() *Cache {
	return &Cache{mu: sync.Mutex{}, entries: map[cacheKey]cacheEntry{}}
}

// Load returns what Load(root, envName) returns, reusing the last result for
// root and envName while its files are unchanged.
func (c *Cache) Load(root, envName string) (Config, []string, error) {
	stamps, err := stampFiles(root, envName)
	if err != nil {
		return Config{}, nil, err
	}

	key := cacheKey{root: root, envName: envName}

	c.mu.Lock()
	entry, cached := c.entries[key]
	c.mu.Unlock()

	if cached && slices.Equal(entry.stamps, stamps) {
		return entry.cfg, slices.Clone(entry.files), nil
	}

	cfg, files, err := Load(root, envName)
	if err != nil {
		return Config{}, nil, err
	}

	c.mu.Lock()
	c.entries[key] = cacheEntry{stamps: stamps, cfg: cfg, files: slices.Clone(files)}
	c.mu.Unlock()

	return cfg, files, nil
}

func stampFiles(root, envName string) ([]fileStamp, error) {
	stems, err := fileStems(envName)
	if err != nil {
		return nil, err
	}

	exts := slices.Concat([]string{fileExt}, misnamedExts())
	stamps := make([]fileStamp, 0, len(stems)*len(exts))

	for _, stem := range stems {
		for _, ext := range exts {
			stamp, err := stampFile(filepath.Join(root, stem+ext))
			if err != nil {
				return nil, err
			}

			stamps = append(stamps, stamp)
		}
	}

	return stamps, nil
}

func stampFile(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileStamp{exists: false, modNano: 0, size: 0}, nil
	}

	if err != nil {
		return fileStamp{}, fmt.Errorf("stat %s: %w", path, err)
	}

	return fileStamp{exists: true, modNano: info.ModTime().UnixNano(), size: info.Size()}, nil
}
