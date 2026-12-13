package uploader

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime/debug"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lomik/carbon-clickhouse/helper/RowBinary"
)

type DebugCacheDumper interface {
	CacheDump(io.Writer)
}

type cached struct {
	*Base
	existsCache CMap // store known keys and don't load it to clickhouse tree
	parser      func(filename string, out io.Writer, newSeries map[string]bool) (uint64, error)
	now         func() time.Time // time source for pre-write decisions; overridden in tests
	expired     uint32           // atomic counter
}

func newCached(base *Base) *cached {
	u := &cached{Base: base}
	u.now = time.Now
	u.Base.handler = u.upload
	u.existsCache = NewCMap()
	u.query = fmt.Sprintf("%s (Date, Level, Path, Version)", u.config.TableName)
	return u
}

func (u *cached) Stat(send func(metric string, value float64)) {
	u.Base.Stat(send)

	send("cacheSize", float64(u.existsCache.Count()))

	expired := atomic.SwapUint32(&u.expired, 0)
	send("expired", float64(expired))
}

func (u *cached) Start() error {
	err := u.Base.Start()
	if err != nil {
		return err
	}

	if u.config.CacheTTL.Value() != 0 {
		u.Go(func(ctx context.Context) {
			u.existsCache.ExpireWorker(ctx, u.config.CacheTTL.Value(), &u.expired)
		})
	}

	return nil
}

func (u *cached) Reset() {
	u.existsCache.Clear()
	debug.FreeOSMemory()
}

// nextRecord reads the next record of one spool file and reports whether the
// caller's loop should go on. A read error other than io.EOF is not dropped
// silently: the caller deletes the spool file once the batch is done, so every
// record behind a corrupt one is lost and this line is the only trace of it.
// The clean end is compared by identity, not errors.Is: the reader formats
// its own errors with %s, so a wrapped io.EOF here must stay LOUD, not silent.
func (u *cached) nextRecord(reader *RowBinary.Reader, kind, filename string) ([]byte, bool) {
	name, err := reader.ReadRecord()
	if err != nil {
		if err != io.EOF {
			u.logger.Warn("spool read",
				zap.String("type", kind), zap.String("name", filename), zap.Error(err),
			)
		}
		return nil, false
	}
	return name, true
}

// upload streams all files of the batch into one INSERT ... FORMAT RowBinary
// carrying the dedup token of the survivor set. Files that vanished before
// the INSERT started are dropped up front; a file that still vanishes while
// being parsed is skipped. All files share ONE newSeries map for this
// attempt, so a series emitted by an earlier file of the batch is not emitted
// again; the map is merged into existsCache only after both the parse loop
// and the INSERT succeeded (a failed attempt commits nothing, so a retry
// emits everything again). On any error the pipe is closed so the INSERT
// request cannot leak; the parse error wins over the resulting upload error.
// The dedup token is computed over the exact survivor set, so a retry of the
// same batch sends the same bytes under the same token.
func (u *cached) upload(ctx context.Context, logger *zap.Logger, filenames []string) (survivors []string, n uint64, err error) {
	// drop vanished files before opening the pipe, so the dedup token covers
	// exactly the set that is sent
	survivors = make([]string, 0, len(filenames))
	for _, fn := range filenames {
		if _, statErr := os.Stat(fn); errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		survivors = append(survivors, fn)
	}

	if len(survivors) == 0 {
		return nil, 0, nil
	}

	var (
		parseErr, uploadErr error
		uploadResult        chan error
	)

	pipeReader, pipeWriter := io.Pipe()
	writer := bufio.NewWriter(pipeWriter)
	startTime := time.Now()

	uploadResult = make(chan error, 1)

	u.Go(func(ctx context.Context) {
		err := u.insertRowBinary(
			u.query,
			pipeReader,
			u.dedupToken(survivors),
		)
		uploadResult <- err
		if err != nil {
			// marked, so the parse loop cannot mistake the pipe close
			// for a parse failure of the file it is streaming (see
			// uploadFailure)
			pipeReader.CloseWithError(&uploadFailure{err})
		}
	})

	// ONE newSeries map per batch attempt: series emitted by an earlier file
	// of the batch must not be emitted again. A failed attempt never merges
	// the map, so a retry emits everything again.
	newSeries := make(map[string]bool)

Loop:
	for _, fn := range survivors {
		m, perr := u.parser(fn, writer, newSeries)
		n += m
		if perr != nil {
			if errors.Is(perr, fs.ErrNotExist) {
				// vanished between the stat above and the parse: skip it
				continue
			}
			var upErr *uploadFailure
			if errors.As(perr, &upErr) || errors.Is(perr, io.ErrClosedPipe) {
				// the INSERT side failed and closed the pipe - e.g. a
				// server rejecting the request before consuming its
				// body: the failure belongs to no file, so it must not
				// count towards quarantine. Two closers race here: the
				// upload goroutine marks its close with uploadFailure,
				// but the HTTP transport may have given up first and
				// closed the request body with a plain Close, which
				// surfaces as io.ErrClosedPipe. Both are upload-side:
				// a spool file read can never produce either. Break
				// without a parse error: the flush below returns the
				// same upload-side error, which handleBatch treats as
				// transient.
				break Loop
			}
			// attribute the failure to this file, so handleBatch can tell a
			// chunk that cannot be parsed from a transient upload failure
			parseErr = &fileParseError{file: fn, err: perr}
			break Loop
		}
	}
	if parseErr == nil {
		parseErr = writer.Flush()
	}
	_ = pipeWriter.CloseWithError(parseErr)

	select {
	case uploadErr = <-uploadResult:
		// pass
	case <-ctx.Done():
		return survivors, n, fmt.Errorf("upload aborted")
	}

	// On a parse error the pipeWriter is closed with it, so the INSERT
	// request usually fails with the same error: the parse error wins (as
	// today). The one exception: io.ErrClosedPipe together with a successful
	// upload means the transport closed an exchange the server had already
	// answered (200) before consuming the whole body; the server's verdict
	// is authoritative, so the batch is not failed over a late pipe close
	// and the new series are committed with it. A real ClickHouse only
	// answers 200 after reading the full body, so this cannot mask data
	// loss there.
	if parseErr != nil {
		return survivors, n, parseErr
	}

	if uploadErr != nil {
		return survivors, n, uploadErr
	}

	// commit new series, once the whole batch succeeded
	// entries inserted together expire spread over the last 10% of
	// cache-ttl instead of all in the same minute (upstream #130)
	u.existsCache.Merge(newSeries, startTime.Unix(), int64(u.config.CacheTTL.Value()/time.Second/10))

	return survivors, n, nil
}
