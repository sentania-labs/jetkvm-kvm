package dchistory

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func testBuckets(first, count int) []Bucket {
	buckets := make([]Bucket, count)
	for i := range buckets {
		n := int32(first + i)
		buckets[i] = Bucket{
			Start: testStart.Unix() + int64(n)*BucketSeconds, Readings: 10, On: n%2 == 0, Changed: n%3 == 0,
			MilliVolts: Values{n, n + 1, n + 2}, MilliAmps: Values{-n, 0, n}, MilliWatts: Values{n, n, n},
		}
	}
	return buckets
}

func mustAppend(t testing.TB, s *store, buckets []Bucket) {
	t.Helper()
	if err := s.append(buckets); err != nil {
		t.Fatal(err)
	}
}

func storedRows(t testing.TB, s *store) []Bucket {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.openLocked(); err != nil {
		t.Fatal(err)
	}
	var rows []Bucket
	if err := s.scanLocked(s.oldestLocked(), 0, 0, func(_ uint64, b storedBucket) bool {
		rows = append(rows, b.Bucket)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

// fullStore holds more than fits, so its ring has wrapped.
func fullStore(t testing.TB, path string, total int) *store {
	s := &store{path: path}
	for at := 0; at < total; at += 5000 {
		mustAppend(t, s, testBuckets(at, min(5000, total-at)))
	}
	return s
}

func TestStoreHasAFixedSize(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "history")
	const total = StoreRows + 12_345
	s := fullStore(t, path, total)
	for _, reopened := range []bool{false, true} {
		if reopened {
			s.close()
		}
		if rows := storedRows(t, s); !slices.Equal(rows, testBuckets(total-StoreRows, StoreRows)) {
			t.Fatalf("got %d rows, or wrong ones (reopened: %v)", len(rows), reopened)
		}
	}
	s.close()
	info, err := os.Stat(path)
	if err != nil || info.Size() != StoreBytes || StoreBytes != 13_478_400 {
		t.Fatalf("the file has %d bytes, want %d: %v", info.Size(), StoreBytes, err)
	}
}

// A power cut can leave any part of the last batch. Everything before it is
// kept, whole records of it too, and the next batch goes on after them.
func TestTornTail(t *testing.T) {
	t.Parallel()
	const kept, batch = 40, 18
	dir := t.TempDir()
	whole := &store{path: filepath.Join(dir, "whole")}
	mustAppend(t, whole, testBuckets(0, kept))
	mustAppend(t, whole, testBuckets(kept, batch))
	whole.close()
	data, err := os.ReadFile(whole.path)
	if err != nil {
		t.Fatal(err)
	}

	check := func(what string, cut int, content []byte, survive int) {
		t.Helper()
		s := &store{path: filepath.Join(dir, "cut")}
		if err := os.WriteFile(s.path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		defer s.close()
		if rows := storedRows(t, s); !slices.Equal(rows, testBuckets(0, survive)) {
			t.Fatalf("%s at byte %d: %d rows are left, want %d", what, cut, len(rows), survive)
		}
		mustAppend(t, s, testBuckets(survive, 3))
		s.close()
		if rows := storedRows(t, s); !slices.Equal(rows, testBuckets(0, survive+3)) {
			t.Fatalf("%s at byte %d: wrong rows after the next batch", what, cut)
		}
	}
	for cut := kept * recordSize; cut <= len(data); cut++ {
		check("file cut", cut, data[:cut], cut/recordSize)
		// The file system may have grown the file before the data arrived.
		zeroed := make([]byte, len(data))
		copy(zeroed, data[:cut])
		survive := cut / recordSize
		// The last bytes of a record can be zero anyway.
		if survive < kept+batch && slices.Equal(zeroed[:(survive+1)*recordSize], data[:(survive+1)*recordSize]) {
			survive++
		}
		check("zeros from", cut, zeroed, survive)
	}
}

// Once the ring is full, a batch overwrites the oldest rows. A cut then
// leaves a mix of new and old bytes.
func TestTornOverwrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "history")
	s := fullStore(t, path, StoreRows+100)
	s.close()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	old := make([]byte, 2*recordSize)
	if _, err := file.ReadAt(old, 100*recordSize); err != nil {
		t.Fatal(err)
	}
	next := make([]byte, 2*recordSize)
	for i, b := range testBuckets(StoreRows+100, 2) {
		encodeRecord(next[i*recordSize:], StoreRows+100+uint64(i), 0, &b)
	}
	const offset = 100 * recordSize
	// Each cut needs a scan of the whole file, so not every byte is tried.
	for _, cut := range []int{1, 4, 10, 20, 51, 52, 53, 60, 103} {
		if _, err := file.WriteAt(next[:cut], offset); err != nil {
			t.Fatal(err)
		}
		s := &store{path: path}
		rows := storedRows(t, s)
		s.close()
		// A cut in front of bytes that do not change leaves a whole record.
		mixed := append(slices.Clone(next[:cut]), old[cut:]...)
		whole := cut / recordSize
		if whole < 2 && slices.Equal(mixed[:(whole+1)*recordSize], next[:(whole+1)*recordSize]) {
			whole++
		}
		last := testBuckets(StoreRows+100+whole-1, 1)[0]
		if rows[len(rows)-1] != last {
			t.Fatalf("cut at %d: the last row is %+v, want %+v", cut, rows[len(rows)-1], last)
		}
		// Only the row that was being overwritten may be missing.
		if len(rows) < StoreRows-1 {
			t.Fatalf("cut at %d: %d rows are left", cut, len(rows))
		}
	}
}

func TestDamagedRowIsLeftOut(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "history")
	s := &store{path: path}
	mustAppend(t, s, testBuckets(0, 30))
	s.close()
	data, _ := os.ReadFile(path)
	data[10*recordSize+20] ^= 1
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	want := append(testBuckets(0, 10), testBuckets(11, 19)...)
	if rows := storedRows(t, s); !slices.Equal(rows, want) {
		t.Fatalf("got %d rows", len(rows))
	}
	s.close()
}

func TestRetention(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	// One bucket an hour for 40 days: the file is far from full.
	for range 40 * 24 {
		g.Record(Reading{MilliVolts: 1})
		g.advance(time.Hour)
		g.Tick()
	}
	g.Flush()
	rows := g.all(Query{Resolution: ResolutionBucket})
	oldest := g.now() - Retention.Milliseconds()
	if len(rows) != 30*24 || rows[0].Time < oldest {
		t.Fatalf("got %d buckets from %d on, want %d from %d on", len(rows), rows[0].Time, 30*24, oldest)
	}
	if rows := g.all(Query{Resolution: ResolutionBucket, Since: testStart.UnixMilli()}); len(rows) != 30*24 {
		t.Fatalf("since the start: got %d buckets", len(rows))
	}
}

func TestPagingWhileReadingsArrive(t *testing.T) {
	t.Parallel()
	for _, resolution := range []string{ResolutionSecond, ResolutionBucket} {
		t.Run(resolution, func(t *testing.T) {
			g := newRig(t, testStart, true)
			g.run(3000)
			g.Flush()

			// Readings arrive from another goroutine, as from the extension.
			const more = 500
			done := make(chan struct{})
			go func() {
				defer close(done)
				for range more / 10 {
					g.run(10)
					g.Flush()
				}
			}()
			var rows []Row
			cursor, finished := "", false
			for {
				select {
				case <-done:
					finished = true
				default:
				}
				page := g.query(Query{Resolution: resolution, Limit: 7, Cursor: cursor})
				if len(page.Rows) > 7 || page.Missed {
					t.Fatalf("bad page: %d rows, missed %v", len(page.Rows), page.Missed)
				}
				rows = append(rows, page.Rows...)
				cursor = page.Cursor
				if finished && !page.More {
					break
				}
			}
			step, want := int64(1000), 3000+more
			if resolution == ResolutionBucket {
				step, want = 10_000, want/10
			}
			if len(rows) != want {
				t.Fatalf("got %d rows, want %d", len(rows), want)
			}
			checkSteps(t, rows, testStart.UnixMilli(), step)
		})
	}
}

func TestWalkOfAFullStore(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	fullStore(t, g.path, StoreRows+777).close()
	g.advance((StoreRows + 777) * BucketSeconds * time.Second)
	rows := g.all(Query{Resolution: ResolutionBucket, MaxRows: 5000})
	if len(rows) != StoreRows {
		t.Fatalf("got %d rows, want %d", len(rows), StoreRows)
	}
	checkSteps(t, rows, testStart.UnixMilli()+777*10_000, 10_000)

	for _, back := range []int{1, 1000, 1024, 1025, 100_000, StoreRows - 1} {
		since := g.now() - int64(back)*10_000
		page := g.query(Query{Resolution: ResolutionBucket, Since: since, Limit: 1})
		if page.Rows[0].Time != since {
			t.Fatalf("since %d starts at %d", since, page.Rows[0].Time)
		}
	}
}

func TestSinceAndCap(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(3000)
	g.Flush()
	for _, q := range []Query{{}, {Limit: 1_000_000}, {Resolution: ResolutionSecond}} {
		q.MaxRows = 50
		if page := g.query(q); len(page.Rows) != 50 || !page.More {
			t.Fatalf("%+v: got %d rows, more %v", q, len(page.Rows), page.More)
		}
	}
	since := testStart.UnixMilli() + 1_000_500
	page := g.query(Query{Since: since})
	if page.Resolution != ResolutionSecond || page.Rows[0].Time != since+500 {
		t.Fatalf("since: %s from %d", page.Resolution, page.From)
	}
	page = g.query(Query{Since: g.now() - 2*3_600_000})
	if page.Resolution != ResolutionBucket || len(page.Rows) != 300 || page.More {
		t.Fatalf("two hours: %s, %d rows", page.Resolution, len(page.Rows))
	}
	page = g.query(Query{Since: g.now() + 1000})
	if len(page.Rows) != 0 || page.More || page.From != 0 {
		t.Fatalf("the future: %+v", page)
	}
}

func TestCursorAfterARestart(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(1000)
	g.Flush()
	_, buckets := g.follow(Query{Resolution: ResolutionBucket})
	_, readings := g.follow(Query{Resolution: ResolutionSecond})
	last := g.now() - 1000

	g.restart()
	g.run(1200)
	g.Flush()
	page := g.query(Query{Cursor: buckets})
	if page.Missed || len(page.Rows) != 120 {
		t.Fatalf("buckets: missed %v, %d rows", page.Missed, len(page.Rows))
	}
	page = g.query(Query{Cursor: readings, MaxRows: 5000})
	if !page.Missed || len(page.Rows) != 1200 || page.Rows[0].Time != last+1000 {
		t.Fatalf("readings: missed %v, %d rows from %d", page.Missed, len(page.Rows), page.From)
	}

	// The file was deleted: the numbers start again.
	g.store.close()
	if err := os.Remove(g.path); err != nil {
		t.Fatal(err)
	}
	g.restart()
	g.run(2000)
	g.Flush()
	page = g.query(Query{Cursor: buckets})
	if !page.Missed || len(page.Rows) != 200 {
		t.Fatalf("new file: missed %v, %d rows", page.Missed, len(page.Rows))
	}
	if page = g.query(Query{Cursor: page.Cursor}); page.Missed || len(page.Rows) != 0 {
		t.Fatalf("after it: missed %v, %d rows", page.Missed, len(page.Rows))
	}
}

func TestCursorThatIsTooOld(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(10)
	cursor := g.query(Query{Resolution: ResolutionSecond}).Cursor
	g.run(hourOfReadings + 50)
	page := g.query(Query{Cursor: cursor})
	if !page.Missed || page.Rows[0].Time != g.now()-3_600_000 {
		t.Fatalf("missed %v, from %d", page.Missed, page.From)
	}
}

func TestBadQueries(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	g.run(10)
	for _, q := range []Query{
		{Resolution: "5m"},
		{Since: -1},
		{Limit: -1},
		{Cursor: "x"},
		{Cursor: "1s.1.2.3.4"},
		{Cursor: "auto.0.0.0.0.0"},
		{Cursor: "1s.0.-1.0.0.0"},
		{Cursor: "10s.0.0.0.0.0", Resolution: ResolutionSecond},
	} {
		if _, err := g.Query(q); err == nil {
			t.Errorf("%+v was accepted", q)
		}
	}
	// A made-up cursor gives an answer, not a crash.
	for _, c := range []string{"10s.0.9223372036854775807.1.0.0", "1s.0.9223372036854775807.1.0.0", "10s.0.0.0.9223372036854775807.9223372036854775807"} {
		g.query(Query{Cursor: c})
	}
}

func TestQueriesAndFlushesAtTheSameTime(t *testing.T) {
	t.Parallel()
	g := newRig(t, testStart, true)
	var wg sync.WaitGroup
	for _, work := range []func(){
		func() { g.run(5) },
		g.Flush,
		func() { _, _ = g.Query(Query{Resolution: ResolutionBucket, MaxRows: 5}) },
		func() { _, _ = g.Query(Query{Resolution: ResolutionSecond, MaxRows: 5}) },
	} {
		wg.Go(func() {
			for range 50 {
				work()
			}
		})
	}
	wg.Wait()
}
