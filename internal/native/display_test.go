package native

import (
	"sync"
	"testing"
	"time"
)

// yieldingLock lets a waiting goroutine in each time it is released.
type yieldingLock struct {
	sync.Mutex
}

func (l *yieldingLock) Unlock() {
	l.Mutex.Unlock()
	time.Sleep(20 * time.Millisecond)
}

func TestSwitchScreenIf(t *testing.T) {
	for _, c := range []struct {
		current      string
		screen       string
		shouldSwitch []string
		want         bool
	}{
		{"home_screen", "cloud_enrollment_screen", []string{"home_screen", "menu_screen"}, true},
		{"reset_config_screen", "cloud_enrollment_screen", []string{"home_screen", "menu_screen"}, false},
		{"cloud_enrollment_screen", "cloud_enrollment_screen", []string{"home_screen"}, false},
		{"cloud_enrollment_screen", "cloud_enrollment_screen", nil, false},
		{"reset_config_screen", "rebooting_screen", nil, true},
		{"", "home_screen", []string{"boot_screen"}, false},
	} {
		screen := c.current
		from, switched := switchScreenIf(&sync.Mutex{},
			func() string { return screen },
			func(name string) { screen = name },
			c.screen, c.shouldSwitch)
		if from != c.current || switched != c.want {
			t.Errorf("from %q to %q if %v: got from %q, switched %v, want switched %v",
				c.current, c.screen, c.shouldSwitch, from, switched, c.want)
		}
		if want := map[bool]string{true: c.screen, false: c.current}[c.want]; screen != want {
			t.Errorf("from %q to %q if %v: the screen is %q, want %q", c.current, c.screen, c.shouldSwitch, screen, want)
		}
	}
}

// A touch is handled under the lock of the UI. One that arrives while the switch looks at
// the screen must wait until the switch is over, so the page it opens is not replaced.
func TestSwitchScreenIfLeavesNoGapForATouch(t *testing.T) {
	var lock yieldingLock
	screen := "home_screen"
	touched := make(chan struct{})

	current := func() string {
		go func() {
			lock.Lock()
			screen = "reset_config_screen"
			lock.Unlock()
			close(touched)
		}()
		return screen
	}
	load := func(name string) { screen = name }

	if _, switched := switchScreenIf(&lock, current, load, "cloud_enrollment_screen", []string{"home_screen"}); !switched {
		t.Fatal("the switch from the home screen did not happen")
	}
	select {
	case <-touched:
	case <-time.After(5 * time.Second):
		t.Fatal("the touch was not handled")
	}

	lock.Lock()
	defer lock.Unlock()
	if screen != "reset_config_screen" {
		t.Fatalf("the display shows %q: the switch replaced the page the touch opened", screen)
	}
}
