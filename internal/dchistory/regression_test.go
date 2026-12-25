package dchistory

import (
	"os"
	"testing"
	"time"
)

// After the ring has wrapped, the newest records are at the beginning of the
// file. They are found also when its end is lost.
func TestTruncatedRingKeepsItsBeginning(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	fullStore(t, g.path, StoreRows+3).close()
	if err := os.Truncate(g.path, 3*recordSize+1); err != nil {
		t.Fatal(err)
	}
	g.advance((StoreRows + 3) * BucketSeconds * time.Second)
	rows := g.all(Query{Resolution: ResolutionBucket})
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want the 3 that are left", len(rows))
	}
	checkSteps(t, rows, testStart.UnixMilli()+StoreRows*10_000, 10_000)
}

// Records at the end were lost, and the clock was behind after the restart:
// the new rows have the numbers and the times of old ones.
func TestCursorAfterLostRecordsAndAClockThatIsBehind(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(30)
	g.Flush()
	_, cursor := g.follow(Query{Resolution: ResolutionBucket})
	g.store.close()
	if err := os.Truncate(g.path, 2*recordSize); err != nil {
		t.Fatal(err)
	}
	g.restart()
	g.jump(-time.Hour)
	started := g.now()
	g.run(40)
	g.Flush()

	page := g.query(Query{Cursor: cursor})
	if !page.Missed || len(page.Rows) != 4 {
		t.Fatalf("missed %v, got %d rows, want the 4 new ones", page.Missed, len(page.Rows))
	}
	checkSteps(t, page.Rows, started, 10_000)
	if page = g.query(Query{Cursor: page.Cursor}); page.Missed || len(page.Rows) != 0 {
		t.Fatalf("after them: missed %v, %d rows", page.Missed, len(page.Rows))
	}
}

func TestReadingWithTheTimeOfTheLastOneBeforeARestart(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(5)
	_, cursor := g.follow(Query{Resolution: ResolutionSecond})
	g.restart()
	g.jump(-time.Second)
	g.run(3)
	if page := g.query(Query{Cursor: cursor}); !page.Missed || len(page.Rows) != 3 {
		t.Fatalf("missed %v, got %d rows, want 3", page.Missed, len(page.Rows))
	}
}

// A row that a wrong clock dated in the future is returned once to each
// client, whenever it started.
func TestFutureRowsAreTheSameForAllClients(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	early := g.query(Query{Resolution: ResolutionBucket}).Cursor
	g.jump(time.Hour)
	g.run(10)
	g.Flush()
	g.jump(-time.Hour)

	fresh := g.query(Query{Resolution: ResolutionBucket})
	follower := g.query(Query{Cursor: early})
	if len(fresh.Rows) != 1 || len(follower.Rows) != 1 || fresh.Rows[0] != follower.Rows[0] {
		t.Fatalf("a new client gets %+v, one that follows %+v", fresh.Rows, follower.Rows)
	}
	g.advance(2 * time.Hour)
	if again := g.query(Query{Cursor: fresh.Cursor}); len(again.Rows) != 0 {
		t.Fatalf("the row came again: %+v", again.Rows)
	}
}

func TestMemoryIsAnHourAndNotANumberOfRows(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(10)
	cursor := g.query(Query{Resolution: ResolutionSecond, Limit: 4}).Cursor
	g.advance(2 * time.Hour)
	if rows := g.all(Query{Resolution: ResolutionSecond}); len(rows) != 0 {
		t.Fatalf("%d readings are left after two hours", len(rows))
	}
	if page := g.query(Query{Cursor: cursor}); !page.Missed || len(page.Rows) != 0 {
		t.Fatalf("a client that was away: missed %v, %d rows", page.Missed, len(page.Rows))
	}

	// Two readings a second: all of the last 2000 seconds are there.
	for range 4000 {
		g.Record(Reading{})
		g.advance(500 * time.Millisecond)
	}
	if rows := g.all(Query{Resolution: ResolutionSecond}); len(rows) != 4000 {
		t.Fatalf("got %d readings, want 4000", len(rows))
	}
	// Ten a second for more than an hour: the memory still reaches back an
	// hour, and the buckets have them all.
	for range 40_000 {
		g.Record(Reading{})
		g.advance(100 * time.Millisecond)
	}
	rows := g.all(Query{Resolution: ResolutionSecond})
	if age := g.now() - rows[0].Time; age < 3_599_000 || age > 3_600_000 {
		t.Fatalf("the memory reaches back %d ms", age)
	}
	g.Flush()
	buckets := g.all(Query{Resolution: ResolutionBucket})
	if last := buckets[len(buckets)-2]; last.Readings != 100 {
		t.Fatalf("a bucket has %d readings, want 100", last.Readings)
	}
}

// The clock of the system must not stop while it is suspended, or the time
// that passed looks like a jump of the wall clock. A test cannot suspend, so
// this only checks that the time is the one since the boot.
func TestSystemClockIsTheTimeSinceTheBoot(t *testing.T) {
	t.Parallel()
	before, ok := uptime(t)
	if !ok {
		t.Skip("no /proc/uptime")
	}
	wall, mono := SystemClock()()
	after, _ := uptime(t)
	if mono < before-20 || mono > after+20 {
		t.Fatalf("the clock shows %d ms, the system runs since %d to %d ms", mono, before, after)
	}
	if off := time.Now().UnixMilli() - wall; off < 0 || off > 60_000 {
		t.Fatalf("the wall clock is off by %d ms", off)
	}
}

// uptime includes the time in suspend.
func uptime(t *testing.T) (ms int64, ok bool) {
	t.Helper()
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, false
	}
	var end int
	for end < len(data) && data[end] != ' ' {
		end++
	}
	d, err := time.ParseDuration(string(data[:end]) + "s")
	if err != nil {
		t.Fatal(err)
	}
	return d.Milliseconds(), true
}

// The bound of 200 seconds also holds without a time server.
func TestPowerCutWithoutTimeSync(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, false)
	for range 40 {
		g.run(10)
		saved := testStart.UnixMilli()
		// What another process finds in the file now.
		other := newRig(t, time.UnixMilli(g.now()), true)
		data, err := os.ReadFile(g.path)
		if err != nil {
			data = nil
		}
		if err := os.WriteFile(other.path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if page := other.query(Query{Resolution: ResolutionBucket}); len(page.Rows) > 0 {
			saved = page.To
		}
		if lost := (g.now() - saved) / 1000; lost > 200 {
			t.Fatalf("a power cut loses %d s", lost)
		}
	}
}

func TestSecondWriterCannotOverwrite(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/history"
	first, second := &store{path: path}, &store{path: path}
	mustAppend(t, first, testBuckets(0, 1))
	if err := second.append(testBuckets(1, 1)); err == nil {
		t.Error("a second writer was let in")
	}
	mustAppend(t, first, testBuckets(2, 1))
	first.close()
	// The first one has gone, as after a restart.
	mustAppend(t, second, testBuckets(3, 1))
	if rows := storedRows(t, second); len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	second.close()
}

func TestSmallStepBackPutsAReadingIntoItsOwnBucket(t *testing.T) {
	t.Parallel()
	for name, flushed := range map[string]bool{"bucket before in memory": false, "bucket before on the disk": true} {
		t.Run(name, func(t *testing.T) {
			g := newRig(t, testStart, true)
			g.Record(Reading{MilliVolts: 1})
			if flushed {
				g.Flush()
			}
			g.advance(11 * time.Second)
			g.Record(Reading{MilliVolts: 11})
			g.jump(-3 * time.Second)
			g.Record(Reading{MilliVolts: 8})
			g.advance(3 * time.Second)
			g.Record(Reading{MilliVolts: 12})
			g.Flush()
			count := 0
			for _, row := range g.all(Query{Resolution: ResolutionBucket}) {
				count += row.Readings
				second := (row.Time - testStart.UnixMilli()) / 1000
				if int64(row.MilliVolts[0]) < second || int64(row.MilliVolts[2]) >= second+10 {
					t.Errorf("the bucket of second %d has the readings of second %d to %d", second, row.MilliVolts[0], row.MilliVolts[2])
				}
			}
			if count != 4 {
				t.Errorf("%d readings, want 4", count)
			}
		})
	}
}

func TestClockAfterTheRangeOfTheFileIsNotSet(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(100)
	g.jump(time.Date(2107, 1, 1, 0, 0, 0, 0, time.UTC).Sub(testStart))
	g.run(100)
	g.Flush()
	rows := g.all(Query{Resolution: ResolutionBucket})
	if len(rows) != 20 {
		t.Fatalf("got %d buckets, want 20", len(rows))
	}
	checkSteps(t, rows, testStart.UnixMilli(), 10_000)
}

func TestBucketCountsManyReadings(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	for range 300 {
		g.Record(Reading{})
		g.advance(30 * time.Millisecond)
	}
	g.Flush()
	if rows := g.all(Query{Resolution: ResolutionBucket}); len(rows) != 1 || rows[0].Readings != 300 {
		t.Fatalf("got %+v, want 300 readings", rows)
	}
}

func TestOversizedFileIsCut(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	if err := os.WriteFile(g.path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(g.path, 10*StoreBytes); err != nil {
		t.Fatal(err)
	}
	g.query(Query{Resolution: ResolutionBucket})
	if info, err := os.Stat(g.path); err != nil || info.Size() > StoreBytes {
		t.Fatalf("the file has %d bytes: %v", info.Size(), err)
	}
}
