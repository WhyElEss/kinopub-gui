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

	// An existing file must be tightened too. os.WriteFile leaves the mode of a
	// file that is already there alone, so a 0644 gui.json in the config volume
	// would have stayed 0644 on every install that had ever run — the three
	// writers go through a fresh file and a rename.
	for _, name := range []string{"gui.json", "jobs.json", "watchlist.json"} {
		if err := os.Chmod(filepath.Join(dir, "kinopub", name), 0o644); err != nil {
			t.Fatalf("chmod %s: %v", name, err)
		}
	}
	if _, err := newSettingsStore().save(defaultSettings()); err != nil {
		t.Fatalf("settings re-save: %v", err)
	}
	if err := newJobStore().save([]persistedJob{{ID: "j2"}}); err != nil {
		t.Fatalf("jobs re-save: %v", err)
	}
	w2 := newWatchList()
	watch2, err := watchFromRequest(domain.RunConfig{InputURL: "https://kino.pub/item/view/2"},
		[]int{1}, "Another", "")
	if err != nil {
		t.Fatalf("watchFromRequest: %v", err)
	}
	w2.upsert(watch2)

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
