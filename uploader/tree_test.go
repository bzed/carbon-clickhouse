package uploader

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lomik/carbon-clickhouse/helper/RowBinary/reader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// treeRow is one row the tree uploader writes for the tree table.
type treeRow struct {
	level uint32
	name  string
}

// treeCountWriter counts the bytes written to it without retaining them, so a
// pathological record does not need gigabytes of memory to be measured.
type treeCountWriter struct{ n int }

func (w *treeCountWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	return len(p), nil
}

// deepTreeName builds a level segs record: segs-1 "a" segments and a last
// segment of tail bytes.
func deepTreeName(segs, tail int) string {
	return strings.Repeat("a.", segs-1) + strings.Repeat("b", tail)
}

// wideTreeName builds a level segs record whose segments are segLen bytes.
func wideTreeName(segs, segLen int) string {
	seg := strings.Repeat("b", segLen)
	return strings.Repeat(seg+".", segs-1) + seg
}

// readTreeRows decodes tree rows: uint32 level, uvarint-length path, uint32
// version (no date column, the test config leaves TreeDate zero).
func readTreeRows(t *testing.T, b []byte) []treeRow {
	t.Helper()

	rows := make([]treeRow, 0, 16)
	br := reader.NewReader(bytes.NewReader(b))
	for {
		var row treeRow
		level, err := br.ReadUint32()
		if errors.Is(err, io.EOF) {
			return rows
		}
		require.NoError(t, err, "read level")
		row.level = level

		row.name, err = br.ReadString()
		require.NoError(t, err, "read path")

		_, err = br.ReadUint32()
		require.NoError(t, err, "read version")

		rows = append(rows, row)
	}
}

// treeSkipped reads and resets the uploader's skipped-records counter.
func treeSkipped(u *Tree) float64 {
	var skipped float64
	u.Stat(func(metric string, value float64) {
		if metric == "skipped" {
			skipped = value
		}
	})
	return skipped
}

// TestTreeParseBudget pins the per-record output budget of the tree parser:
// one crafted deep name must not expand to O(name^2) bytes in the INSERT, the
// oversized record is skipped and counted, and the remaining records of the
// file are still emitted untouched.
func TestTreeParseBudget(t *testing.T) {
	t.Run("artifact shape is bounded", func(t *testing.T) {
		// the audit artifact's shape: a 64 KiB name of 32768 tiny segments,
		// which expanded to ~1 GiB of rows (~2 GiB with the batch's dedupe
		// keys) before the budget
		base, uploadDir := newTestBase(t, "http://127.0.0.1:1/")
		u := NewTree(base)

		p := testPoint()
		p.path = deepTreeName(32768, 1)
		require.Len(t, p.path, 65535)
		link := writeSpoolPoints(t, uploadDir, "default.1", []point{p})

		var out treeCountWriter
		n, err := u.parseFile(link, &out, map[string]bool{})
		require.NoError(t, err)

		assert.Zero(t, out.n, "a skipped record must not write any bytes")
		assert.Zero(t, n, "the oversized record must not be counted as emitted")
		assert.Equal(t, float64(1), treeSkipped(u), "the skipped record must bump the counter")
	})

	t.Run("byte budget", func(t *testing.T) {
		// 128 levels of 512 bytes each: well under the fan-out cap, but the
		// ancestor prefixes add up to slightly more than the byte budget
		base, uploadDir := newTestBase(t, "http://127.0.0.1:1/")
		u := NewTree(base)

		p := testPoint()
		p.path = wideTreeName(128, 512)
		require.Len(t, p.path, 128*513-1)
		link := writeSpoolPoints(t, uploadDir, "default.1", []point{p})

		out := treeCountWriter{}
		n, err := u.parseFile(link, &out, map[string]bool{})
		require.NoError(t, err)

		assert.Zero(t, out.n)
		assert.Zero(t, n)
		assert.Equal(t, float64(1), treeSkipped(u))
	})

	t.Run("fan-out budget", func(t *testing.T) {
		// 1500 levels of 2 bytes: the rows add up to only ~2.25 MiB, but the
		// record copies 1500 ancestors, more than the fan-out cap allows
		base, uploadDir := newTestBase(t, "http://127.0.0.1:1/")
		u := NewTree(base)

		p := testPoint()
		p.path = deepTreeName(1500, 1)
		link := writeSpoolPoints(t, uploadDir, "default.1", []point{p})

		out := treeCountWriter{}
		n, err := u.parseFile(link, &out, map[string]bool{})
		require.NoError(t, err)

		assert.Zero(t, out.n, "a fan-out-skipped record must not write any bytes")
		assert.Zero(t, n)
		assert.Equal(t, float64(1), treeSkipped(u))
	})

	t.Run("skipped record does not poison newSeries", func(t *testing.T) {
		// a rejected series must not be registered: the cost check must not
		// leave the series marked as existing (the trace Index.parseName
		// leaves when it registers before refusing)
		base, uploadDir := newTestBase(t, "http://127.0.0.1:1/")
		u := NewTree(base)

		p := testPoint()
		p.path = deepTreeName(32768, 1)
		link := writeSpoolPoints(t, uploadDir, "default.1", []point{p})

		newSeries := map[string]bool{}
		if _, err := u.parseFile(link, &treeCountWriter{}, newSeries); err != nil {
			t.Fatal(err)
		}

		assert.False(t, newSeries[p.path])
		assert.Empty(t, newSeries)
	})

	t.Run("records after a skipped one are emitted", func(t *testing.T) {
		base, uploadDir := newTestBase(t, "http://127.0.0.1:1/")
		u := NewTree(base)

		deep := testPoint()
		deep.path = deepTreeName(32768, 1)
		shallow := testPoint() // test.metric.one
		link := writeSpoolPoints(t, uploadDir, "default.1", []point{deep, shallow})

		var out bytes.Buffer
		n, err := u.parseFile(link, &out, map[string]bool{})
		require.NoError(t, err)

		assert.Equal(t, uint64(1), n)
		assert.Equal(t, float64(1), treeSkipped(u))
		assert.Equal(t, []treeRow{
			{level: 3, name: "test.metric.one"},
			{level: 2, name: "test.metric."},
			{level: 1, name: "test."},
		}, readTreeRows(t, out.Bytes()))
	})

	t.Run("shallow record unchanged", func(t *testing.T) {
		// behavior preservation pin: the fast path emits the same rows as
		// before, and nothing is counted as skipped
		base, uploadDir := newTestBase(t, "http://127.0.0.1:1/")
		u := NewTree(base)

		link := writeSpoolPoints(t, uploadDir, "default.1", []point{testPoint()})

		start := uint32(time.Now().Unix())
		var out bytes.Buffer
		newSeries := map[string]bool{}
		n, err := u.parseFile(link, &out, newSeries)
		require.NoError(t, err)

		assert.Equal(t, uint64(1), n)
		assert.Zero(t, treeSkipped(u))
		assert.Equal(t, []treeRow{
			{level: 3, name: "test.metric.one"},
			{level: 2, name: "test.metric."},
			{level: 1, name: "test."},
		}, readTreeRows(t, out.Bytes()))
		assert.Equal(t, map[string]bool{
			"test.metric.one": true,
			"test.metric.":    true,
			"test.":           true,
		}, newSeries)

		// the version column is the parse time
		br := reader.NewReader(bytes.NewReader(out.Bytes()))
		_, err = br.ReadUint32()
		require.NoError(t, err)
		_, err = br.ReadString()
		require.NoError(t, err)
		version, err := br.ReadUint32()
		require.NoError(t, err)
		assert.GreaterOrEqual(t, version, start)
		assert.LessOrEqual(t, version, uint32(time.Now().Unix()))
	})

	t.Run("legal deep record stays linear", func(t *testing.T) {
		// a deep record under both budgets is emitted, and growing the tail
		// of the last segment grows the output by that tail only: the
		// ancestors above it do not repeat it
		emit := func(tail int) int {
			base, uploadDir := newTestBase(t, "http://127.0.0.1:1/")
			u := NewTree(base)

			p := testPoint()
			p.path = deepTreeName(64, tail)
			link := writeSpoolPoints(t, uploadDir, "default.1", []point{p})

			var out bytes.Buffer
			n, err := u.parseFile(link, &out, map[string]bool{})
			require.NoError(t, err)
			assert.Equal(t, uint64(1), n, "a legal deep record must be emitted")
			assert.Zero(t, treeSkipped(u))
			assert.Len(t, readTreeRows(t, out.Bytes()), 64, "one row per level")
			return out.Len()
		}

		small := emit(1000)
		large := emit(2000)

		assert.Equal(t, 1000, large-small, "output must grow with the name, not with its square")
	})
}
