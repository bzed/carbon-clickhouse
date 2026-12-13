package uploader

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// attemptsCap mirrors maxAttempts in base.go: how many consecutive failed
// attempts of one spool file are tolerated before it is quarantined.
const attemptsCap = 3

// quarantineName is the subdirectory of the spool root unparseable chunks are
// moved to.
const quarantineName = "quarantine"

// logCapture collects the uploader log so a test can assert on it. The upload
// threads write concurrently, so it is guarded.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// capturingLogger returns a logger that writes every entry as JSON to a
// buffer the test can inspect.
func capturingLogger() (*zap.Logger, *logCapture) {
	c := &logCapture{}
	encCfg := zap.NewProductionEncoderConfig()
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(encCfg),
		zapcore.AddSync(c),
		zap.DebugLevel,
	)
	return zap.New(core), c
}

// writeCorruptSpoolPoints creates a spool master carrying two points and cuts
// the last 5 bytes off it, as a chunk whose finalization failed (e.g. ENOSPC
// on the last flush) ends up on disk: its last record is incomplete, so every
// parse attempt fails with a truncation error.
func writeCorruptSpoolPoints(t *testing.T, uploadDir, spoolName string) {
	t.Helper()
	require := require.New(t)

	link := writeSpoolPoints(t, uploadDir, spoolName, []point{testPoint(), testPoint()})

	target, err := os.Readlink(link)
	require.NoError(err)
	master := target
	if !filepath.IsAbs(master) {
		master = filepath.Join(filepath.Dir(link), master)
	}

	fi, err := os.Stat(master)
	require.NoError(err)
	require.Greater(fi.Size(), int64(5))
	require.NoError(os.Truncate(master, fi.Size()-5))
}

// TestUnparseableChunkQuarantinedAfterBoundedAttempts pins the terminal state
// for a chunk that can never be parsed: after a bounded number of attempts it
// leaves the spool (into <spool>/quarantine) with a loud error, while the
// healthy chunk of the same batch - whose INSERT it was aborting - finishes.
func TestUnparseableChunkQuarantinedAfterBoundedAttempts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fake := &fakeClickHouse{}
	fake.up.Store(true)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	base, uploadDir := newTestBase(t, srv.URL)
	logger, logs := capturingLogger()
	base.logger = logger

	// the healthy chunk is queued BEHIND the broken one, so it is in the same
	// batch and its INSERT is aborted by every parse failure
	writeCorruptSpoolPoints(t, uploadDir, "default.101")
	writeSpoolPoints(t, uploadDir, "default.100", []point{testPoint()})

	var finished finishedRecorder
	base.onFinished = finished.add

	_ = NewPoints(base, false)
	base.Enqueue("default.101")
	base.Enqueue("default.100")
	require.NoError(base.Start())
	defer base.Stop()

	require.Eventually(func() bool { return len(finished.snapshot()) == 1 }, 5*time.Second, 10*time.Millisecond,
		"the healthy chunk must finish once the unparseable one is out of the batch")
	assert.Equal([]string{"default.100"}, finished.snapshot())
	assert.True(markerExists(t, uploadDir, "default.100"), "the healthy chunk must be marked finished")

	// the unparseable chunk is moved out of the spool root, where no scanner
	// (writer link/cleanup, uploader rescan, spool budget) picks it up again
	spoolRoot := filepath.Dir(uploadDir)
	_, err := os.Stat(filepath.Join(spoolRoot, quarantineName, "default.101"))
	require.NoError(err, "the unparseable chunk must be moved to the quarantine directory")

	_, err = os.Lstat(filepath.Join(uploadDir, "default.101"))
	assert.True(os.IsNotExist(err), "the quarantined chunk's link must be gone: %v", err)
	assert.False(markerExists(t, uploadDir, "default.101"), "a quarantined chunk must not be marked finished")

	// no further attempts: cap failures + the successful retry of the rest
	attempts := len(fake.snapshot())
	assert.Equal(attemptsCap+1, attempts,
		"the chunk must be parsed %d times, never more", attemptsCap)

	time.Sleep(300 * time.Millisecond)
	assert.Equal(attempts, len(fake.snapshot()), "a quarantined chunk must not be retried")

	// a loud, operator-facing error names the chunk and where it went
	text := logs.String()
	assert.Contains(text, `"level":"error"`)
	assert.Contains(text, "quarantin")
	assert.Contains(text, "default.101")

	stats := map[string]float64{}
	base.Stat(func(metric string, value float64) { stats[metric] = value })
	assert.Equal(float64(1), stats["quarantined"], "the quarantine must be counted")
}

// TestTransientUploadFailureDoesNotQuarantine pins the other side of the
// distinction: uploads that fail in transport (ClickHouse answering 500, not
// the chunk failing to parse) keep retrying on the backoff and are never
// quarantined, even beyond the attempt cap.
func TestTransientUploadFailureDoesNotQuarantine(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fake := &fakeClickHouse{}
	fake.up.Store(true)
	fake.failInserts.Store(2) // two failed attempts, then success
	srv := httptest.NewServer(fake)
	defer srv.Close()

	base, uploadDir := newTestBase(t, srv.URL)

	writeSpoolPoints(t, uploadDir, "default.100", []point{testPoint()})

	var finished finishedRecorder
	base.onFinished = finished.add

	_ = NewPoints(base, false)
	base.Enqueue("default.100")
	require.NoError(base.Start())
	defer base.Stop()

	require.Eventually(func() bool { return len(finished.snapshot()) == 1 }, 5*time.Second, 10*time.Millisecond,
		"a chunk whose INSERT failed transiently must be uploaded on a later attempt")
	assert.True(markerExists(t, uploadDir, "default.100"))
	assert.Equal(3, len(fake.snapshot()), "two failed attempts then one success")

	_, err := os.Stat(filepath.Join(filepath.Dir(uploadDir), quarantineName))
	assert.True(os.IsNotExist(err), "a transient failure must never be quarantined: %v", err)
	base.Lock()
	defer base.Unlock()
	assert.False(base.backoff.Failing(), "the backoff must be reset by the successful retry")
}

// TestPermanentOutageDoesNotQuarantine is the bounded-transient case: an
// upload destination that keeps failing every attempt makes the uploader back
// off and retry, well past the attempt cap, without quarantining anything - a
// chunk that parses fine must not be punished for a broken ClickHouse.
func TestPermanentOutageDoesNotQuarantine(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fake := &fakeClickHouse{}
	fake.up.Store(true)           // /ping succeeds: the retry really reaches the handler
	fake.failInserts.Store(10000) // every INSERT fails
	srv := httptest.NewServer(fake)
	defer srv.Close()

	base, uploadDir := newTestBase(t, srv.URL)

	writeSpoolPoints(t, uploadDir, "default.100", []point{testPoint()})

	var finished finishedRecorder
	base.onFinished = finished.add

	_ = NewPoints(base, false)
	base.Enqueue("default.100")
	require.NoError(base.Start())
	defer base.Stop()

	require.Eventually(func() bool { return fake.inserts.Load() > int64(attemptsCap)+1 }, 10*time.Second, 10*time.Millisecond,
		"a failing INSERT must be retried past the attempt cap")

	assert.Empty(finished.snapshot(), "nothing may be marked finished while the INSERTs fail")
	_, err := os.Stat(filepath.Join(filepath.Dir(uploadDir), quarantineName))
	assert.True(os.IsNotExist(err), "a permanent outage must never quarantine a parseable chunk: %v", err)
	_, err = os.Lstat(filepath.Join(uploadDir, "default.100"))
	assert.NoError(err, "the chunk must stay in the spool for the retry")
	base.Lock()
	defer base.Unlock()
	assert.True(base.backoff.Failing(), "the retry must stay on the backoff")
}

// earlyRejectClickHouse answers /ping with 200 but rejects the first n
// INSERTs WITHOUT reading the request body, the way a real server does when
// it refuses a request up front (auth failure, missing table or INSERT
// grant, quota exceeded, a proxy error): the transport aborts and closes the
// request body while the uploader is still streaming the spool into it.
// That pipe close must not be counted as a parse failure of the file being
// streamed, or a healthy large chunk is quarantined by an operational
// incident (the round-1 review's C1).
type earlyRejectClickHouse struct {
	rejects atomic.Int64 // countdown of INSERTs to reject up front
	inserts atomic.Int64
}

func (f *earlyRejectClickHouse) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/ping" {
		w.WriteHeader(http.StatusOK)
		return
	}

	f.inserts.Add(1)
	if f.rejects.Add(-1) >= 0 {
		w.Header().Set("X-ClickHouse-Exception-Code", "516")
		w.WriteHeader(http.StatusInternalServerError)
		return // the body is never read
	}
	_, _ = io.Copy(io.Discard, r.Body)
	w.WriteHeader(http.StatusOK)
}

// TestEarlyRejectedInsertDoesNotQuarantine pins C1's invariant: an INSERT
// rejected before its body is consumed fails the batch as a TRANSIENT error
// - the failure belongs to no file, no attempt counter moves, nothing is
// quarantined - and the chunk uploads once the destination accepts again.
// The chunk is large (several MB) so the parse loop provably crosses the
// transport abort mid-file; a small chunk would finish parsing into the
// pipe buffering before the rejection arrives and hide the bug.
func TestEarlyRejectedInsertDoesNotQuarantine(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fake := &earlyRejectClickHouse{}
	fake.rejects.Store(4) // four up-front rejections, then accept
	srv := httptest.NewServer(fake)
	defer srv.Close()

	base, uploadDir := newTestBase(t, srv.URL)

	// ~5 MB of valid points: the parse loop is still writing when the
	// rejected INSERT closes the pipe
	points := make([]point, 150000)
	for i := range points {
		points[i] = testPoint()
	}
	writeSpoolPoints(t, uploadDir, "default.100", points)

	var finished finishedRecorder
	base.onFinished = finished.add

	_ = NewPoints(base, false)
	base.Enqueue("default.100")
	require.NoError(base.Start())
	defer base.Stop()

	require.Eventually(func() bool { return len(finished.snapshot()) == 1 }, 10*time.Second, 10*time.Millisecond,
		"the chunk must upload once the destination accepts again")
	assert.True(markerExists(t, uploadDir, "default.100"))
	assert.GreaterOrEqual(fake.inserts.Load(), int64(5), "four rejections then the accepted retry")

	// nothing was quarantined; the never-counts variant below pins that no
	// attempt was ever recorded (a success has reset the map by now, so the
	// empty-map assertion is only meaningful there)
	_, err := os.Stat(filepath.Join(filepath.Dir(uploadDir), quarantineName))
	assert.True(os.IsNotExist(err), "an INSERT rejected up front must never quarantine the chunk: %v", err)
}

// TestEarlyRejectedInsertNeverCountsAttempts pins the same invariant without
// the accepting retry: while every INSERT is rejected up front, the attempt
// map must stay EMPTY - no strike may ever be recorded for an upload-side
// failure. Without a success there is no resetAttempts to mask a
// misattributed strike, so this is the assertion that catches the
// marker-only mutant even on a single rejection.
func TestEarlyRejectedInsertNeverCountsAttempts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fake := &earlyRejectClickHouse{}
	fake.rejects.Store(1 << 30) // reject everything
	srv := httptest.NewServer(fake)
	defer srv.Close()

	base, uploadDir := newTestBase(t, srv.URL)

	points := make([]point, 150000)
	for i := range points {
		points[i] = testPoint()
	}
	writeSpoolPoints(t, uploadDir, "default.100", points)

	_ = NewPoints(base, false)
	base.Enqueue("default.100")
	require.NoError(base.Start())
	defer base.Stop()

	// well past the quarantine cap: any counted strike would have moved the
	// chunk by now
	require.Eventually(func() bool { return fake.inserts.Load() > int64(attemptsCap)+2 }, 15*time.Second, 10*time.Millisecond,
		"the rejected INSERT must keep being retried")

	_, err := os.Stat(filepath.Join(filepath.Dir(uploadDir), quarantineName))
	assert.True(os.IsNotExist(err), "a permanent up-front rejection must never quarantine a parseable chunk: %v", err)
	_, err = os.Lstat(filepath.Join(uploadDir, "default.100"))
	assert.NoError(err, "the chunk must stay in the spool for the retry")

	base.Lock()
	assert.Empty(base.attempts,
		"an upload-side failure belongs to no file: not one strike may be recorded, and no success has reset the map here")
	base.Unlock()
}

// TestCachedEarlyRejectedInsertDoesNotQuarantine is the cached-uploader
// variant of TestEarlyRejectedInsertDoesNotQuarantine: the series uploader
// parses the spool through the same batch pipe, so its parse loop must
// classify the transport's pipe close as upload-side too - deleting the
// guard in cached.go leaves every other test green (round-2 re-review I1').
func TestCachedEarlyRejectedInsertDoesNotQuarantine(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fake := &earlyRejectClickHouse{}
	fake.rejects.Store(4) // four up-front rejections, then accept
	srv := httptest.NewServer(fake)
	defer srv.Close()

	base, uploadDir := newTestBase(t, srv.URL, func(c *Config) { c.TableName = "graphite.series" })
	_ = NewSeries(base, false)

	// DISTINCT paths: the series uploader emits one row per series, so a
	// chunk of one repeated series would produce a single small write that
	// completes before the rejection arrives and never crosses the abort
	points := make([]point, 150000)
	for i := range points {
		points[i] = testPoint()
		points[i].path = fmt.Sprintf("test.metric.%d", i)
	}
	writeSpoolPoints(t, uploadDir, "default.100", points)

	var finished finishedRecorder
	base.onFinished = finished.add

	base.Enqueue("default.100")
	require.NoError(base.Start())
	defer base.Stop()

	require.Eventually(func() bool { return len(finished.snapshot()) == 1 }, 10*time.Second, 10*time.Millisecond,
		"the chunk must upload once the destination accepts again")
	assert.GreaterOrEqual(fake.inserts.Load(), int64(5), "four rejections then the accepted retry")

	_, err := os.Stat(filepath.Join(filepath.Dir(uploadDir), quarantineName))
	assert.True(os.IsNotExist(err), "an INSERT rejected up front must never quarantine the cached uploader's chunk: %v", err)
}

// TestAttemptCountingIsPerFile pins the accounting the transient/terminal
// split rests on: the failure counter is per file, not shared. A shared (or
// global) counter would quarantine the second failing file of an incident
// after the first one used up the budget.
func TestAttemptCountingIsPerFile(t *testing.T) {
	assert := assert.New(t)

	u := &Base{}
	assert.Equal(1, u.failAttempt("a"))
	assert.Equal(2, u.failAttempt("a"))
	// a different file starts from zero
	assert.Equal(1, u.failAttempt("b"))
	// one file's success does not clear another file's history
	u.clearAttempts("a")
	assert.Equal(2, u.failAttempt("b"))
	// and the cap is reachable per file, never sooner
	assert.Equal(attemptsCap, u.failAttempt("b"))
}

// TestQuarantineBlamesTheFailingFile pins the attribution: with a healthy
// chunk queued BEFORE and AFTER the corrupt one, the quarantine hits exactly
// the corrupt chunk - wrapping the first (or any other) file of the batch
// would quarantine a healthy chunk and keep the broken one in the spool.
func TestQuarantineBlamesTheFailingFile(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fake := &fakeClickHouse{}
	fake.up.Store(true)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	base, uploadDir := newTestBase(t, srv.URL)

	// batch order is queue order: healthy, corrupt, healthy
	writeSpoolPoints(t, uploadDir, "default.100", []point{testPoint()})
	writeCorruptSpoolPoints(t, uploadDir, "default.101")
	writeSpoolPoints(t, uploadDir, "default.102", []point{testPoint()})

	var finished finishedRecorder
	base.onFinished = finished.add

	_ = NewPoints(base, false)
	base.Enqueue("default.100")
	base.Enqueue("default.101")
	base.Enqueue("default.102")
	require.NoError(base.Start())
	defer base.Stop()

	require.Eventually(func() bool { return len(finished.snapshot()) == 2 }, 5*time.Second, 10*time.Millisecond,
		"both healthy chunks must finish once the corrupt one is out of the batch")
	assert.ElementsMatch([]string{"default.100", "default.102"}, finished.snapshot(),
		"the healthy chunks of the batch must be the ones uploaded")

	// exactly the corrupt chunk is quarantined
	entries, err := os.ReadDir(filepath.Join(filepath.Dir(uploadDir), quarantineName))
	require.NoError(err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal([]string{"default.101"}, names,
		"the quarantine must contain exactly the chunk that failed to parse")
	assert.False(markerExists(t, uploadDir, "default.101"))
}
