package wire

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/protobuf/proto"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

func randomBatch(r *rand.Rand, seq uint64) *pb.Batch {
	b := &pb.Batch{Seq: seq}
	for range r.IntN(20) {
		s := &pb.Series{Metric: "m." + string(rune('a'+r.IntN(26))), Kind: pb.Kind(r.IntN(2))}
		for i := range r.IntN(MaxLabels + 1) {
			s.Labels = append(s.Labels, &pb.Label{Name: "l" + string(rune('a'+i)), Value: strings.Repeat("v", r.IntN(MaxLabelLength+1))})
		}
		for range 1 + r.IntN(5) {
			s.TimestampsMs = append(s.TimestampsMs, r.Int64())
			v := r.NormFloat64() * 1e9
			switch r.IntN(10) {
			case 0:
				v = math.Inf(1)
			case 1:
				v = math.NaN()
			}
			s.Values = append(s.Values, v)
		}
		b.Series = append(b.Series, s)
	}
	return b
}

func TestPushRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 300 {
		want := &pb.PushRequest{Source: "host-" + string(rune('a'+r.IntN(26))), Stream: "s1"}
		var encoded [][]byte
		seq := uint64(r.IntN(1000))
		for range r.IntN(50) {
			seq += 1 + uint64(r.IntN(3))
			b := randomBatch(r, seq)
			data, err := MarshalBatch(b)
			if err != nil {
				t.Fatal(err)
			}
			encoded = append(encoded, data)
			want.Batches = append(want.Batches, b)
		}
		got, err := DecodePush(EncodePush(want.Source, want.Stream, encoded))
		if err != nil {
			t.Fatal(err)
		}
		// NaN != NaN, so compare encodings rather than values.
		gotBytes, _ := proto.MarshalOptions{Deterministic: true}.Marshal(got)
		wantBytes, _ := proto.MarshalOptions{Deterministic: true}.Marshal(want)
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("round trip changed the push")
		}
		for _, b := range got.Batches {
			if err := ValidateBatch(b); err != nil {
				t.Fatalf("valid batch refused: %v", err)
			}
		}
	}
}

func zstdBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	return enc.EncodeAll(raw, nil)
}

func TestDecodePushRefuses(t *testing.T) {
	b1, _ := MarshalBatch(&pb.Batch{Seq: 2})
	b2, _ := MarshalBatch(&pb.Batch{Seq: 2})
	cases := map[string][]byte{
		"not zstd":          []byte("hello"),
		"not protobuf":      zstdBytes(t, []byte{0xff, 0xff, 0xff}),
		"no source":         EncodePush("", "s", nil),
		"no stream":         EncodePush("a", "", nil),
		"long source":       EncodePush(strings.Repeat("a", MaxLabelLength+1), "s", nil),
		"seq not rising":    EncodePush("a", "s", [][]byte{b1, b2}),
		"too large":         make([]byte, MaxCompressed+1),
		"decodes too large": zstdBytes(t, make([]byte, MaxDecoded+1)),
	}
	for name, body := range cases {
		if _, err := DecodePush(body); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}

func TestValidateBatch(t *testing.T) {
	ok := func() *pb.Series {
		return &pb.Series{Metric: "m", Labels: []*pb.Label{{Name: "a", Value: "b"}}, TimestampsMs: []int64{1}, Values: []float64{1}}
	}
	cases := map[string]func(*pb.Batch){
		"seq zero":        func(b *pb.Batch) { b.Seq = 0 },
		"empty metric":    func(b *pb.Batch) { b.Series[0].Metric = "" },
		"reserved source": func(b *pb.Batch) { b.Series[0].Labels[0].Name = "source" },
		"reserved name":   func(b *pb.Batch) { b.Series[0].Labels[0].Name = "__name__" },
		"repeated label":  func(b *pb.Batch) { b.Series[0].Labels = append(b.Series[0].Labels, &pb.Label{Name: "a", Value: "c"}) },
		"long value":      func(b *pb.Batch) { b.Series[0].Labels[0].Value = strings.Repeat("x", MaxLabelLength+1) },
		"too many labels": func(b *pb.Batch) {
			for i := range MaxLabels {
				b.Series[0].Labels = append(b.Series[0].Labels, &pb.Label{Name: "x" + string(rune('a'+i)), Value: "v"})
			}
		},
		"uneven points": func(b *pb.Batch) { b.Series[0].Values = nil },
	}
	if err := ValidateBatch(&pb.Batch{Seq: 1, Series: []*pb.Series{ok()}}); err != nil {
		t.Fatalf("valid batch refused: %v", err)
	}
	for name, mutate := range cases {
		b := &pb.Batch{Seq: 1, Series: []*pb.Series{ok()}}
		mutate(b)
		if err := ValidateBatch(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestShortenLabel(t *testing.T) {
	if got := ShortenLabel("ecr/app:v1"); got != "ecr/app:v1" {
		t.Errorf("a short value changed: %q", got)
	}
	fits := strings.Repeat("y", MaxLabelLength)
	if got := ShortenLabel(fits); got != fits {
		t.Errorf("a value of exactly the limit changed")
	}
	image := "123456789012.dkr.ecr.us-east-1.amazonaws.com/check-runner:2026-11-28-abcdef1"
	got := ShortenLabel(image)
	if len(got) != MaxLabelLength || !strings.HasPrefix(got, image[:20]) || !strings.HasSuffix(got, "2026-11-28-abcdef1") {
		t.Errorf("ShortenLabel(%q) = %q", image, got)
	}
	if other := strings.Replace(image, "east-1", "east-2", 1); ShortenLabel(other) == got {
		t.Errorf("two long values that share both ends shortened alike: %q", got)
	}
	if err := ValidateSeries(&pb.Series{Metric: "m", Labels: []*pb.Label{{Name: "image", Value: got}}}); err != nil {
		t.Errorf("a shortened value is still refused: %v", err)
	}
	if Scrub(got) != "" {
		t.Errorf("a shortened image looks like a secret: %q", got)
	}
	// Multi-byte runes on both cuts stay whole.
	wide := strings.Repeat("é", 50)
	if got := ShortenLabel(wide); len(got) > MaxLabelLength || !utf8.ValidString(got) {
		t.Errorf("ShortenLabel(%q) = %q, %d bytes", wide, got, len(got))
	}
}

func FuzzDecodePush(f *testing.F) {
	r := rand.New(rand.NewPCG(3, 4))
	for i := range 5 {
		b, _ := MarshalBatch(randomBatch(r, uint64(i+1)))
		f.Add(EncodePush("src", "stream", [][]byte{b}))
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, body []byte) {
		req, err := DecodePush(body)
		if err != nil {
			return
		}
		for _, b := range req.Batches {
			_ = ValidateBatch(b)
		}
		var batches [][]byte
		for _, b := range req.Batches {
			data, err := MarshalBatch(b)
			if err != nil {
				t.Fatal(err)
			}
			batches = append(batches, data)
		}
		again, err := DecodePush(EncodePush(req.Source, req.Stream, batches))
		if err != nil {
			t.Fatalf("re-encoded push did not decode: %v", err)
		}
		if len(again.Batches) != len(req.Batches) || again.Source != req.Source {
			t.Fatal("re-encoded push differs")
		}
	})
}

// The agent keeps the push encoder for its whole life, so the encoder's own buffers count against the
// agent's 25 MB budget.
func TestPushEncoderStaysSmall(t *testing.T) {
	// 50 batches of 200 series, about the size of a replaying host's push.
	var batches [][]byte
	for i := range 50 {
		b := &pb.Batch{Seq: uint64(i + 1)}
		for j := range 200 {
			b.Series = append(b.Series, &pb.Series{Metric: "host.net.rx_bytes", Labels: []*pb.Label{{Name: "iface", Value: fmt.Sprintf("eth%d", j)}},
				TimestampsMs: []int64{int64(i) * 1000}, Values: []float64{float64(i*j) * 1.5}})
		}
		data, _ := MarshalBatch(b)
		batches = append(batches, data)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range 3 {
		EncodePush("src", "stream", batches)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if grew := int64(after.HeapInuse) - int64(before.HeapInuse); grew > 4<<20 {
		t.Errorf("encoding pushes keeps %d KB in the heap", grew>>10)
	}
}

func TestScrub(t *testing.T) {
	for _, v := range []string{"sk-ant-api03-abc", "ghp_0123456789", "AKIAABCDEFGHIJKLMNOP", "xoxb-1-2",
		"wtt_AbCdEf", "Qm9vbGVhbjEyMzQ1Njc4OTBhYmNkZWZnaGlqa2xtbm9wcXJzdA"} {
		if Scrub(v) == "" {
			t.Errorf("%q passed the scrubber", v)
		}
	}
	for _, v := range []string{"eth0", "/var/lib/docker", "postgres", "nginx:1.27",
		"3f9a1c0b7e2d4a6f8b1c3e5d7f9a0b2c4d6e8f0a1b3c5d7e9f0a2b4c6d8e0f1a", "kworker/u12:3-flush-253:0"} {
		if why := Scrub(v); why != "" {
			t.Errorf("%q refused: %s", v, why)
		}
	}
}

func TestGoodbyeRoundTrip(t *testing.T) {
	b, _ := MarshalBatch(&pb.Batch{Seq: 3, Series: []*pb.Series{{Metric: "m", TimestampsMs: []int64{1}, Values: []float64{2}}}})
	for _, reason := range []string{GoodbyeShutdown, GoodbyeSpot, GoodbyeSleep} {
		for _, batches := range [][][]byte{nil, {b}} {
			got, err := DecodePush(EncodePushGoodbye("host-a", "s1", batches, reason))
			if err != nil {
				t.Fatal(err)
			}
			want := &pb.PushRequest{Source: "host-a", Stream: "s1", Goodbye: true, GoodbyeReason: reason}
			if len(batches) > 0 {
				want.Batches = []*pb.Batch{{Seq: 3, Series: []*pb.Series{{Metric: "m", TimestampsMs: []int64{1}, Values: []float64{2}}}}}
			}
			if !proto.Equal(got, want) {
				t.Errorf("%s with %d batches: got %v", reason, len(batches), got)
			}
			// The generated code must write the same bytes, so the hand-built encoding is the real field.
			raw, _ := proto.MarshalOptions{Deterministic: true}.Marshal(want)
			hand, _ := zstdDecoderForTest(t).DecodeAll(EncodePushGoodbye("host-a", "s1", batches, reason), nil)
			if !bytes.Equal(raw, hand) {
				t.Errorf("%s with %d batches: hand encoding differs from generated", reason, len(batches))
			}
		}
	}
	if got, err := DecodePush(EncodePush("host-a", "s1", nil)); err != nil || got.Goodbye || got.GoodbyeReason != "" {
		t.Errorf("a plain push decoded as %v, %v", got, err)
	}
	for name, req := range map[string]*pb.PushRequest{
		"unknown reason":         {Source: "a", Stream: "s", Goodbye: true, GoodbyeReason: "bored"},
		"no reason":              {Source: "a", Stream: "s", Goodbye: true},
		"reason without goodbye": {Source: "a", Stream: "s", GoodbyeReason: GoodbyeShutdown},
	} {
		raw, _ := proto.Marshal(req)
		if _, err := DecodePush(zstdBytes(t, raw)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}

func zstdDecoderForTest(t *testing.T) *zstd.Decoder {
	t.Helper()
	d, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
