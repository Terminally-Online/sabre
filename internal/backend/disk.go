package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble"
	"go.uber.org/zap"
)

// defaultMaxDiskBytes bounds the durable tier when the config names no ceiling.
const defaultMaxDiskBytes = 64 << 30

// maxUncheckedBytes is the most that is written between two looks at the size.
const maxUncheckedBytes = 64 << 20

var (
	generationName = regexp.MustCompile(`^gen-(\d{8})$`)
	// pebbleFile matches the files a database keeps at the root of its own
	// directory, which is where the cache lived before it had generations.
	pebbleFile = regexp.MustCompile(`^(\d+\.(sst|log)|(MANIFEST|OPTIONS)-\d+|CURRENT|LOCK|marker\..+|temporary\..+)$`)
)

// diskTier is the durable half of the cache, held under a fixed size.
//
// Most of what it stores is immutable and never expires, so nothing about an
// entry says when it can go: without a ceiling the tier grows for as long as
// there are new blocks to read. It is kept as two generations. Writes go to the
// current one; when that reaches half the ceiling a new one is started and the
// one before it is deleted whole. An entry read out of the older generation is
// written forward, so what is still in use survives and what is not falls away.
// Dropping a directory costs an unlink per file, where deleting the same keys
// one at a time would cost a tombstone each and the compactions to clear them.
type diskTier struct {
	dir  string
	max  int64
	opts func() *pebble.Options
	free func()

	// mu guards the generations. Every read and write holds it shared for as
	// long as it is using a database, so one is only closed once it is idle.
	mu       sync.RWMutex
	current  *generation
	previous *generation
	closed   bool

	unchecked atomic.Int64
	rotating  atomic.Bool
	work      sync.WaitGroup
}

type generation struct {
	id  int
	db  *pebble.DB
	dir string
}

func openDiskTier(cfg CacheConfig) (*diskTier, error) {
	cache := pebble.NewCache(cfg.BlockCacheBytes)
	d := &diskTier{
		dir:  cfg.Path,
		max:  cfg.MaxDiskBytes,
		opts: func() *pebble.Options { return pebbleOptions(cache) },
		free: cache.Unref,
	}
	if err := d.open(); err != nil {
		return nil, errors.Join(err, d.close())
	}
	return d, nil
}

// open resumes the two newest generations and clears whatever else the cache
// left in its directory: a generation whose removal was cut short, or the
// single database an earlier version kept there.
func (d *diskTier) open() error {
	if err := os.MkdirAll(d.dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return err
	}
	var ids []int
	var stale []string
	for _, e := range entries {
		if m := generationName.FindStringSubmatch(e.Name()); m != nil && e.IsDir() {
			id, _ := strconv.Atoi(m[1])
			ids = append(ids, id)
		} else if !e.IsDir() && pebbleFile.MatchString(e.Name()) {
			stale = append(stale, filepath.Join(d.dir, e.Name()))
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		ids = []int{1}
	}
	if d.current, err = d.generation(ids[len(ids)-1]); err != nil {
		return err
	}
	if len(ids) > 1 {
		if d.previous, err = d.generation(ids[len(ids)-2]); err != nil {
			return err
		}
		for _, id := range ids[:len(ids)-2] {
			stale = append(stale, d.path(id))
		}
	}
	if len(stale) > 0 {
		d.work.Go(func() { remove(stale...) })
	}
	return nil
}

func (d *diskTier) path(id int) string {
	return filepath.Join(d.dir, fmt.Sprintf("gen-%08d", id))
}

func (d *diskTier) generation(id int) (*generation, error) {
	db, err := pebble.Open(d.path(id), d.opts())
	if err != nil {
		return nil, fmt.Errorf("cache generation %d: %w", id, err)
	}
	return &generation{id: id, db: db, dir: d.path(id)}, nil
}

// get reads an entry, reporting whether it came from the older generation and
// so needs writing forward to be kept.
func (d *diskTier) get(key string) (e entry, aging, ok bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return entry{}, false, false
	}
	if e, ok := d.current.get(key); ok {
		return e, false, true
	}
	if d.previous != nil {
		if e, ok := d.previous.get(key); ok {
			return e, true, true
		}
	}
	return entry{}, false, false
}

func (g *generation) get(key string) (entry, bool) {
	val, closer, err := g.db.Get([]byte(key))
	if err != nil {
		return entry{}, false
	}
	defer func() { _ = closer.Close() }()
	var e entry
	return e, json.Unmarshal(val, &e) == nil
}

// put writes an entry to the current generation. It never syncs: the cache is
// regenerable, so the request path does not pay for an fsync.
func (d *diskTier) put(key string, e entry) {
	buf, _ := json.Marshal(e)

	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	_ = d.current.db.Set([]byte(key), buf, pebble.NoSync)

	if d.unchecked.Add(int64(len(key)+len(buf))) < min(maxUncheckedBytes, d.max/16) {
		return
	}
	d.unchecked.Store(0)
	if d.current.size() < d.max/2 || !d.rotating.CompareAndSwap(false, true) {
		return
	}
	d.work.Go(func() {
		defer d.rotating.Store(false)
		if err := d.rotate(); err != nil {
			zap.L().Error("cache rotation", zap.Error(err))
		}
	})
}

func (g *generation) size() int64 {
	return int64(g.db.Metrics().DiskSpaceUsage())
}

func (d *diskTier) delete(key string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	for _, g := range []*generation{d.current, d.previous} {
		if g != nil {
			_ = g.db.Delete([]byte(key), pebble.NoSync)
		}
	}
}

// rotate starts a new generation and deletes the oldest. The new database is
// opened before the lock is taken, so requests wait only for the swap.
func (d *diskTier) rotate() error {
	d.mu.RLock()
	id := d.current.id + 1
	d.mu.RUnlock()

	next, err := d.generation(id)
	if err != nil {
		return err
	}
	d.mu.Lock()
	oldest := d.previous
	d.previous, d.current = d.current, next
	d.mu.Unlock()

	if oldest == nil {
		return nil
	}
	err = oldest.db.Close()
	remove(oldest.dir)
	return err
}

// settle waits for any rotation or removal in progress.
func (d *diskTier) settle() { d.work.Wait() }

func (d *diskTier) close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.mu.Unlock()
	d.settle()

	var errs []error
	for _, g := range []*generation{d.current, d.previous} {
		if g != nil {
			errs = append(errs, g.db.Close())
		}
	}
	d.free()
	return errors.Join(errs...)
}

func remove(paths ...string) {
	for _, p := range paths {
		if err := os.RemoveAll(p); err != nil {
			zap.L().Error("cache removal", zap.String("path", p), zap.Error(err))
		}
	}
}
