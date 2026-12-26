package grpc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slchris/qubes-air/console/internal/transport"
	pb "github.com/slchris/qubes-air/console/internal/transport/relaypb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// limitStream is a thread-safe frame sink: forward workers, stream pumps and
// the test all touch it, so fakeTunnelStream's unsynchronized slice is not
// enough here.
type limitStream struct {
	grpc.ServerStream
	mu   sync.Mutex
	sent []*pb.Frame
}

func (s *limitStream) Send(f *pb.Frame) error {
	s.mu.Lock()
	s.sent = append(s.sent, f)
	s.mu.Unlock()
	return nil
}

func (s *limitStream) Recv() (*pb.Frame, error) { return nil, io.EOF }

func (s *limitStream) frames() []*pb.Frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*pb.Frame(nil), s.sent...)
}

func (s *limitStream) waitFor(t *testing.T, timeout time.Duration, match func(*pb.Frame) bool) *pb.Frame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		for _, f := range s.frames() {
			if match(f) {
				return f
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for frame")
		}
		time.Sleep(time.Millisecond)
	}
}

func frameErrorCode(frames []*pb.Frame, reqID string) string {
	for _, f := range frames {
		if f.GetRequestId() == reqID && f.GetError() != nil {
			return f.GetError().GetCode()
		}
	}
	return ""
}

func frameErrorMessage(frames []*pb.Frame, reqID string) string {
	for _, f := range frames {
		if f.GetRequestId() == reqID && f.GetError() != nil {
			return f.GetError().GetMessage()
		}
	}
	return ""
}

func newLimitSession(t *testing.T, ctx context.Context, inv QrexecInvoker, limits tunnelLimits) (*tunnelSession, *limitStream) {
	t.Helper()
	runCtx, cancel := context.WithCancel(ctx)
	stream := &limitStream{}
	sess := newTunnelSession(runCtx, cancel, NewServer(ServerConfig{}, inv), stream)
	sess.limits = limits
	t.Cleanup(func() {
		sess.shutdown()
		sess.closeStreams()
	})
	return sess, stream
}

func forwardHeader(reqID, service string) *pb.Frame {
	return requestHeaderFrame(reqID, pb.Direction_LOCAL_TO_REMOTE, service, "relay", "remote-dev", 0)
}

func pendingState(sess *tunnelSession) (int, int64) {
	sess.pendMu.Lock()
	defer sess.pendMu.Unlock()
	return len(sess.pend), sess.pendingBytes
}

func activeCallCount(sess *tunnelSession) int {
	sess.callMu.Lock()
	defer sess.callMu.Unlock()
	return len(sess.activeCalls)
}

func streamCount(sess *tunnelSession) int {
	sess.streamMu.Lock()
	defer sess.streamMu.Unlock()
	return len(sess.streams)
}

func requireKeepAliveEcho(t *testing.T, sess *tunnelSession, stream *limitStream) {
	t.Helper()
	const sentAt = int64(42)
	before := len(stream.frames())
	require.NoError(t, sess.dispatch(keepAliveFrame(sentAt)))
	require.Eventually(t, func() bool {
		return len(stream.frames()) > before
	}, time.Second, time.Millisecond)
	found := false
	for _, f := range stream.frames() {
		if f.GetKeepAlive() != nil && f.GetKeepAlive().GetUnixMs() == sentAt {
			found = true
		}
	}
	require.True(t, found, "tunnel should still answer a keepalive after a per-request refusal")
}

// captureInvoker records the body length and edges without keeping another
// 16 MiB copy, then signals completion.
type captureInvoker struct {
	calls   atomic.Int32
	results chan capturedCall
}

type capturedCall struct {
	length int
	first  byte
	last   byte
}

func (c *captureInvoker) Invoke(_ context.Context, _, _ string, in []byte) (transport.Result, error) {
	c.calls.Add(1)
	call := capturedCall{length: len(in)}
	if len(in) > 0 {
		call.first = in[0]
		call.last = in[len(in)-1]
	}
	c.results <- call
	return transport.Result{}, nil
}

type blockingInvoker struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingInvoker) Invoke(ctx context.Context, _, _ string, _ []byte) (transport.Result, error) {
	b.calls.Add(1)
	b.entered <- struct{}{}
	select {
	case <-b.release:
		return transport.Result{}, nil
	case <-ctx.Done():
		return transport.Result{}, ctx.Err()
	}
}

func TestTunnelLimitDefaultsMatchContract(t *testing.T) {
	assert.Equal(t, 64, tunnelMaxPendingRequests)
	assert.Equal(t, 16, tunnelMaxConcurrentCalls)
	assert.Equal(t, 32, tunnelMaxStreams)
	assert.Equal(t, int64(16<<20+64<<10), int64(tunnelMaxRequestBodyBytes))
	assert.Equal(t, int64(64<<20), int64(tunnelMaxPendingBytes))
	assert.Equal(t, 180*time.Second, tunnelMaxCallDuration)
	assert.Greater(t, int64(tunnelMaxMessageBytes), int64(tunnelMaxRequestBodyBytes))
}

func TestTunnelRejectsTooManyPendingRequestsAndDuplicateIDs(t *testing.T) {
	sess, stream := newLimitSession(t, context.Background(), &fakeInvoker{}, defaultTunnelLimits())

	require.NoError(t, sess.dispatch(forwardHeader("dup", "qubesair.Ping")))
	require.NoError(t, sess.dispatch(forwardHeader("dup", "qubesair.Ping")))
	frames := stream.frames()
	require.Equal(t, codeInvalid, frameErrorCode(frames, "dup"))
	require.Contains(t, frameErrorMessage(frames, "dup"), "duplicate request id")
	require.NoError(t, sess.dispatch(&pb.Frame{RequestId: "dup", Kind: &pb.Frame_Error{Error: &pb.CallError{
		Code: codeInternal, Message: "cancel duplicate probe",
	}}}))

	for i := 0; i < tunnelMaxPendingRequests; i++ {
		require.NoError(t, sess.dispatch(forwardHeader(fmt.Sprintf("pending-%d", i), "qubesair.Ping")))
	}
	pending, _ := pendingState(sess)
	require.Equal(t, tunnelMaxPendingRequests, pending)

	require.NoError(t, sess.dispatch(dataFrame("pending-0", streamRequest, []byte("body"))))
	_, pendingBytes := pendingState(sess)
	require.Equal(t, int64(len("body")), pendingBytes)

	require.NoError(t, sess.dispatch(forwardHeader("over-limit", "qubesair.Ping")))
	frames = stream.frames()
	require.Equal(t, codeResourceExhausted, frameErrorCode(frames, "over-limit"))
	require.Contains(t, frameErrorMessage(frames, "over-limit"), "too many pending requests")
	pending, _ = pendingState(sess)
	require.Equal(t, tunnelMaxPendingRequests, pending)
	requireKeepAliveEcho(t, sess, stream)

	sess.shutdown()
	sess.closeStreams()
	pending, pendingBytes = pendingState(sess)
	assert.Zero(t, pending)
	assert.Zero(t, pendingBytes)
	assert.Zero(t, activeCallCount(sess))
	assert.Zero(t, streamCount(sess))
}

func TestTunnelRequestBodyAndAggregateLimits(t *testing.T) {
	limits := tunnelLimits{maxRequestBodyBytes: 100, maxPendingBytes: 150}
	sess, stream := newLimitSession(t, context.Background(), &fakeInvoker{}, limits)

	require.NoError(t, sess.dispatch(forwardHeader("a", "qubesair.Ping")))
	require.NoError(t, sess.dispatch(dataFrame("a", streamRequest, bytes.Repeat([]byte{'a'}, 80))))
	require.NoError(t, sess.dispatch(forwardHeader("b", "qubesair.Ping")))
	require.NoError(t, sess.dispatch(dataFrame("b", streamRequest, bytes.Repeat([]byte{'b'}, 80))))
	frames := stream.frames()
	require.Equal(t, codeResourceExhausted, frameErrorCode(frames, "b"))
	require.Contains(t, frameErrorMessage(frames, "b"), "tunnel pending data")
	_, pendingBytes := pendingState(sess)
	require.Equal(t, int64(80), pendingBytes)

	require.NoError(t, sess.dispatch(forwardHeader("c", "qubesair.Ping")))
	require.NoError(t, sess.dispatch(dataFrame("c", streamRequest, bytes.Repeat([]byte{'c'}, 101))))
	frames = stream.frames()
	require.Equal(t, codeResourceExhausted, frameErrorCode(frames, "c"))
	require.Contains(t, frameErrorMessage(frames, "c"), "request body exceeds")

	require.NoError(t, sess.dispatch(forwardHeader("d", "qubesair.Ping")))
	require.NoError(t, sess.dispatch(dataFrame("d", streamRequest, bytes.Repeat([]byte{'d'}, 70))))
	_, pendingBytes = pendingState(sess)
	require.Equal(t, int64(150), pendingBytes)
	require.NoError(t, sess.dispatch(dataFrame("d", streamRequest, []byte("e"))))
	frames = stream.frames()
	require.Equal(t, codeResourceExhausted, frameErrorCode(frames, "d"))
	require.Contains(t, frameErrorMessage(frames, "d"), "tunnel pending data")
	_, pendingBytes = pendingState(sess)
	require.Equal(t, int64(80), pendingBytes)
	requireKeepAliveEcho(t, sess, stream)

	sess.shutdown()
	sess.closeStreams()
	pending, pendingBytes := pendingState(sess)
	assert.Zero(t, pending)
	assert.Zero(t, pendingBytes)
}

func TestTunnelAccepts16MiBPush(t *testing.T) {
	inv := &captureInvoker{results: make(chan capturedCall, 1)}
	sess, stream := newLimitSession(t, context.Background(), inv, defaultTunnelLimits())

	payload := bytes.Repeat([]byte{'x'}, 16<<20)
	require.NoError(t, sess.dispatch(forwardHeader("push-16m", "qubesair.FileCopy")))
	require.NoError(t, sess.dispatch(dataFrame("push-16m", streamRequest, payload)))
	require.NoError(t, sess.dispatch(eosFrame("push-16m", streamRequest)))

	select {
	case got := <-inv.results:
		require.Equal(t, 16<<20, got.length)
		assert.Equal(t, byte('x'), got.first)
		assert.Equal(t, byte('x'), got.last)
	case <-time.After(10 * time.Second):
		t.Fatal("16 MiB push was not dispatched")
	}
	stream.waitFor(t, 5*time.Second, func(f *pb.Frame) bool {
		return f.GetRequestId() == "push-16m" && f.GetEos() != nil
	})
	frames := stream.frames()
	assert.Empty(t, frameErrorCode(frames, "push-16m"))
	sess.wg.Wait()
	assert.Zero(t, activeCallCount(sess))
}

func waitEntered(t *testing.T, inv *blockingInvoker, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		select {
		case <-inv.entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d calls started", i, count)
		}
	}
}

func TestTunnelConcurrentCallLimit(t *testing.T) {
	inv := &blockingInvoker{entered: make(chan struct{}, 64), release: make(chan struct{})}
	sess, stream := newLimitSession(t, context.Background(), inv, defaultTunnelLimits())

	for i := 0; i < tunnelMaxConcurrentCalls; i++ {
		id := fmt.Sprintf("call-%d", i)
		require.NoError(t, sess.dispatch(forwardHeader(id, "qubesair.Ping")))
		require.NoError(t, sess.dispatch(eosFrame(id, streamRequest)))
	}
	waitEntered(t, inv, tunnelMaxConcurrentCalls)
	require.Equal(t, tunnelMaxConcurrentCalls, activeCallCount(sess))

	require.NoError(t, sess.dispatch(forwardHeader("call-over", "qubesair.Ping")))
	require.NoError(t, sess.dispatch(eosFrame("call-over", streamRequest)))
	frames := stream.frames()
	require.Equal(t, codeResourceExhausted, frameErrorCode(frames, "call-over"))
	require.Contains(t, frameErrorMessage(frames, "call-over"), "too many concurrent calls")
	require.Equal(t, tunnelMaxConcurrentCalls, activeCallCount(sess))
	requireKeepAliveEcho(t, sess, stream)

	close(inv.release)
	sess.wg.Wait()
	assert.Zero(t, activeCallCount(sess))

	require.NoError(t, sess.dispatch(forwardHeader("call-after", "qubesair.Ping")))
	require.NoError(t, sess.dispatch(eosFrame("call-after", streamRequest)))
	waitEntered(t, inv, 1)
	sess.wg.Wait()
	assert.Empty(t, frameErrorCode(stream.frames(), "call-after"))
}

func TestTunnelStreamLimit(t *testing.T) {
	var peersMu sync.Mutex
	var peers []net.Conn
	ctx, cancelCaller := context.WithCancel(verifiedPeer(serviceCallerCert("relay-dom0", "relay")))
	defer cancelCaller()

	runCtx, cancelRun := context.WithCancel(ctx)
	stream := &limitStream{}
	srv := NewServer(ServerConfig{}, &fakeInvoker{})
	srv.desktopDialer = func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		peersMu.Lock()
		peers = append(peers, server)
		peersMu.Unlock()
		return client, nil
	}
	sess := newTunnelSession(runCtx, cancelRun, srv, stream)
	t.Cleanup(func() {
		sess.shutdown()
		sess.closeStreams()
		peersMu.Lock()
		for _, p := range peers {
			_ = p.Close()
		}
		peersMu.Unlock()
	})

	for i := 0; i < tunnelMaxStreams; i++ {
		require.NoError(t, sess.dispatch(forwardHeader(fmt.Sprintf("stream-%d", i), DesktopStreamService)))
	}
	require.Equal(t, tunnelMaxStreams, streamCount(sess))

	require.NoError(t, sess.dispatch(forwardHeader("stream-over", DesktopStreamService)))
	frames := stream.frames()
	require.Equal(t, codeResourceExhausted, frameErrorCode(frames, "stream-over"))
	require.Contains(t, frameErrorMessage(frames, "stream-over"), "too many concurrent streams")
	require.Equal(t, tunnelMaxStreams, streamCount(sess))
	requireKeepAliveEcho(t, sess, stream)

	sess.shutdown()
	sess.closeStreams()
	assert.Zero(t, streamCount(sess))
	assert.Zero(t, activeCallCount(sess))
	pending, pendingBytes := pendingState(sess)
	assert.Zero(t, pending)
	assert.Zero(t, pendingBytes)
}

func TestCallContextDeadlineBounds(t *testing.T) {
	now := time.Now()
	ctx, cancel := callContext(context.Background(), 0)
	defer cancel()
	dl, ok := ctx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, now.Add(tunnelMaxCallDuration), dl, 2*time.Second)

	shortDeadline := now.Add(time.Second).UnixMilli()
	shortCtx, shortCancel := callContext(context.Background(), shortDeadline)
	defer shortCancel()
	shortDL, ok := shortCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, time.UnixMilli(shortDeadline), shortDL, 10*time.Millisecond)

	longDeadline := now.Add(time.Hour).UnixMilli()
	longCtx, longCancel := callContext(context.Background(), longDeadline)
	defer longCancel()
	longDL, ok := longCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, now.Add(tunnelMaxCallDuration), longDL, 2*time.Second)

	pastDeadline := now.Add(-time.Minute).UnixMilli()
	pastCtx, pastCancel := callContext(context.Background(), pastDeadline)
	defer pastCancel()
	pastDL, ok := pastCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, now.Add(tunnelMaxCallDuration), pastDL, 2*time.Second)
}

func TestTunnelIgnoresPastCallerDeadline(t *testing.T) {
	inv := &fakeInvoker{}
	sess, stream := newLimitSession(t, context.Background(), inv, defaultTunnelLimits())
	hdr := requestHeaderFrame("past-deadline", pb.Direction_LOCAL_TO_REMOTE, "qubesair.Ping", "relay", "remote-dev",
		time.Now().Add(-time.Minute).UnixMilli())
	require.NoError(t, sess.dispatch(hdr))
	require.NoError(t, sess.dispatch(eosFrame("past-deadline", streamRequest)))
	stream.waitFor(t, 3*time.Second, func(f *pb.Frame) bool {
		return f.GetRequestId() == "past-deadline" && f.GetEos() != nil && f.GetEos().GetStreamId() == streamResponse
	})
	assert.Empty(t, frameErrorCode(stream.frames(), "past-deadline"))
	sess.wg.Wait()
	assert.Zero(t, activeCallCount(sess))
}

func TestTunnelCallTimeoutIsReportedPerRequest(t *testing.T) {
	inv := &blockingInvoker{entered: make(chan struct{}, 1), release: make(chan struct{})}
	sess, stream := newLimitSession(t, context.Background(), inv, defaultTunnelLimits())
	hdr := requestHeaderFrame("slow", pb.Direction_LOCAL_TO_REMOTE, "qubesair.Ping", "relay", "remote-dev",
		time.Now().Add(80*time.Millisecond).UnixMilli())
	require.NoError(t, sess.dispatch(hdr))
	require.NoError(t, sess.dispatch(eosFrame("slow", streamRequest)))
	stream.waitFor(t, 3*time.Second, func(f *pb.Frame) bool {
		return f.GetRequestId() == "slow" && f.GetError() != nil
	})
	require.Equal(t, codeTimeout, frameErrorCode(stream.frames(), "slow"))
	requireKeepAliveEcho(t, sess, stream)
	sess.wg.Wait()
	assert.Zero(t, activeCallCount(sess))
}

func TestTunnelContextTimeoutIsReportedPerRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	inv := &blockingInvoker{entered: make(chan struct{}, 1), release: make(chan struct{})}
	sess, stream := newLimitSession(t, ctx, inv, defaultTunnelLimits())
	require.NoError(t, sess.dispatch(forwardHeader("slow-ctx", "qubesair.Ping")))
	require.NoError(t, sess.dispatch(eosFrame("slow-ctx", streamRequest)))
	stream.waitFor(t, 3*time.Second, func(f *pb.Frame) bool {
		return f.GetRequestId() == "slow-ctx" && f.GetError() != nil
	})
	require.Equal(t, codeTimeout, frameErrorCode(stream.frames(), "slow-ctx"))
	requireKeepAliveEcho(t, sess, stream)
	sess.wg.Wait()
	assert.Zero(t, activeCallCount(sess))
}

func TestReverseCallBufferLimits(t *testing.T) {
	b := newReverseCallBuffer(tunnelLimits{
		maxPendingRequests:  2,
		maxConcurrentCalls:  1,
		maxRequestBodyBytes: 100,
		maxPendingBytes:     150,
	})

	require.NoError(t, b.open("a", "qubesair.GetCredential"))
	require.ErrorIs(t, b.open("a", "qubesair.GetCredential"), errDuplicateRequestID)
	require.NoError(t, b.open("b", "qubesair.GetCredential"))
	require.ErrorIs(t, b.open("c", "qubesair.GetCredential"), errTooManyPendingRequests)

	require.NoError(t, b.append("a", bytes.Repeat([]byte{'a'}, 80)))
	require.ErrorIs(t, b.append("b", bytes.Repeat([]byte{'b'}, 80)), errPendingBytesExceeded)
	require.ErrorIs(t, b.append("a", bytes.Repeat([]byte{'a'}, 30)), errRequestBodyTooLarge)
	assert.Zero(t, b.bytes)

	require.NoError(t, b.open("c", "qubesair.GetCredential"))
	require.NoError(t, b.append("c", []byte("12345")))
	rc, ok := b.take("c")
	require.True(t, ok)
	assert.Equal(t, []byte("12345"), rc.buf)
	assert.Zero(t, b.bytes)

	require.NoError(t, b.begin("c"))
	require.ErrorIs(t, b.begin("d"), errTooManyConcurrentCalls)
	b.finish("c")
	require.NoError(t, b.begin("d"))
	b.finish("d")
	assert.Empty(t, b.active)

	require.NoError(t, b.open("e", "qubesair.GetCredential"))
	require.NoError(t, b.append("e", []byte("dropme")))
	b.drop("e")
	assert.Empty(t, b.calls)
	assert.Zero(t, b.bytes)
}

func TestReverseCallBufferFinishIsConcurrencySafe(t *testing.T) {
	b := newReverseCallBuffer(tunnelLimits{maxConcurrentCalls: 64})
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		id := fmt.Sprintf("race-%d", i)
		require.NoError(t, b.begin(id))
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.finish(id)
			_ = b.open(id, "qubesair.GetCredential")
			_, _ = b.take(id)
		}()
	}
	wg.Wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	assert.Empty(t, b.active)
}

type reverseSample struct {
	service string
	body    string
}

func fakeTunnelSent(f *fakeTunnel) []*pb.Frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*pb.Frame(nil), f.sent...)
}

func TestClientReverseLimitsAndResetsAcrossTunnel(t *testing.T) {
	cli := NewClient(ClientConfig{}, nil)
	cli.limits = tunnelLimits{maxRequestBodyBytes: 8, maxPendingRequests: 2, maxPendingBytes: 16, maxConcurrentCalls: 1}
	called := make(chan reverseSample, 4)
	cli.reverse = func(_ context.Context, service string, in []byte) ([]byte, error) {
		called <- reverseSample{service: service, body: string(in)}
		return nil, nil
	}

	oversize := &fakeTunnel{frames: []*pb.Frame{
		requestHeaderFrame("rev-1", pb.Direction_REMOTE_TO_LOCAL, "qubesair.GetCredential+key", "remote", "", 0),
		dataFrame("rev-1", streamRequest, []byte("123456789")),
		eosFrame("rev-1", streamRequest),
	}}
	cli.setStream(oversize)
	err := cli.recvLoop(context.Background(), oversize)
	require.ErrorIs(t, err, io.EOF)
	sent := fakeTunnelSent(oversize)
	require.Equal(t, codeResourceExhausted, frameErrorCode(sent, "rev-1"))
	require.Contains(t, frameErrorMessage(sent, "rev-1"), "request body exceeds")
	select {
	case got := <-called:
		t.Fatalf("oversize reverse request reached the handler: %+v", got)
	default:
	}

	valid := &fakeTunnel{frames: []*pb.Frame{
		requestHeaderFrame("rev-2", pb.Direction_REMOTE_TO_LOCAL, "qubesair.GetCredential+key", "remote", "", 0),
		dataFrame("rev-2", streamRequest, []byte("1234")),
		eosFrame("rev-2", streamRequest),
	}}
	cli.setStream(valid)
	err = cli.recvLoop(context.Background(), valid)
	require.ErrorIs(t, err, io.EOF)
	select {
	case got := <-called:
		assert.Equal(t, "qubesair.GetCredential+key", got.service)
		assert.Equal(t, "1234", got.body)
	case <-time.After(3 * time.Second):
		t.Fatal("valid reverse request after reconnect never reached the handler")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		found := false
		for _, f := range fakeTunnelSent(valid) {
			if f.GetRequestId() == "rev-2" && f.GetEos() != nil {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reverse handler never finished the response")
		}
		time.Sleep(time.Millisecond)
	}
}

type sizedFileCopyInvoker struct {
	got atomic.Int64
}

func (s *sizedFileCopyInvoker) Invoke(_ context.Context, _, service string, in []byte) (transport.Result, error) {
	if service != "qubesair.FileCopy" {
		return transport.Result{}, nil
	}
	s.got.Store(int64(len(in)))
	return transport.Result{Stdout: bytes.Repeat([]byte{'y'}, 16<<20)}, nil
}

func TestClientServerCarries16MiBOverMTLS(t *testing.T) {
	inv := &sizedFileCopyInvoker{}
	ca, caKey := mkCA(t)
	addr := startInvokerServer(t, mkServerTLS(t, ca, caKey), inv)
	cli := NewClient(testClientConfig(addr, mkClientTLS(t, ca, caKey)), nil)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = cli.Start(runCtx) }()
	_, err := callWhenReady(t, cli, "remote-test", "qubesair.Ping", nil)
	require.NoError(t, err)

	ctx, callCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer callCancel()
	out, err := cli.Call(ctx, "remote-test", "qubesair.FileCopy", bytes.Repeat([]byte{'z'}, 16<<20))
	require.NoError(t, err)
	assert.Equal(t, int64(16<<20), inv.got.Load())
	assert.Len(t, out, 16<<20)
}

func TestReverseCallBufferRejectsConcurrentOverLimit(t *testing.T) {
	b := newReverseCallBuffer(tunnelLimits{maxConcurrentCalls: 1})
	require.NoError(t, b.open("first", "qubesair.GetCredential"))
	rc, ok := b.take("first")
	require.True(t, ok)
	require.Equal(t, "qubesair.GetCredential", rc.service)
	require.NoError(t, b.begin("first"))
	require.ErrorIs(t, b.begin("second"), errTooManyConcurrentCalls)
	b.finish("first")
	require.NoError(t, b.begin("second"))
	b.finish("second")
	assert.Empty(t, b.active)
}

func TestReverseCallBufferDuplicateActiveID(t *testing.T) {
	b := newReverseCallBuffer(tunnelLimits{})
	require.NoError(t, b.begin("active"))
	require.ErrorIs(t, b.open("active", "qubesair.GetCredential"), errDuplicateRequestID)
}
