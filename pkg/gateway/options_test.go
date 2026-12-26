package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	stdlog "log"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/activatedio/apiinfra/pkg/gateway"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// listener is a running ProvideServer and how to reach it.
type listener struct {
	app     *fx.App
	address string
	tls     bool
	// inside gets a value when a slow call has begun.
	inside chan bool
}

const slowCall = 400 * time.Millisecond

// listen starts one with options, which may be nil. Beside the package's own
// routes it has /slow, which goes through the gateway's connection to a gRPC
// call that takes slowCall, and a few that act on the HTTP server.
func listen(t *testing.T, options *gateway.Options) *listener {
	t.Helper()
	l := &listener{inside: make(chan bool, 1), tls: options != nil && options.TLSConfig != nil}
	slow := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if r, ok := req.(*healthpb.HealthCheckRequest); ok && r.GetService() == "slow" {
			l.inside <- true
			time.Sleep(slowCall)
		}
		return next(ctx, req)
	}
	routes := func(ctx context.Context, mux *runtime.ServeMux, target string, opts []grpc.DialOption) error {
		conn, err := grpc.NewClient(target, opts...)
		if err != nil {
			return err
		}
		context.AfterFunc(ctx, func() { _ = conn.Close() })
		for path, h := range map[string]runtime.HandlerFunc{
			"/slow": func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
				if _, err := healthpb.NewHealthClient(conn).Check(r.Context(), &healthpb.HealthCheckRequest{Service: "slow"}); err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
				}
			},
			"/sleep": func(w http.ResponseWriter, _ *http.Request, _ map[string]string) {
				time.Sleep(slowCall)
				_, _ = io.WriteString(w, "slept")
			},
			"/body": func(_ http.ResponseWriter, r *http.Request, _ map[string]string) { _, _ = io.Copy(io.Discard, r.Body) },
			"/twice": func(w http.ResponseWriter, _ *http.Request, _ map[string]string) {
				w.WriteHeader(http.StatusOK)
				w.WriteHeader(http.StatusOK) // the server logs this
			},
		} {
			if err := mux.HandlePath(http.MethodGet, path, h); err != nil {
				return err
			}
		}
		return nil
	}
	var rs *gateway.RunningServer
	opts := append(providers(&gateway.ServerConfig{Host: "localhost"}), fx.NopLogger, gateway.ProvideServer(), fx.Populate(&rs),
		fx.Decorate(func() gateway.Func { return routes }),
		fx.Provide(func() []grpc.UnaryServerInterceptor { return []grpc.UnaryServerInterceptor{slow} }))
	if options != nil {
		opts = append(opts, fx.Supply(options))
	}
	l.app = fx.New(opts...)
	require.NoError(t, l.app.Start(t.Context()))
	t.Cleanup(func() { _ = l.app.Stop(context.Background()) })
	l.address = fmt.Sprintf("localhost:%d", rs.Port)
	return l
}

func (l *listener) url(path string) string {
	if l.tls {
		return "https://" + l.address + path
	}
	return "http://" + l.address + path
}

// anyCertificate trusts whatever is served: these tests are not about trust.
var anyCertificate = &tls.Config{InsecureSkipVerify: true}

// get answers the status, or "error".
func (l *listener) get(t *testing.T, path string, header http.Header) (string, http.Header, string) {
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: anyCertificate, ForceAttemptHTTP2: true, DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, l.url(path), nil)
	require.NoError(t, err)
	req.Header = header
	res, err := c.Do(req)
	if err != nil {
		return "error", nil, ""
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	return res.Status, res.Header, string(raw)
}

// call answers the code of a gRPC call on the public port.
func (l *listener) call(ctx context.Context, t *testing.T, service string) string {
	creds := insecure.NewCredentials()
	if l.tls {
		creds = credentials.NewTLS(anyCertificate)
	}
	conn, err := grpc.NewClient(l.address, grpc.WithTransportCredentials(creds))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: service})
	return status.Code(err).String()
}

// closes says whether the server closes a connection on which said was sent,
// well before a second is over.
func (l *listener) closes(t *testing.T, said string, answers int) string {
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", l.address)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, said)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	r := bufio.NewReader(conn)
	for range answers {
		res, err := http.ReadResponse(r, nil)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
	for {
		if _, err = r.ReadByte(); err != nil {
			break
		}
	}
	if timeout, ok := err.(net.Error); ok && timeout.Timeout() { //nolint:errorlint // as conn returns it
		return "stays open"
	}
	return "closes"
}

func certificate(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	of := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, of, of, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// noFlusher is a ResponseWriter as a middleware often wraps it.
type noFlusher struct{ http.ResponseWriter }

// lines is a log's output, written to by the server's goroutines.
type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// Every field does what it says, and its zero value leaves the default. No
// Options, and empty ones, are the same.
func TestOptions(t *testing.T) {
	const short = 100 * time.Millisecond
	request := func(more string) string { return "GET /health HTTP/1.1\r\nHost: x\r\n" + more }
	errorLog := &lines{}
	for name, v := range map[string]struct {
		set       *gateway.Options
		act       func(t *testing.T, l *listener) string
		byDefault string
		want      string
	}{
		"TLSConfig": {
			set: &gateway.Options{TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate(t, "ours")}, MinVersion: tls.VersionTLS13}},
			act: func(t *testing.T, l *listener) string {
				d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}}}
				conn, err := d.DialContext(t.Context(), "tcp", l.address)
				if err != nil {
					return "no TLS"
				}
				defer func() { _ = conn.Close() }()
				st := conn.(*tls.Conn).ConnectionState()
				return st.PeerCertificates[0].Subject.CommonName + " " + st.NegotiatedProtocol
			},
			byDefault: "no TLS", want: "ours h2",
		},
		"ServeMuxOptions": {
			set: &gateway.Options{ServeMuxOptions: []runtime.ServeMuxOption{runtime.WithRoutingErrorHandler(
				func(_ context.Context, _ *runtime.ServeMux, _ runtime.Marshaler, w http.ResponseWriter, _ *http.Request, code int) {
					w.WriteHeader(code)
					_, _ = io.WriteString(w, "ours")
				})}},
			act: func(t *testing.T, l *listener) string {
				s, _, body := l.get(t, "/nothing", nil)
				return fmt.Sprint(s, " ours: ", body == "ours")
			},
			byDefault: "404 Not Found ours: false", want: "404 Not Found ours: true",
		},
		"GRPCServerOptions": {
			set:       &gateway.Options{GRPCServerOptions: []grpc.ServerOption{grpc.MaxRecvMsgSize(100)}},
			act:       func(t *testing.T, l *listener) string { return l.call(t.Context(), t, strings.Repeat("a", 200)) },
			byDefault: "OK", want: "ResourceExhausted",
		},
		"JSONMiddleware": {
			set: &gateway.Options{JSONMiddleware: []func(http.Handler) http.Handler{
				func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Add("X-Order", "first")
						next.ServeHTTP(noFlusher{w}, r)
					})
				},
				func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Add("X-Order", "second")
						next.ServeHTTP(w, r)
					})
				},
			}},
			act: func(t *testing.T, l *listener) string {
				_, h, _ := l.get(t, "/health", nil)
				return strings.Join(h.Values("X-Order"), ",") + " and gRPC " + l.call(t.Context(), t, "")
			},
			byDefault: " and gRPC OK", want: "first,second and gRPC OK",
		},
		"MaxHeaderBytes": {
			set: &gateway.Options{MaxHeaderBytes: 1 << 10},
			act: func(t *testing.T, l *listener) string {
				s, _, _ := l.get(t, "/health", http.Header{"X-Long": {strings.Repeat("a", 10<<10)}})
				return s
			},
			byDefault: "200 OK", want: "431 Request Header Fields Too Large",
		},
		"ReadHeaderTimeout": {
			set:       &gateway.Options{ReadHeaderTimeout: short},
			act:       func(t *testing.T, l *listener) string { return l.closes(t, request(""), 0) },
			byDefault: "stays open", want: "closes",
		},
		"ReadTimeout": {
			set: &gateway.Options{ReadTimeout: short},
			act: func(t *testing.T, l *listener) string {
				return l.closes(t, "GET /body HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\nab", 0)
			},
			byDefault: "stays open", want: "closes",
		},
		"WriteTimeout": {
			set:       &gateway.Options{WriteTimeout: short},
			act:       func(t *testing.T, l *listener) string { s, _, _ := l.get(t, "/sleep", nil); return s },
			byDefault: "200 OK", want: "error",
		},
		"IdleTimeout": {
			set:       &gateway.Options{IdleTimeout: short},
			act:       func(t *testing.T, l *listener) string { return l.closes(t, request("\r\n"), 1) },
			byDefault: "stays open", want: "closes",
		},
		"ErrorLog": {
			set: &gateway.Options{ErrorLog: stdlog.New(errorLog, "", 0)},
			act: func(t *testing.T, l *listener) string {
				l.get(t, "/twice", nil)
				time.Sleep(short)
				return fmt.Sprint(strings.Contains(errorLog.String(), "superfluous"))
			},
			byDefault: "false", want: "true",
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, v.byDefault, v.act(t, listen(t, nil)), "without Options")
			require.Equal(t, v.byDefault, v.act(t, listen(t, &gateway.Options{})), "with empty ones")
			require.Equal(t, v.want, v.act(t, listen(t, v.set)))
		})
	}
}

// A certificate that changes is served from the next handshake on.
func TestOptions_CertificateChanges(t *testing.T) {
	first, second := certificate(t, "first"), certificate(t, "second")
	var now atomic.Pointer[tls.Certificate]
	now.Store(&first)
	l := listen(t, &gateway.Options{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return now.Load(), nil }}})
	served := func() string {
		conn, err := (&tls.Dialer{Config: anyCertificate}).DialContext(t.Context(), "tcp", l.address)
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		return conn.(*tls.Conn).ConnectionState().PeerCertificates[0].Subject.CommonName
	}
	require.Equal(t, "first", served())
	now.Store(&second)
	require.Equal(t, "second", served())
}

// What becomes of a call that runs when the app stops.
func TestOptions_StopTimeout(t *testing.T) {
	encrypted := func() *tls.Config {
		return &tls.Config{Certificates: []tls.Certificate{certificate(t, "x")}, MinVersion: tls.VersionTLS12}
	}
	asJSON := func(t *testing.T, l *listener) string { s, _, _ := l.get(t, "/slow", nil); return s }
	asGRPC := func(t *testing.T, l *listener) string { return l.call(t.Context(), t, "slow") }
	is := func(want string) func(*testing.T, string, error) {
		return func(t *testing.T, got string, stop error) {
			require.NoError(t, stop)
			require.Equal(t, want, got)
		}
	}
	isNot := func(not string) func(*testing.T, string, error) {
		return func(t *testing.T, got string, stop error) {
			require.NoError(t, stop)
			require.NotEqual(t, not, got)
		}
	}
	tooLong := func(t *testing.T, got string, stop error) {
		require.ErrorIs(t, stop, context.DeadlineExceeded)
		require.NotContains(t, got, "OK")
	}
	for name, v := range map[string]struct {
		options gateway.Options
		act     func(t *testing.T, l *listener) string
		assert  func(t *testing.T, got string, stop error)
	}{
		"JSON":                   {gateway.Options{StopTimeout: 10 * time.Second}, asJSON, is("200 OK")},
		"gRPC":                   {gateway.Options{StopTimeout: 10 * time.Second}, asGRPC, is("OK")},
		"JSON over TLS":          {gateway.Options{StopTimeout: 10 * time.Second, TLSConfig: encrypted()}, asJSON, is("200 OK")},
		"gRPC over TLS":          {gateway.Options{StopTimeout: 10 * time.Second, TLSConfig: encrypted()}, asGRPC, is("OK")},
		"JSON that takes longer": {gateway.Options{StopTimeout: slowCall / 4}, asJSON, tooLong},
		"gRPC that takes longer": {gateway.Options{StopTimeout: slowCall / 4}, asGRPC, tooLong},
		"JSON by default":        {gateway.Options{}, asJSON, isNot("200 OK")},
		"gRPC by default":        {gateway.Options{}, asGRPC, isNot("OK")},
	} {
		t.Run(name, func(t *testing.T) {
			l := listen(t, &v.options)
			got := make(chan string, 1)
			go func() { got <- v.act(t, l) }()
			<-l.inside
			stop := l.app.Stop(t.Context())
			v.assert(t, <-got, stop)
		})
	}
}

// A call whose caller left still runs to its end before Stop returns.
func TestOptions_StopWaitsForCallsWithoutCaller(t *testing.T) {
	l := listen(t, &gateway.Options{StopTimeout: 10 * time.Second})
	ctx, leave := context.WithCancel(t.Context())
	left := make(chan string, 1)
	go func() { left <- l.call(ctx, t, "slow") }() //nolint:testifylint // it asserts nothing about the call
	<-l.inside
	began := time.Now()
	leave()
	require.Equal(t, "Canceled", <-left)
	require.NoError(t, l.app.Stop(t.Context()))
	require.GreaterOrEqual(t, time.Since(began), slowCall*3/4)
}

// A listener that ends by itself: here one that has no certificate to serve.
func TestOptions_ShutdownOnExit(t *testing.T) {
	for name, v := range map[string]struct {
		stops  bool
		assert func(t *testing.T, ended <-chan fx.ShutdownSignal)
	}{
		"by default": {false, func(t *testing.T, ended <-chan fx.ShutdownSignal) {
			select {
			case <-ended:
				t.Fatal("the app ended")
			case <-time.After(300 * time.Millisecond):
			}
		}},
		"set": {true, func(t *testing.T, ended <-chan fx.ShutdownSignal) {
			select {
			case s := <-ended:
				require.Equal(t, 1, s.ExitCode)
			case <-time.After(5 * time.Second):
				t.Fatal("the app did not end")
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			l := listen(t, &gateway.Options{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}, ShutdownOnExit: v.stops})
			v.assert(t, l.app.Wait())
		})
	}
}
