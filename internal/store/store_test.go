package store_test

import (
	"encoding/gob"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/store"
)

func init() {
	// Register a concrete type used in persistence tests.
	gob.Register(item{})
}

type item struct {
	Name  string
	Value int
}

func TestGetSetDelete(t *testing.T) {
	s := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s.Close()

	if _, ok := s.Get("missing"); ok {
		t.Fatal("expected missing key to not be found")
	}

	s.Set("a", 42)
	v, ok := s.Get("a")
	if !ok {
		t.Fatal("expected key 'a' to exist")
	}
	if v.(int) != 42 {
		t.Fatalf("expected 42, got %v", v)
	}

	s.Delete("a")
	if _, ok := s.Get("a"); ok {
		t.Fatal("expected deleted key to be absent")
	}

	// Delete of non-existent key should be a no-op.
	s.Delete("missing")
}

func TestKeys(t *testing.T) {
	s := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s.Close()
	s.Set("b", 1)
	s.Set("a", 2)
	s.Set("c", 3)

	keys := s.Keys()
	sort.Strings(keys)

	want := []string{"a", "b", "c"}
	for i, k := range keys {
		if k != want[i] {
			t.Fatalf("keys mismatch: got %v, want %v", keys, want)
		}
	}
}

func TestSaveLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	s1 := store.New(path)
	if err := s1.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s1.Close()
	s1.Set("x", item{Name: "hello", Value: 7})
	s1.Set("y", item{Name: "world", Value: 99})

	if err := s1.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := store.New(path)
	if err := s2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s2.Close()

	v, ok := s2.Get("x")
	if !ok {
		t.Fatal("expected key 'x' after load")
	}
	got := v.(item)
	if got.Name != "hello" || got.Value != 7 {
		t.Fatalf("unexpected value: %+v", got)
	}

	v, ok = s2.Get("y")
	if !ok {
		t.Fatal("expected key 'y' after load")
	}
	got = v.(item)
	if got.Name != "world" || got.Value != 99 {
		t.Fatalf("unexpected value: %+v", got)
	}
}

func TestLoadMissingFile(t *testing.T) {
	s := store.New(filepath.Join(t.TempDir(), "nonexistent.db"))
	if err := s.Load(); err != nil {
		t.Fatalf("Load on missing file should return nil, got: %v", err)
	}
	defer s.Close()
}

func TestSaveCreatesParentDirs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "dir", "test.db")
	s := store.New(path)
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s.Close()
	s.Set("k", item{Name: "v"})
	if err := s.Save(); err != nil {
		t.Fatalf("Save with missing parent dirs: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected file to exist: %v", err)
	}
}

func TestAtomicSave(t *testing.T) {
	// After Save, no .tmp file should remain.
	path := filepath.Join(t.TempDir(), "test.db")
	s := store.New(path)
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s.Close()
	s.Set("k", 1)
	if err := s.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temp file should not exist after successful Save")
	}
}

func TestConcurrentAccess(t *testing.T) {
	s := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s.Close()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			key := "k"
			_ = s.Set(key, n)
			s.Get(key)
			s.Keys()
		}(i)
	}
	wg.Wait()
}

type unregisteredType struct {
	Secret string
}

func TestSetAndSetWithOwnerErrorPropagation(t *testing.T) {
	// 1. Unloaded store must return an error.
	unloaded := store.New(filepath.Join(t.TempDir(), "unloaded.db"))
	if err := unloaded.Set("k", 1); err == nil {
		t.Fatal("expected error from Set on unloaded store")
	}
	if err := unloaded.SetWithOwner("k", 1, "owner1"); err == nil {
		t.Fatal("expected error from SetWithOwner on unloaded store")
	}

	// 2. Unregistered concrete gob type must propagate gob encode error.
	s := store.New(filepath.Join(t.TempDir(), "err.db"))
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s.Close()
	if err := s.Set("bad", unregisteredType{Secret: "nope"}); err == nil {
		t.Fatal("expected gob encode error for unregistered type from Set")
	}
	if err := s.SetWithOwner("bad", unregisteredType{Secret: "nope"}, "owner1"); err == nil {
		t.Fatal("expected gob encode error for unregistered type from SetWithOwner")
	}

	// 3. Closed DB must propagate SQLite execute error.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Set("k", item{Name: "after-close", Value: 1}); err == nil {
		t.Fatal("expected SQLite error after Close from Set")
	}
	if err := s.SetWithOwner("k", item{Name: "after-close", Value: 1}, "owner1"); err == nil {
		t.Fatal("expected SQLite error after Close from SetWithOwner")
	}
}

func TestGetByPrefixAndAllEntries(t *testing.T) {
	s := store.New(filepath.Join(t.TempDir(), "prefix.db"))
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s.Close()

	if err := s.SetWithOwner("mup:1:a", item{Name: "mup-a", Value: 1}, "1"); err != nil {
		t.Fatalf("SetWithOwner: %v", err)
	}
	if err := s.SetWithOwner("mup:2:b", item{Name: "mup-b", Value: 2}, "2"); err != nil {
		t.Fatalf("SetWithOwner: %v", err)
	}
	if err := s.SetWithOwner("frq:1:c", item{Name: "frq-c", Value: 3}, "1"); err != nil {
		t.Fatalf("SetWithOwner: %v", err)
	}

	mupEntries := s.GetByPrefix("mup:")
	if len(mupEntries) != 2 {
		t.Fatalf("expected 2 mup entries, got %d", len(mupEntries))
	}
	owner1Mup := s.GetByOwnerAndPrefix("1", "mup:")
	if len(owner1Mup) != 1 || owner1Mup[0].Key != "mup:1:a" {
		t.Fatalf("unexpected owner1 mup entries: %+v", owner1Mup)
	}
	all := s.GetAllEntries()
	if len(all) != 3 {
		t.Fatalf("expected 3 total entries, got %d", len(all))
	}
}

func TestLiteralPrefixes(t *testing.T) {
	s := store.New(":memory:")
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for key, owner := range map[string]string{"x%_a": "1", "x%_b": "2", "x%za": "1", "X%_a": "1", "xaza": "1", "\xffa": "1"} {
		if err := s.SetWithOwner(key, key, owner); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.GetByPrefix("x%_"); len(got) != 2 || got[0].Key != "x%_a" || got[1].Key != "x%_b" {
		t.Fatalf("prefix: %+v", got)
	}
	if got := s.GetByOwnerAndPrefix("1", "x%_"); len(got) != 1 || got[0].Key != "x%_a" {
		t.Fatalf("owner prefix: %+v", got)
	}
	if len(s.GetByPrefix("")) != 6 || len(s.GetByPrefix("\xff")) != 1 {
		t.Fatal("unbounded prefix mismatch")
	}
}

func TestStoreReadErrors(t *testing.T) {
	s := store.New(":memory:")
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB().Exec("INSERT INTO kv VALUES ('bad',x'00','owner')"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAllEntriesWithError(); err == nil {
		t.Fatal("expected corrupt gob error")
	}
	if _, err := s.GetByOwnerAndPrefixWithError("owner", "ba"); err == nil {
		t.Fatal("expected corrupt gob error")
	}
	if _, err := s.DB().Exec("DROP TABLE kv"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAllEntriesWithError(); err == nil {
		t.Fatal("expected query error")
	}
}

func TestStoreDSNs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a?#% b.db")
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=foreign_keys(ON)&_pragma=journal_mode(WAL)&mode=rwc"}
	for _, name := range []string{path, uri.String(), ":memory:", "file::memory:?cache=shared", "file:registry?mode=memory&cache=shared"} {
		t.Run(name, func(t *testing.T) {
			s := store.New(name)
			if err := s.Load(); err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Set("example", 1); err != nil {
				t.Fatal(err)
			}
			if _, ok := s.Get("example"); !ok {
				t.Fatal("failed to read back key")
			}
			if strings.Contains(name, "memory") {
				if s.DB() != s.ReadDB() || s.DB().Stats().MaxOpenConnections != 1 {
					t.Fatal("memory database must share one connection")
				}
				return
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			for pragma, want := range map[string]int{"cache_size": -8000, "query_only": 1, "busy_timeout": 10000} {
				var got int
				if err := s.ReadDB().QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
					t.Fatalf("%s=%d, want %d: %v", pragma, got, want, err)
				}
			}
			if name == uri.String() {
				var enabled int
				if err := s.ReadDB().QueryRow("PRAGMA foreign_keys").Scan(&enabled); err != nil || enabled != 1 {
					t.Fatalf("foreign_keys=%d: %v", enabled, err)
				}
			}
		})
	}
}

func TestLoadCloseNoGoroutineLeaks(t *testing.T) {
	// Only count the store and database/sql workers, excluding the test runner.
	workers := func() int {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		return strings.Count(stacks, "store.(*Store).mupWriterLoop(") + strings.Count(stacks, "database/sql.(*DB).connectionOpener(")
	}
	before := workers()
	s := store.New(filepath.Join(t.TempDir(), "lifecycle.db"))
	defer s.Close()
	for range 3 {
		if err := s.Load(); err != nil {
			t.Fatal(err)
		}
		writer, reader := s.DB(), s.ReadDB()
		if err := s.Load(); err != nil {
			t.Fatal(err)
		}
		if writer != s.DB() || reader != s.ReadDB() {
			t.Fatal("Load replaced live handles")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for workers() > before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := workers() - before; n > 0 {
		t.Fatalf("%d leaked database goroutines", n)
	}
}
