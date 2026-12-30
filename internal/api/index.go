package api

import (
	"context"
	"errors"
	"net/http"
	"sync"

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

// indexMiddleware gives the operations in indexOperations access to the
// current index, or answers 503 while there is none. Handlers read it with
// indexFrom. The first call loads it and later ones return the same Index,
// so one request always sees one Index, but doesn't keep it in memory
// before the handler needs it.
func indexMiddleware(source IndexSource) StrictMiddlewareFunc {
	return func(next StrictHandlerFunc, operationID string) StrictHandlerFunc {
		if !indexOperations[operationID] {
			return next
		}
		return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
			if source.Current() == nil {
				return nil, errIndexNotReady
			}
			return next(context.WithValue(ctx, indexKey{}, sync.OnceValue(source.Current)), w, r, request)
		}
	}
}

// indexFrom returns the request's index. An Index is hundreds of MB, and a
// request that holds one keeps it in memory after a newer one replaces it:
// call indexFrom after any wait, e.g. for the database. It fails only if the
// operation is missing from indexOperations.
func indexFrom(ctx context.Context) (*beacon.Index, error) {
	load, ok := ctx.Value(indexKey{}).(func() *beacon.Index)
	if !ok {
		return nil, errors.New("no beacon index in request context: operation missing from indexOperations")
	}
	return load(), nil
}
