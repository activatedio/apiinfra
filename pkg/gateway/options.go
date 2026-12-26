package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	stdlog "log"
	"net/http"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/zerolog/log"
	"go.uber.org/fx"
	"google.golang.org/grpc"
)

// Options are for a service that needs more of the gateway listener than
// ServerConfig says. A consumer provides one *Options via fx.Provide or
// fx.Supply; without one, and for every field left at its zero value, the
// listener behaves as it does by default. ProvideGrpcServer takes none.
type Options struct {
	// TLSConfig is what the public listener serves with, in place of the
	// files that ServerConfig names, which are read once. Use it for a
	// certificate that is read again when it changes (GetCertificate) or
	// for other versions and key exchanges. Setting it turns TLS on
	// whatever ServerConfig.TLS says. It is cloned.
	//
	// Client certificates are then this config's own business. If the
	// mTLS mode asks for them and ClientAuth is not
	// RequireAndVerifyClientCert, the listener panics at start.
	TLSConfig *tls.Config

	// ServeMuxOptions are applied to the gateway's mux after the
	// package's own, so a marshaler for "*" given here replaces the
	// default one.
	ServeMuxOptions []runtime.ServeMuxOption

	// GRPCServerOptions are applied to the gRPC server. Interceptors
	// belong in Params: those given here run after them.
	GRPCServerOptions []grpc.ServerOption

	// JSONMiddleware wraps only what is not gRPC, inside HTTPMiddleware,
	// which wraps both. A middleware here may replace the ResponseWriter;
	// one in HTTPMiddleware must keep http.Flusher, or gRPC calls fail.
	// First is outermost.
	JSONMiddleware []func(http.Handler) http.Handler

	// ReadHeaderTimeout is 30 seconds unless set. The others are those of
	// http.Server, whose zero value is no limit, and for MaxHeaderBytes
	// http.DefaultMaxHeaderBytes. All of them hold for gRPC calls on the
	// public port too.
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	MaxHeaderBytes    int

	// ErrorLog is the public HTTP server's.
	ErrorLog *stdlog.Logger

	// StopTimeout lets running calls finish on Stop: the public listener
	// takes no new ones and waits for those that run, then the gRPC
	// server does, and the gateway's own connection closes last. What
	// still runs after StopTimeout is cut, and Stop returns an error.
	//
	// Without it the callers of running calls get an error: the gateway's
	// connection closes first, and gRPC calls on the public port are cut
	// next. A service whose calls should survive a rolling update wants
	// this set.
	//
	// With it, a listener without TLS takes HTTP/2 by prior knowledge
	// only, as gRPC clients speak it, and no longer by an HTTP/1.1
	// Upgrade: a connection taken over that way can't be waited for.
	StopTimeout time.Duration

	// ShutdownOnExit stops the app with exit code 1 when a listener ends
	// by itself. Without it that is only logged, and the process stays up
	// without serving.
	ShutdownOnExit bool
}

// verifiesClients says whether the mTLS mode asks for client certificates,
// and panics if a TLSConfig is set that does not.
func (o *Options) verifiesClients(mode MTLSMode, cfg *ServerConfig) bool {
	if o.TLSConfig == nil {
		return resolveMTLS(mode, cfg)
	}
	want := mode == MTLSAlways || mode == MTLSFromConfig && cfg.MTLS
	verifies := o.TLSConfig.ClientAuth == tls.RequireAndVerifyClientCert
	if want && !verifies {
		panic("gateway: mTLS requires Options.TLSConfig.ClientAuth to be RequireAndVerifyClientCert")
	}
	return verifies
}

// httpServer is the public listener's server, without its handler and TLS.
func (o *Options) httpServer() *http.Server {
	srv := &http.Server{
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       o.ReadTimeout,
		WriteTimeout:      o.WriteTimeout,
		IdleTimeout:       o.IdleTimeout,
		MaxHeaderBytes:    o.MaxHeaderBytes,
		ErrorLog:          o.ErrorLog,
	}
	if o.ReadHeaderTimeout != 0 {
		srv.ReadHeaderTimeout = o.ReadHeaderTimeout
	}
	return srv
}

// ended logs that a listener ended, and stops the app if it should.
func (o *Options) ended(what string, err error, app fx.Shutdowner) {
	if err == nil || errors.Is(err, http.ErrServerClosed) || errors.Is(err, grpc.ErrServerStopped) {
		return
	}
	log.Error().Err(err).Msg(what + " exited")
	if !o.ShutdownOnExit {
		return
	}
	if err := app.Shutdown(fx.ExitCode(1)); err != nil {
		log.Error().Err(err).Msg("the app could not be stopped")
	}
}

// stop ends both servers and the gateway's connection.
func (o *Options) stop(ctx context.Context, public *http.Server, calls *grpc.Server, closeGateway func()) error {
	if o.StopTimeout == 0 {
		closeGateway()
		calls.GracefulStop()
		return nil
	}
	defer closeGateway()
	ctx, cancel := context.WithTimeout(ctx, o.StopTimeout)
	defer cancel()
	if err := public.Shutdown(ctx); err != nil {
		err = errors.Join(err, public.Close())
		calls.Stop()
		return err
	}
	// A call can run on after its caller left, so the gRPC server is
	// waited for as well.
	done := make(chan struct{})
	go func() {
		defer close(done)
		calls.GracefulStop()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
