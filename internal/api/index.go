package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/ethereum/launchpad-backend/internal/beacon"
)

// IndexSource provides the latest beacon index.
type IndexSource interface {
	// Current returns the latest Index, or nil if none has been built yet.
	Current() *beacon.Index
}

// errIndexNotReady is returned by the index middleware before the first
// beacon index is built. The response error handler answers 503.
var errIndexNotReady = errors.New("beacon index not ready")

// indexOperations are the operations that read the beacon index. The index
// middleware loads it for them and answers 503 while there is none.
var indexOperations = map[string]bool{
	"GetLatestEpoch":                       true,
	"GetLatestEthstore":                    true,
	"GetValidators":                        true,
	"GetValidatorsByDepositor":             true,
	"GetValidatorsByWithdrawalCredentials": true,
}

type indexKey struct{}

// indexMiddleware loads the current index once per request, for the
// operations in indexOperations, and stores it in the request context.
// Handlers read it with indexFrom, so one request always sees one Index.
func indexMiddleware(source IndexSource) StrictMiddlewareFunc {
	return func(next StrictHandlerFunc, operationID string) StrictHandlerFunc {
		if !indexOperations[operationID] {
			return next
		}
		return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
			idx := source.Current()
			if idx == nil {
				return nil, errIndexNotReady
			}
			return next(context.WithValue(ctx, indexKey{}, idx), w, r, request)
		}
	}
}

// indexFrom returns the index the middleware stored in ctx. It fails only
// if the operation is missing from indexOperations.
func indexFrom(ctx context.Context) (*beacon.Index, error) {
	idx, ok := ctx.Value(indexKey{}).(*beacon.Index)
	if !ok {
		return nil, errors.New("no beacon index in request context: operation missing from indexOperations")
	}
	return idx, nil
}
