// Package wire encodes the agent's pushes: protobuf messages from pb, compressed with zstd.
package wire

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

const (
	ContentType     = "application/x-protobuf"
	ContentEncoding = "zstd"
	IngestPath      = "/api/v1/ingest"

	// MaxCompressed and MaxDecoded bound one push. A replaying agent sends up to 50 batches of a few
	// hundred series, well under a megabyte before compression.
	MaxCompressed = 4 << 20
	MaxDecoded    = 32 << 20
)

// Limits on what one series may carry, checked by Validate.
const (
	MaxLabels      = 8
	MaxLabelLength = 64
	MaxNameLength  = 128
)

// ReservedLabels are set by the collector and refused from agents.
var ReservedLabels = map[string]bool{"__name__": true, "__kind__": true, "source": true}

var (
	encoderOnce sync.Once
	encoder     *zstd.Encoder
	decoderOnce sync.Once
	decoder     *zstd.Decoder
)

func zstdEncoder() *zstd.Encoder {
	encoderOnce.Do(func() {
		// A push is at most 50 batches of a few kilobytes, so a 256 KB window loses nothing against the
		// default 8 MB one, whose history buffer the agent would otherwise hold for its whole life.
		encoder, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1),
			zstd.WithWindowSize(256<<10), zstd.WithLowerEncoderMem(true))
	})
	return encoder
}

func zstdDecoder() *zstd.Decoder {
	decoderOnce.Do(func() {
		decoder, _ = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(MaxDecoded), zstd.WithDecoderConcurrency(0))
	})
	return decoder
}

// MarshalBatch encodes one batch as it is kept in the agent's buffer.
func MarshalBatch(b *pb.Batch) ([]byte, error) {
	return proto.MarshalOptions{Deterministic: true}.Marshal(b)
}

// EncodePush builds a compressed PushRequest from batches already encoded by MarshalBatch. A repeated
// message field is the concatenation of its elements, so buffered batches go out without decoding.
func EncodePush(source, stream string, batches [][]byte) []byte {
	return EncodePushGoodbye(source, stream, batches, "")
}

// Reasons a source says goodbye.
const (
	GoodbyeShutdown = "shutdown"
	GoodbyeSpot     = "spot-interruption"
	// GoodbyeSleep is a Mac going to sleep: the fleet shows it asleep, and its next push wakes it.
	GoodbyeSleep = "sleep"
)

// goodbyeReasons are the reasons a collector accepts.
var goodbyeReasons = map[string]bool{GoodbyeShutdown: true, GoodbyeSpot: true, GoodbyeSleep: true}

// EncodePushGoodbye is EncodePush with the goodbye flag and its reason set, unless reason is empty.
func EncodePushGoodbye(source, stream string, batches [][]byte, reason string) []byte {
	size := len(source) + len(stream) + len(reason) + 24
	for _, b := range batches {
		size += len(b) + 8
	}
	raw := make([]byte, 0, size)
	raw = protowire.AppendTag(raw, 1, protowire.BytesType)
	raw = protowire.AppendString(raw, source)
	raw = protowire.AppendTag(raw, 2, protowire.BytesType)
	raw = protowire.AppendString(raw, stream)
	for _, b := range batches {
		raw = protowire.AppendTag(raw, 3, protowire.BytesType)
		raw = protowire.AppendBytes(raw, b)
	}
	if reason != "" {
		raw = protowire.AppendTag(raw, 4, protowire.VarintType)
		raw = protowire.AppendVarint(raw, 1)
		raw = protowire.AppendTag(raw, 5, protowire.BytesType)
		raw = protowire.AppendString(raw, reason)
	}
	return zstdEncoder().EncodeAll(raw, nil)
}

var ErrTooLarge = errors.New("push too large")

// DecodePush reverses EncodePush and checks the request's shape. It does not check each batch; the
// collector checks each batch's series with ValidateSeries, so one bad series does not cost the rest.
func DecodePush(body []byte) (*pb.PushRequest, error) {
	if len(body) > MaxCompressed {
		return nil, ErrTooLarge
	}
	raw, err := zstdDecoder().DecodeAll(body, nil)
	if err != nil {
		return nil, fmt.Errorf("zstd: %w", err)
	}
	if len(raw) > MaxDecoded {
		return nil, ErrTooLarge
	}
	var req pb.PushRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("protobuf: %w", err)
	}
	if req.Source == "" || len(req.Source) > MaxLabelLength {
		return nil, fmt.Errorf("source must be 1 to %d bytes", MaxLabelLength)
	}
	if req.Stream == "" || len(req.Stream) > MaxLabelLength {
		return nil, fmt.Errorf("stream must be 1 to %d bytes", MaxLabelLength)
	}
	switch {
	case req.Goodbye && !goodbyeReasons[req.GoodbyeReason]:
		return nil, fmt.Errorf("goodbye_reason must be %s, %s or %s", GoodbyeShutdown, GoodbyeSpot, GoodbyeSleep)
	case !req.Goodbye && req.GoodbyeReason != "":
		return nil, errors.New("goodbye_reason without goodbye")
	}
	for i := 1; i < len(req.Batches); i++ {
		if req.Batches[i].Seq <= req.Batches[i-1].Seq {
			return nil, fmt.Errorf("batch seq %d follows %d: batches must ascend", req.Batches[i].Seq, req.Batches[i-1].Seq)
		}
	}
	return &req, nil
}

// ValidateBatch checks the limits the storage relies on, for the batch and every series in it. The
// collector's ingest checks the seq itself and each series with ValidateSeries, so one bad series costs
// only that series; the JSON push API refuses the whole request, to tell its caller what is wrong.
func ValidateBatch(b *pb.Batch) error {
	if b.Seq == 0 {
		return errors.New("seq starts at 1")
	}
	for _, s := range b.Series {
		if err := ValidateSeries(s); err != nil {
			return err
		}
	}
	return nil
}

// ValidateSeries checks one series against the limits the storage relies on.
func ValidateSeries(s *pb.Series) error {
	if s.Metric == "" || len(s.Metric) > MaxNameLength {
		return fmt.Errorf("metric name must be 1 to %d bytes", MaxNameLength)
	}
	if len(s.Labels) > MaxLabels {
		return fmt.Errorf("%s: %d labels, at most %d", s.Metric, len(s.Labels), MaxLabels)
	}
	seen := map[string]bool{}
	for _, l := range s.Labels {
		if l.Name == "" || len(l.Name) > MaxLabelLength || len(l.Value) > MaxLabelLength {
			return fmt.Errorf("%s: label names must be 1 to %d bytes and values at most %d", s.Metric, MaxLabelLength, MaxLabelLength)
		}
		if ReservedLabels[l.Name] || strings.HasPrefix(l.Name, "__") || seen[l.Name] {
			return fmt.Errorf("%s: label %q is reserved or repeated", s.Metric, l.Name)
		}
		seen[l.Name] = true
	}
	if len(s.TimestampsMs) != len(s.Values) {
		return fmt.Errorf("%s: %d timestamps for %d values", s.Metric, len(s.TimestampsMs), len(s.Values))
	}
	return nil
}

// ShortenLabel fits a label value into MaxLabelLength bytes. A value that fits is returned as is. A longer
// one keeps its start and its end, which between them usually name the thing (an image's registry and its
// tag, a mount's first and last directories), around a short hash of the whole value, so two long values
// that share both ends still differ: "<head>~<8 hex>~<tail>". Cuts fall on UTF-8 boundaries.
func ShortenLabel(v string) string {
	if len(v) <= MaxLabelLength {
		return v
	}
	sum := sha256.Sum256([]byte(v))
	mid := "~" + hex.EncodeToString(sum[:4]) + "~"
	room := MaxLabelLength - len(mid)
	head, tail := room/2, room-room/2
	for head > 0 && !utf8.RuneStart(v[head]) {
		head--
	}
	start := len(v) - tail
	for start < len(v) && !utf8.RuneStart(v[start]) {
		start++
	}
	return v[:head] + mid + v[start:]
}

// EncodeResponse and DecodeResponse carry the collector's answer, uncompressed.
func EncodeResponse(r *pb.PushResponse) ([]byte, error) { return proto.Marshal(r) }

func DecodeResponse(data []byte) (*pb.PushResponse, error) {
	var r pb.PushResponse
	if err := proto.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}
