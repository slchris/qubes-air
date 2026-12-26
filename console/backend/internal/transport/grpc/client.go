// client.go — LOCAL sys-relay side. Dials OUTBOUND to the remote Remote-Relay,
// keeps one long-lived bidi Tunnel, multiplexes qrexec calls by request_id,
// reconnects on drop. Implements transport.Transport.
//
// SECURITY: the transport only moves frames; authorization always lives in the
// two dom0s. A forward Call has already passed local dom0 policy A/B before it
// reaches here. A reverse (REMOTE_TO_LOCAL) request is routed to c.reverse,
// which hands it to the local dom0 (policy C: ask) — this file never decides
// authorization, it only carries frames.

package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/slchris/qubes-air/console/internal/transport"
	pb "github.com/slchris/qubes-air/console/internal/transport/relaypb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// ClientConfig configures the outbound relay client.
type ClientConfig struct {
	RemoteEndpoint string        // host:port of the remote Remote-Relay
	RelayName      string        // local relay identity (sys-relay-<zone>)
	RemoteName     string        // target remote_name (RemoteVM attr)
	KeepAlive      time.Duration // heartbeat interval
	ReconnectMin   time.Duration // backoff floor
	ReconnectMax   time.Duration // backoff ceiling
	TLS            *tls.Config   // mTLS: client cert (from vault), CA, server verify
	// TLSProvider, if set, is called on EACH (re)connect to obtain the current
	// mTLS config. This is how certificate ROTATION takes effect without a
	// restart: after vault rotates the relay cert, the next reconnect fetches the
	// new one. When nil, the static TLS above is used on every connect.
	TLSProvider func() (*tls.Config, error)
	// Dialer, if set, replaces the default TCP dial with a caller-supplied one.
	//
	// This is the hook for reaching a remote that has no route to it — GCP IAP
	// or AWS SSM forwarding open a per-connection tunnel to a private instance
	// with no inbound rule (see service/agentdial.go). Those are not addresses
	// anything can dial, so RemoteEndpoint stays a label and this does the work.
	//
	// Nil keeps gRPC's own dialing, byte for byte: the option below is only
	// applied when this is set, so the routed path is untouched by the seam.
	Dialer func(ctx context.Context, addr string) (net.Conn, error)
}

// withDefaults returns a copy of cfg with sane defaults filled in.
func (cfg ClientConfig) withDefaults() ClientConfig {
	if cfg.KeepAlive <= 0 {
		cfg.KeepAlive = 20 * time.Second
	}
	if cfg.ReconnectMin <= 0 {
		cfg.ReconnectMin = 500 * time.Millisecond
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = 30 * time.Second
	}
	return cfg
}

// Client is the local relay's outbound gRPC transport. It maintains one Tunnel
// and satisfies transport.Transport.
type Client struct {
	cfg     ClientConfig
	reverse transport.ReverseHandler // handles REMOTE_TO_LOCAL frames → local dom0 (policy C: ask)
	limits  tunnelLimits

	mu       sync.Mutex
	inflight map[string]*pendingCall        // request_id → waiter (forward calls we originated)
	streams  map[string]*pendingStream      // request_id → live stream (CallStream, e.g. GUI)
	stream   pb.RelayTransport_TunnelClient // the live bidi stream (nil when disconnected)
	sendMu   sync.Mutex                     // serializes Send: gRPC streams forbid concurrent Send
}

// pendingCall accumulates a forward call's response until EOS/error.
type pendingCall struct {
	buf    []byte
	stderr []byte
	done   chan callResult
}

// pendingStream carries a streaming (unbuffered) forward call's response chunks
// as they arrive, rather than accumulating them. recv is closed on EOS or error;
// err (set before the close) distinguishes a clean end from a failure. Used by
// CallStream to proxy a raw TCP stream (GUI/VNC) over the Tunnel.
type pendingStream struct {
	recv chan []byte
	err  error
}

type callResult struct {
	out      []byte
	stderr   []byte
	exitCode int
	err      error
}

// compile-time checks: *Client satisfies transport.Transport and can stream.
var (
	_ transport.Transport       = (*Client)(nil)
	_ transport.StreamTransport = (*Client)(nil)
)

// ErrNotConnected means no request was dispatched and no stream input was read.
// Callers may retry only this pre-dispatch error when waiting for a tunnel.
var ErrNotConnected = errors.New("transport/grpc: tunnel not connected")

// ErrDisconnected means an accepted call lost its tunnel. Its remote outcome
// may be unknown: retrying could repeat a side effect or corrupt a byte stream.
var ErrDisconnected = errors.New("transport/grpc: dispatched call lost its tunnel")

// NewClient builds the client. reverse routes reverse calls to the local dom0;
// it must never decide authorization itself.
func NewClient(cfg ClientConfig, reverse transport.ReverseHandler) *Client {
	return &Client{
		cfg:      cfg.withDefaults(),
		reverse:  reverse,
		limits:   defaultTunnelLimits(),
		inflight: make(map[string]*pendingCall),
		streams:  make(map[string]*pendingStream),
	}
}

func (c *Client) effectiveLimits() tunnelLimits {
	return c.limits.withDefaults()
}

// Start dials outbound and keeps the Tunnel alive (reconnect + keepalive) until
// ctx is canceled. Blocks; run it in its own goroutine. It returns ctx.Err()
// when the context is canceled.
func (c *Client) Start(ctx context.Context) error {
	backoff := c.cfg.ReconnectMin
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		err := c.runOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// runOnce returned due to a connection error; back off and redial.
		_ = err // connection errors are transient; loop and reconnect.

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(jitter(backoff)):
		}
		backoff *= 2
		if backoff > c.cfg.ReconnectMax {
			backoff = c.cfg.ReconnectMax
		}
	}
}

// runOnce dials, opens the Tunnel, sends the handshake, and pumps frames until
// the connection drops or ctx is canceled. It always tears down inflight calls
// before returning so no caller is left hanging.
// resolveTLS returns the mTLS config for a connection attempt: the TLSProvider
// (fresh, for rotation) if set, else the static TLS. mTLS is mandatory — a nil
// result is an error rather than an insecure dial.
func (c *Client) resolveTLS() (*tls.Config, error) {
	if c.cfg.TLSProvider != nil {
		t, err := c.cfg.TLSProvider()
		if err != nil {
			return nil, err
		}
		if t == nil {
			return nil, errors.New("transport/grpc: TLSProvider returned nil config")
		}
		return t, nil
	}
	if c.cfg.TLS == nil {
		return nil, errors.New("transport/grpc: nil TLS config (mTLS required)")
	}
	return c.cfg.TLS, nil
}

func (c *Client) runOnce(ctx context.Context) (runErr error) {
	// Resolve mTLS for THIS connection. With a TLSProvider, each reconnect picks
	// up the current cert — this is how rotation takes effect without a restart.
	tlsCfg, err := c.resolveTLS()
	if err != nil {
		return fmt.Errorf("resolve mTLS: %w", err)
	}
	creds := credentials.NewTLS(tlsCfg)
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(tunnelMaxMessageBytes)),
	}
	if c.cfg.Dialer != nil {
		opts = append(opts, grpc.WithContextDialer(c.cfg.Dialer))
	}
	conn, err := grpc.NewClient(c.cfg.RemoteEndpoint, opts...)
	if err != nil {
		return fmt.Errorf("dial %s: %w", c.cfg.RemoteEndpoint, err)
	}
	defer conn.Close()

	// Scope the stream to a child context so we can cancel recv/keepalive on exit.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := pb.NewRelayTransportClient(conn).Tunnel(streamCtx)
	if err != nil {
		return fmt.Errorf("open tunnel: %w", err)
	}

	// Send the handshake before allowing a call to write its first header.
	if err := c.sendOn(stream, handshakeFrame(c.cfg.RelayName, c.cfg.RemoteName)); err != nil {
		return fmt.Errorf("send handshake: %w", err)
	}
	c.setStream(stream)
	defer func() { c.clearStream(runErr) }()

	// Keepalive ticker runs alongside recvLoop; both stop when streamCtx is done.
	go c.keepAliveLoop(streamCtx)

	// recvLoop blocks until the stream errors (drop) or ctx cancels.
	return c.recvLoop(streamCtx, stream)
}

func (c *Client) keepAliveLoop(ctx context.Context) {
	t := time.NewTicker(c.cfg.KeepAlive)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.send(keepAliveFrame(time.Now().UnixMilli())); err != nil {
				return // stream is dead; recvLoop will observe it too.
			}
		}
	}
}

// Call implements transport.Transport: send a forward (LOCAL_TO_REMOTE) qrexec
// call over the Tunnel and wait for the response. The call has ALREADY passed
// local dom0 policy before reaching here.
func (c *Client) Call(ctx context.Context, target, service string, in []byte) ([]byte, error) {
	res, err := c.call(ctx, target, service, in)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		// Preserve the caller-visible contract (non-zero exit is an error) while
		// still surfacing stdout, which the old text-trailer protocol could not.
		return res.Stdout, fmt.Errorf("remote service %q exited %d: %s",
			service, res.ExitCode, strings.TrimSpace(string(res.Stderr)))
	}
	return res.Stdout, nil
}

// CallResult is Call with the outcome kept structured: stdout, stderr and the
// service's exit code travel separately, so a caller can act on the exit code
// instead of parsing output. It satisfies transport.ResultTransport.
func (c *Client) CallResult(ctx context.Context, target, service string, in []byte) (transport.Result, error) {
	return c.call(ctx, target, service, in)
}

// call sends one forward request and waits for its structured result.
func (c *Client) call(ctx context.Context, target, service string, in []byte) (transport.Result, error) {
	if !transport.ValidName(target) || !transport.ValidName(service) {
		return transport.Result{}, transport.ErrInvalidName
	}

	reqID := uuid.NewString()
	pc := &pendingCall{done: make(chan callResult, 1)}

	c.mu.Lock()
	stream := c.stream
	if stream == nil {
		c.mu.Unlock()
		return transport.Result{}, ErrNotConnected
	}
	c.inflight[reqID] = pc
	c.mu.Unlock()

	// Always clean up our inflight entry when we leave.
	defer func() {
		c.mu.Lock()
		delete(c.inflight, reqID)
		c.mu.Unlock()
	}()

	var deadlineMs int64
	if dl, ok := ctx.Deadline(); ok {
		deadlineMs = dl.UnixMilli()
	}

	// Bind every frame to the tunnel on which this request was registered.
	if err := c.sendOn(stream, requestHeaderFrame(reqID, pb.Direction_LOCAL_TO_REMOTE, service, c.cfg.RelayName, target, deadlineMs)); err != nil {
		return transport.Result{}, fmt.Errorf("send header: %w", err)
	}
	if len(in) > 0 {
		if err := c.sendOn(stream, dataFrame(reqID, streamRequest, in)); err != nil {
			return transport.Result{}, fmt.Errorf("send body: %w", err)
		}
	}
	if err := c.sendOn(stream, eosFrame(reqID, streamRequest)); err != nil {
		return transport.Result{}, fmt.Errorf("send eos: %w", err)
	}

	select {
	case <-ctx.Done():
		return transport.Result{}, ctx.Err()
	case res := <-pc.done:
		if res.err != nil {
			return transport.Result{}, res.err
		}
		return transport.Result{Stdout: res.out, Stderr: res.stderr, ExitCode: res.exitCode}, nil
	}
}

// CallStream runs a bidirectional forward call: stdin is streamed to the remote
// as request chunks and response chunks are written to stdout as they arrive,
// unbuffered. This is what carries a raw TCP stream (GUI/VNC over the agent's
// mTLS) — the remote server side (qubesair.StreamTCP+<port>) proxies to a
// loopback port, so nothing is exposed on the remote's LAN. Like Call, the call
// has already passed local dom0 policy before reaching here.
func (c *Client) CallStream(ctx context.Context, target, service string, stdin io.Reader, stdout io.Writer) error {
	if !transport.ValidName(target) || !transport.ValidName(service) {
		return transport.ErrInvalidName
	}

	reqID := uuid.NewString()
	ps := &pendingStream{recv: make(chan []byte, 16)}

	c.mu.Lock()
	stream := c.stream
	if stream == nil {
		c.mu.Unlock()
		return ErrNotConnected
	}
	c.streams[reqID] = ps
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.streams, reqID)
		c.mu.Unlock()
	}()

	var deadlineMs int64
	if dl, ok := ctx.Deadline(); ok {
		deadlineMs = dl.UnixMilli()
	}
	if err := c.sendOn(stream, requestHeaderFrame(reqID, pb.Direction_LOCAL_TO_REMOTE, service, c.cfg.RelayName, target, deadlineMs)); err != nil {
		return fmt.Errorf("send header: %w", err)
	}

	// stdin → request data frames, EOS when it ends. A send error means the
	// tunnel died; the recv side observes that too and returns.
	pumpCtx, stopPump := context.WithCancel(ctx)
	defer stopPump()
	go c.sendStreamInput(pumpCtx, stream, reqID, stdin)

	// response chunks → stdout until EOS (recv closed) or ctx cancels.
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case chunk, ok := <-ps.recv:
			if !ok {
				return ps.err
			}
			if _, err := stdout.Write(chunk); err != nil {
				return err
			}
		}
	}
}

// sendStreamInput never follows a reconnect. The caller owns stdin and must
// close it to release a blocked Read after CallStream returns.
func (c *Client) sendStreamInput(ctx context.Context, stream pb.RelayTransport_TunnelClient, reqID string, stdin io.Reader) {
	buf := make([]byte, 32*1024)
	for ctx.Err() == nil {
		n, rerr := stdin.Read(buf)
		if ctx.Err() != nil {
			return
		}
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			if err := c.sendOn(stream, dataFrame(reqID, streamRequest, chunk)); err != nil {
				return
			}
		}
		if rerr != nil {
			_ = c.sendOn(stream, eosFrame(reqID, streamRequest))
			return
		}
	}
}

// recvLoop reads frames and dispatches by request_id: forward responses wake
// the inflight waiter; REMOTE_TO_LOCAL requests go to c.reverse (→ local dom0).
// It returns when the stream errors (drop) or ctx is canceled.
// A dispatch over frame types. Flat by nature; each arm is independent.
//
//nolint:gocyclo // frame-type dispatch; remove when each frame type goes to a named handler or gocyclo <= 15
func (c *Client) recvLoop(ctx context.Context, stream pb.RelayTransport_TunnelClient) error {
	// reverse accumulates inbound reverse-request bodies by request_id.
	reverse := newReverseCallBuffer(c.effectiveLimits())

	for {
		frame, err := stream.Recv()
		if err != nil {
			return err // connection dropped; Start will reconnect.
		}
		reqID := frame.GetRequestId()

		switch {
		case frame.GetHandshake() != nil:
			// Server ack; nothing to do.

		case frame.GetKeepAlive() != nil:
			// Heartbeat; liveness only.

		case frame.GetRequestHeader() != nil:
			hdr := frame.GetRequestHeader()
			if hdr.GetDirection() == pb.Direction_REMOTE_TO_LOCAL {
				// A reverse call originated remotely: start accumulating its body.
				c.handleReverseHeader(reverse, reqID, hdr)
			}
			// LOCAL_TO_REMOTE headers echoed back are unexpected on the client; ignore.

		case frame.GetData() != nil:
			d := frame.GetData()
			switch d.GetStreamId() {
			case streamResponse:
				// Response body for a forward call we originated.
				c.appendForward(reqID, d.GetPayload())
			case streamStderr:
				// Stderr for a forward call, kept separate from stdout.
				c.appendForwardStderr(reqID, d.GetPayload())
			case streamRequest:
				// Body of an inbound reverse request.
				if err := reverse.append(reqID, d.GetPayload()); err != nil {
					_ = c.send(errorFrame(reqID, reverseErrorCode(err), err.Error()))
				}
			}

		case frame.GetEos() != nil:
			eos := frame.GetEos()
			switch eos.GetStreamId() {
			case streamResponse:
				// Forward call complete; the EOS carries the command's exit code.
				c.completeForward(reqID, nil, int(eos.GetExitCode()))
			case streamRequest:
				// Inbound reverse request fully received → route to local dom0.
				c.startReverse(ctx, reverse, reqID)
			}

		case frame.GetError() != nil:
			ce := frame.GetError()
			// Error can terminate either a forward call or an in-progress reverse.
			reverse.drop(reqID)
			c.completeForward(reqID, fmt.Errorf("remote: %s: %s", ce.GetCode(), ce.GetMessage()), 0)
		}
	}
}

func (c *Client) handleReverseHeader(reverse *reverseCallBuffer, reqID string, hdr *pb.RequestHeader) {
	if c.hasActiveForward(reqID) {
		_ = c.send(errorFrame(reqID, codeInvalid, errDuplicateRequestID.Error()))
		return
	}
	if err := reverse.open(reqID, hdr.GetQrexecService()); err != nil {
		_ = c.send(errorFrame(reqID, reverseErrorCode(err), err.Error()))
	}
}

func (c *Client) startReverse(ctx context.Context, reverse *reverseCallBuffer, reqID string) {
	rc, ok := reverse.take(reqID)
	if !ok {
		return
	}
	if err := reverse.begin(reqID); err != nil {
		_ = c.send(errorFrame(reqID, codeResourceExhausted, err.Error()))
		return
	}
	go func(reqID string, rc *reverseCall) {
		defer reverse.finish(reqID)
		c.handleReverse(ctx, reqID, rc)
	}(reqID, rc)
}

func (c *Client) hasActiveForward(reqID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.inflight[reqID]; ok {
		return true
	}
	_, ok := c.streams[reqID]
	return ok
}

func reverseErrorCode(err error) string {
	if errors.Is(err, errDuplicateRequestID) {
		return codeInvalid
	}
	return codeResourceExhausted
}

// reverseCall accumulates an inbound reverse (remote → local) request.
type reverseCall struct {
	service string
	buf     []byte
}

// reverseCallBuffer bounds the reverse requests one tunnel may accumulate and
// execute at once, mirroring the server's forward-call limits.
type reverseCallBuffer struct {
	mu     sync.Mutex
	limits tunnelLimits
	calls  map[string]*reverseCall
	active map[string]struct{}
	bytes  int64
}

func newReverseCallBuffer(limits tunnelLimits) *reverseCallBuffer {
	return &reverseCallBuffer{
		limits: limits.withDefaults(),
		calls:  make(map[string]*reverseCall),
		active: make(map[string]struct{}),
	}
}

func (b *reverseCallBuffer) open(reqID, service string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.calls[reqID]; exists {
		return errDuplicateRequestID
	}
	if _, exists := b.active[reqID]; exists {
		return errDuplicateRequestID
	}
	if len(b.calls) >= b.limits.maxPendingRequests {
		return errTooManyPendingRequests
	}
	b.calls[reqID] = &reverseCall{service: service}
	return nil
}

func (b *reverseCallBuffer) append(reqID string, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	rc, ok := b.calls[reqID]
	if !ok {
		return nil
	}
	if int64(len(rc.buf))+int64(len(payload)) > b.limits.maxRequestBodyBytes {
		b.bytes -= int64(len(rc.buf))
		delete(b.calls, reqID)
		return errRequestBodyTooLarge
	}
	if b.bytes+int64(len(payload)) > b.limits.maxPendingBytes {
		b.bytes -= int64(len(rc.buf))
		delete(b.calls, reqID)
		return errPendingBytesExceeded
	}
	rc.buf = append(rc.buf, payload...)
	b.bytes += int64(len(payload))
	return nil
}

func (b *reverseCallBuffer) take(reqID string) (*reverseCall, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rc, ok := b.calls[reqID]
	if !ok {
		return nil, false
	}
	b.bytes -= int64(len(rc.buf))
	delete(b.calls, reqID)
	return rc, true
}

func (b *reverseCallBuffer) begin(reqID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.active) >= b.limits.maxConcurrentCalls {
		return errTooManyConcurrentCalls
	}
	b.active[reqID] = struct{}{}
	return nil
}

func (b *reverseCallBuffer) finish(reqID string) {
	b.mu.Lock()
	delete(b.active, reqID)
	b.mu.Unlock()
}

func (b *reverseCallBuffer) drop(reqID string) {
	b.mu.Lock()
	if rc, ok := b.calls[reqID]; ok {
		b.bytes -= int64(len(rc.buf))
		delete(b.calls, reqID)
	}
	b.mu.Unlock()
}

// handleReverse routes a completed inbound reverse request to the local dom0 via
// c.reverse (policy C: ask), then streams the result back on the same request_id.
// It NEVER decides authorization — c.reverse does that through dom0.
func (c *Client) handleReverse(ctx context.Context, reqID string, rc *reverseCall) {
	if c.reverse == nil {
		_ = c.send(errorFrame(reqID, codeInternal, "no reverse handler"))
		return
	}
	out, err := c.reverse(ctx, rc.service, rc.buf)
	if err != nil {
		_ = c.send(errorFrame(reqID, codeInternal, err.Error()))
		return
	}
	if len(out) > 0 {
		if err := c.send(dataFrame(reqID, streamResponse, out)); err != nil {
			return
		}
	}
	_ = c.send(eosFrame(reqID, streamResponse))
}

// appendForward delivers a response chunk: to a streaming call as it arrives, or
// buffered into a plain forward call. The stream send blocks under back-pressure,
// which is fine because relay-call gives each streaming call its own tunnel.
func (c *Client) appendForward(reqID string, payload []byte) {
	c.mu.Lock()
	ps := c.streams[reqID]
	pc := c.inflight[reqID]
	c.mu.Unlock()
	if ps != nil {
		ps.recv <- payload
		return
	}
	if pc != nil {
		c.mu.Lock()
		pc.buf = append(pc.buf, payload...)
		c.mu.Unlock()
	}
}

// appendForwardStderr buffers a forward call's stderr. Streaming calls
// (CallStream) have no structured result and drop it, as before.
func (c *Client) appendForwardStderr(reqID string, payload []byte) {
	c.mu.Lock()
	pc := c.inflight[reqID]
	if pc != nil {
		pc.stderr = append(pc.stderr, payload...)
	}
	c.mu.Unlock()
}

// completeForward delivers the final result (or error) to a forward-call waiter,
// or ends a streaming call by closing its recv channel (err set first).
func (c *Client) completeForward(reqID string, err error, exitCode int) {
	c.mu.Lock()
	ps := c.streams[reqID]
	pc := c.inflight[reqID]
	if ps != nil {
		delete(c.streams, reqID)
	}
	if pc != nil {
		delete(c.inflight, reqID)
	}
	c.mu.Unlock()
	if ps != nil {
		ps.err = err
		close(ps.recv)
		return
	}
	if pc == nil {
		return
	}
	if err != nil {
		pc.done <- callResult{err: err}
	} else {
		pc.done <- callResult{out: pc.buf, stderr: pc.stderr, exitCode: exitCode}
	}
}

// setStream publishes the live stream.
func (c *Client) setStream(stream pb.RelayTransport_TunnelClient) {
	c.mu.Lock()
	c.stream = stream
	c.mu.Unlock()
}

// clearStream drops the live stream and fails every inflight forward call so no
// caller hangs across a reconnect.
func (c *Client) clearStream(cause error) {
	c.mu.Lock()
	c.stream = nil
	pending := c.inflight
	c.inflight = make(map[string]*pendingCall)
	streams := c.streams
	c.streams = make(map[string]*pendingStream)
	c.mu.Unlock()
	// Do not wrap ErrNotConnected from a lower layer: these calls were already
	// accepted and therefore cannot promise that retrying is safe.
	err := fmt.Errorf("%w: %v", ErrDisconnected, cause)
	for _, pc := range pending {
		pc.done <- callResult{err: err}
	}
	for _, ps := range streams {
		ps.err = err
		close(ps.recv)
	}
}

// send serializes writes to the live stream (gRPC forbids concurrent Send).
func (c *Client) send(frame *pb.Frame) error {
	c.mu.Lock()
	stream := c.stream
	c.mu.Unlock()
	if stream == nil {
		return ErrNotConnected
	}
	return c.sendOn(stream, frame)
}

// sendOn serializes writes on the selected tunnel. A failed Send has an
// ambiguous remote outcome and must never surface the safe-to-retry sentinel.
func (c *Client) sendOn(stream pb.RelayTransport_TunnelClient, frame *pb.Frame) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if err := stream.Send(frame); err != nil {
		return fmt.Errorf("%w: %v", ErrDisconnected, err)
	}
	return nil
}

// jitter returns d ± up to 20% to avoid thundering-herd reconnects.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	delta := time.Duration(rand.Int63n(int64(d) / 5)) // #nosec G404 -- reconnect backoff jitter to avoid a thundering herd; unpredictability buys an attacker nothing and this value never leaves the retry timer //nolint:gosec // reconnect jitter, not security-sensitive; remove when the jitter uses crypto/rand or gosec stops flagging backoff jitter
	return d - (delta / 2) + delta
}
