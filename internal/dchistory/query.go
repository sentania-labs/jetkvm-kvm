package dchistory

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Resolutions of a query.
const (
	ResolutionAuto   = "auto"
	ResolutionSecond = "1s"
	ResolutionBucket = "10s"
)

// ErrBadQuery is the cause of each error that a wrong query gives.
var ErrBadQuery = errors.New("invalid query")

// Query asks for rows. With a Cursor the answer goes on where the one that
// gave the cursor ended, and Since is not used.
type Query struct {
	Since      int64 // Unix time in milliseconds, 0 for everything
	Resolution string
	Limit      int // 0 for MaxRows
	Cursor     string
	MaxRows    int
}

// Row is one reading, or one bucket of readings. A reading has Readings 1 and
// the same minimum, average and maximum.
type Row struct {
	Time       int64  `json:"time"` // Unix time in milliseconds
	Readings   int    `json:"readings"`
	On         bool   `json:"isOn"`
	Changed    bool   `json:"changed"`
	MilliVolts Values `json:"mV"`
	MilliAmps  Values `json:"mA"`
	MilliWatts Values `json:"mW"`
	// RestoreState is only known for a reading.
	RestoreState *int8 `json:"restoreState,omitempty"`
}

// Page is the answer to a Query. From and To are the time that its rows cover,
// 0 without rows.
type Page struct {
	Resolution string `json:"resolution"`
	From       int64  `json:"from"`
	To         int64  `json:"to"`
	Rows       []Row  `json:"rows"`
	More       bool   `json:"more"`
	// Missed tells that rows after the cursor are gone, or may be.
	Missed bool   `json:"missed"`
	Cursor string `json:"cursor"`
	// ClockSet is false while the KVM does not know the time.
	ClockSet bool `json:"clockSet"`
}

// cursor is a position in the rows of one resolution.
type cursor struct {
	resolution string
	// next is the sequence number to go on from. run and last are the run and
	// the time of the row before it, or 0. They show whether next still
	// counts the same rows.
	next uint64
	run  uint64
	last int64
	// Rows before the sequence number filterEnd, which are those that the
	// first query found, are left out when they are older than since. Later
	// ones are not, so a client that follows gets them also when the clock
	// was set back.
	filterEnd uint64
	since     int64
}

func (c cursor) String() string {
	return fmt.Sprintf("%s.%d.%d.%d.%d.%d", c.resolution, c.run, c.next, c.last, c.filterEnd, c.since)
}

func parseCursor(text string) (c cursor, err error) {
	bad := fmt.Errorf("%w: the cursor is not one that this method returned", ErrBadQuery)
	parts := strings.Split(text, ".")
	if len(parts) != 6 || (parts[0] != ResolutionSecond && parts[0] != ResolutionBucket) {
		return c, bad
	}
	c.resolution = parts[0]
	for i, to := range map[int]*uint64{1: &c.run, 2: &c.next, 4: &c.filterEnd} {
		if *to, err = strconv.ParseUint(parts[i], 10, 63); err != nil {
			return c, bad
		}
	}
	for i, to := range map[int]*int64{3: &c.last, 5: &c.since} {
		if *to, err = strconv.ParseInt(parts[i], 10, 64); err != nil || *to < 0 {
			return c, bad
		}
	}
	return c, nil
}

// Query returns the rows in the order they were recorded.
func (r *Recorder) Query(q Query) (*Page, error) {
	limit := q.MaxRows
	if q.Limit < 0 || q.Since < 0 {
		return nil, fmt.Errorf("%w: since and limit must not be negative", ErrBadQuery)
	}
	if q.Limit > 0 {
		limit = min(q.Limit, q.MaxRows)
	}
	switch q.Resolution {
	case "":
		q.Resolution = ResolutionAuto
	case ResolutionAuto, ResolutionSecond, ResolutionBucket:
	default:
		return nil, fmt.Errorf("%w: resolution must be %s, %s or %s", ErrBadQuery, ResolutionAuto, ResolutionSecond, ResolutionBucket)
	}

	r.mu.Lock()
	now, _ := r.nowLocked()
	clockSet := r.clockSet
	r.mu.Unlock()

	var at *cursor
	if q.Cursor != "" {
		c, err := parseCursor(q.Cursor)
		if err != nil {
			return nil, err
		}
		if q.Resolution != ResolutionAuto && q.Resolution != c.resolution {
			return nil, fmt.Errorf("%w: the cursor is for the resolution %s", ErrBadQuery, c.resolution)
		}
		at, q.Resolution = &c, c.resolution
	}
	if q.Resolution == ResolutionAuto {
		q.Resolution = ResolutionBucket
		if clockSet && q.Since > 0 && now-q.Since <= RecentAge.Milliseconds() {
			q.Resolution = ResolutionSecond
		}
	}

	page := &Page{Resolution: q.Resolution, Rows: []Row{}, ClockSet: clockSet}
	if q.Resolution == ResolutionSecond {
		r.queryRecent(page, at, q.Since, limit, now)
		return page, nil
	}
	return page, r.store.query(page, at, q.Since, limit, now, clockSet)
}

func (p *Page) add(row Row, length int64) {
	if len(p.Rows) == 0 || row.Time < p.From {
		p.From = row.Time
	}
	p.To = max(p.To, row.Time+length)
	p.Rows = append(p.Rows, row)
}

// take is the step of a query for one row. It returns false when the page is
// full, and then the cursor stays before that row. A row from before tooOld is
// left out; a client that has a cursor missed it.
func (p *Page) take(c *cursor, seq uint64, run uint32, limit int, tooOld, length int64, follows bool, row Row) bool {
	if wanted := seq >= c.filterEnd || row.Time >= c.since; wanted && row.Time < tooOld {
		p.Missed = p.Missed || follows
	} else if wanted {
		if len(p.Rows) == limit {
			p.More = true
			return false
		}
		p.add(row, length)
	}
	c.next, c.run, c.last = seq+1, uint64(run), row.Time
	return true
}

func (r *Recorder) queryRecent(page *Page, at *cursor, since int64, limit int, now int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	oldest, next := r.recent.oldest(), r.recent.next
	if !r.clockSet {
		// Readings without a time are not returned, and no cursor may pass
		// them.
		c := cursor{resolution: ResolutionSecond, run: uint64(r.run), next: oldest, filterEnd: oldest}
		if at != nil {
			c = *at
		} else if since > 0 {
			c.since, c.filterEnd = since, next
		}
		page.Cursor = c.String()
		return
	}

	c := cursor{resolution: ResolutionSecond, next: oldest, filterEnd: next, since: since}
	switch {
	case at == nil:
	case at.run != uint64(r.run) || at.next > next:
		// All that this process has is newer than what the client got.
		c.since, page.Missed = 0, true
	default:
		c = *at
		if c.next < oldest {
			c.next, page.Missed = oldest, true
		}
	}
	c.run = uint64(r.run)
	for seq := c.next; seq < next; seq++ {
		row := r.recent.at(seq)
		// Rows that are left out cost nothing but this test.
		if seq < c.filterEnd && row.time < c.since {
			c.next, c.last = seq+1, row.time
			continue
		}
		restore := row.restoreState
		if !page.take(&c, seq, r.run, limit, now-RecentAge.Milliseconds(), 0, at != nil, Row{
			Time: row.time, Readings: 1, On: row.on,
			MilliVolts:   Values{row.mV, row.mV, row.mV},
			MilliAmps:    Values{row.mA, row.mA, row.mA},
			MilliWatts:   Values{row.mW, row.mW, row.mW},
			RestoreState: &restore,
		}) {
			break
		}
	}
	page.Cursor = c.String()
}

func (s *store) query(page *Page, at *cursor, since int64, limit int, now int64, clockSet bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.openLocked(); err != nil {
		return fmt.Errorf("the history file cannot be read: %w", err)
	}
	var tooOld int64
	if clockSet {
		tooOld = now - Retention.Milliseconds()
	}

	c := cursor{resolution: ResolutionBucket, next: s.oldestLocked(), filterEnd: s.next, since: since}
	// Both limits let a first query skip blocks. A client that has a cursor is
	// told of rows that it missed for their age, so those are looked at.
	notBefore := max(since, tooOld)
	if at != nil {
		var err error
		if c, page.Missed, err = s.resumeLocked(*at); err != nil {
			return err
		}
		notBefore = c.since
	}
	full := false
	err := s.scanLocked(c.next, c.filterEnd, notBefore/1000, func(seq uint64, b storedBucket) bool {
		full = !page.take(&c, seq, b.run, limit, tooOld, bucketMs, at != nil, Row{
			Time: b.Start * 1000, Readings: b.Readings, On: b.On, Changed: b.Changed,
			MilliVolts: b.MilliVolts, MilliAmps: b.MilliAmps, MilliWatts: b.MilliWatts,
		})
		return !full
	})
	if err != nil {
		return err
	}
	if !full && c.next < s.next {
		// The scan skipped the end, or the last record is damaged.
		b, _, err := s.atLocked(s.next - 1)
		if err != nil {
			return err
		}
		c.next, c.run, c.last = s.next, uint64(b.run), b.Start*1000
	}
	page.Cursor = c.String()
	return nil
}

// resumeLocked returns where a client with a cursor goes on, and if it may have
// missed rows.
func (s *store) resumeLocked(c cursor) (cursor, bool, error) {
	oldest := s.oldestLocked()
	if c.next <= oldest {
		missed := c.next < oldest
		c.next = oldest
		return c, missed, nil
	}
	if c.next <= s.next {
		b, ok, err := s.atLocked(c.next - 1)
		if err != nil || c.run == 0 || (ok && uint64(b.run) == c.run && b.Start*1000 == c.last) {
			return c, false, err
		}
	}
	// Records were lost, and new ones may have their numbers. What was written
	// after the run of the cursor is new to the client. If nothing of that run
	// is left, all may be new.
	next := oldest
	err := s.scanLocked(oldest, 0, 0, func(seq uint64, b storedBucket) bool {
		if seq >= c.next {
			return false
		}
		if uint64(b.run) == c.run {
			next = seq + 1
		}
		return true
	})
	return cursor{resolution: c.resolution, next: next}, true, err
}
