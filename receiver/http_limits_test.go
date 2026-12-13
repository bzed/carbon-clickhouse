package receiver

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/golang/snappy"

	"github.com/lomik/carbon-clickhouse/helper/RowBinary"
	"github.com/lomik/carbon-clickhouse/helper/prompb"
	"github.com/lomik/carbon-clickhouse/helper/tags"
)

// expectNoSpoolData checks that no write buffer arrives on the receiver's
// writeChan within a short grace window: a request rejected for its body
// size must not have written (partial) data to the spool.
func expectNoSpoolData(t *testing.T, writeChan chan *RowBinary.WriteBuffer) {
	t.Helper()
	select {
	case b := <-writeChan:
		b.Release()
		t.Fatal("rejected request wrote a buffer to the spool")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestPrometheusBodyTooLarge(t *testing.T) {
	writeChan := make(chan *RowBinary.WriteBuffer, 1)
	rcv, err := New("prometheus://127.0.0.1:0", tags.DisabledTagConfig(),
		WriteChan(writeChan),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer rcv.Stop()
	p := rcv.(*PrometheusRemoteWrite)

	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("POST", "/", bytes.NewReader(make([]byte, maxHTTPBodySize+1))))

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status: got %d, want 413", w.Code)
	}
	expectNoSpoolData(t, writeChan)
}

func TestPrometheusSnappyBomb(t *testing.T) {
	writeChan := make(chan *RowBinary.WriteBuffer, 1)
	rcv, err := New("prometheus://127.0.0.1:0", tags.DisabledTagConfig(),
		WriteChan(writeChan),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer rcv.Stop()
	p := rcv.(*PrometheusRemoteWrite)

	// A snappy block whose length header claims a decoded size above
	// maxSnappyDecodedSize. DecodedLen reads only the header, so the
	// receiver must reject it before allocating the decoded size.
	var bomb bytes.Buffer
	var hdr [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(hdr[:], uint64(maxSnappyDecodedSize)+1)
	bomb.Write(hdr[:n])
	bomb.Write([]byte("not a valid snappy block"))

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("POST", "/", bytes.NewReader(bomb.Bytes())))
	runtime.ReadMemStats(&after)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("snappy bomb status: got %d, want 413", w.Code)
	}
	if growth := int64(after.TotalAlloc) - int64(before.TotalAlloc); growth > 32<<20 {
		t.Fatalf("snappy bomb: receiver allocated %d bytes; the decoded size must not be allocated", growth)
	}
	expectNoSpoolData(t, writeChan)
}

// TestSnappyDecodedLimit pins the documented bound on what one prometheus
// request may be expanded into: the decoded payload is capped at the body cap,
// so a request cannot grow beyond it (README, "Request limits").
func TestSnappyDecodedLimit(t *testing.T) {
	if maxSnappyDecodedSize != 64<<20 {
		t.Fatalf("maxSnappyDecodedSize = %d, want the documented 64 MiB", maxSnappyDecodedSize)
	}
	if maxSnappyDecodedSize > maxHTTPBodySize {
		t.Fatalf("maxSnappyDecodedSize (%d) exceeds maxHTTPBodySize (%d)", maxSnappyDecodedSize, maxHTTPBodySize)
	}
}

func TestTelegrafBodyTooLarge(t *testing.T) {
	writeChan := make(chan *RowBinary.WriteBuffer, 1)
	rcv, err := New("telegraf+http+json://127.0.0.1:0", tags.DisabledTagConfig(),
		WriteChan(writeChan),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer rcv.Stop()
	tj := rcv.(*TelegrafHttpJson)

	w := httptest.NewRecorder()
	tj.ServeHTTP(w, httptest.NewRequest("POST", "/", bytes.NewReader(make([]byte, maxHTTPBodySize+1))))

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status: got %d, want 413", w.Code)
	}
	expectNoSpoolData(t, writeChan)
}

func TestHTTPServerTimeouts(t *testing.T) {
	cases := []struct {
		dsn string
		srv func(Receiver) *http.Server
	}{
		{
			dsn: "prometheus://127.0.0.1:0",
			srv: func(rcv Receiver) *http.Server { return rcv.(*PrometheusRemoteWrite).server() },
		},
		{
			dsn: "telegraf+http+json://127.0.0.1:0",
			srv: func(rcv Receiver) *http.Server { return rcv.(*TelegrafHttpJson).server() },
		},
	}
	for _, c := range cases {
		rcv, err := New(c.dsn, tags.DisabledTagConfig())
		if err != nil {
			t.Fatal(err)
		}
		s := c.srv(rcv)
		if s == nil {
			t.Fatalf("%s: http server is nil", c.dsn)
		}
		if s.ReadHeaderTimeout != 10*time.Second {
			t.Fatalf("%s: ReadHeaderTimeout = %v, want 10s", c.dsn, s.ReadHeaderTimeout)
		}
		if s.IdleTimeout != 2*time.Minute {
			t.Fatalf("%s: IdleTimeout = %v, want 2m", c.dsn, s.IdleTimeout)
		}
		rcv.Stop()
	}
}

// promInflightBody builds a snappy-compressed remote-write request with one
// series and one sample, so the handler reaches RowBinary.Writer.Flush and
// blocks there while nothing consumes writeChan.
func promInflightBody(t *testing.T) []byte {
	t.Helper()

	wire, err := proto.Marshal(&prompb.WriteRequest{
		Timeseries: []*prompb.TimeSeries{{
			Labels:  []*prompb.Label{{Name: "__name__", Value: "audit.http.inflight"}},
			Samples: []*prompb.Sample{{Value: 1, Timestamp: time.Now().UnixMilli()}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return snappy.Encode(nil, wire)
}

// telegrafInflightBody builds a telegraf JSON payload with one point, so the
// handler blocks in RowBinary.Writer.Flush like the prometheus one.
func telegrafInflightBody(t *testing.T) []byte {
	t.Helper()

	body, err := json.Marshal(TelegrafHttpPayload{
		Metrics: []TelegrafHttpMetric{{
			Name:      "audit.http.inflight",
			Timestamp: time.Now().Unix(),
			Fields:    map[string]interface{}{"value": float64(1)},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// postAsync sends one request and stores its status code in code.
func postAsync(t *testing.T, wg *sync.WaitGroup, url, contentType string, body []byte, code *int) {
	t.Helper()

	wg.Add(1)
	go func() {
		defer wg.Done()
		resp, err := http.Post(url, contentType, bytes.NewReader(body))
		if err != nil {
			t.Errorf("post %s: %v", url, err)
			return
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		*code = resp.StatusCode
	}()
}

// drainWriteChan consumes write buffers again, so handlers blocked in Flush
// can return. Call the returned func once the requests are done.
func drainWriteChan(ch chan *RowBinary.WriteBuffer) func() {
	done := make(chan struct{})
	go func() {
		for {
			select {
			case b := <-ch:
				b.Release()
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

// waitForInflight waits until the receiver's in-flight gate holds want slots.
// While it holds all of them, a further request can only be refused.
func waitForInflight(t *testing.T, base *Base, want int) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if got := len(base.inflightSlots); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("in-flight slots held: got %d, want %d", len(base.inflightSlots), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestHTTPInflightCap pins the in-flight admission gate of both HTTP metric
// listeners: with the cap forced to 4, exactly 4 requests pin a write buffer
// and the 5th is refused with 503 + Retry-After before its body is read. The
// snappy sub-test pins the decoded-length guard headroom in front of
// snappy.Decode.
func TestHTTPInflightCap(t *testing.T) {
	const inflightCap = 4

	t.Run("prometheus", func(t *testing.T) {
		writeChan := make(chan *RowBinary.WriteBuffer) // unconsumed: Flush blocks
		rcv, err := New("prometheus://127.0.0.1:0", tags.DisabledTagConfig(),
			WriteChan(writeChan),
			MaxInflightRequests(inflightCap),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer rcv.Stop()
		p := rcv.(*PrometheusRemoteWrite)

		if got := cap(p.inflightSlots); got != inflightCap {
			t.Fatalf("in-flight gate cap: got %d, want %d", got, inflightCap)
		}

		body := promInflightBody(t)
		url := "http://" + p.Addr().String() + "/write"

		var wg sync.WaitGroup
		codes := make([]int, inflightCap)
		for i := range codes {
			postAsync(t, &wg, url, "application/x-protobuf", body, &codes[i])
		}
		waitForInflight(t, &p.Base, inflightCap)

		resp, err := http.Post(url, "application/x-protobuf", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("request over the in-flight cap: got %d, want 503", resp.StatusCode)
		}
		if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "5" {
			t.Fatalf("Retry-After: got %q, want %q", retryAfter, "5")
		}
		if rejected := atomic.LoadUint64(&p.stat.rejected); rejected != 1 {
			t.Fatalf("stat.rejected: got %d, want 1", rejected)
		}

		stopDrain := drainWriteChan(writeChan)
		wg.Wait()
		stopDrain()

		for i, code := range codes {
			if code != http.StatusOK {
				t.Fatalf("admitted request %d: got %d, want 200", i, code)
			}
		}
		waitForInflight(t, &p.Base, 0)
	})

	t.Run("telegraf_http_json", func(t *testing.T) {
		writeChan := make(chan *RowBinary.WriteBuffer) // unconsumed: Flush blocks
		rcv, err := New("telegraf+http+json://127.0.0.1:0", tags.DisabledTagConfig(),
			WriteChan(writeChan),
			MaxInflightRequests(inflightCap),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer rcv.Stop()
		tj := rcv.(*TelegrafHttpJson)

		if got := cap(tj.inflightSlots); got != inflightCap {
			t.Fatalf("in-flight gate cap: got %d, want %d", got, inflightCap)
		}

		body := telegrafInflightBody(t)
		url := "http://" + tj.Addr().String() + "/write"

		var wg sync.WaitGroup
		codes := make([]int, inflightCap)
		for i := range codes {
			postAsync(t, &wg, url, "application/json", body, &codes[i])
		}
		waitForInflight(t, &tj.Base, inflightCap)

		resp, err := http.Post(url, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("request over the in-flight cap: got %d, want 503", resp.StatusCode)
		}
		if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "5" {
			t.Fatalf("Retry-After: got %q, want %q", retryAfter, "5")
		}
		if rejected := atomic.LoadUint64(&tj.stat.rejected); rejected != 1 {
			t.Fatalf("stat.rejected: got %d, want 1", rejected)
		}

		stopDrain := drainWriteChan(writeChan)
		wg.Wait()
		stopDrain()

		for i, code := range codes {
			if code != http.StatusOK {
				t.Fatalf("admitted request %d: got %d, want 200", i, code)
			}
		}
		waitForInflight(t, &tj.Base, 0)
	})

	t.Run("default-cap", func(t *testing.T) {
		// 0/unset means DefaultMaxInflightRequests, never "unlimited": a
		// receiver built without the option must not reopen the hole.
		cases := []struct {
			name string
			opts []Option
		}{
			{name: "unset"},
			{name: "zero", opts: []Option{MaxInflightRequests(0)}},
		}
		for _, c := range cases {
			rcv, err := New("prometheus://127.0.0.1:0", tags.DisabledTagConfig(), c.opts...)
			if err != nil {
				t.Fatal(err)
			}
			// hardcoded, not DefaultMaxInflightRequests: the default must
			// fail loudly if the constant is bumped, not silently follow it
			if got := cap(rcv.(*PrometheusRemoteWrite).inflightSlots); got != 16 {
				t.Fatalf("%s in-flight cap: got %d, want 16", c.name, got)
			}
			rcv.Stop()
		}
	})

	t.Run("snappy-exact-max", func(t *testing.T) {
		// The guard keeps maxSnappyDecodedOverhead free below
		// maxSnappyDecodedSize, so the declaration just under the bound is
		// still accepted (given a body large enough for the expansion bound)
		// and everything above it is refused.
		bound := int64(maxSnappyDecodedSize - maxSnappyDecodedOverhead)
		bigBody := int64(maxSnappyDecodedSize / maxSnappyExpansion) // expansion-bound-satisfying compressed size
		for _, decodedLen := range []int64{bound - 1, bound} {
			if !snappyDecodedLenAllowed(decodedLen, bigBody) {
				t.Fatalf("decodedLen %d: refused, want accepted", decodedLen)
			}
		}
		for _, decodedLen := range []int64{bound + 1, maxSnappyDecodedSize} {
			if snappyDecodedLenAllowed(decodedLen, bigBody) {
				t.Fatalf("decodedLen %d: accepted, want refused", decodedLen)
			}
		}

		// The expansion bound: a small body cannot declare a huge decoded
		// size even when the declaration is below the absolute cap — the
		// allocation must stay proportional to the bytes actually sent.
		smallBomb := int64(5)
		hugeDecl := int64(maxSnappyDecodedSize - maxSnappyDecodedOverhead - 1)
		if snappyDecodedLenAllowed(hugeDecl, smallBomb) {
			t.Fatalf("decodedLen %d from a %d-byte body: accepted, want refused by the expansion bound", hugeDecl, smallBomb)
		}
		// a well-compressed payload within the ratio still passes
		if !snappyDecodedLenAllowed(16<<20, 4<<20) {
			t.Fatalf("decodedLen 16 MiB from a 4 MiB body: refused, want accepted")
		}
		// pin the expansion constant itself: 31:1 must pass (fails if
		// maxSnappyExpansion drops below 31) and 35:1 must be refused (fails
		// if it is raised past 34)
		if !snappyDecodedLenAllowed(31*(1<<20), 1<<20) {
			t.Fatalf("decodedLen 31 MiB from a 1 MiB body: refused, want accepted")
		}
		if snappyDecodedLenAllowed(33*(1<<20)+2*(1<<20), 1<<20) {
			t.Fatalf("decodedLen 35 MiB from a 1 MiB body: accepted, want refused")
		}

		writeChan := make(chan *RowBinary.WriteBuffer, 16)
		rcv, err := New("prometheus://127.0.0.1:0", tags.DisabledTagConfig(),
			WriteChan(writeChan),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer rcv.Stop()
		p := rcv.(*PrometheusRemoteWrite)

		// 5 bytes declaring exactly maxSnappyDecodedSize: passing the guard
		// makes snappy.Decode allocate that size before rejecting the payload
		// as corrupt (artifact http-listeners-nocap-poc.txt).
		bomb := []byte{0x80, 0x80, 0x80, 0x80, 0x01}

		prevGCPercent := debug.SetGCPercent(-1)
		defer debug.SetGCPercent(prevGCPercent)
		runtime.GC()

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		resp, err := http.Post("http://"+p.Addr().String()+"/write", "application/x-protobuf", bytes.NewReader(bomb))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		runtime.ReadMemStats(&after)

		if growth := int64(after.HeapAlloc) - int64(before.HeapAlloc); growth > 32<<20 {
			t.Fatalf("at-max snappy declaration allocated %d bytes; the declared decoded size must not be allocated", growth)
		}
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("at-max snappy declaration: got %d, want 413", resp.StatusCode)
		}
		expectNoSpoolData(t, writeChan)
	})
}

// TestSnappyDecodedLenNoOverflow pins the expansion arithmetic against int32
// wrap-around: with a compressed body near maxHTTPBodySize, the bound
// 32*compressedLen+overhead exceeds MaxInt32 and wrapped to a negative number
// on 32-bit builds, refusing a legitimate payload with 413. The helper takes
// int64, so the inputs are exercised the same way on every platform.
func TestSnappyDecodedLenNoOverflow(t *testing.T) {
	// compressedLen sits just below maxHTTPBodySize so 32*compressedLen plus
	// the overhead wraps int32; decodedLen is the largest declaration the
	// absolute cap accepts (maxSnappyDecodedSize minus its overhead).
	compressedLen := int64(67108857)
	decodedLen := int64(maxSnappyDecodedSize - maxSnappyDecodedOverhead)
	wrapped := int32(compressedLen) * maxSnappyExpansion
	wrapped += maxSnappyDecodedOverhead
	if wrapped >= 0 {
		t.Fatalf("test inputs no longer overflow int32 (%d)", wrapped)
	}
	if !snappyDecodedLenAllowed(decodedLen, compressedLen) {
		t.Fatalf("decodedLen %d from a %d-byte body: refused, want accepted", decodedLen, compressedLen)
	}
	if !snappyDecodedLenAllowed(maxSnappyDecodedSize-maxSnappyDecodedOverhead, maxHTTPBodySize) {
		t.Fatal("largest allowed declaration from a maxHTTPBodySize body: refused, want accepted")
	}
}

// TestHTTPInflightRejectClosesConnection pins that a gate rejection is not
// held back by an unread request body: the client declares Content-Length: 1
// and never sends the byte, yet must get the 503 at once, with
// Connection: close so net/http does not drain the body first.
func TestHTTPInflightRejectClosesConnection(t *testing.T) {
	cases := []struct {
		name, url string
		slots     func(Receiver) (*Base, string)
	}{
		{"prometheus", "prometheus://127.0.0.1:0", func(r Receiver) (*Base, string) {
			p := r.(*PrometheusRemoteWrite)
			return &p.Base, p.Addr().String()
		}},
		{"telegraf_http_json", "telegraf+http+json://127.0.0.1:0", func(r Receiver) (*Base, string) {
			p := r.(*TelegrafHttpJson)
			return &p.Base, p.Addr().String()
		}},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			rcv, err := New(c.url, tags.DisabledTagConfig(),
				WriteChan(make(chan *RowBinary.WriteBuffer)),
				MaxInflightRequests(1),
			)
			if err != nil {
				t.Fatal(err)
			}
			defer rcv.Stop()
			base, addr := c.slots(rcv)
			base.inflightSlots <- struct{}{} // gate full

			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := io.WriteString(conn, "POST /write HTTP/1.1\r\nHost: x\r\nContent-Length: 1\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("no 503 while the body is withheld: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("got %d, want 503", resp.StatusCode)
			}
			if !resp.Close {
				t.Fatal("503 lacks Connection: close")
			}
		})
	}
}
