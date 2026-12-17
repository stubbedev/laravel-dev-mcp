package app

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/internal/serve"
)

// The endpoint HTTP serves on unless told otherwise.
const (
	DefaultHTTPAddr = serve.DefaultHost + ":8765"
	DefaultHTTPPath = "/mcp"
)

const (
	sessionTTL = 30 * time.Minute

	// readHeaderTimeout bounds slow-loris clients; shutdownTimeout is how long
	// in-flight requests get to drain on SIGINT/SIGTERM.
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 5 * time.Second
)

// authMiddleware enforces the bearer token want (LARAVELD_TOKEN) when
// configured. When no token is set it is a no-op, preserving the zero-config
// local flow.
func authMiddleware(want string, next http.Handler) http.Handler {
	if want == "" {
		return next
	}

	return http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		got := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		if got == "" {
			got = req.Header.Get("X-Mcp-Token")
		}

		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writer.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(writer, "unauthorized", http.StatusUnauthorized)

			return
		}

		next.ServeHTTP(writer, req)
	})
}

// HTTP serves MCP over Streamable HTTP on Addr (host:port) at the endpoint
// Path, which starts with a slash. Listening is told the endpoint's URL once
// the server accepts connections.
type HTTP struct {
	Addr      string
	Path      string
	Listening func(url string)
}

// serve runs the MCP server over the SDK's Streamable HTTP transport on a
// single endpoint, with idle-session reaping and, when LARAVELD_TOKEN is set,
// bearer auth. The handler exposes request headers to tool handlers
// (header-pinned roots). Shuts down when ctx is cancelled.
func (h HTTP) serve(ctx context.Context, tools toolServer) error {
	// A fresh server per session: the SDK calls this factory only for new
	// sessions.
	getServer := func(*http.Request) *mcp.Server { return tools.newServer() }

	// The SDK defaults are what we want for everything but the session TTL.
	streamOpts := new(mcp.StreamableHTTPOptions)
	streamOpts.SessionTimeout = sessionTTL

	handler := mcp.NewStreamableHTTPHandler(getServer, streamOpts)

	mux := http.NewServeMux()
	mux.Handle(h.Path, authMiddleware(tools.env.cfg.AuthToken, handler))
	mux.HandleFunc("/healthz", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{"status":"ok"}`))
	})

	// net/http defaults for everything else; only the header timeout differs.
	httpSrv := new(http.Server)
	httpSrv.Handler = mux
	httpSrv.ReadHeaderTimeout = readHeaderTimeout

	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", h.Addr)
	if err != nil {
		return fmt.Errorf("serve MCP over HTTP: %w", err)
	}

	go func() {
		<-ctx.Done()
		// ctx is already done here; WithoutCancel keeps its values but gives
		// Shutdown its own deadline to drain in-flight requests.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()

		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	h.Listening(serve.HTTPScheme + listener.Addr().String() + h.Path)

	err = httpSrv.Serve(listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve MCP over HTTP on %s: %w", h.Addr, err)
	}

	return nil
}
