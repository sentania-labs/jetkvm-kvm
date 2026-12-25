package dchistory

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// The history file is a ring of fixed-size records without a header. The
// record with the sequence number s is at offset (s % StoreRows) * recordSize,
// so the file never grows past StoreBytes: once it is full, a new record
// takes the place of the oldest one.
//
// A record, little endian:
//
//	 0  uint32     CRC-32 (IEEE) of the bytes 4 to 51
//	 4  uint32     run: a random number of the process that wrote it, not 0
//	 8  uint32     start of the bucket, Unix time in seconds
//	12  uint16     lap: s / StoreRows
//	14  uint16     bits 0 to 13: number of readings, bit 14: output on at the
//	               end, bit 15: output changed inside
//	16  9 * int32  min, avg, max of mV, then of mA, then of mW
//
// The checksum finds a record that a power cut left half written, and the lap
// tells a record from the one that had its place 30 days before. The run tells
// whether a cursor belongs to these records: when some were lost, others get
// their sequence numbers.
const (
	recordSize = 52

	// StoreRows is 30 days of 10-second buckets.
	StoreRows = 30 * 24 * 60 * 60 / BucketSeconds
	// StoreBytes is the largest size of the history file, 13,478,400 bytes.
	StoreBytes = StoreRows * recordSize

	maxReadings = 1<<14 - 1
	flagOn      = 1 << 14
	flagChanged = 1 << 15

	// blockRows is how many places of the ring share one entry in the index
	// that lets a search by time skip what is too old.
	blockRows = 1024
)

func encodeRecord(dst []byte, seq uint64, run uint32, b *Bucket) {
	binary.LittleEndian.PutUint32(dst[4:], run)
	binary.LittleEndian.PutUint32(dst[8:], uint32(b.Start))
	binary.LittleEndian.PutUint16(dst[12:], uint16(seq/StoreRows))
	readings := uint16(min(b.Readings, maxReadings))
	if b.On {
		readings |= flagOn
	}
	if b.Changed {
		readings |= flagChanged
	}
	binary.LittleEndian.PutUint16(dst[14:], readings)
	at := 16
	for _, v := range [...]*Values{&b.MilliVolts, &b.MilliAmps, &b.MilliWatts} {
		for _, n := range v {
			binary.LittleEndian.PutUint32(dst[at:], uint32(n))
			at += 4
		}
	}
	binary.LittleEndian.PutUint32(dst, crc32.ChecksumIEEE(dst[4:recordSize]))
}

// decodeRecord returns the record at a place of the ring, or false when it was
// never written or is damaged.
func decodeRecord(src []byte, place uint64) (seq uint64, b storedBucket, ok bool) {
	if binary.LittleEndian.Uint32(src) != crc32.ChecksumIEEE(src[4:recordSize]) {
		return 0, storedBucket{}, false
	}
	b.run = binary.LittleEndian.Uint32(src[4:])
	b.Start = int64(binary.LittleEndian.Uint32(src[8:]))
	readings := binary.LittleEndian.Uint16(src[14:])
	b.Readings = int(readings & maxReadings)
	b.On = readings&flagOn != 0
	b.Changed = readings&flagChanged != 0
	at := 16
	for _, v := range [...]*Values{&b.MilliVolts, &b.MilliAmps, &b.MilliWatts} {
		for i := range v {
			v[i] = int32(binary.LittleEndian.Uint32(src[at:]))
			at += 4
		}
	}
	return uint64(binary.LittleEndian.Uint16(src[12:]))*StoreRows + place, b, true
}

type storedBucket struct {
	Bucket
	run uint32
}

var errDiscarded = errors.New("the history was deleted")

// store is the history file. Its lock is held across disk access, so nothing
// that the serial reader waits for may take it.
type store struct {
	path string
	// run is written into each record.
	run uint32

	mu        sync.Mutex
	file      *os.File
	discarded bool
	// next is the sequence number that the next record gets. Everything
	// before it is on the disk: it moves only after a sync.
	next uint64
	// newest is the latest start in each block, over all the block ever held.
	newest [StoreRows/blockRows + 1]int64
	// buf is for reads, out for writes.
	buf []byte
	out []byte
}

func (s *store) openLocked() error {
	if s.discarded {
		return errDiscarded
	}
	if s.file != nil {
		return nil
	}
	file, err := os.OpenFile(s.path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	// Two writers would overwrite each other's records.
	if err := lockFile(file); err != nil {
		_ = file.Close()
		return fmt.Errorf("lock %s: %w", s.path, err)
	}
	if info, err := file.Stat(); err == nil && info.Size() > StoreBytes {
		if err := file.Truncate(StoreBytes); err != nil {
			_ = file.Close()
			return err
		}
	}
	// The name of a new file must survive a power cut too.
	if dir, err := os.Open(filepath.Dir(s.path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	s.file = file
	if err := s.loadLocked(); err != nil {
		s.closeLocked()
		return fmt.Errorf("read %s: %w", s.path, err)
	}
	return nil
}

// loadLocked finds the end of the ring: it is after the valid record with the
// highest sequence number. A record that a power cut damaged is not valid, so
// a torn end is dropped, and the next record overwrites it.
func (s *store) loadLocked() error {
	s.next = 0
	clear(s.newest[:])
	for place := uint64(0); place < StoreRows; {
		data, err := s.readLocked(place, StoreRows-place)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return nil
		}
		for ; len(data) > 0; data, place = data[recordSize:], place+1 {
			if seq, b, ok := decodeRecord(data, place); ok {
				s.next = max(s.next, seq+1)
				s.noteLocked(place, b.Start)
			}
		}
	}
	return nil
}

func (s *store) noteLocked(place uint64, start int64) {
	block := &s.newest[place/blockRows]
	*block = max(*block, start)
}

// readLocked returns the records from a place on: at most count, at most one
// block, and less at the end of the file.
func (s *store) readLocked(place, count uint64) ([]byte, error) {
	if s.buf == nil {
		s.buf = make([]byte, blockRows*recordSize)
	}
	count = min(count, blockRows-place%blockRows, StoreRows-place)
	n, err := s.file.ReadAt(s.buf[:count*recordSize], int64(place)*recordSize)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return s.buf[:n-n%recordSize], nil
}

func (s *store) oldestLocked() uint64 {
	if s.next <= StoreRows {
		return 0
	}
	return s.next - StoreRows
}

// append writes the buckets and returns when they are on the disk. After an
// error none of them counts as written, and the next call writes over them.
func (s *store) append(buckets []Bucket) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.openLocked(); err != nil {
		return err
	}
	for done := 0; done < len(buckets); {
		seq := s.next + uint64(done)
		place := seq % StoreRows
		run := min(len(buckets)-done, int(StoreRows-place))
		if size := run * recordSize; cap(s.out) < size {
			s.out = make([]byte, size)
		}
		out := s.out[:run*recordSize]
		for i := range run {
			encodeRecord(out[i*recordSize:], seq+uint64(i), s.run, &buckets[done+i])
		}
		if _, err := s.file.WriteAt(out, int64(place)*recordSize); err != nil {
			return err
		}
		done += run
	}
	if err := s.file.Sync(); err != nil {
		return err
	}
	for i := range buckets {
		s.noteLocked((s.next+uint64(i))%StoreRows, buckets[i].Start)
	}
	s.next += uint64(len(buckets))
	return nil
}

// atLocked returns one record, or false when it is gone or damaged.
func (s *store) atLocked(seq uint64) (storedBucket, bool, error) {
	if seq < s.oldestLocked() || seq >= s.next {
		return storedBucket{}, false, nil
	}
	place := seq % StoreRows
	data, err := s.readLocked(place, 1)
	if err != nil || len(data) == 0 {
		return storedBucket{}, false, err
	}
	found, b, ok := decodeRecord(data, place)
	return b, ok && found == seq, nil
}

// scanLocked calls visit for each record from seq on, in the order they were
// written, until visit returns false. Blocks that hold nothing from the time
// notBefore on are skipped while seq is before filterEnd.
func (s *store) scanLocked(seq, filterEnd uint64, notBefore int64, visit func(seq uint64, b storedBucket) bool) error {
	for seq < s.next {
		place := seq % StoreRows
		blockEnd := seq + min(blockRows-place%blockRows, StoreRows-place)
		if blockEnd <= filterEnd && s.newest[place/blockRows] < notBefore {
			seq = blockEnd
			continue
		}
		data, err := s.readLocked(place, s.next-seq)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			// The file is shorter than it was. The ring goes on at its
			// beginning.
			seq += StoreRows - place
			continue
		}
		for ; len(data) > 0; data, seq, place = data[recordSize:], seq+1, place+1 {
			found, b, ok := decodeRecord(data, place)
			if ok && found == seq && !visit(seq, b) {
				return nil
			}
		}
	}
	return nil
}

func (s *store) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
}

// discard deletes the file, for good: nothing is written after it.
func (s *store) discard() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discarded = true
	s.closeLocked()
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *store) closeLocked() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}
