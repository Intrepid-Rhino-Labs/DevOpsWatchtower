// Package buffer keeps the agent's encoded batches on disk, numbered, until the collector acks them.
//
// Batches go into segment files named after the first seq they hold. A segment is deleted once every
// batch in it is acked, or, when the buffer is over its size or age cap, oldest first whether acked or
// not; batches lost that way are counted as dropped.
package buffer

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
)

type Options struct {
	MaxBytes     int64
	MaxAge       time.Duration
	SegmentBytes int64
	SegmentAge   time.Duration
	// Sync fsyncs after each append, so a batch survives a power cut as well as a crash.
	Sync bool
	Now  func() time.Time
}

func DefaultOptions() Options {
	return Options{
		MaxBytes: 64 << 20, MaxAge: 24 * time.Hour,
		SegmentBytes: 1 << 20, SegmentAge: 10 * time.Minute,
		Sync: true, Now: time.Now,
	}
}

// Record is one buffered batch. Data is the batch as given to Append; it is kept zstd compressed on disk.
type Record struct {
	Seq     uint64
	Written time.Time
	Data    []byte
}

const headerSize = 4 + 4 + 8 + 8 // length, crc, seq, written (unix ns)

const segmentPrefix, segmentSuffix = "seg-", ".wtb"

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

type segment struct {
	path     string
	firstSeq uint64 // from the file name; the seq its first record has or will have
	created  time.Time
	size     int64
	records  []recordPos
}

type recordPos struct {
	seq     uint64
	offset  int64
	written time.Time
}

func (s *segment) lastSeq() uint64 {
	if len(s.records) == 0 {
		return s.firstSeq - 1
	}
	return s.records[len(s.records)-1].seq
}

func (s *segment) newest() time.Time {
	if len(s.records) == 0 {
		return s.created
	}
	return s.records[len(s.records)-1].written
}

type Buffer struct {
	dir    string
	opts   Options
	stream string

	mu       sync.Mutex
	segments []*segment // oldest first; the last is open for appends
	active   *os.File
	nextSeq  uint64
	acked    uint64
	dropped  uint64
	total    int64
	damaged  []string

	savedAck   uint64
	savedAckAt time.Time
	enc        *zstd.Encoder
	dec        *zstd.Decoder

	// snapshot is Stats as of the last change, for readers that must not wait on the lock while an Append
	// syncs to a slow disk.
	snapshot atomic.Pointer[Stats]
}

// ackFile holds the highest acked seq, so a restarted agent does not resend what the collector has.
const ackFile = "acked"

// ackSaveEvery bounds how often the acked seq is written to disk. Losing the last second of acks only
// means those batches are sent again and skipped by the collector.
const ackSaveEvery = time.Second

// Open loads the buffer in dir, creating it if needed. A record cut short by a crash at the end of the
// newest segment is cut off. An older segment is cut off where it is damaged too, and the batches that
// followed in it count as dropped: losing them is better than an agent that cannot start, and so reports
// nothing at all. Damaged says what was lost.
func Open(dir string, opts Options) (*Buffer, error) {
	if opts.MaxBytes < 2*opts.SegmentBytes || opts.SegmentBytes <= 0 {
		return nil, fmt.Errorf("buffer: MaxBytes (%d) must be at least twice SegmentBytes (%d)", opts.MaxBytes, opts.SegmentBytes)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(true), zstd.WithWindowSize(1<<16))
	if err != nil {
		return nil, err
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(64<<20))
	if err != nil {
		return nil, err
	}
	b := &Buffer{dir: dir, opts: opts, nextSeq: 1, enc: enc, dec: dec}
	stream, err := loadStream(dir)
	if err != nil {
		return nil, err
	}
	b.stream = stream

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, segmentPrefix) || !strings.HasSuffix(name, segmentSuffix) {
			continue
		}
		first, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, segmentPrefix), segmentSuffix), 10, 64)
		if err != nil || first == 0 {
			return nil, fmt.Errorf("buffer: bad segment name %s", name)
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		b.segments = append(b.segments, &segment{path: filepath.Join(dir, name), firstSeq: first, created: info.ModTime()})
	}
	slices.SortFunc(b.segments, func(x, y *segment) int { return compareUint(x.firstSeq, y.firstSeq) })
	for i, s := range b.segments {
		if err := b.scan(s, i == len(b.segments)-1); err != nil {
			return nil, err
		}
		b.total += s.size
		b.nextSeq = max(b.nextSeq, s.lastSeq()+1)
	}
	if len(b.segments) == 0 {
		if err := b.newSegment(); err != nil {
			return nil, err
		}
	} else {
		last := b.segments[len(b.segments)-1]
		f, err := os.OpenFile(last.path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		b.active = f
	}
	if data, err := os.ReadFile(filepath.Join(dir, ackFile)); err == nil {
		if seq, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); err == nil {
			b.acked = min(seq, b.nextSeq-1)
			b.savedAck = b.acked
		}
	}
	// Seqs run on from one segment to the next, so any missing between two were lost to damage. Those the
	// collector already has are no loss.
	for i, s := range b.segments[1:] {
		before := b.segments[i]
		if from, to := max(before.lastSeq(), b.acked)+1, s.firstSeq-1; from <= to {
			b.dropped += to - from + 1
			b.damaged = append(b.damaged, fmt.Sprintf("%s: batches %d to %d are lost", before.path, from, to))
		}
	}
	b.publish()
	return b, nil
}

// Damaged names each segment Open found damaged and the batches lost with it, for the agent to log.
func (b *Buffer) Damaged() []string { return b.damaged }

func (b *Buffer) saveAck(now time.Time, force bool) error {
	if b.acked == b.savedAck || (!force && now.Sub(b.savedAckAt) < ackSaveEvery) {
		return nil
	}
	path := filepath.Join(b.dir, ackFile)
	if err := os.WriteFile(path+".tmp", []byte(strconv.FormatUint(b.acked, 10)+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	b.savedAck, b.savedAckAt = b.acked, now
	return nil
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// loadStream returns the buffer's stream id, making one the first time. A new buffer directory means a
// new stream, so the collector knows the seqs start again.
func loadStream(dir string) (string, error) {
	path := filepath.Join(dir, "stream")
	data, err := os.ReadFile(path)
	if err == nil && len(strings.TrimSpace(string(data))) > 0 {
		return strings.TrimSpace(string(data)), nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	stream := hex.EncodeToString(id[:])
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(stream+"\n"), 0o600); err != nil {
		return "", err
	}
	return stream, os.Rename(tmp, path)
}

func (b *Buffer) scan(s *segment, newest bool) error {
	f, err := os.Open(s.path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var offset int64
	expect := s.firstSeq
	for {
		rec, n, err := readRecord(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || rec.Seq != expect {
			// A crash mid-append leaves a partial record at the end of the newest segment; a power cut or a bad
			// disk can damage an older one. A read that failed for another reason may work next time.
			if newest || err == nil || errors.Is(err, errCorrupt) {
				if terr := os.Truncate(s.path, offset); terr != nil {
					return terr
				}
				break
			}
			return fmt.Errorf("buffer: %s at offset %d: %w", s.path, offset, err)
		}
		s.records = append(s.records, recordPos{seq: rec.Seq, offset: offset, written: rec.Written})
		offset += n
		expect++
	}
	s.size = offset
	return nil
}

var errCorrupt = errors.New("corrupt record")

func readRecord(r io.Reader) (Record, int64, error) {
	var h [headerSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return Record{}, 0, errCorrupt
		}
		return Record{}, 0, err
	}
	length := binary.LittleEndian.Uint32(h[0:4])
	sum := binary.LittleEndian.Uint32(h[4:8])
	if length > 64<<20 {
		return Record{}, 0, errCorrupt
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return Record{}, 0, errCorrupt
	}
	if crc32.Update(crc32.Checksum(h[8:], castagnoli), castagnoli, data) != sum {
		return Record{}, 0, errCorrupt
	}
	return Record{
		Seq:     binary.LittleEndian.Uint64(h[8:16]),
		Written: time.Unix(0, int64(binary.LittleEndian.Uint64(h[16:24]))),
		Data:    data,
	}, int64(headerSize) + int64(length), nil
}

func encodeRecord(rec Record) []byte {
	buf := make([]byte, headerSize+len(rec.Data))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(rec.Data)))
	binary.LittleEndian.PutUint64(buf[8:16], rec.Seq)
	binary.LittleEndian.PutUint64(buf[16:24], uint64(rec.Written.UnixNano()))
	copy(buf[headerSize:], rec.Data)
	binary.LittleEndian.PutUint32(buf[4:8], crc32.Update(crc32.Checksum(buf[8:headerSize], castagnoli), castagnoli, rec.Data))
	return buf
}

func (b *Buffer) newSegment() error {
	if b.active != nil {
		if err := b.active.Close(); err != nil {
			return err
		}
	}
	path := filepath.Join(b.dir, fmt.Sprintf("%s%020d%s", segmentPrefix, b.nextSeq, segmentSuffix))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	b.active = f
	b.segments = append(b.segments, &segment{path: path, firstSeq: b.nextSeq, created: b.opts.Now()})
	return nil
}

// Stream is the id the collector tracks this buffer's seqs under.
func (b *Buffer) Stream() string { return b.stream }

// Append stores the batch build encodes for the next seq, and returns that seq.
func (b *Buffer) Append(build func(seq uint64) ([]byte, error)) (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.publish()
	now := b.opts.Now()
	active := b.segments[len(b.segments)-1]
	if active.size >= b.opts.SegmentBytes || (len(active.records) > 0 && now.Sub(active.created) >= b.opts.SegmentAge) {
		if err := b.newSegment(); err != nil {
			return 0, err
		}
		active = b.segments[len(b.segments)-1]
	}
	data, err := build(b.nextSeq)
	if err != nil {
		return 0, err
	}
	rec := Record{Seq: b.nextSeq, Written: now, Data: b.enc.EncodeAll(data, nil)}
	buf := encodeRecord(rec)
	if _, err := b.active.Write(buf); err != nil {
		return 0, err
	}
	if b.opts.Sync {
		if err := b.active.Sync(); err != nil {
			return 0, err
		}
	}
	active.records = append(active.records, recordPos{seq: rec.Seq, offset: active.size, written: now})
	active.size += int64(len(buf))
	b.total += int64(len(buf))
	b.nextSeq++
	return rec.Seq, b.enforceCaps(now)
}

// enforceCaps deletes the oldest closed segments while the buffer is over its size cap or their newest
// batch is past the age cap.
func (b *Buffer) enforceCaps(now time.Time) error {
	for len(b.segments) > 1 {
		oldest := b.segments[0]
		if b.total <= b.opts.MaxBytes && now.Sub(oldest.newest()) <= b.opts.MaxAge {
			return nil
		}
		for _, r := range oldest.records {
			if r.seq > b.acked {
				b.dropped++
			}
		}
		if err := b.removeOldest(); err != nil {
			return err
		}
	}
	return nil
}

func (b *Buffer) removeOldest() error {
	oldest := b.segments[0]
	if err := os.Remove(oldest.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b.total -= oldest.size
	b.segments = b.segments[1:]
	return nil
}

// Pending returns up to max unacked batches, oldest first.
func (b *Buffer) Pending(max int) ([]Record, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Record
	for _, s := range b.segments {
		if s.lastSeq() <= b.acked || len(s.records) == 0 {
			continue
		}
		f, err := os.Open(s.path)
		if err != nil {
			return nil, err
		}
		i, _ := slices.BinarySearchFunc(s.records, b.acked+1, func(r recordPos, seq uint64) int { return compareUint(r.seq, seq) })
		if _, err := f.Seek(s.records[i].offset, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
		r := bufio.NewReader(f)
		for ; i < len(s.records) && len(out) < max; i++ {
			rec, _, err := readRecord(r)
			if err == nil {
				rec.Data, err = b.dec.DecodeAll(rec.Data, nil)
			}
			if err != nil {
				f.Close()
				return nil, fmt.Errorf("buffer: read %s seq %d: %w", s.path, s.records[i].seq, err)
			}
			out = append(out, rec)
		}
		f.Close()
		if len(out) >= max {
			break
		}
	}
	return out, nil
}

// Ack records that the collector holds every batch up to seq, and deletes segments it fully covers.
func (b *Buffer) Ack(seq uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.publish()
	if seq >= b.nextSeq {
		// The collector holds this stream further than this buffer has numbered, which happens when the
		// buffer's segments were lost but its stream file kept. Number on from there, or every new batch
		// would be refused as a resend.
		b.nextSeq = seq + 1
		if err := b.newSegment(); err != nil {
			return err
		}
	}
	b.acked = max(b.acked, seq)
	for len(b.segments) > 1 && b.segments[0].lastSeq() <= b.acked {
		if err := b.removeOldest(); err != nil {
			return err
		}
	}
	return b.saveAck(b.opts.Now(), false)
}

type Stats struct {
	Bytes    int64
	Pending  uint64
	Dropped  uint64
	Segments int
	NextSeq  uint64
	Acked    uint64
}

func (b *Buffer) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stats()
}

// Snapshot is Stats as of the buffer's last Append or Ack. It never waits, so a reader on a timer gets
// figures at most one change old instead of stalling behind a sync.
func (b *Buffer) Snapshot() Stats {
	if s := b.snapshot.Load(); s != nil {
		return *s
	}
	return b.Stats()
}

// publish stores the current Stats for Snapshot; the caller holds the lock.
func (b *Buffer) publish() {
	s := b.stats()
	b.snapshot.Store(&s)
}

// stats counts what the buffer holds; the caller holds the lock.
func (b *Buffer) stats() Stats {
	var pending uint64
	for _, s := range b.segments {
		for _, r := range s.records {
			if r.seq > b.acked {
				pending++
			}
		}
	}
	return Stats{Bytes: b.total, Pending: pending, Dropped: b.dropped, Segments: len(b.segments), NextSeq: b.nextSeq, Acked: b.acked}
}

func (b *Buffer) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active == nil {
		return nil
	}
	err := errors.Join(b.saveAck(b.opts.Now(), true), b.active.Close())
	b.active = nil
	b.enc.Close()
	b.dec.Close()
	return err
}
