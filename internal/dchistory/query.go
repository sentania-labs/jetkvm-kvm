package dchistory

import (
	"errors"
	"fmt"
	"math"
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
	// Missed tells that rows after the cursor are gone.
	Missed bool   `json:"missed"`
	Cursor string `json:"cursor"`
	// ClockSet is false while the KVM does not know the time.
	ClockSet bool `json:"clockSet"`
}

// cursor is a position in the rows of one resolution.
type cursor struct {
	resolution string
	// epoch is that of the recorder, for rows in memory.
	epoch uint64
	// next is the sequence number to go on from, and last the time of the
	// row before it, or 0. For rows on the disk, last also proves that the
	// file is still the one the cursor was made for.
	next uint64
	last int64
	// Rows before the sequence number filterEnd, which are those that the
	// first query found, are left out when they are older than since. Later
	// ones are not, so a client that follows gets them also when the clock
	// was set back.
	filterEnd uint64
	since     int64
}

func (c cursor) String() string {
	return fmt.Sprintf("%s.%d.%d.%d.%d.%d", c.resolution, c.epoch, c.next, c.last, c.filterEnd, c.since)
}

func parseCursor(text string) (c cursor, err error) {
	bad := fmt.Errorf("%w: the cursor is not one that this method returned", ErrBadQuery)
	parts := strings.Split(text, ".")
	if len(parts) != 6 || (parts[0] != ResolutionSecond && parts[0] != ResolutionBucket) {
		return c, bad
	}
	c.resolution = parts[0]
	for i, to := range map[int]*uint64{1: &c.epoch, 2: &c.next, 4: &c.filterEnd} {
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
		if clockSet && q.Since > 0 && now-q.Since <= RecentRows*1000 {
			q.Resolution = ResolutionSecond
		}
	}

	page := &Page{Resolution: q.Resolution, Rows: []Row{}, ClockSet: clockSet}
	if q.Resolution == ResolutionSecond {
		r.queryRecent(page, at, q.Since, limit)
		return page, nil
	}
	return page, r.store.query(page, at, q.Since, limit, now, clockSet)
}

// position is where a query starts: at the cursor when it fits the rows from
// oldest to next, else at the time that the cursor or the query names.
func position(at *cursor, fits bool, resolution string, oldest, next uint64, since int64) (c cursor, missed bool) {
	switch {
	case at == nil:
		return cursor{resolution: resolution, next: oldest, filterEnd: next, since: since}, false
	case !fits:
		// The rows that the cursor counted are gone. Go on after the time of
		// the last one that the client got.
		c = cursor{resolution: resolution, next: oldest, last: at.last, filterEnd: next, since: at.since}
		if at.last > 0 {
			c.since = at.last + 1
		}
		return c, true
	case at.next < oldest:
		c = *at
		c.next = oldest
		return c, true
	}
	return *at, false
}

func (p *Page) add(row Row, length int64) {
	if len(p.Rows) == 0 || row.Time < p.From {
		p.From = row.Time
	}
	p.To = max(p.To, row.Time+length)
	p.Rows = append(p.Rows, row)
}

// take is the step of a query for one row. It returns false when the page is
// full, and then the cursor stays before that row.
func (p *Page) take(c *cursor, seq uint64, limit int, hidden bool, length int64, row Row) bool {
	if !hidden && (seq >= c.filterEnd || row.Time >= c.since) {
		if len(p.Rows) == limit {
			p.More = true
			return false
		}
		p.add(row, length)
	}
	c.next, c.last = seq+1, row.Time
	return true
}

func (r *Recorder) queryRecent(page *Page, at *cursor, since int64, limit int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.recent.next
	if !r.clockSet {
		// Readings without a time are not returned, and no cursor may pass
		// them.
		c := cursor{resolution: ResolutionSecond, epoch: r.epoch, next: r.recent.oldest(), filterEnd: r.recent.oldest()}
		if at != nil {
			c = *at
		} else if since > 0 {
			c.since, c.filterEnd = since, next
		}
		page.Cursor = c.String()
		return
	}

	fits := at != nil && at.epoch == r.epoch && at.next <= next
	c, missed := position(at, fits, ResolutionSecond, r.recent.oldest(), next, since)
	c.epoch = r.epoch
	page.Missed = missed
	for seq := c.next; seq < next; seq++ {
		row := r.recent.at(seq)
		// Rows that are left out cost nothing but this test.
		if seq < c.filterEnd && row.time < c.since {
			c.next, c.last = seq+1, row.time
			continue
		}
		restore := row.restoreState
		if !page.take(&c, seq, limit, false, 0, Row{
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
	tooOld, tooNew := int64(0), int64(math.MaxInt64)
	if clockSet {
		tooOld, tooNew = now-Retention.Milliseconds(), now+jumpMs
	}

	oldest := s.oldestLocked()
	fits := false
	if at != nil && at.next <= s.next {
		switch {
		case at.next == 0 || at.next <= oldest || at.last == 0:
			fits = true
		default:
			b, ok, err := s.atLocked(at.next - 1)
			if err != nil {
				return err
			}
			fits = ok && b.Start*1000 == at.last
		}
	}
	c, missed := position(at, fits, ResolutionBucket, oldest, s.next, since)
	page.Missed = missed

	// Everything that is too old is left out, and everything before since
	// among the rows of the first query. Both let the scan skip blocks.
	skipEnd, notBefore := c.filterEnd, max(c.since, tooOld)
	if c.next >= c.filterEnd {
		skipEnd, notBefore = s.next, tooOld
	}
	full := false
	err := s.scanLocked(c.next, skipEnd, notBefore/1000, func(seq uint64, b Bucket) bool {
		row := Row{
			Time: b.Start * 1000, Readings: b.Readings, On: b.On, Changed: b.Changed,
			MilliVolts: b.MilliVolts, MilliAmps: b.MilliAmps, MilliWatts: b.MilliWatts,
		}
		// A row from the future was written while the clock was wrong. A
		// client that follows gets it, for others its time comes.
		hidden := row.Time < tooOld || (seq < c.filterEnd && row.Time > tooNew)
		full = !page.take(&c, seq, limit, hidden, bucketMs, row)
		return !full
	})
	if err != nil {
		return err
	}
	if !full && c.next < s.next {
		// The scan skipped the end, or the last record is damaged.
		b, ok, err := s.atLocked(s.next - 1)
		if err != nil {
			return err
		}
		c.next, c.last = s.next, 0
		if ok {
			c.last = b.Start * 1000
		}
	}
	page.Cursor = c.String()
	return nil
}
