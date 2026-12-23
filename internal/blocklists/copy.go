package blocklists

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/wire"
)

const (
	copySuffix      = ".list"
	temporarySuffix = ".tmp"
)

// version describes one version of a list. It is the first line of the file that
// holds the copy, so that the two cannot be of different versions.
type version struct {
	URL          string    `json:"url"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	SHA256       string    `json:"sha256"`
	DomainCount  int       `json:"domains"`
	SkippedLines int       `json:"skipped_lines"`
	DownloadedAt time.Time `json:"downloaded_at"`
}

// listCopy is the last good copy of a list. It is never changed, only replaced.
type listCopy struct {
	version
	domains filtering.Domains
}

func (k *Keeper) fileOf(id string) string { return filepath.Join(k.dir, id+copySuffix) }

// save replaces the file at once, so that a crash leaves either the last
// good copy or the new one.
func (k *Keeper) save(id string, c *listCopy) (err error) {
	file, err := os.CreateTemp(k.dir, "*"+temporarySuffix)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	to := bufio.NewWriter(file)
	if err := json.NewEncoder(to).Encode(c.version); err != nil {
		return err
	}
	for name := range c.domains {
		to.WriteString(string(name))
		to.WriteByte('\n')
	}
	if err := errors.Join(to.Flush(), file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), k.fileOf(id))
}

// load returns nil if there is no last good copy.
func (k *Keeper) load(id string) (*listCopy, error) {
	content, err := os.ReadFile(k.fileOf(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	first, rest, _ := strings.Cut(string(content), "\n")
	var c listCopy
	if err := json.Unmarshal([]byte(first), &c.version); err != nil {
		return nil, fmt.Errorf("its first line cannot be read: %w", err)
	}
	c.domains = filtering.Domains{}
	for line := range strings.Lines(rest) {
		name, whole := strings.CutSuffix(line, "\n")
		if !whole {
			return nil, errors.New("its last line is cut off")
		}
		c.domains[wire.Name(name)] = true
	}
	if len(c.domains) == 0 || len(c.domains) != c.DomainCount {
		return nil, fmt.Errorf("it has %d domains, not %d", len(c.domains), c.DomainCount)
	}
	return &c, nil
}

// removeOthers deletes the copies of lists that are not subscribed to any more.
func (k *Keeper) removeOthers(isSubscribed func(id string) bool) error {
	return k.removeFiles(copySuffix, func(id string) bool { return !isSubscribed(id) })
}

func (k *Keeper) removeFiles(suffix string, unwanted func(name string) bool) error {
	files, err := os.ReadDir(k.dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if name, ok := strings.CutSuffix(file.Name(), suffix); ok && unwanted(name) {
			err = errors.Join(err, os.Remove(filepath.Join(k.dir, file.Name())))
		}
	}
	return err
}
