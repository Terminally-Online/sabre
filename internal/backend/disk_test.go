package backend

import (
	"crypto/rand"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
)

const testCeiling = 16 << 20

func ceilingConfig(t *testing.T) CacheConfig {
	t.Helper()
	return CacheConfig{
		Enabled:      true,
		Path:         t.TempDir(),
		MemEntries:   1,
		TTLBlock:     24 * time.Hour,
		MaxDiskBytes: testCeiling,
	}
}

func openStore(t *testing.T, cfg CacheConfig) *Store {
	t.Helper()
	s, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open(%q) error = %v", cfg.Path, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// randomBody is incompressible, so a byte written is a byte on disk.
func randomBody(t *testing.T, size int) []byte {
	t.Helper()
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func bytesUnder(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%q) error = %v", dir, err)
	}
	return total
}

func TestStore_ImmortalEntriesStayUnderTheCeiling(t *testing.T) {
	cfg := ceilingConfig(t)
	s := openStore(t, cfg)

	const writes, size = 400, 256 << 10
	for i := range writes {
		s.PutImmortal(fmt.Sprintf("key-%d", i), randomBody(t, size), "1")
		s.disk.settle()
	}
	last := fmt.Sprintf("key-%d", writes-1)
	if _, ok := s.Get(last); !ok {
		t.Errorf("Get(%q) = miss, want the newest entry kept", last)
	}
	if _, ok := s.Get("key-0"); ok {
		t.Errorf("Get(%q) = hit, want the oldest entry dropped", "key-0")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if got := bytesUnder(t, cfg.Path); got > testCeiling {
		t.Errorf("after writing %d bytes the cache holds %d, want at most %d", writes*size, got, testCeiling)
	}
}

func TestStore_EntriesInUseOutliveTheirGeneration(t *testing.T) {
	s := openStore(t, ceilingConfig(t))

	want := "still wanted"
	s.PutImmortal("hot", []byte(want), "1")
	for i := range 400 {
		s.PutImmortal(fmt.Sprintf("cold-%d", i), randomBody(t, 256<<10), "1")
		s.disk.settle()
		if got, ok := s.Get("hot"); !ok || string(got) != want {
			t.Fatalf("Get(%q) after %d writes = %q, %v, want %q, true", "hot", i+1, got, ok, want)
		}
	}
}

func TestStore_BothGenerationsSurviveARestart(t *testing.T) {
	cfg := ceilingConfig(t)
	s := openStore(t, cfg)
	s.PutImmortal("older", []byte("a"), "1")
	if err := s.disk.rotate(); err != nil {
		t.Fatalf("rotate() error = %v", err)
	}
	s.PutImmortal("newer", []byte("b"), "1")
	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	s = openStore(t, cfg)
	for key, want := range map[string]string{"older": "a", "newer": "b"} {
		if got, ok := s.Get(key); !ok || string(got) != want {
			t.Errorf("Get(%q) after reopening = %q, %v, want %q, true", key, got, ok, want)
		}
	}
}

func TestOpen_RemovesAnUnboundedCacheAndNothingElse(t *testing.T) {
	cfg := ceilingConfig(t)
	db, err := pebble.Open(cfg.Path, &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("k"), randomBody(t, 1<<20), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err := db.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(cfg.Path, "notes.txt")
	if err := os.WriteFile(kept, []byte("not ours"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, cfg)
	s.disk.settle()

	entries, err := os.ReadDir(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if got, want := strings.Join(names, " "), "gen-00000001 notes.txt"; got != want {
		t.Errorf("Open() left %q in the cache directory, want %q", got, want)
	}
}

func TestStore_RotatesUnderConcurrentUse(t *testing.T) {
	s := openStore(t, ceilingConfig(t))
	body := randomBody(t, 64<<10)
	done := make(chan struct{})
	for w := range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for i := range 200 {
				key := fmt.Sprintf("%d-%d", w, i)
				s.PutImmortal(key, body, "1")
				s.Get(key)
				s.Get(fmt.Sprintf("%d-%d", w, i/2))
			}
		}()
	}
	for range 8 {
		<-done
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	if _, ok := s.Get("absent"); ok {
		t.Error("Get() after Close() = hit, want miss")
	}
}
