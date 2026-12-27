package exchange

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

// DefaultAddress is where the controller listens for its runners. Port 8080 has
// only metrics.
const DefaultAddress = ":8443"

// Authenticator finds the command that a token belongs to.
type Authenticator interface {
	// Authenticate returns the command that holds the token. The error wraps
	// [engine.ErrRefused] when the token is not valid or no command holds it. After
	// any other error, the runner sends its request again. An error MUST NOT have
	// the token in it.
	Authenticate(ctx context.Context, token string) (engine.CommandRef, error)
}

// ServerOptions are what a [Server] needs.
type ServerOptions struct {
	Exchange      engine.Exchange
	Authenticator Authenticator
	// Certificate returns the certificate of the controller. The server calls it
	// for each connection, so a new certificate needs no restart.
	Certificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// Address is where the server listens. The default is DefaultAddress.
	Address string
	// Log gets each refusal and each error, with no secret value and no token.
	Log *slog.Logger
}

// Server is the endpoint that the runners talk to.
type Server struct {
	options ServerOptions
}

// NewServer returns a server that does not listen yet.
func NewServer(o ServerOptions) *Server {
	if o.Address == "" {
		o.Address = DefaultAddress
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Server{options: o}
}

// Start listens on the address of the server and calls [Server.Serve].
func (s *Server) Start(ctx context.Context) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.options.Address)
	if err != nil {
		return fmt.Errorf("listen for the runners: %w", err)
	}
	return s.Serve(ctx, listener)
}

// Serve answers requests until ctx ends. Then it answers the requests that it
// already has and returns, because a command whose input gets lost cannot run.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	server := &http.Server{
		Handler:           s.Handler(),
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: s.options.Certificate},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(s.options.Log.Handler(), slog.LevelDebug),
	}
	stopped := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		limit, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
		defer cancel()
		stopped <- server.Shutdown(limit)
	})
	defer stop()
	if err := server.ServeTLS(listener, "", ""); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve the runners: %w", err)
	}
	return <-stopped
}

// Handler returns the handler of the endpoint. The caller MUST serve it over TLS,
// because an answer can have secret values in it.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /runs/{run}/{step}/input", s.handle(s.input))
	mux.HandleFunc("POST /runs/{run}/{step}/outcome", s.handle(s.outcome))
	return mux
}

// problem is an error that the runner sees. The log gets the cause.
type problem struct {
	status  int
	message string
	cause   error
}

// handle finds the sender by its token, and compares it with the path before it
// reads the body.
func (s *Server) handle(answer func(http.ResponseWriter, *http.Request, engine.CommandRef) *problem) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ref, p := s.sender(r)
		if p == nil {
			p = answer(w, r, ref)
		}
		if p == nil {
			return
		}
		level := slog.LevelWarn
		if !refusal(p.status) {
			level = slog.LevelError
		}
		s.options.Log.Log(r.Context(), level, "a runner request failed",
			"path", r.URL.Path, "status", p.status, "message", p.message, "error", p.cause)
		if p.status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		http.Error(w, p.message, p.status)
	}
}

func (s *Server) sender(r *http.Request) (engine.CommandRef, *problem) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if token = strings.TrimSpace(token); !strings.EqualFold(scheme, "Bearer") || token == "" {
		return engine.CommandRef{}, &problem{status: http.StatusUnauthorized, message: "the request has no bearer token"}
	}
	ctx, cancel := context.WithTimeout(r.Context(), engineTimeout)
	defer cancel()
	ref, err := s.options.Authenticator.Authenticate(ctx, token)
	switch {
	case errors.Is(err, engine.ErrRefused):
		return engine.CommandRef{}, &problem{http.StatusUnauthorized, "the token does not belong to a command", err}
	case err != nil:
		return engine.CommandRef{}, &problem{http.StatusServiceUnavailable, "the controller cannot check the token", err}
	case ref.Run == "" || ref.UID == "" || r.PathValue("run") != ref.Run || r.PathValue("step") != string(ref.Kind):
		return engine.CommandRef{}, &problem{status: http.StatusForbidden, message: "the token belongs to another command"}
	}
	return ref, nil
}

func (s *Server) input(w http.ResponseWriter, r *http.Request, ref engine.CommandRef) *problem {
	ctx, cancel := context.WithTimeout(r.Context(), engineTimeout)
	defer cancel()
	input, err := s.options.Exchange.Input(ctx, ref)
	if err != nil {
		return engineProblem(err)
	}
	w.Header().Set("Content-Type", "application/json")
	answer := inputAnswer{Document: input.Document, Secrets: input.Secrets, Plan: input.Plan}
	if err := json.NewEncoder(w).Encode(answer); err != nil {
		s.options.Log.ErrorContext(ctx, "the input did not reach its command", "path", r.URL.Path, "error", err)
	}
	return nil
}

func (s *Server) outcome(w http.ResponseWriter, r *http.Request, ref engine.CommandRef) *problem {
	report := engine.Report{ExitCode: 1}
	if value := r.Header.Get(exitCodeHeader); value != "" {
		code, err := strconv.Atoi(value)
		if err != nil {
			return &problem{status: http.StatusBadRequest, message: "the header " + exitCodeHeader + " is not a number"}
		}
		report.ExitCode = code
	}
	var err error
	report.Document, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxDocument))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return &problem{status: http.StatusRequestEntityTooLarge, message: tooLargeMessage()}
	case err != nil:
		return &problem{http.StatusRequestTimeout, "the request ended before its last byte", err}
	}
	ctx, cancel := context.WithTimeout(r.Context(), engineTimeout)
	defer cancel()
	if err := s.options.Exchange.Outcome(ctx, ref, report); err != nil {
		return engineProblem(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// engineProblem gives the runner the text of a refusal, which says what the
// controller already has. It keeps the text of any other error for the log.
func engineProblem(err error) *problem {
	if errors.Is(err, engine.ErrRefused) {
		return &problem{http.StatusConflict, err.Error(), err}
	}
	return &problem{http.StatusServiceUnavailable, "the controller cannot answer now", err}
}

func tooLargeMessage() string {
	return fmt.Sprintf("the outcome document is larger than %d bytes", maxDocument)
}
