package panel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// configFiles are the files shown on the config page, in order.
var configFiles = []string{config.GlobalFileName, config.MirrorsFileName, config.OnDemandFileName}

// configCache keeps the last valid configuration and re-loads it when one of
// the files changes (checked at most every recheck).
type configCache struct {
	dir     string
	recheck time.Duration

	mu        sync.Mutex
	cfg       *config.Config // last valid config; nil if never valid
	err       error          // error of the current files, nil when valid
	stamp     string
	checkedAt time.Time
}

func newConfigCache(dir string) *configCache {
	return &configCache{dir: dir, recheck: 2 * time.Second}
}

// stampOf identifies the current file versions (size + mtime + inode).
func (c *configCache) stampOf() string {
	var b strings.Builder
	for _, name := range configFiles {
		fi, err := os.Stat(filepath.Join(c.dir, name))
		if err != nil {
			fmt.Fprintf(&b, "%s:missing;", name)
			continue
		}
		fmt.Fprintf(&b, "%s:%d:%d;", name, fi.Size(), fi.ModTime().UnixNano())
	}
	return b.String()
}

// get returns the last valid config (never nil: an empty config when the
// files were never valid) and the error of the current files.
func (c *configCache) get(now time.Time) (*config.Config, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkedAt.IsZero() || now.Sub(c.checkedAt) >= c.recheck || now.Before(c.checkedAt) {
		c.checkedAt = now
		if st := c.stampOf(); st != c.stamp {
			c.stamp = st
			cfg, err := config.Load(c.dir)
			c.err = err
			if err == nil {
				c.cfg = cfg
			}
		}
	}
	if c.cfg == nil {
		return &config.Config{Dir: c.dir}, c.err
	}
	return c.cfg, c.err
}
