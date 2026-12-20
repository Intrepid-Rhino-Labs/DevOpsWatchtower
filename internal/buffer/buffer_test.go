package buffer

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func testOptions(c *clock) Options {
	return Options{MaxBytes: 64 << 10, MaxAge: 24 * time.Hour, SegmentBytes: 4 << 10, SegmentAge: 10 * time.Minute, Now: c.now}
}

// payload is a batch of 200 random bytes after its seq, so compression cannot shrink it much and the
// size caps behave as they would with real batches.
func payload() func(uint64) ([]byte, error) {
	return func(got uint64) ([]byte, error) {
		noise := make([]byte, 200)
		rand.Read(noise)
		return append(fmt.Appendf(nil, "batch %d ", got), noise...), nil
	}
}

func appendN(t *testing.T, b *Buffer, n int) {
	t.Helper()
	for range n {
		if _, err := b.Append(payload()); err != nil {
			t.Fatal(err)
		}
	}
}

func seqs(t *testing.T, b *Buffer, max int) []uint64 {
	t.Helper()
	recs, err := b.Pending(max)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]uint64, len(recs))
	for i, r := range recs {
		out[i] = r.Seq
		if want := fmt.Sprintf("batch %d ", r.Seq); string(r.Data[:len(want)]) != want {
			t.Fatalf("seq %d holds %q", r.Seq, r.Data[:20])
		}
	}
	return out
}

func checkRun(t *testing.T, got []uint64, from, to uint64) {
	t.Helper()
	if len(got) != int(to-from+1) {
		t.Fatalf("got %d seqs (%v...), want %d to %d", len(got), got[:min(5, len(got))], from, to)
	}
	for i, s := range got {
		if s != from+uint64(i) {
			t.Fatalf("seq %d at %d, want %d", s, i, from+uint64(i))
		}
	}
}

func TestAppendPendingAck(t *testing.T) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(t.TempDir(), testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	appendN(t, b, 100)
	checkRun(t, seqs(t, b, 1000), 1, 100)
	checkRun(t, seqs(t, b, 30), 1, 30)
	segmentsBefore := b.Stats().Segments
	if err := b.Ack(60); err != nil {
		t.Fatal(err)
	}
	checkRun(t, seqs(t, b, 1000), 61, 100)
	st := b.Stats()
	if st.Pending != 40 || st.Segments >= segmentsBefore || st.Dropped != 0 {
		t.Errorf("after ack: %+v (segments before %d)", st, segmentsBefore)
	}
}

func TestReopenKeepsStreamAndNumbering(t *testing.T) {
	dir := t.TempDir()
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	appendN(t, b, 50)
	if err := b.Ack(50); err != nil {
		t.Fatal(err)
	}
	stream := b.Stream()
	b.Close()

	b, err = Open(dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.Stream() != stream {
		t.Errorf("stream %s became %s", stream, b.Stream())
	}
	seq, err := b.Append(payload())
	if err != nil {
		t.Fatal(err)
	}
	if seq != 51 {
		t.Errorf("after reopen with everything acked, next seq = %d, want 51", seq)
	}
	// The ack is kept across a restart, so nothing the collector holds is sent again.
	checkRun(t, seqs(t, b, 1000), 51, 51)
}

func TestAckIsSavedAtMostOnceASecondAndSurvivesACrash(t *testing.T) {
	dir := t.TempDir()
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	appendN(t, b, 30)
	b.Ack(10)
	b.Ack(20) // same second: not written
	saved := func() string {
		data, _ := os.ReadFile(filepath.Join(dir, ackFile))
		return string(data)
	}
	if got := saved(); got != "10\n" {
		t.Fatalf("ack file = %q after two acks in one second, want 10", got)
	}
	c.t = c.t.Add(time.Second)
	b.Ack(25)
	if got := saved(); got != "25\n" {
		t.Fatalf("ack file = %q a second later, want 25", got)
	}
	// No Close: a crash. The reopened buffer resends from 26.
	b2, err := Open(dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	checkRun(t, seqs(t, b2, 100), 26, 30)
}

func TestRecordsAreCompressedOnDisk(t *testing.T) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(t.TempDir(), testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	batch := []byte(strings.Repeat("host.cpu.seconds mode=user 1234.5 ", 100))
	if _, err := b.Append(func(uint64) ([]byte, error) { return batch, nil }); err != nil {
		t.Fatal(err)
	}
	if st := b.Stats(); st.Bytes >= int64(len(batch))/4 {
		t.Errorf("a %d-byte repetitive batch took %d bytes on disk", len(batch), st.Bytes)
	}
	recs, err := b.Pending(1)
	if err != nil || len(recs) != 1 || string(recs[0].Data) != string(batch) {
		t.Fatalf("read back %d records, %v", len(recs), err)
	}
}

func TestTornTailIsCutOff(t *testing.T) {
	dir := t.TempDir()
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	appendN(t, b, 5)
	b.Close()
	last := b.segments[len(b.segments)-1].path
	f, err := os.OpenFile(last, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	half := encodeRecord(Record{Seq: 6, Written: c.t, Data: []byte("cut short by a crash")})
	f.Write(half[:len(half)/2])
	f.Close()

	b, err = Open(dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	checkRun(t, seqs(t, b, 100), 1, 5)
	if seq, err := b.Append(payload()); err != nil || seq != 6 {
		t.Fatalf("append after torn tail: seq %d, %v", seq, err)
	}
	checkRun(t, seqs(t, b, 100), 1, 6)
}

// Damage in an older segment must not stop the agent: on 2026-12-19 one damaged file kept a host's agent
// restarting every 5 seconds, and the host out of Watchtower, until the file was moved by hand.
func TestDamageInAnOlderSegmentLosesOnlyWhatFollowsItThere(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, s *segment)
		kept   int // of the first segment's batches
	}{
		{"a flipped byte in the first batch", func(t *testing.T, s *segment) { flip(t, s.path, headerSize+3) }, 0},
		{"a flipped byte in the fourth batch", func(t *testing.T, s *segment) { flip(t, s.path, s.records[3].offset+headerSize+3) }, 3},
		{"zeros from the fourth batch on", func(t *testing.T, s *segment) {
			if err := os.Truncate(s.path, s.records[3].offset); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(s.path, s.size); err != nil {
				t.Fatal(err)
			}
		}, 3},
		{"cut short at a batch's end", func(t *testing.T, s *segment) {
			if err := os.Truncate(s.path, s.records[3].offset); err != nil {
				t.Fatal(err)
			}
		}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := &clock{time.Unix(1_800_000_000, 0)}
			b, err := Open(dir, testOptions(c))
			if err != nil {
				t.Fatal(err)
			}
			const n = 100
			appendN(t, b, n)
			b.Close()
			second := b.segments[1].firstSeq
			lost := second - 1 - uint64(tc.kept)
			tc.damage(t, b.segments[0])

			b, err = Open(dir, testOptions(c))
			if err != nil {
				t.Fatal(err)
			}
			got := seqs(t, b, n)
			checkRun(t, got[:tc.kept], 1, uint64(tc.kept))
			checkRun(t, got[tc.kept:], second, n)
			if st := b.Stats(); st.Dropped != lost || st.Pending != n-lost {
				t.Errorf("dropped %d and pending %d, want %d and %d", st.Dropped, st.Pending, lost, n-lost)
			}
			if d := b.Damaged(); len(d) != 1 || !strings.Contains(d[0], filepath.Base(b.segments[0].path)) {
				t.Errorf("damaged = %q", d)
			}
			if seq, err := b.Append(payload()); err != nil || seq != n+1 {
				t.Fatalf("append: seq %d, %v", seq, err)
			}
			if err := b.Ack(n + 1); err != nil {
				t.Fatal(err)
			}
			if st := b.Stats(); st.Pending != 0 || st.Segments != 1 {
				t.Errorf("after the ack: %+v", st)
			}
			b.Close()
		})
	}
}

func TestDamageInWhatTheCollectorHasIsNotCountedAsDropped(t *testing.T) {
	dir := t.TempDir()
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	appendN(t, b, 100)
	acked := b.segments[0].lastSeq() - 2
	if err := b.Ack(acked); err != nil {
		t.Fatal(err)
	}
	b.Close()
	flip(t, b.segments[0].path, headerSize+3)

	b, err = Open(dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if st := b.Stats(); st.Dropped != 2 || st.Pending != 100-acked-2 {
		t.Errorf("dropped %d and pending %d, want 2 and %d", st.Dropped, st.Pending, 100-acked-2)
	}
}

func flip(t *testing.T, path string, offset int64) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[offset] ^= 0xff
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSizeCapDropsOldestAndCountsThem(t *testing.T) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	opts := testOptions(c)
	b, err := Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const n = 2000
	appendN(t, b, n)
	st := b.Stats()
	if st.Bytes > opts.MaxBytes {
		t.Errorf("buffer holds %d bytes, cap %d", st.Bytes, opts.MaxBytes)
	}
	if st.Dropped == 0 || st.Dropped+st.Pending != n {
		t.Fatalf("dropped %d + pending %d != %d appended", st.Dropped, st.Pending, n)
	}
	// What is left is the newest batches, in order, with no hole.
	checkRun(t, seqs(t, b, n), st.Dropped+1, n)
}

func TestAckedBatchesAreNotCountedAsDropped(t *testing.T) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(t.TempDir(), testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for range 2000 {
		seq, err := b.Append(payload())
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Ack(seq); err != nil {
			t.Fatal(err)
		}
	}
	if st := b.Stats(); st.Dropped != 0 || st.Pending != 0 {
		t.Errorf("stats = %+v", st)
	}
}

func TestAgeCapDropsOldBatches(t *testing.T) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(t.TempDir(), testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	appendN(t, b, 10)
	c.t = c.t.Add(25 * time.Hour)
	appendN(t, b, 1)
	st := b.Stats()
	if st.Dropped != 10 || st.Pending != 1 {
		t.Fatalf("after 25 hours: %+v", st)
	}
	checkRun(t, seqs(t, b, 100), 11, 11)
}

func TestAckAheadOfBufferRenumbers(t *testing.T) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(t.TempDir(), testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	appendN(t, b, 3)
	if err := b.Ack(500); err != nil {
		t.Fatal(err)
	}
	if seq, _ := b.Append(payload()); seq != 501 {
		t.Errorf("seq after an ack ahead = %d, want 501", seq)
	}
	// Numbering survives a restart even when the newest segment is empty, from the segment's name.
	if err := b.Ack(900); err != nil {
		t.Fatal(err)
	}
	b.Close()
	b, err = Open(b.dir, testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	if seq, _ := b.Append(payload()); seq != 901 {
		t.Errorf("seq after reopen = %d, want 901", seq)
	}
}

func TestNewDirectoryIsANewStream(t *testing.T) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	a, err := Open(filepath.Join(t.TempDir(), "a"), testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(filepath.Join(t.TempDir(), "b"), testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if a.Stream() == b.Stream() || len(a.Stream()) != 32 {
		t.Errorf("streams %q and %q", a.Stream(), b.Stream())
	}
}

func TestCapCountsOnlyUnackedBatchesAsDropped(t *testing.T) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	b, err := Open(t.TempDir(), testOptions(c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	appendN(t, b, 250)
	// Seqs 1 to 5 are acked, but their segment holds unacked batches too, so it stays until the cap.
	if err := b.Ack(5); err != nil {
		t.Fatal(err)
	}
	appendN(t, b, 200)
	st := b.Stats()
	if st.Dropped == 0 || st.Dropped+st.Pending != 450-5 {
		t.Fatalf("dropped %d + pending %d, want %d", st.Dropped, st.Pending, 450-5)
	}
}

// Snapshot answers while another holds the lock, as an Append syncing to a slow disk does, and follows
// each Append and Ack.
func TestSnapshotNeverWaitsAndFollowsChanges(t *testing.T) {
	b, err := Open(t.TempDir(), DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if s := b.Snapshot(); s.NextSeq != 1 || s.Pending != 0 {
		t.Fatalf("fresh snapshot = %+v", s)
	}
	for range 3 {
		if _, err := b.Append(func(seq uint64) ([]byte, error) { return []byte("x"), nil }); err != nil {
			t.Fatal(err)
		}
	}
	if s := b.Snapshot(); s != b.Stats() || s.Pending != 3 || s.NextSeq != 4 {
		t.Fatalf("after 3 appends: snapshot %+v, stats %+v", s, b.Stats())
	}
	if err := b.Ack(2); err != nil {
		t.Fatal(err)
	}
	if s := b.Snapshot(); s != b.Stats() || s.Pending != 1 || s.Acked != 2 {
		t.Fatalf("after ack: snapshot %+v, stats %+v", s, b.Stats())
	}
	b.mu.Lock()
	got := make(chan Stats, 1)
	go func() { got <- b.Snapshot() }()
	select {
	case s := <-got:
		if s.Pending != 1 {
			t.Errorf("snapshot under the lock = %+v", s)
		}
	case <-time.After(2 * time.Second):
		t.Error("Snapshot waited for the lock")
	}
	b.mu.Unlock()
}
