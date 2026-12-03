package gui

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTimingGate returns a gate with a real hash, the throttle delay switched
// off, and a counter over the password check.
func newTimingGate(t *testing.T) (*authGate, *atomic.Int32) {
	t.Helper()
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	g := newAuthGate(hash, "owner", nil)
	g.globalDelay = 0
	var calls atomic.Int32
	real := g.verify
	g.verify = func(password, stored string) bool {
		calls.Add(1)
		return real(password, stored)
	}
	return g, &calls
}

func loginRequest() *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r.RemoteAddr = "192.168.2.50:40000"
	return r
}

// A wrong account name has to cost what a wrong password costs. Written as one
// && chain, Go's short-circuit skipped scrypt whenever the name was wrong, and
// the reply came back orders of magnitude sooner — the name was readable with a
// stopwatch even though the response body never changed.
func TestLogin_WrongUserStillPaysForTheCheck(t *testing.T) {
	cases := []struct {
		name     string
		user     string
		password string
	}{
		{"wrong account name", "nobody", "correct horse battery staple"},
		{"wrong password", "owner", "hunter2"},
		{"empty password", "owner", ""},
		{"over-long password", "owner", string(make([]byte, maxPasswordLen+1))},
		{"both wrong", "nobody", "hunter2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, calls := newTimingGate(t)
			if _, err := g.login(loginRequest(), c.user, c.password, ""); err == nil {
				t.Fatal("login succeeded; want a refusal")
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("password check ran %d times, want exactly 1", got)
			}
		})
	}
}

// The per-client limit is the one that stops a brute force, and it still bites.
func TestLogin_PerIPLockoutStillRefuses(t *testing.T) {
	g, _ := newTimingGate(t)
	for i := 0; i < maxFailPerIP; i++ {
		if _, err := g.login(loginRequest(), "owner", "hunter2", ""); err != errLoginRefused {
			t.Fatalf("attempt %d: err = %v, want errLoginRefused", i+1, err)
		}
	}
	if _, err := g.login(loginRequest(), "owner", "correct horse battery staple", ""); err != errTooManyAttempts {
		t.Fatalf("err = %v, want errTooManyAttempts once the client is locked out", err)
	}
}

// A flood of wrong passwords from elsewhere must not close the form for the
// owner. It used to: twenty failures inside the window refused EVERY sign-in,
// so anyone able to reach the login could keep the owner out of it for as long
// as they cared to repeat it.
func TestLogin_GlobalFloodSlowsButDoesNotRefuse(t *testing.T) {
	g, _ := newTimingGate(t)

	for i := 0; i < maxFailGlobal+5; i++ {
		r := loginRequest()
		r.Header.Set("CF-Connecting-IP", "203.0.113."+itoa(i))
		if _, err := g.login(r, "owner", "hunter2", ""); err == nil {
			t.Fatalf("attempt %d succeeded with a wrong password", i+1)
		}
	}

	g.mu.Lock()
	flooded := g.globalFlood()
	g.mu.Unlock()
	if !flooded {
		t.Fatal("the global counter did not reach the flood threshold; the test proves nothing")
	}

	owner := loginRequest()
	owner.Header.Set("CF-Connecting-IP", "192.168.2.50")
	token, err := g.login(owner, "owner", "correct horse battery staple", "")
	if err != nil {
		t.Fatalf("the owner was refused during a flood: %v", err)
	}
	if token == "" {
		t.Fatal("no session token")
	}

	// A sign-in that worked clears the slowdown for the next one.
	g.mu.Lock()
	stillFlooded := g.globalFlood()
	g.mu.Unlock()
	if stillFlooded {
		t.Error("a successful sign-in left the global slowdown in place")
	}
}

// Each verification asks for 16 MiB; the login is reachable from the internet,
// so only a few may run at once.
func TestLogin_BoundsConcurrentVerifications(t *testing.T) {
	g, _ := newTimingGate(t)

	var (
		inFlight atomic.Int32
		maxSeen  atomic.Int32
	)
	g.verify = func(string, string) bool {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		inFlight.Add(-1)
		return false
	}

	var wg sync.WaitGroup
	for i := 0; i < maxConcurrentVerifies*4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := loginRequest()
			r.Header.Set("CF-Connecting-IP", "198.51.100."+itoa(i))
			_, _ = g.login(r, "owner", "hunter2", "")
		}(i)
	}
	wg.Wait()

	if got := maxSeen.Load(); got > maxConcurrentVerifies {
		t.Errorf("%d verifications ran at once, want at most %d", got, maxConcurrentVerifies)
	}
}

// itoa keeps the test free of strconv noise.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
