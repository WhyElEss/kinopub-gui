package gui

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ZioSHik/kinopub-gui/internal/domain"
)

// Two checks of the same followed title may not overlap. findNewEpisodes reads
// which episodes already have a card and only then creates one — a kino.pub
// round trip and a walk of the whole library later — so overlapping checks both
// saw the same episode as missing and queued it twice. The two downloads then
// share one deterministic work path and write over each other.
func TestCheckWatch_SerializesChecks(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s := NewServer("test", nil)

	w, err := watchFromRequest(domain.RunConfig{InputURL: "https://kino.pub/item/view/42"},
		[]int{1}, "Title", "")
	if err != nil {
		t.Fatalf("watchFromRequest: %v", err)
	}
	s.watches.upsert(w)

	var (
		inFlight atomic.Int32
		maxSeen  atomic.Int32
		runs     atomic.Int32
	)
	s.findNew = func(context.Context, Watch) ([]string, int, int, error) {
		runs.Add(1)
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond) // the window the race used to live in
		inFlight.Add(-1)
		return nil, 0, 0, nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.checkWatch(context.Background(), w.ID)
		}()
	}
	wg.Wait()

	if got := maxSeen.Load(); got != 1 {
		t.Errorf("%d checks ran at once, want 1", got)
	}
	if got := runs.Load(); got != 4 {
		t.Errorf("checks run = %d, want all 4 to have run (serialized, not dropped)", got)
	}
}

// A sweep that starts while another is running returns instead of racing it:
// the background timer and the "Check all" button both land in checkAllWatches.
func TestCheckAllWatches_OneSweepAtATime(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s := NewServer("test", nil)

	w, err := watchFromRequest(domain.RunConfig{InputURL: "https://kino.pub/item/view/7"},
		[]int{1}, "Title", "")
	if err != nil {
		t.Fatalf("watchFromRequest: %v", err)
	}
	s.watches.upsert(w)

	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	s.findNew = func(context.Context, Watch) ([]string, int, int, error) {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil, 0, 0, nil
	}

	done := make(chan struct{})
	go func() {
		s.checkAllWatches(context.Background())
		close(done)
	}()
	<-started

	// Second sweep while the first is inside a check: it must return at once.
	returned := make(chan struct{})
	go func() {
		s.checkAllWatches(context.Background())
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("a second sweep blocked instead of returning")
	}

	close(release)
	<-done

	if got := runs.Load(); got != 1 {
		t.Errorf("checks run = %d, want 1 (the second sweep must not check anything)", got)
	}
}
