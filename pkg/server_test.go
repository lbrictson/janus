package pkg

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewSSOStateIgnoresRequestState(t *testing.T) {
	supplied := strings.Repeat("A", 4096)
	req := httptest.NewRequest("GET", "/auth/azureadv2?provider=azureadv2&state="+supplied, nil)
	first := newSSOState(req)
	second := newSSOState(req)
	if first == supplied || strings.Contains(first, supplied) {
		t.Error("state must not be taken from the request")
	}
	if len(first) > 128 {
		t.Errorf("state is unexpectedly long: %d", len(first))
	}
	if first == second {
		t.Error("state must be different on every call")
	}
}

func TestCleanStaleSSOSessions(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, age time.Duration) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		modTime := time.Now().Add(-age)
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stale := write("session_OLD", 2*time.Hour)
	fresh := write("session_NEW", time.Minute)
	unrelated := write("not-a-session", 2*time.Hour)

	removed, err := cleanStaleSSOSessions(dir, time.Hour)
	if err != nil {
		t.Fatalf("cleanStaleSSOSessions() error = %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale session file should be removed")
	}
	for _, path := range []string{fresh, unrelated} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s should be kept: %v", filepath.Base(path), err)
		}
	}
}
