// Package dchistory keeps the readings of the DC power extension: each one of
// the last hour in memory, and 10-second buckets of the last 30 days in a file
// of a fixed size.
//
// # Time
//
// The clock of a KVM can be wrong after a start, until the network gives the
// time. Between two readings time is therefore taken from the monotonic clock,
// and the wall clock only says where that stretch lies:
//
//   - A clock before Options.Earliest is not set. Readings are kept, but not
//     returned and not written. A clock that was set and falls back to such a
//     time is ignored.
//   - When the clock is set or jumps by 10 seconds or more, everything that is
//     still in memory moves with it, because it was measured that long ago.
//   - Buckets reach the disk only when the time is confirmed: by time sync, or
//     because the clock was set and did not jump for ConfirmAfter, which is
//     for a KVM without a time server.
//   - What is on the disk stays as it is. Records have a sequence number, and
//     neither their place in the file nor the paging depends on their time.
//     No record is deleted for its age: one older than 30 days is left out of
//     the answers and overwritten when its place is needed. A clock that is
//     wrong for a while thus cannot empty the file. A record that such a clock
//     dated in the future is left out of new queries until that time.
package dchistory

import (
	"math"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

const (
	// BucketSeconds is the length of a bucket on the disk.
	BucketSeconds = 10
	// RecentRows is one hour of readings, one a second.
	RecentRows = 60 * 60
	// Retention is the age up to which buckets are returned.
	Retention = 30 * 24 * time.Hour

	// FlushAfter is how long a finished bucket waits to be written with
	// others. A power cut loses that, plus the bucket that was being filled
	// and one tick: at most 200 seconds of readings.
	FlushAfter = 3 * time.Minute
	// TickInterval is how often the recorder looks if there is work.
	TickInterval = 10 * time.Second
	// ConfirmAfter is how long a clock that time sync has not confirmed must
	// run without a jump before buckets are written with its time.
	ConfirmAfter = 5 * time.Minute

	// pendingRows is how many finished buckets wait in memory while the time
	// is not known or the disk cannot be written: one hour. Then the oldest
	// one is dropped.
	pendingRows = 60 * 60 / BucketSeconds

	bucketMs = BucketSeconds * 1000
	// jumpMs is the change of the clock that counts as a jump. A smaller one
	// is a correction: later readings follow it, earlier ones stay.
	jumpMs = bucketMs
)

// Values are the minimum, the average and the maximum.
type Values [3]int32

// Bucket sums up the readings of 10 seconds.
type Bucket struct {
	// Start is the Unix time in seconds.
	Start    int64
	Readings int
	// On is the state of the output at the last reading, and Changed tells
	// that not all readings of the bucket had that state.
	On         bool
	Changed    bool
	MilliVolts Values
	MilliAmps  Values
	MilliWatts Values
}

// Reading is what the extension sends once a second.
type Reading struct {
	On                                bool
	RestoreState                      int
	MilliVolts, MilliAmps, MilliWatts float64
}

type recentRow struct {
	time         int64 // Unix time in milliseconds
	mV, mA, mW   int32
	restoreState int8
	on           bool
}

// ring keeps the newest rows. Each row has a sequence number.
type ring[T any] struct {
	rows []T
	next uint64
	size uint64
}

func newRing[T any](rows int) ring[T] { return ring[T]{rows: make([]T, rows)} }

func (r *ring[T]) oldest() uint64   { return r.next - r.size }
func (r *ring[T]) at(seq uint64) *T { return &r.rows[seq%uint64(len(r.rows))] }

func (r *ring[T]) push(row T) (dropped bool) {
	*r.at(r.next) = row
	r.next++
	if r.size == uint64(len(r.rows)) {
		return true
	}
	r.size++
	return false
}

// dropBefore forgets the rows before a sequence number.
func (r *ring[T]) dropBefore(seq uint64) {
	if seq > r.oldest() {
		r.size = r.next - min(seq, r.next)
	}
}

type sums struct {
	min, max int32
	sum      int64
}

func (s *sums) add(v int32, first bool) {
	if first {
		*s = sums{min: v, max: v}
	}
	s.min, s.max = min(s.min, v), max(s.max, v)
	s.sum += int64(v)
}

func (s *sums) values(count int) Values {
	return Values{s.min, int32(math.Round(float64(s.sum) / float64(count))), s.max}
}

// openBucket is the bucket that readings are added to.
type openBucket struct {
	start      int64 // Unix time in milliseconds
	count      int
	on         bool
	changed    bool
	mV, mA, mW sums
}

func (o *openBucket) bucket() Bucket {
	return Bucket{
		Start:      o.start / 1000,
		Readings:   o.count,
		On:         o.on,
		Changed:    o.changed,
		MilliVolts: o.mV.values(o.count),
		MilliAmps:  o.mA.values(o.count),
		MilliWatts: o.mW.values(o.count),
	}
}

// waitingBucket is a finished bucket that is not on the disk yet.
type waitingBucket struct {
	Bucket
	closedAt int64 // on the monotonic clock, in milliseconds
}

// Clock returns the Unix time and the time on a clock that never jumps, both
// in milliseconds.
type Clock func() (wall, mono int64)

// SystemClock is the Clock of the system.
func SystemClock() Clock {
	start := time.Now()
	return func() (int64, int64) {
		now := time.Now()
		return now.UnixMilli(), now.Sub(start).Milliseconds()
	}
}

// Options configure a Recorder.
type Options struct {
	// Path is the history file. Its directory must exist.
	Path  string
	Clock Clock
	// Earliest is the earliest time that the clock can show when it is set.
	Earliest time.Time
	// Synced tells if time sync has set the clock.
	Synced func() bool
	Logger *zerolog.Logger
}

// Recorder keeps the readings. Record is called for each reading and never
// waits for the disk; Tick writes to it.
type Recorder struct {
	opts  Options
	store store
	// epoch tells cursors into the memory of this run from those of others.
	epoch uint64

	// flushMu is held by the one flush that runs, across disk access.
	flushMu     sync.Mutex
	batch       []Bucket
	writeFailed bool

	// mu guards what is below. It is never held across disk access.
	mu      sync.Mutex
	recent  ring[recentRow]
	waiting ring[waitingBucket]
	open    openBucket
	// offset is wall clock minus monotonic clock, as last accepted.
	offset int64
	// clockSet tells that offset comes from a clock that is set, and
	// steadySince is the monotonic time since when it has not jumped.
	clockSet    bool
	steadySince int64
	started     bool
	dropped     int
}

// New returns a Recorder. It does not touch the disk.
func New(opts Options) *Recorder {
	return &Recorder{
		opts:  opts,
		store: store{path: opts.Path},
		epoch: uint64(rand.Uint32()),
	}
}

func roundInt32(v float64) int32 {
	return int32(math.Round(min(max(v, math.MinInt32), math.MaxInt32)))
}

// Record adds a reading.
func (r *Recorder) Record(reading Reading) {
	if math.IsNaN(reading.MilliVolts) || math.IsNaN(reading.MilliAmps) || math.IsNaN(reading.MilliWatts) {
		return
	}
	mV, mA, mW := roundInt32(reading.MilliVolts), roundInt32(reading.MilliAmps), roundInt32(reading.MilliWatts)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recent.rows == nil {
		// Only a KVM with the extension needs this memory.
		r.recent = newRing[recentRow](RecentRows)
		r.waiting = newRing[waitingBucket](pendingRows)
	}
	now, mono := r.nowLocked()

	r.recent.push(recentRow{
		time: now, mV: mV, mA: mA, mW: mW,
		restoreState: int8(min(max(reading.RestoreState, math.MinInt8), math.MaxInt8)),
		on:           reading.On,
	})

	start := now - now%bucketMs
	// After a small step back of the clock the bucket stays open until the
	// clock has caught up.
	if r.open.count > 0 && start > r.open.start {
		r.closeBucketLocked(mono)
	}
	o := &r.open
	first := o.count == 0
	if first {
		*o = openBucket{start: start, on: reading.On}
	}
	o.changed = o.changed || o.on != reading.On
	o.on = reading.On
	o.mV.add(mV, first)
	o.mA.add(mA, first)
	o.mW.add(mW, first)
	o.count++
}

// nowLocked reads the clocks and follows a change of the wall clock.
func (r *Recorder) nowLocked() (now, mono int64) {
	wall, mono := r.opts.Clock()
	offset := wall - mono
	set := wall >= r.opts.Earliest.UnixMilli()

	switch jump := offset - r.offset; {
	case !r.started:
		r.started = true
		r.offset, r.clockSet, r.steadySince = offset, set, mono
	case !set:
		// Not set yet, or it was set and fell back: the time goes on from
		// what is known.
	case !r.clockSet || jump >= jumpMs || jump <= -jumpMs:
		r.offset, r.clockSet, r.steadySince = offset, true, mono
		r.moveLocked(jump)
	default:
		r.offset = offset
	}
	return mono + r.offset, mono
}

// moveLocked corrects the time of all that is in memory. Buckets stay on the
// 10-second grid, so their start is off by up to 5 seconds.
func (r *Recorder) moveLocked(by int64) {
	for seq := r.recent.oldest(); seq < r.recent.next; seq++ {
		r.recent.at(seq).time += by
	}
	grid := int64(math.Round(float64(by)/bucketMs)) * bucketMs
	for seq := r.waiting.oldest(); seq < r.waiting.next; seq++ {
		r.waiting.at(seq).Start += grid / 1000
	}
	r.open.start += grid
}

func (r *Recorder) closeBucketLocked(mono int64) {
	if r.waiting.push(waitingBucket{Bucket: r.open.bucket(), closedAt: mono}) {
		r.dropped++
	}
	r.open = openBucket{}
}

// Tick finishes a bucket whose time is over and writes the finished ones when
// the oldest has waited long enough. Call it every TickInterval.
func (r *Recorder) Tick() { r.flush(false) }

// Flush writes everything, also the bucket that is being filled.
func (r *Recorder) Flush() { r.flush(true) }

func (r *Recorder) flush(all bool) {
	synced := r.opts.Synced()

	r.flushMu.Lock()
	defer r.flushMu.Unlock()

	r.mu.Lock()
	now, mono := r.nowLocked()
	if r.open.count > 0 && (all || now >= r.open.start+bucketMs) {
		r.closeBucketLocked(mono)
	}
	confirmed := r.clockSet && (synced || mono-r.steadySince >= ConfirmAfter.Milliseconds())
	due := r.waiting.size > 0 &&
		(all || mono-r.waiting.at(r.waiting.oldest()).closedAt >= FlushAfter.Milliseconds())
	if !confirmed || !due {
		r.mu.Unlock()
		return
	}
	r.batch = r.batch[:0]
	for seq := r.waiting.oldest(); seq < r.waiting.next; seq++ {
		r.batch = append(r.batch, r.waiting.at(seq).Bucket)
	}
	end := r.waiting.next
	r.mu.Unlock()

	if err := r.store.append(r.batch); err != nil {
		if !r.writeFailed {
			r.opts.Logger.Warn().Err(err).Msg("DC power history cannot be written, will try again")
		}
		r.writeFailed = true
		return
	}
	r.writeFailed = false

	r.mu.Lock()
	r.waiting.dropBefore(end)
	dropped := r.dropped
	r.dropped = 0
	r.mu.Unlock()
	if dropped > 0 {
		r.opts.Logger.Warn().Int("buckets", dropped).Msg("DC power history: buckets were dropped before they could be written")
	}
}

// Run calls Tick until stop is closed.
func (r *Recorder) Run(stop <-chan struct{}) {
	ticker := time.NewTicker(TickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			r.Tick()
		case <-stop:
			return
		}
	}
}

// Close writes everything and closes the file.
func (r *Recorder) Close() {
	r.Flush()
	r.store.close()
}
