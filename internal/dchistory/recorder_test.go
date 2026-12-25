package dchistory

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

var testStart = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

const (
	testMaxRows    = 1000
	hourOfReadings = 3600
)

// rig is a recorder with a clock that only moves when the test says so.
type rig struct {
	*Recorder
	t      testing.TB
	path   string
	mu     sync.Mutex
	wall   int64
	mono   int64
	synced bool
}

func newRig(t testing.TB, start time.Time, synced bool) *rig {
	g := &rig{t: t, path: filepath.Join(t.TempDir(), "history"), wall: start.UnixMilli(), synced: synced}
	g.restart()
	t.Cleanup(func() { g.store.close() })
	return g
}

// restart is a new process on the same file. What was in memory is gone.
func (g *rig) restart() {
	if g.Recorder != nil {
		g.store.close()
	}
	logger := zerolog.Nop()
	g.Recorder = New(Options{
		Path: g.path,
		Clock: func() (int64, int64) {
			g.mu.Lock()
			defer g.mu.Unlock()
			return g.wall, g.mono
		},
		Earliest: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		Synced: func() bool {
			g.mu.Lock()
			defer g.mu.Unlock()
			return g.synced
		},
		Logger: &logger,
	})
}

func (g *rig) advance(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wall += d.Milliseconds()
	g.mono += d.Milliseconds()
}

// jump moves the wall clock only.
func (g *rig) jump(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wall += d.Milliseconds()
}

func (g *rig) setSynced() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.synced = true
}

func (g *rig) now() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.wall
}

// run records one reading a second, with a tick every 10 seconds. The
// milliwatts count the readings.
func (g *rig) run(seconds int) {
	for i := range seconds {
		g.Record(Reading{On: true, RestoreState: 2, MilliVolts: 19500, MilliAmps: 1000, MilliWatts: float64(i)})
		g.advance(time.Second)
		if i%10 == 9 {
			g.Tick()
		}
	}
}

func (g *rig) query(q Query) *Page {
	g.t.Helper()
	if q.MaxRows == 0 {
		q.MaxRows = testMaxRows
	}
	page, err := g.Query(q)
	if err != nil {
		g.t.Fatal(err)
	}
	return page
}

// all follows the cursor until nothing is left.
func (g *rig) all(q Query) []Row {
	g.t.Helper()
	rows, _ := g.follow(q)
	return rows
}

func (g *rig) follow(q Query) (rows []Row, cursor string) {
	g.t.Helper()
	for {
		page := g.query(q)
		rows = append(rows, page.Rows...)
		q.Cursor = page.Cursor
		if !page.More {
			return rows, page.Cursor
		}
	}
}

func checkSteps(t *testing.T, rows []Row, first, step int64) {
	t.Helper()
	for i, row := range rows {
		if want := first + int64(i)*step; row.Time != want {
			t.Fatalf("row %d has the time %d, want %d", i, row.Time, want)
		}
	}
}

func TestMemoryKeepsTheLastHour(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(hourOfReadings + 100)
	rows := g.all(Query{Resolution: ResolutionSecond})
	if len(rows) != hourOfReadings {
		t.Fatalf("got %d readings, want %d", len(rows), hourOfReadings)
	}
	checkSteps(t, rows, testStart.UnixMilli()+100_000, 1000)
	if rows[0].MilliWatts != (Values{100, 100, 100}) || *rows[0].RestoreState != 2 || rows[0].Readings != 1 {
		t.Fatalf("wrong oldest reading: %+v", rows[0])
	}
}

func TestBucketMaths(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	record := func(on bool, mV, mA, mW float64) {
		g.Record(Reading{On: on, MilliVolts: mV, MilliAmps: mA, MilliWatts: mW})
		g.advance(time.Second)
	}
	// Three readings, the output goes on; then 7 s and a whole bucket without
	// readings; then two readings that do not differ.
	record(false, 0, -5, 0)
	record(true, 19000, 100, 1900)
	record(true, 20000, 105, 2101)
	g.advance(17 * time.Second)
	record(true, 100, 1, 1)
	record(true, 101, 2, 2)
	g.Flush()

	rows := g.all(Query{Resolution: ResolutionBucket})
	want := []Row{
		{
			Time: testStart.UnixMilli(), Readings: 3, On: true, Changed: true,
			MilliVolts: Values{0, 13000, 20000}, MilliAmps: Values{-5, 67, 105}, MilliWatts: Values{0, 1334, 2101},
		},
		{
			Time: testStart.UnixMilli() + 20_000, Readings: 2, On: true,
			MilliVolts: Values{100, 101, 101}, MilliAmps: Values{1, 2, 2}, MilliWatts: Values{1, 2, 2},
		},
	}
	if len(rows) != 2 || rows[0] != want[0] || rows[1] != want[1] {
		t.Fatalf("got  %+v\nwant %+v", rows, want)
	}
	page := g.query(Query{Resolution: ResolutionBucket})
	if page.From != testStart.UnixMilli() || page.To != testStart.UnixMilli()+30_000 {
		t.Fatalf("covers %d to %d", page.From, page.To)
	}
}

func TestBatchAndWhatACutLoses(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	most := 0
	for range 1000 {
		g.run(1)
		if g.now()/1000%10 == 0 {
			g.Tick()
		}
		// What another process finds in the file now.
		other := store{path: copyFile(t, g.path)}
		page := &Page{}
		if err := other.query(page, nil, 0, StoreRows, 0, false); err != nil {
			t.Fatal(err)
		}
		other.close()
		saved := testStart.UnixMilli()
		if len(page.Rows) > 0 {
			saved = page.To
		}
		most = max(most, int(g.now()-saved)/1000)
	}
	if most <= 60 || most > 200 {
		t.Fatalf("a power cut loses up to %d s, want at most 200, in batches of some minutes", most)
	}
}

func TestSilentExtensionIsFlushed(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(5)
	for range 20 {
		g.advance(TickInterval)
		g.Tick()
	}
	if rows := g.all(Query{Resolution: ResolutionBucket}); len(rows) != 1 || rows[0].Readings != 5 {
		t.Fatalf("got %+v", rows)
	}
}

func TestClockThatWasNotSet(t *testing.T) {
	t.Parallel()
	g := newRig(t, time.Unix(100, 0), false)
	g.run(600)
	if page := g.query(Query{Resolution: ResolutionSecond}); len(page.Rows) != 0 || page.ClockSet {
		t.Fatalf("readings without a time were returned: %+v", page)
	}
	cursor := g.query(Query{Resolution: ResolutionSecond}).Cursor
	if _, err := os.Stat(g.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file was made without the time: %v", err)
	}

	g.jump(testStart.Sub(time.UnixMilli(g.now())) + 3*time.Second)
	g.setSynced()
	set := g.now()
	g.run(10)
	g.Flush()

	recent := g.all(Query{Cursor: cursor})
	if len(recent) != 610 {
		t.Fatalf("got %d readings", len(recent))
	}
	checkSteps(t, recent, set-600_000, 1000)

	count := 0
	for _, row := range g.all(Query{Resolution: ResolutionBucket}) {
		// Moved buckets are on the grid, so they are off by up to 5 s.
		if row.Time < set-600_000-5000 || row.Time > g.now() || row.Time%10_000 != 0 {
			t.Fatalf("bucket at %d, the clock was set at %d", row.Time, set)
		}
		count += row.Readings
	}
	if count != 610 {
		t.Fatalf("the buckets hold %d readings, want 610", count)
	}
}

func TestClockThatIsNeverSet(t *testing.T) {
	t.Parallel()
	g := newRig(t, time.Unix(100, 0), false)
	g.run(2 * 3600)
	g.Close()
	if _, err := os.Stat(g.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file was made without the time: %v", err)
	}
	if g.waiting.size != pendingRows {
		t.Fatalf("%d buckets wait, want %d", g.waiting.size, pendingRows)
	}
}

func TestClockWithoutTimeSync(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, false)
	g.run(int(ConfirmAfter/time.Second) - 10)
	if rows := g.all(Query{Resolution: ResolutionBucket}); len(rows) != 0 {
		t.Fatalf("%d buckets were written before the time was confirmed", len(rows))
	}
	g.run(20)
	if rows := g.all(Query{Resolution: ResolutionBucket}); len(rows) < 18 {
		t.Fatalf("only %d buckets were written after it", len(rows))
	}
}

func TestClockJumps(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		by time.Duration
		// left is how many buckets a new query finds at the end. The 30 from
		// the time of the jump are left out if they seem to be older than 30
		// days.
		left int
	}{
		"forward an hour":  {time.Hour, 131},
		"forward 10 years": {10 * 365 * 24 * time.Hour, 131},
		"back an hour":     {-time.Hour, 131},
		"back a year":      {-365 * 24 * time.Hour, 101},
	} {
		t.Run(name, func(t *testing.T) {
			by := test.by
			g := newRig(t, testStart, true)
			g.run(1000)
			g.Flush()
			_, cursor := g.follow(Query{Resolution: ResolutionBucket})
			_, recentCursor := g.follow(Query{Resolution: ResolutionSecond})

			g.jump(by)
			jumped := g.now()
			g.run(300)
			g.Flush()

			// A client that follows gets what is new, and only that.
			rows := g.all(Query{Cursor: cursor})
			if len(rows) != 30 {
				t.Fatalf("got %d new buckets, want 30", len(rows))
			}
			checkSteps(t, rows, jumped, 10_000)
			recent := g.all(Query{Cursor: recentCursor})
			if len(recent) != 300 {
				t.Fatalf("got %d new readings, want 300", len(recent))
			}
			// The readings in memory moved with the clock.
			checkSteps(t, g.all(Query{Resolution: ResolutionSecond}), jumped-1_000_000, 1000)

			// Back to the right time, all that was recorded with it is there.
			g.jump(-by)
			g.run(10)
			g.Flush()
			g.restart()
			if rows := g.all(Query{Resolution: ResolutionBucket}); len(rows) != test.left {
				t.Fatalf("%d buckets are left, want %d", len(rows), test.left)
			}
		})
	}
}

func TestClockThatFallsBackTo1970IsIgnored(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(100)
	g.jump(-time.Duration(testStart.UnixNano()))
	g.run(100)
	g.Flush()
	rows := g.all(Query{Resolution: ResolutionBucket})
	if len(rows) != 20 {
		t.Fatalf("got %d buckets, want 20", len(rows))
	}
	checkSteps(t, rows, testStart.UnixMilli(), 10_000)
}

func copyFile(t testing.TB, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	to := path + ".copy"
	if err := os.WriteFile(to, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return to
}

func TestSmallClockSteps(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	for i := range 100 {
		g.run(7)
		if i%2 == 0 {
			g.jump(-2 * time.Second)
		} else {
			g.jump(2 * time.Second)
		}
	}
	g.Flush()
	count := 0
	for _, row := range g.all(Query{Resolution: ResolutionBucket}) {
		if row.Readings > 20 {
			t.Fatalf("bucket %d has %d readings", row.Time, row.Readings)
		}
		count += row.Readings
	}
	if count != 700 {
		t.Fatalf("the buckets hold %d readings, want 700", count)
	}
}

func TestDiskThatFails(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	good := g.path
	g.store.path = filepath.Join(good, "missing", "history")
	g.run(400)
	if _, err := g.Query(Query{Resolution: ResolutionBucket, MaxRows: 1}); err == nil {
		t.Fatal("no error without a file")
	}
	g.store.path = good
	g.run(10)
	if rows := g.all(Query{Resolution: ResolutionBucket}); len(rows) < 40 {
		t.Fatalf("only %d buckets were written once the disk worked", len(rows))
	}
}

// The serial reader must not wait for the disk: with the lock of the store
// taken, as it is during a slow write, readings are still recorded.
func TestRecordDoesNotWaitForTheDisk(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(400)
	g.store.mu.Lock()
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		g.Flush()
	}()
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		for range 100 {
			g.Record(Reading{})
			g.advance(time.Second)
		}
	}()
	select {
	case <-recorded:
	case <-time.After(10 * time.Second):
		t.Error("Record waits for the disk")
	}
	g.store.mu.Unlock()
	<-flushed
	<-recorded
}

func TestRecordDoesNotAllocate(t *testing.T) {
	g := newRig(t, testStart, true)
	g.run(20)
	if n := testing.AllocsPerRun(5000, func() {
		g.Record(Reading{On: true, MilliVolts: 19500, MilliAmps: 1000, MilliWatts: 19500})
		g.advance(time.Second)
	}); n != 0 {
		t.Fatalf("%v allocations per reading", n)
	}
}

func BenchmarkRecord(b *testing.B) {
	logger := zerolog.Nop()
	r := New(Options{Clock: SystemClock(), Synced: func() bool { return true }, Logger: &logger})
	b.ReportAllocs()
	for b.Loop() {
		r.Record(Reading{On: true, MilliVolts: 19500, MilliAmps: 1000, MilliWatts: 19500})
	}
}
