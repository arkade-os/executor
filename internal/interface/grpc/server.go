package grpc

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"slices"
	"time"

	executorv1 "github.com/arkade-os/executor/api-spec/protobuf/gen/executor/v1"
	"github.com/arkade-os/executor/internal/core/application/health"
	"github.com/arkade-os/executor/internal/interface/grpc/handlers"
	"github.com/meshapi/grpc-api-gateway/gateway"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const maxRequestBodySize = 1 << 20

//go:embed web/index.html
var index []byte

type Server struct {
	public, admin *port
}

type port struct {
	listener net.Listener
	http     *http.Server
	grpc     *grpc.Server
	conn     *grpc.ClientConn
}

type Options struct {
	PublicPort, AdminPort int
	PublicRateLimit       int
	PublicRegistry        bool // the public port registers artifacts and templates too
	Status                StatusSource
	Health                handlers.Health
}

func Listen(
	ctx context.Context, opts Options, executor *handlers.Executor, admin *handlers.Admin,
) (*Server, error) {
	publicServices := func(s *grpc.Server, mux *gateway.ServeMux, conn *grpc.ClientConn) {
		executorv1.RegisterExecutorServiceServer(s, executor)
		executorv1.RegisterExecutorServiceHandler(ctx, mux, conn)
	}
	adminServices := func(s *grpc.Server, mux *gateway.ServeMux, conn *grpc.ClientConn) {
		publicServices(s, mux, conn)
		executorv1.RegisterAdminServiceServer(s, admin)
		executorv1.RegisterAdminServiceHandler(ctx, mux, conn)
	}
	publicInterceptors := []grpc.UnaryServerInterceptor{logUnary}
	if !opts.PublicRegistry {
		publicInterceptors = append(publicInterceptors, adminOnly(
			executorv1.ExecutorService_RegisterArtifact_FullMethodName,
			executorv1.ExecutorService_RegisterTemplate_FullMethodName,
		))
	}
	publicSrv, err := listen(opts.PublicPort, publicServices, publicInterceptors...)
	if err != nil {
		return nil, err
	}
	publicSrv.http.Handler = allowAnyOrigin(publicSrv.http.Handler)
	if opts.PublicRateLimit > 0 {
		publicSrv.http.Handler = newRateLimiter(
			opts.PublicRateLimit,
		).middleware(publicSrv.http.Handler)
	}
	adminSrv, err := listen(opts.AdminPort, adminServices, logUnary)
	if err != nil {
		publicSrv.close()
		return nil, err
	}
	adminSrv.http.Handler = adminPages(opts.Status, opts.Health, adminSrv.http.Handler)
	return &Server{public: publicSrv, admin: adminSrv}, nil
}

func (s *Server) PublicAddr() string { return s.public.listener.Addr().String() }
func (s *Server) AdminAddr() string  { return s.admin.listener.Addr().String() }

func (s *Server) Serve() error {
	errs := make(chan error, 2)
	for _, p := range []*port{s.public, s.admin} {
		go func() { errs <- p.http.Serve(p.listener) }()
	}
	log.Infof("listening on %s, admin on %s", s.PublicAddr(), s.AdminAddr())
	if err := <-errs; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) Stop() {
	s.public.close()
	s.admin.close()
}

func (p *port) close() {
	p.grpc.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.http.Shutdown(ctx); err != nil {
		log.WithError(err).Warn("shutdown server")
	}
	_ = p.conn.Close()
}

func listen(
	portNumber int, register func(*grpc.Server, *gateway.ServeMux, *grpc.ClientConn),
	interceptors ...grpc.UnaryServerInterceptor,
) (*port, error) {
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", portNumber))
	if err != nil {
		return nil, err
	}
	grpcServer := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxRequestBodySize), grpc.ChainUnaryInterceptor(interceptors...),
	)

	// the gateway reaches grpc through the same port
	_, boundPort, _ := net.SplitHostPort(listener.Addr().String())
	conn, err := grpc.NewClient(
		"127.0.0.1:"+boundPort, grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	gatewayMux := gateway.NewServeMux(gateway.WithErrorHandler(restError))
	register(grpcServer, gatewayMux, conn)

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &port{
		listener: listener,
		grpc:     grpcServer,
		conn:     conn,
		http: &http.Server{
			Handler:           route(grpcServer, gatewayMux),
			Protocols:         protocols,
			ReadHeaderTimeout: 10 * time.Second,
			// without ReadTimeout, h2c connections die after ReadHeaderTimeout
			ReadTimeout: 30 * time.Second,
			IdleTimeout: 2 * time.Minute,
		},
	}, nil
}

func route(grpcServer *grpc.Server, gatewayMux http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			return
		}
		if isRest(r) {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
			gatewayMux.ServeHTTP(w, r)
			return
		}
		grpcServer.ServeHTTP(w, r)
	})
}

func adminPages(status StatusSource, checks handlers.Health, api http.Handler) http.Handler {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collector{status: status, health: checks})
	serveIndex := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().
			Set("Content-Security-Policy", "default-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		_, _ = w.Write(index)
	}
	serveHealth := func(w http.ResponseWriter, r *http.Request) {
		entries := checks.Check(r.Context())
		body := struct {
			Healthy bool              `json:"healthy"`
			Checks  map[string]string `json:"checks"`
		}{Healthy: health.Healthy(entries), Checks: map[string]string{}}
		for _, e := range entries {
			body.Checks[e.Name] = "ok"
			if e.Err != nil {
				body.Checks[e.Name] = e.Err.Error()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if !body.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(body)
	}
	pages := map[string]http.Handler{
		"/":        http.HandlerFunc(serveIndex),
		"/metrics": promhttp.HandlerFor(registry, promhttp.HandlerOpts{}),
		"/healthz": http.HandlerFunc(serveHealth),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if page, ok := pages[r.URL.Path]; ok && r.Method == http.MethodGet {
			page.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}

func adminOnly(methods ...string) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
	) (any, error) {
		if slices.Contains(methods, info.FullMethod) {
			return nil, status.Error(codes.PermissionDenied, "served on the admin port only")
		}
		return handler(ctx, req)
	}
}

func allowAnyOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, DELETE, OPTIONS")
		next.ServeHTTP(w, r)
	})
}

func isRest(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodDelete {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}

// restError answers FailedPrecondition with 412 where the gateway would send 400.
func restError(
	ctx context.Context, mux *gateway.ServeMux, m gateway.Marshaler, w http.ResponseWriter,
	r *http.Request, err error,
) {
	if status.Code(err) == codes.FailedPrecondition {
		err = gateway.HTTPStatusError{HTTPStatus: http.StatusPreconditionFailed, Err: err}
	}
	gateway.DefaultHTTPErrorHandler(ctx, mux, m, w, r, err)
}

func logUnary(
	ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	entry := log.WithFields(
		log.Fields{"method": info.FullMethod, "duration": time.Since(start).String()},
	)
	if err != nil {
		entry.WithError(err).Warn("grpc call failed")
	} else {
		entry.Debug("grpc call")
	}
	return resp, err
}
