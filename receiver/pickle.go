package receiver

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/lomik/graphite-pickle/framing"
	"go.uber.org/zap"
)

// maxPickleMessageSize bounds one pickle frame. Keep in sync with og-rek's
// MaxBinStringLen (vendor/github.com/lomik/og-rek), which rejects inner
// strings above it: raising this without raising that starts failing
// legitimate BINSTRINGs between the two values. og-rek additionally caps the
// decoder's per-message working set (stack/memo/opcode counts, see its
// ogorek.go), sized so every legitimate graphite pickle up to this limit still
// decodes. Measured peak heap of one frame: ~256 MiB for a single legal 64 MiB
// BINSTRING (bounded only here), 0.4-0.8 GiB for a legal dense frame (its own
// decoded tree) and up to ~0.7 GiB for the worst attack shape the caps admit.
const maxPickleMessageSize = 67108864

// Pickle receive metrics from TCP connections
type Pickle struct {
	Base
	parseChan chan []byte
}

// Addr returns binded socket address. For bind port 0 in tests
func (rcv *Pickle) Addr() net.Addr {
	return rcv.boundAddr()
}

func (rcv *Pickle) Stat(send func(metric string, value float64)) {
	rcv.SendStat(send, "metricsReceived", "messagesReceived", "errors", "active", "futureDropped", "pastDropped",
		"tooLongDropped", "blacklistRegexDropped", "paused", "rejected")
}

func (rcv *Pickle) HandleConnection(conn net.Conn) {
	senderCtx := rcv.senderCtx()
	defer func() {
		if r := recover(); r != nil {
			rcv.logger.Error("panic recovered", zap.String("traceback", fmt.Sprint(r)))
		}
	}()

	atomic.AddInt64(&rcv.stat.active, 1)
	defer atomic.AddInt64(&rcv.stat.active, -1)

	defer conn.Close()

	finished := make(chan bool)
	defer close(finished)

	rcv.Go(func(ctx context.Context) {
		select {
		case <-finished:
			return
		case <-ctx.Done():
			conn.Close()
			return
		}
	})

	for {
		conn.SetReadDeadline(time.Now().Add(2 * time.Minute))
		data, err := readPickleFrame(conn, maxPickleMessageSize)
		if err == framing.ErrPrefixLength {
			atomic.AddUint64(&rcv.stat.errors, 1)
			rcv.logger.Warn("bad message size")
			return
		} else if err != nil {
			if err != io.EOF {
				atomic.AddUint64(&rcv.stat.errors, 1)
				rcv.logger.Warn("can't read message body", zap.Error(err))
			}
			return
		}

		// The hand-off is cancellable: at Stop the parse goroutines exit on
		// the same context, and a sender parked here must return for Stop to
		// complete. The data buffer has no pool to return to, so the cancel
		// path just drops it.
		select {
		case rcv.parseChan <- data:
		case <-senderCtx.Done():
			return
		}
	}
}

// Listen bind port. Receive messages and send to out channel
func (rcv *Pickle) Listen(addr *net.TCPAddr) error {
	return rcv.StartFunc(func() error {

		tcpListener, err := net.ListenTCP("tcp", addr)
		if err != nil {
			return err
		}
		rcv.setGateListener(tcpListener)

		rcv.Go(func(ctx context.Context) {
			<-ctx.Done()
			rcv.closeGateListener()
		})

		handler := rcv.HandleConnection

		rcv.Go(func(ctx context.Context) {
			if err := rcv.serveGated(ctx, tcpListener.Addr().(*net.TCPAddr), handler); err != nil {
				rcv.logger.Error("serve gated failed", zap.Error(err))
			}
		})

		for i := 0; i < rcv.parseThreads; i++ {
			rcv.Go(func(ctx context.Context) {
				rcv.PickleParser(ctx, rcv.parseChan)
			})
		}

		return nil
	})
}
