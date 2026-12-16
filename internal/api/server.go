package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"launchpad-backend/internal/beacon"
)

// ErrNotImplemented is returned by handlers that are still stubs.
var ErrNotImplemented = errors.New("not implemented")

// IndexSource provides the latest beacon index.
type IndexSource interface {
	// Current returns the latest Index, or nil if none has been built yet.
	Current() *beacon.Index
}

// Server implements StrictServerInterface.
type Server struct {
	index IndexSource
}

var _ StrictServerInterface = (*Server)(nil)

// NewServer returns a Server that reads beacon data from index.
func NewServer(index IndexSource) *Server {
	return &Server{index: index}
}

// NewHandler returns the HTTP handler for the API. Every response,
// including routing and parameter errors, uses the {status, data} envelope.
func NewHandler(s StrictServerInterface, log *slog.Logger) http.Handler {
	r := chi.NewRouter()
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	})

	strict := NewStrictHandlerWithOptions(s, nil, StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadRequest, err.Error())
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, ErrNotImplemented) {
				writeError(w, http.StatusNotImplemented, err.Error())
				return
			}
			log.Error("handler error", "path", r.URL.Path, "err", err)
			writeError(w, http.StatusInternalServerError, "internal error")
		},
	})

	return HandlerWithOptions(strict, ChiServerOptions{
		BaseRouter: r,
		ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadRequest, err.Error())
		},
	})
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(ErrorEnvelope{Status: "ERROR: " + msg, Data: nil})
}

// GetLatestEpoch is a stub.
func (s *Server) GetLatestEpoch(context.Context, GetLatestEpochRequestObject) (GetLatestEpochResponseObject, error) {
	return nil, ErrNotImplemented
}

// GetLatestEthstore is a stub.
func (s *Server) GetLatestEthstore(context.Context, GetLatestEthstoreRequestObject) (GetLatestEthstoreResponseObject, error) {
	return nil, ErrNotImplemented
}

// GetValidators is a stub.
func (s *Server) GetValidators(context.Context, GetValidatorsRequestObject) (GetValidatorsResponseObject, error) {
	return nil, ErrNotImplemented
}

// GetValidatorDeposits is a stub.
func (s *Server) GetValidatorDeposits(context.Context, GetValidatorDepositsRequestObject) (GetValidatorDepositsResponseObject, error) {
	return nil, ErrNotImplemented
}

// GetValidatorsByDepositor is a stub.
func (s *Server) GetValidatorsByDepositor(context.Context, GetValidatorsByDepositorRequestObject) (GetValidatorsByDepositorResponseObject, error) {
	return nil, ErrNotImplemented
}

// GetValidatorsByWithdrawalCredentials is a stub.
func (s *Server) GetValidatorsByWithdrawalCredentials(context.Context, GetValidatorsByWithdrawalCredentialsRequestObject) (GetValidatorsByWithdrawalCredentialsResponseObject, error) {
	return nil, ErrNotImplemented
}
