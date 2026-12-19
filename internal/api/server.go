package api

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/go-chi/chi/v5"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"

	"github.com/ethereum/launchpad-backend/internal/beacon"
)

// ErrNotImplemented is returned by handlers that are still stubs.
var ErrNotImplemented = errors.New("not implemented")

// Server implements StrictServerInterface.
//
// Handlers of the operations in indexOperations read the beacon index with
// indexFrom. The index middleware has already answered 503 if there is none.
type Server struct {
	deposits      Deposits
	chain         ChainSource
	maxDepositLag time.Duration
	gap           GapSource
	maxGapAge     time.Duration
	now           func() time.Time
}

var _ StrictServerInterface = (*Server)(nil)

// Config configures a Server.
type Config struct {
	// Deposits is the Postgres deposit index, served while it is for
	// Chain's chain and deposit contract and its cursor is within
	// MaxDepositLag of now.
	Deposits      Deposits
	Chain         ChainSource
	MaxDepositLag time.Duration
	// Gap is the deposit gap, trusted while its execution head is within
	// MaxGapAge of now.
	Gap       GapSource
	MaxGapAge time.Duration
}

// NewServer returns a Server.
func NewServer(cfg Config) *Server {
	return &Server{
		deposits:      cfg.Deposits,
		chain:         cfg.Chain,
		maxDepositLag: cfg.MaxDepositLag,
		gap:           cfg.Gap,
		maxGapAge:     cfg.MaxGapAge,
		now:           time.Now,
	}
}

// routePattern is the chi route pattern r matched, e.g.
// /api/v1/validator/{indexOrPubkey}, or "unknown".
func routePattern(r *http.Request) string {
	if rc := chi.RouteContext(r.Context()); rc != nil {
		if p := rc.RoutePattern(); p != "" {
			return p
		}
	}
	return "unknown"
}

// NewHandler returns the HTTP handler for the API.
//
// Requests are validated against the embedded OpenAPI spec (patterns,
// item limits, ranges) before they reach s. Every response, including
// routing and validation errors, uses the {status, data} envelope.
// Operations that read the beacon index get it from index, once per request,
// and answer 503 while it has none.
func NewHandler(s StrictServerInterface, index IndexSource, log *slog.Logger) (http.Handler, error) {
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

	strict := NewStrictHandlerWithOptions(s, []StrictMiddlewareFunc{indexMiddleware(index)}, StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadRequest, err.Error())
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, ErrNotImplemented) {
				writeError(w, http.StatusNotImplemented, err.Error())
				return
			}
			if errors.Is(err, errIndexNotReady) {
				writeError(w, http.StatusServiceUnavailable, err.Error())
				return
			}
			var unavailable *unavailableError
			if errors.As(err, &unavailable) {
				if unavailable.err != nil {
					// No path: it can hold a wallet address.
					log.Warn(unavailable.msg, "err", unavailable.err)
				}
				writeError(w, http.StatusServiceUnavailable, unavailable.msg)
				return
			}
			// The route pattern, never the path: paths hold wallet
			// addresses and pubkeys.
			log.Error("handler error", "route", routePattern(r), "err", err)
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

// maxEpoch is how FAR_FUTURE_EPOCH (and anything else above int64) is
// serialized, as beaconcha.in does.
const maxEpoch = math.MaxInt64

// APR formula constants: BASE_REWARD_FACTOR and epochs per year
// (365.25 days / 384 s).
const (
	baseRewardFactor = 64
	epochsPerYear    = 82181.25
)

// GetLatestEpoch returns the index's epoch and its active validator count.
func (s *Server) GetLatestEpoch(ctx context.Context, _ GetLatestEpochRequestObject) (GetLatestEpochResponseObject, error) {
	idx, err := indexFrom(ctx)
	if err != nil {
		return nil, err
	}
	return GetLatestEpoch200JSONResponse{
		Status: GetLatestEpoch200JSONResponseBodyStatusOK,
		Data: EpochSummary{
			Epoch:           clampInt64(uint64(idx.Epoch)),
			Validatorscount: clampInt64(idx.ActiveValidators),
		},
	}, nil
}

// GetLatestEthstore returns the active stake, the APR derived from it and
// the number of days since genesis.
func (s *Server) GetLatestEthstore(ctx context.Context, _ GetLatestEthstoreRequestObject) (GetLatestEthstoreResponseObject, error) {
	idx, err := indexFrom(ctx)
	if err != nil {
		return nil, err
	}
	stakeGwei := float64(idx.ActiveEffectiveBalance)
	apr := 0.0
	if stakeGwei > 0 {
		// APR = BASE_REWARD_FACTOR * epochs per year / sqrt(total ETH * 1e9),
		// and total ETH * 1e9 is the stake in gwei.
		apr = baseRewardFactor * epochsPerYear / math.Sqrt(stakeGwei)
	}
	day := max(0, int(s.now().Sub(idx.GenesisTime)/(24*time.Hour)))
	return GetLatestEthstore200JSONResponse{
		Status: GetLatestEthstore200JSONResponseBodyStatusOK,
		Data: Ethstore{
			Apr:                     apr,
			Day:                     &day,
			EffectiveBalancesSumWei: stakeGwei * 1e9,
		},
	}, nil
}

// GetValidators returns the validators named by index or pubkey, deduplicated
// and sorted by index. Unknown ones are omitted.
func (s *Server) GetValidators(ctx context.Context, req GetValidatorsRequestObject) (GetValidatorsResponseObject, error) {
	idx, err := indexFrom(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[phase0.ValidatorIndex]struct{}, len(req.IndexOrPubkey))
	found := make([]beacon.Validator, 0, len(req.IndexOrPubkey))
	for _, item := range req.IndexOrPubkey {
		vi, ok := lookupValidator(idx, item)
		if !ok {
			continue
		}
		if _, dup := seen[vi]; dup {
			continue
		}
		seen[vi] = struct{}{}
		if v, ok := idx.Validator(vi); ok {
			found = append(found, v)
		}
	}
	slices.SortFunc(found, func(a, b beacon.Validator) int { return cmp.Compare(a.Index, b.Index) })

	data := make([]Validator, len(found))
	for i, v := range found {
		data[i] = toValidator(v)
	}
	return GetValidators200JSONResponse{Status: GetValidators200JSONResponseBodyStatusOK, Data: data}, nil
}

// lookupValidator resolves a decimal index or a hex pubkey. The spec has
// already checked the item's format.
func lookupValidator(idx *beacon.Index, item string) (phase0.ValidatorIndex, bool) {
	if len(item) < 2*len(phase0.BLSPubKey{}) {
		n, err := strconv.ParseUint(item, 10, 64)
		if err != nil {
			// Too large for uint64, so no such validator.
			return 0, false
		}
		return phase0.ValidatorIndex(n), true
	}
	var pk phase0.BLSPubKey
	if !decodeHex(pk[:], item) {
		return 0, false
	}
	return idx.ValidatorIndex(pk)
}

func toValidator(v beacon.Validator) Validator {
	name := ""
	lastAttestationSlot := 0
	return Validator{
		Validatorindex:             clampInt64(uint64(v.Index)),
		Pubkey:                     hexString(v.PublicKey[:]),
		Withdrawalcredentials:      hexString(v.WithdrawalCredentials),
		Balance:                    clampInt64(uint64(v.Balance)),
		Effectivebalance:           clampInt64(uint64(v.EffectiveBalance)),
		Slashed:                    v.Slashed,
		Activationeligibilityepoch: clampInt64(uint64(v.ActivationEligibilityEpoch)),
		Activationepoch:            clampInt64(uint64(v.ActivationEpoch)),
		Exitepoch:                  clampInt64(uint64(v.ExitEpoch)),
		Withdrawableepoch:          clampInt64(uint64(v.WithdrawableEpoch)),
		Status:                     ValidatorStatus(v.Status.String()),
		Name:                       &name,
		Lastattestationslot:        &lastAttestationSlot,
	}
}

// GetValidatorsByWithdrawalCredentials returns one page of the validators
// withdrawing to an address (0x01 and 0x02 credentials), or with exactly the
// given 32-byte credentials, in ascending index order.
func (s *Server) GetValidatorsByWithdrawalCredentials(ctx context.Context, req GetValidatorsByWithdrawalCredentialsRequestObject) (GetValidatorsByWithdrawalCredentialsResponseObject, error) {
	idx, err := indexFrom(ctx)
	if err != nil {
		return nil, err
	}
	limit, offset := page(req.Params.Limit, req.Params.Offset)

	var matches []phase0.ValidatorIndex
	var addr beacon.Address
	var creds [32]byte
	switch {
	case decodeHex(addr[:], req.WithdrawalCredentialsOrEth1address):
		matches = beacon.Page(idx.ByWithdrawalAddress(addr), offset, limit)
	case decodeHex(creds[:], req.WithdrawalCredentialsOrEth1address):
		matches = idx.ByWithdrawalCredentials(creds, offset, limit)
	default:
		// The spec pattern admits only the two lengths above.
		return nil, fmt.Errorf("unexpected withdrawal credentials parameter length %d", len(req.WithdrawalCredentialsOrEth1address))
	}

	data := make([]ValidatorIndexRef, 0, len(matches))
	for _, vi := range matches {
		v, ok := idx.Validator(vi)
		if !ok {
			return nil, fmt.Errorf("index lookup returned unknown validator %d", vi)
		}
		data = append(data, ValidatorIndexRef{
			Publickey:      hexString(v.PublicKey[:]),
			Validatorindex: clampInt64(uint64(vi)),
		})
	}
	return GetValidatorsByWithdrawalCredentials200JSONResponse{
		Status: GetValidatorsByWithdrawalCredentials200JSONResponseBodyStatusOK,
		Data:   data,
	}, nil
}

// page returns the limit and offset query parameters, or their spec
// defaults (100 and 0). The spec bounds them.
func page(limit *Limit, offset *Offset) (int, int) {
	l, o := 100, 0
	if limit != nil {
		l = *limit
	}
	if offset != nil {
		o = *offset
	}
	return l, o
}

// decodeHex decodes s, with or without a 0x prefix, into dst. It reports
// false unless s holds exactly len(dst) bytes of valid hex.
func decodeHex(dst []byte, s string) bool {
	s = strings.TrimPrefix(s, "0x")
	if len(s) != 2*len(dst) {
		return false
	}
	_, err := hex.Decode(dst, []byte(s))
	return err == nil
}

// hexString encodes b as 0x-prefixed lowercase hex.
func hexString(b []byte) string {
	return "0x" + hex.EncodeToString(b)
}

// clampInt64 converts n to int64, clamping values above math.MaxInt64.
// That maps FAR_FUTURE_EPOCH to 9223372036854775807, as beaconcha.in does.
func clampInt64(n uint64) int64 {
	if n > maxEpoch {
		return maxEpoch
	}
	return int64(n)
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
