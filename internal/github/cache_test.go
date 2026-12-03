package github

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCacheBase(t *testing.T) {
	cache := NewCache("feature")
	if got := cache.Base("main"); got != "main" {
		t.Fatalf("fallback base = %q", got)
	}
	cache.PR = &PR{BaseRefName: "release"}
	if got := cache.Base("main"); got != "release" {
		t.Fatalf("PR base = %q", got)
	}
}

func TestCacheCloneDoesNotShareMutableState(t *testing.T) {
	original := NewCache("feature")
	original.PR = &PR{Title: "old", Commits: []PRCommit{{OID: "old"}}, Checks: []PRCheck{{Name: "old"}}, Labels: []PRLabel{{Name: "old"}}}
	original.PR.CheckRollupCounts = &PRCheckRollupCounts{
		CheckRuns:      []PRCheckStateCount{{State: "SUCCESS", Count: 2}},
		StatusContexts: []PRCheckStateCount{{State: "PENDING", Count: 3}},
	}
	original.Comments = []Comment{{Body: "old"}}
	original.Reviews = []Review{{Body: "old"}}
	clone := original.Clone()
	original.PR.Title, original.PR.Commits[0].OID, original.PR.Checks[0].Name, original.PR.Labels[0].Name = "new", "new", "new", "new"
	original.Comments[0].Body, original.Reviews[0].Body = "new", "new"
	original.PR.CheckRollupCounts.CheckRuns[0].Count = 5
	original.PR.CheckRollupCounts.StatusContexts[0].Count = 6
	if clone.PR.CheckRollupCounts.CheckRuns[0].Count != 2 || clone.PR.CheckRollupCounts.StatusContexts[0].Count != 3 {
		t.Fatalf("clone shares CI aggregate counts: %#v", clone.PR.CheckRollupCounts)
	}
	if clone.PR.Title != "old" || clone.PR.Commits[0].OID != "old" || clone.PR.Checks[0].Name != "old" || clone.PR.Labels[0].Name != "old" || clone.Comments[0].Body != "old" || clone.Reviews[0].Body != "old" {
		t.Fatalf("clone changed with original: %#v", clone)
	}
}

func TestCacheRoundTripAndHeadIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "github.json")
	c := NewCache("feature/x")
	c.PR = &PR{Number: 12, URL: "https://example/pr/12", Author: PRUser{Login: "octocat"}, CreatedAt: "2026-08-07T14:49:25Z", Assignees: []PRUser{{Login: "alice"}}, Labels: []PRLabel{{Name: "bug", Color: "d73a4a"}}}
	c.ExplicitCheckout = true
	c.Comments = []Comment{{ID: 42, Body: "cached comment"}}
	c.Activities = []Activity{{ID: 7, Event: "labeled"}}
	c.LastPublishedManagedBodyHash = "hash"
	if err := SaveCache(path, c); err != nil {
		t.Fatal(err)
	}

	got, err := LoadCache(path, "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	if got.PR == nil || got.PR.Number != 12 || got.PR.Author.Login != "octocat" || got.PR.CreatedAt != "2026-08-07T14:49:25Z" || len(got.PR.Assignees) != 1 || len(got.PR.Labels) != 1 || len(got.Comments) != 1 || got.Comments[0].ID != 42 || len(got.Activities) != 1 || got.Activities[0].Event != "labeled" || !got.ExplicitCheckout || got.LastPublishedManagedBodyHash != "hash" {
		t.Fatalf("unexpected cache: %#v", got)
	}
	other, err := LoadCache(path, "feature-x")
	if err != nil {
		t.Fatal(err)
	}
	if other.PR != nil || other.Head != "feature-x" {
		t.Fatalf("cache leaked across heads: %#v", other)
	}
}

func TestLoadLegacyVersionOneCacheWithoutOpeningMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"head":"feature","pr":{"number":1,"url":"https://example/pr/1","body":"legacy"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCache(path, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if got.PR == nil || got.PR.Body != "legacy" || got.PR.Author.Login != "" || got.PR.CreatedAt != "" {
		t.Fatalf("legacy cache = %#v", got)
	}
}

func TestSaveCacheUsesOwnerOnlyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose Unix owner permission bits")
	}
	dir := filepath.Join(t.TempDir(), "cache")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "github.json")
	if err := SaveCache(path, NewCache("feature")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir mode = %v", info.Mode().Perm())
	}
	file, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if file.Mode().Perm()&0o077 != 0 {
		t.Fatalf("cache file mode = %v", file.Mode().Perm())
	}
}

func TestSaveCacheReplacesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github.json")
	first := NewCache("feature")
	first.PR = &PR{Number: 1}
	if err := SaveCache(path, first); err != nil {
		t.Fatal(err)
	}
	second := NewCache("feature")
	second.PR = &PR{Number: 2}
	if err := SaveCache(path, second); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCache(path, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if got.PR == nil || got.PR.Number != 2 {
		t.Fatalf("existing cache was not replaced: %#v", got)
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".github-*.json"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary files remain: %v, %v", matches, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("cache file mode = %o, want 600", perm)
	}
}

func TestLoadCacheResetsOnVersionMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github.json")
	if err := os.WriteFile(path, []byte(`{"version":99,"head":"feature","pr":{"number":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cache, err := LoadCache(path, "feature")
	if err != nil {
		t.Fatalf("version mismatch must reset, not fail: %v", err)
	}
	if cache.PR != nil || cache.Head != "feature" || cache.Version != CacheVersion {
		t.Fatalf("expected fresh cache, got %#v", cache)
	}
}

func TestLoadCacheRejectsMalformedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github.json")
	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCache(path, "feature"); err == nil {
		t.Fatal("expected malformed cache error")
	}
}

func TestSaveCacheKeepsNewerFetchOfSamePR(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github.json")
	newer := NewCache("feature")
	newer.PR, newer.Comments, newer.FetchedAt = &PR{Number: 1, Title: "fresh"}, []Comment{{Body: "new"}}, "2026-12-02T00:00:00Z"
	if err := SaveCache(path, newer); err != nil {
		t.Fatal(err)
	}
	older := NewCache("feature")
	older.PR, older.FetchedAt, older.ExplicitCheckout = &PR{Number: 1, Title: "stale"}, "2026-12-01T00:00:00Z", true
	if err := SaveCache(path, older); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCache(path, "feature")
	if err != nil || got.PR.Title != "fresh" || len(got.Comments) != 1 || !got.ExplicitCheckout {
		t.Fatalf("newer fetch was overwritten: %+v, %v", got, err)
	}
}
