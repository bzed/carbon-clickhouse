package uploader

import (
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lomik/carbon-clickhouse/helper/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cutTailChunk writes a spool file carrying the given points and cuts the last
// cut bytes off it, as a chunk whose finalization failed (e.g. ENOSPC on the
// last flush) ends up on disk.
func cutTailChunk(t *testing.T, points []point, cut int64) string {
	t.Helper()

	tmp, err := writeFile(points, config.CompAlgoNone, 0)
	require.NoError(t, err)
	t.Cleanup(func() { os.Remove(tmp) })

	fi, err := os.Stat(tmp)
	require.NoError(t, err)
	require.Greater(t, fi.Size(), cut)
	require.NoError(t, os.Truncate(tmp, fi.Size()-cut))

	return tmp
}

// TestTruncatedChunkCounted pins the parse contract of the points uploader: a
// chunk whose last record was cut short must be reported as an error (with the
// intact prefix still counted), not swallowed as a clean end of file. The
// upload then fails the batch instead of uploading the prefix as a success.
func TestTruncatedChunkCounted(t *testing.T) {
	base, _ := newTestBase(t, "http://unused.invalid")
	u := NewPoints(base, false)

	// mid-record truncation: 5 bytes of the second record's value are gone
	truncated := cutTailChunk(t, []point{testPoint(), testPoint()}, 5)
	n, err := u.parseAndFilter(truncated, io.Discard)
	require.Error(t, err, "a truncated chunk must not parse as a success")
	assert.Contains(t, err.Error(), "record truncated")
	assert.False(t, errors.Is(err, io.EOF), "a truncation must not be mistaken for a clean EOF")
	assert.Equal(t, uint64(1), n, "the intact prefix is still counted")

	// Pin: a complete chunk still parses cleanly.
	complete := cutTailChunk(t, []point{testPoint(), testPoint()}, 0)
	n, err = u.parseAndFilter(complete, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), n)
}

// TestTruncatedChunkFailsBatch pins the consequence for the upload path: a
// truncated chunk fails its batch (retried by the backoff machinery) instead of
// being marked finished and its tail silently dropped.
func TestTruncatedChunkFailsBatch(t *testing.T) {
	fake := &fakeClickHouse{}
	fake.up.Store(true)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	base, uploadDir := newTestBase(t, srv.URL)

	complete, err := writeFile([]point{testPoint(), testPoint()}, config.CompAlgoNone, 0)
	require.NoError(t, err)
	defer os.Remove(complete)
	data, err := os.ReadFile(complete)
	require.NoError(t, err)
	require.Greater(t, len(data), 5)

	// the spool master is missing its tail, as after a failed finalization
	master := filepath.Join(uploadDir, "..", "default.20")
	require.NoError(t, os.WriteFile(master, data[:len(data)-5], 0644))
	require.NoError(t, os.Symlink(master, filepath.Join(uploadDir, "default.20")))

	var finished finishedRecorder
	base.onFinished = finished.add

	_ = NewPoints(base, false)
	base.Enqueue("default.20")
	require.NoError(t, base.Start())
	defer base.Stop()

	require.Eventually(t, func() bool { return base.backoff.Failing() }, 5*time.Second, 10*time.Millisecond,
		"a truncated chunk must fail the batch instead of uploading its prefix as a success")
	assert.Empty(t, finished.snapshot(), "a truncated chunk must not be finished")
	assert.False(t, markerExists(t, uploadDir, "default.20"), "a truncated chunk must not be marked finished")
}
