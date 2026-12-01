package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

const tcpBackendDialTimeout = 10 * time.Second
const tcpKeepAlivePeriod = 2 * time.Minute
const tcpMaxActiveConnections = 128

var tcpDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, address)
}

// serveTCP accepts connections on ln and forwards them to target via bidirectional io.Copy.
func serveTCP(ctx context.Context, ln net.Listener, target, name string) {
	sem := make(chan struct{}, tcpMaxActiveConnections)
	var handlers sync.WaitGroup
	defer handlers.Wait()

	stopListenerCloser := make(chan struct{})
	listenerCloserDone := make(chan struct{})
	go func() {
		defer close(listenerCloserDone)
		select {
		case <-ctx.Done():
			_ = ln.Close()
		case <-stopListenerCloser:
		}
	}()
	defer func() {
		close(stopListenerCloser)
		<-listenerCloserDone
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if isClosedListenerError(err) || ctx.Err() != nil {
				return
			}
			slog.Error("tcp accept error", "name", name, "error", err)
			continue
		}
		select {
		case sem <- struct{}{}:
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				defer func() { <-sem }()
				defer recoverConnPanic("tcp", name, func() { _ = conn.Close() })
				handleTCPConn(ctx, conn, target, name)
			}()
		default:
			slog.Warn("tcp connection limit exceeded; closing accepted connection", "name", name, "limit", tcpMaxActiveConnections)
			_, finish := tcpAccessBegin(ctx, conn, name, "limits")
			_ = conn.Close()
			finish()
		}
	}
}

func handleTCPConn(ctx context.Context, clientConn net.Conn, target, name string) {
	enableTCPKeepAlive(clientConn)
	dial := tcpDialContext
	attest := func(context.Context) {}
	if opts, _ := ctx.Value(tcpAccessKey{}).(*tcpAccessOptions); opts != nil && opts.policy != nil {
		// The admission point: blocks and the deny list decide and the
		// connection is registered before the backend is dialed; revoking
		// it cancels ctx, which closes both ends below.
		entry := &trackedConn{service: name, port: opts.port, identify: whoisIdentify(opts.provide, remoteAddrString(clientConn))}
		admitted, done, d := opts.policy.admit(ctx, entry)
		if d.Reason != "" {
			_, finish := tcpAccessBegin(ctx, clientConn, name, d.Reason)
			_ = clientConn.Close()
			finish()
			return
		}
		defer done()
		ctx = admitted
		dial = opts.policy.guardDial(tcpDialContext)
		attest = func(ctx context.Context) {
			opts.policy.attestFromResolver(ctx, opts.identity, remoteAddrString(clientConn))
		}
	}
	clientConn, finish := tcpAccessBegin(ctx, clientConn, name, "")
	defer finish()
	defer clientConn.Close()

	dialCtx, cancel := context.WithTimeout(ctx, tcpBackendDialTimeout)
	defer cancel()

	backendConn, err := dial(dialCtx, "tcp", target)
	if err != nil {
		slog.Error("tcp dial backend", "name", name, "target", target, "error", err)
		return
	}
	defer backendConn.Close()
	enableTCPKeepAlive(backendConn)

	// A panic on one direction closes both ends, which also ends the other.
	drop := func() {
		_ = clientConn.Close()
		_ = backendConn.Close()
	}
	done := make(chan struct{})
	go func() {
		defer recoverConnPanic("tcp", name, drop)
		select {
		case <-ctx.Done():
			_ = clientConn.Close()
			_ = backendConn.Close()
		case <-done:
		}
	}()
	defer close(done)

	var wg sync.WaitGroup
	wg.Add(2)

	// client → backend
	go func() {
		defer wg.Done()
		defer recoverConnPanic("tcp", name, drop)
		_, _ = io.Copy(backendConn, clientConn)
		// Signal backend that client is done writing
		if halfCloser, ok := backendConn.(interface{ CloseWrite() error }); ok {
			_ = halfCloser.CloseWrite()
		}
	}()

	// backend → client
	go func() {
		defer wg.Done()
		defer recoverConnPanic("tcp", name, drop)
		_, _ = io.Copy(clientConn, backendConn)
		// Signal client that backend is done writing
		if halfCloser, ok := clientConn.(interface{ CloseWrite() error }); ok {
			_ = halfCloser.CloseWrite()
		}
	}()

	// Off the dial path and off this goroutine: the bytes already flow
	// while it resolves, and the connection ending cancels it.
	attestCtx, stopAttest := context.WithCancel(ctx)
	attested := make(chan struct{})
	go func() { defer close(attested); attest(attestCtx) }()
	wg.Wait()
	stopAttest()
	<-attested
}

func enableTCPKeepAlive(conn net.Conn) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tc.SetKeepAlive(true)
	_ = tc.SetKeepAlivePeriod(tcpKeepAlivePeriod)
}
