package catalog

import (
	"context"
	"testing"
	"time"
)

func TestResolveDoesNotWaitForVisitWriteLock(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(t.Context(), dir, "")
	check(t, err)
	t.Cleanup(func() { db.Close() })
	s := Store{DB: db}
	shared, err := s.SaveShortcut(t.Context(), admin, "", Shortcut{
		Name: "Library", Provider: "go", Keyword: "library", URL: "https://example.test",
	})
	check(t, err)
	// Another connection holds a write transaction while the WAL still permits reads.
	other, err := Open(t.Context(), dir, "")
	check(t, err)
	t.Cleanup(func() { other.Close() })
	tx, err := other.BeginTx(t.Context(), nil)
	check(t, err)
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	res, err := s.Resolve(ctx, admin, "go", "library", true)
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Errorf("redirect waited %s for visit accounting", elapsed)
	}
	if err != nil || res.URL != shared.URL {
		t.Errorf("resolve = %+v, %v; want %q", res, err, shared.URL)
	}
}

func TestResolveStillReturnsLookupError(t *testing.T) {
	s := testStore(t, false)
	check(t, s.DB.Close())
	res, err := s.Resolve(t.Context(), admin, "go", "library", true)
	if err == nil || res.URL != "" {
		t.Fatalf("resolve = %+v, %v; want lookup error without a URL", res, err)
	}
}
