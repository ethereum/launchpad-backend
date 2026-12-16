package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/go-chi/chi/v5"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"

	"github.com/ethereum/launchpad-backend/internal/beacon"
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

// NewHandler returns the HTTP handler for the API.
//
// Requests are validated against the embedded OpenAPI spec (patterns,
// item limits, ranges) before they reach s. Every response, including
// routing and validation errors, uses the {status, data} envelope.
func NewHandler(s StrictServerInterface, log *slog.Logger) (http.Handler, error) {
	spec, err := GetSwagger()
	if err != nil {
		return nil, fmt.Errorf("load embedded OpenAPI spec: %w", err)
	}

	r := chi.NewRouter()
	r.Use(oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{
		// The spec's servers are per-network public hostnames. Don't
		// require the Host header to match one of them.
		DoNotValidateServers: true,
		ErrorHandlerWithOpts: func(_ context.Context, err error, w http.ResponseWriter, _ *http.Request, opts oapimiddleware.ErrorHandlerOpts) {
			code := opts.StatusCode
			if code == 0 {
				code = http.StatusBadRequest
			}
			if opts.MatchedRoute == nil {
				// Not an operation in the spec at all.
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, code, validationMessage(err))
		},
	}))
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
	}), nil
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

// validationMessage turns a request validation error into a one-line
// message naming the parameter and the rule it broke. kin-openapi's own
// messages include the full schema and echo the input back.
func validationMessage(err error) string {
	var reqErr *openapi3filter.RequestError
	if !errors.As(err, &reqErr) || reqErr.Parameter == nil {
		msg, _, _ := strings.Cut(err.Error(), "\n")
		return msg
	}
	reason := reqErr.Reason
	var schemaErr *openapi3.SchemaError
	if errors.As(err, &schemaErr) && schemaErr.Reason != "" {
		reason = schemaErr.Reason
	} else if reason == "" && reqErr.Err != nil {
		reason, _, _ = strings.Cut(reqErr.Err.Error(), "\n")
	}
	// The JSON Schema 2020-12 validator formats reasons as
	// "jsonschema validation failed with ...\n- at '<path>': <reason>".
	if i := strings.LastIndex(reason, "\n- at "); i >= 0 {
		if _, after, ok := strings.Cut(reason[i:], "': "); ok {
			reason = after
		}
	}
	reason, _, _ = strings.Cut(reason, "\n")
	return fmt.Sprintf("invalid %s parameter %q: %s", reqErr.Parameter.In, reqErr.Parameter.Name, reason)
}
