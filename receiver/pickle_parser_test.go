package receiver

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lomik/carbon-clickhouse/helper/RowBinary"
	"github.com/lomik/carbon-clickhouse/helper/tags"
	pickle "github.com/lomik/graphite-pickle"
)

// pickleSeries appends (name, (ts, value)) to b, with name as a BINUNICODE
// string so it may be longer than 255 bytes.
func pickleSeries(b *bytes.Buffer, name string, ts uint32, value float64) {
	b.WriteByte('(')
	b.WriteByte('X')
	var lb [4]byte
	binary.LittleEndian.PutUint32(lb[:], uint32(len(name)))
	b.Write(lb[:])
	b.WriteString(name)
	b.WriteByte('(')
	var ib [4]byte
	binary.LittleEndian.PutUint32(ib[:], ts)
	b.WriteByte('J')
	b.Write(ib[:])
	b.WriteByte('G')
	var fb [8]byte
	binary.BigEndian.PutUint64(fb[:], math.Float64bits(value))
	b.Write(fb[:])
	b.WriteString("tt")
}

// An oversized name followed by another series in the same message must not
// crash the parser; the oversized one is counted as an error and the next
// one is still written.
func TestPickleOversizedNameThenNext(t *testing.T) {
	writeChan := make(chan *RowBinary.WriteBuffer, 4)
	base := &Base{}
	base.Init(zap.NewNop(), tags.DisabledTagConfig(), WriteChan(writeChan))

	now := uint32(time.Now().Unix())
	var msg bytes.Buffer
	msg.WriteByte('(')
	pickleSeries(&msg, strings.Repeat("x", RowBinary.WriteBufferSize), now, 1)
	pickleSeries(&msg, "a.b", now, 2)
	msg.WriteString("l.")

	base.PickleParseBytes(context.Background(), msg.Bytes(), now)

	if got := base.stat.errors; got != 1 {
		t.Errorf("errors = %d, want 1", got)
	}
	select {
	case wb := <-writeChan:
		if !bytes.Contains(wb.Bytes(), []byte("a.b")) {
			t.Errorf("a.b not written")
		}
		wb.Release()
	default:
		t.Errorf("nothing written")
	}
}

// A BINSTRING carries its own length field, which is attacker-controlled input.
// The decoder must not size an allocation from it: the audited payload below is
// five bytes declaring 0xffffffff, which used to reserve 4 GiB before a single
// payload byte was read. A declared length above the listener's frame cap
// (maxPickleMessageSize) must be a plain decode error instead, and the error
// travels the ordinary path: the message is dropped and counted.
func TestPickleBinstringAllocationCap(t *testing.T) {
	t.Run("declared length beyond the frame cap is a decode error", func(t *testing.T) {
		writeChan := make(chan *RowBinary.WriteBuffer, 4)
		base := &Base{}
		base.Init(zap.NewNop(), tags.DisabledTagConfig(), WriteChan(writeChan))

		// 'T' (BINSTRING) + little-endian 0xffffffff, no payload bytes.
		body := []byte{'T', 0xff, 0xff, 0xff, 0xff}

		base.PickleParseBytes(context.Background(), body, uint32(time.Now().Unix()))

		if got := base.stat.errors; got != 1 {
			t.Errorf("errors = %d, want 1", got)
		}
		select {
		case wb := <-writeChan:
			t.Errorf("unexpected %d-byte write for a rejected message", wb.Len())
			wb.Release()
		default:
		}

		// The declared length itself must be refused, not merely fail later
		// with unexpected EOF while reading bytes that are not there.
		err := pickle.ParseMessage(body, func(string, float64, int64) {})
		if err == nil {
			t.Fatalf("ParseMessage accepted a BINSTRING length of 0xffffffff")
		}
		if !strings.Contains(err.Error(), "BINSTRING length 4294967295") {
			t.Errorf("ParseMessage error = %v, want a BINSTRING length rejection", err)
		}
	})

	// BINUNICODE carries the same kind of untrusted length field and gets the
	// same ceiling.
	t.Run("BINUNICODE length beyond the frame cap is a decode error", func(t *testing.T) {
		writeChan := make(chan *RowBinary.WriteBuffer, 4)
		base := &Base{}
		base.Init(zap.NewNop(), tags.DisabledTagConfig(), WriteChan(writeChan))

		// 'X' (BINUNICODE) + little-endian 0x7fffffff, no payload bytes.
		body := []byte{'X', 0xff, 0xff, 0xff, 0x7f}

		base.PickleParseBytes(context.Background(), body, uint32(time.Now().Unix()))

		if got := base.stat.errors; got != 1 {
			t.Errorf("errors = %d, want 1", got)
		}
		select {
		case wb := <-writeChan:
			t.Errorf("unexpected %d-byte write for a rejected message", wb.Len())
			wb.Release()
		default:
		}
		err := pickle.ParseMessage(body, func(string, float64, int64) {})
		if err == nil {
			t.Fatalf("ParseMessage accepted a BINUNICODE length of 0x7fffffff")
		}
		if !strings.Contains(err.Error(), "BINUNICODE length 2147483647") {
			t.Errorf("ParseMessage error = %v, want a BINUNICODE length rejection", err)
		}
	})

	// The cap is pinned to the frame cap from above: this subtest fails if
	// MaxBinStringLen is raised past maxPickleMessageSize, so the string cap
	// can never silently grow beyond the frame that could carry the string.
	t.Run("frame cap plus one is the rejection boundary", func(t *testing.T) {
		body := []byte{'T', 0x01, 0x00, 0x00, 0x04} // 0x04000001 = frame cap + 1
		err := pickle.ParseMessage(body, func(string, float64, int64) {})
		if err == nil {
			t.Fatalf("ParseMessage accepted a BINSTRING length of frame cap + 1")
		}
		if !strings.Contains(err.Error(), "BINSTRING length 67108865") {
			t.Errorf("ParseMessage error = %v, want a BINSTRING length 67108865 rejection", err)
		}
	})

	// The cap must not break legitimate payloads: a 1 MiB BINSTRING still
	// decodes, byte for byte.
	t.Run("1 MiB payload decodes", func(t *testing.T) {
		now := uint32(time.Now().Unix())
		name := strings.Repeat("n", 1<<20)

		var msg bytes.Buffer
		msg.WriteByte('(') // list of series
		msg.WriteByte('(') // one series: name, (ts, value)
		msg.WriteByte('T')
		var lb [4]byte
		binary.LittleEndian.PutUint32(lb[:], uint32(len(name)))
		msg.Write(lb[:])
		msg.WriteString(name)
		msg.WriteByte('(')
		msg.WriteByte('J')
		var ib [4]byte
		binary.LittleEndian.PutUint32(ib[:], now)
		msg.Write(ib[:])
		msg.WriteByte('G')
		var fb [8]byte
		binary.BigEndian.PutUint64(fb[:], math.Float64bits(1.5))
		msg.Write(fb[:])
		msg.WriteString("ttl.")

		var gotLen int
		var gotTs int64
		var gotValue float64
		err := pickle.ParseMessage(msg.Bytes(), func(n string, value float64, timestamp int64) {
			gotLen = len(n)
			gotTs = timestamp
			gotValue = value
		})
		if err != nil {
			t.Fatalf("ParseMessage: %v", err)
		}
		if gotLen != len(name) {
			t.Errorf("decoded name length = %d, want %d", gotLen, len(name))
		}
		if gotTs != int64(now) || gotValue != 1.5 {
			t.Errorf("decoded point = (%d, %v), want (%d, 1.5)", gotTs, gotValue, now)
		}
	})
}

// A malformed message counts as an error.
func TestPickleMalformedCountsError(t *testing.T) {
	base := &Base{}
	base.Init(zap.NewNop(), tags.DisabledTagConfig(), WriteChan(make(chan *RowBinary.WriteBuffer, 1)))
	base.PickleParseBytes(context.Background(), []byte("not a pickle"), uint32(time.Now().Unix()))
	if got := base.stat.errors; got != 1 {
		t.Errorf("errors = %d, want 1", got)
	}
}

// A high-bit BINUNICODE length assembles into a negative int32; it must be
// rejected explicitly rather than slipping through as an empty string and
// surfacing later as a confusing unexpected-EOF.
func TestPickleBinunicodeNegativeLength(t *testing.T) {
	// 'X' (BINUNICODE) + little-endian 0xffffffff = -1 as int32.
	body := []byte{'X', 0xff, 0xff, 0xff, 0xff}

	err := pickle.ParseMessage(body, func(string, float64, int64) {})
	if err == nil {
		t.Fatal("ParseMessage accepted a negative BINUNICODE length")
	}
	if !strings.Contains(err.Error(), "BINUNICODE length -1") {
		t.Errorf("ParseMessage error = %v, want a negative BINUNICODE length rejection", err)
	}
}
