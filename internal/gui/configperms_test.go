package gui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ZioSHik/kinopub-gui/internal/domain"
)

// Everything this app writes into /config/kinopub is private to it. These three
// files used to land 0644, which on the Pi means any process that can read the
// config volume — another container pointed at it, a backup job, a user in the
// media group — could read the whole library layout, the output paths and the
// queue. The credential blob and totp.json were already 0600; these were the
// odd ones out.
func TestConfigFilesAreOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	if _, err := newSettingsStore().save(defaultSettings()); err != nil {
		t.Fatalf("settings save: %v", err)
	}
	if err := newJobStore().save([]persistedJob{{ID: "j1"}}); err != nil {
		t.Fatalf("jobs save: %v", err)
	}
	w := newWatchList()
	watch, err := watchFromRequest(domain.RunConfig{InputURL: "https://kino.pub/item/view/1"},
		[]int{1}, "Title", "")
	if err != nil {
		t.Fatalf("watchFromRequest: %v", err)
	}
	w.upsert(watch)

	for _, name := range []string{"gui.json", "jobs.json", "watchlist.json"} {
		path := filepath.Join(dir, "kinopub", name)
		st, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", name, perm)
		}
	}
}
