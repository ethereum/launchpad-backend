// Package execution is a JSON-RPC client for the parts of an execution
// node's API that the deposit indexer and the deposit gap use.
package execution

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
)

// Header is the part of an execution block header this service uses. Hashes
// are taken from the node, never recomputed.
type Header struct {
	Number     uint64
	Hash       [32]byte
	ParentHash [32]byte
	Time       uint64
}

// Log is one log emitted by the deposit contract.
type Log struct {
	BlockNumber uint64
	BlockHash   [32]byte
	TxHash      [32]byte
	LogIndex    uint32
	Data        []byte
	Removed     bool
}

// ErrNotFound means the node doesn't have the requested block.
var ErrNotFound = errors.New("not found")

// batchSize caps the calls in one JSON-RPC batch.
const batchSize = 200

// RPC is a client for an execution node's JSON-RPC endpoint.
type RPC struct {
	c       *rpc.Client
	timeout time.Duration
}

// DialRPC connects to an execution node. headers are sent with every
// request, e.g. an API key. client, if not nil, makes the HTTP requests.
// timeout, if positive, bounds each call (each batch, for batched calls),
// so a hung node can't stall the caller.
func DialRPC(ctx context.Context, url string, headers map[string]string, client *http.Client, timeout time.Duration) (*RPC, error) {
	opts := make([]rpc.ClientOption, 0, len(headers)+1)
	if client != nil {
		opts = append(opts, rpc.WithHTTPClient(client))
	}
	for k, v := range headers {
		opts = append(opts, rpc.WithHeader(k, v))
	}
	c, err := rpc.DialOptions(ctx, url, opts...)
	if err != nil {
		// The URL may carry a key in its path or query: don't quote it.
		return nil, fmt.Errorf("connect to execution node: %w", err)
	}
	return &RPC{c: c, timeout: timeout}, nil
}

// call bounds ctx by the call timeout.
func (r *RPC) call(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, r.timeout)
}

func (r *RPC) callContext(ctx context.Context, result any, method string, args ...any) error {
	ctx, cancel := r.call(ctx)
	defer cancel()
	return r.c.CallContext(ctx, result, method, args...)
}

func (r *RPC) batchCallContext(ctx context.Context, batch []rpc.BatchElem) error {
	ctx, cancel := r.call(ctx)
	defer cancel()
	return r.c.BatchCallContext(ctx, batch)
}

// Close closes the connection.
func (r *RPC) Close() { r.c.Close() }

// ChainID returns the chain ID.
func (r *RPC) ChainID(ctx context.Context) (uint64, error) {
	var s string
	if err := r.callContext(ctx, &s, "eth_chainId"); err != nil {
		return 0, fmt.Errorf("eth_chainId: %w", err)
	}
	return parseQuantity(s)
}

// BlockNumber returns the latest block number.
func (r *RPC) BlockNumber(ctx context.Context) (uint64, error) {
	var s string
	if err := r.callContext(ctx, &s, "eth_blockNumber"); err != nil {
		return 0, fmt.Errorf("eth_blockNumber: %w", err)
	}
	return parseQuantity(s)
}

type rawHeader struct {
	Number     string `json:"number"`
	Hash       string `json:"hash"`
	ParentHash string `json:"parentHash"`
	Timestamp  string `json:"timestamp"`
}

func (h *rawHeader) parse() (Header, error) {
	var out Header
	var err error
	if out.Number, err = parseQuantity(h.Number); err != nil {
		return Header{}, fmt.Errorf("header number: %w", err)
	}
	if out.Time, err = parseQuantity(h.Timestamp); err != nil {
		return Header{}, fmt.Errorf("header timestamp: %w", err)
	}
	if out.Hash, err = parseHash(h.Hash); err != nil {
		return Header{}, fmt.Errorf("header hash: %w", err)
	}
	if out.ParentHash, err = parseHash(h.ParentHash); err != nil {
		return Header{}, fmt.Errorf("header parentHash: %w", err)
	}
	return out, nil
}

// Headers returns the canonical headers at the given heights, in order,
// batching eth_getBlockByNumber calls.
func (r *RPC) Headers(ctx context.Context, numbers []uint64) ([]Header, error) {
	out := make([]Header, 0, len(numbers))
	for start := 0; start < len(numbers); start += batchSize {
		chunk := numbers[start:min(len(numbers), start+batchSize)]
		raws := make([]*rawHeader, len(chunk))
		batch := make([]rpc.BatchElem, len(chunk))
		for i, n := range chunk {
			batch[i] = rpc.BatchElem{Method: "eth_getBlockByNumber", Args: []any{quantity(n), false}, Result: &raws[i]}
		}
		if err := r.batchCallContext(ctx, batch); err != nil {
			return nil, fmt.Errorf("eth_getBlockByNumber batch: %w", err)
		}
		for i, el := range batch {
			if el.Error != nil {
				return nil, fmt.Errorf("eth_getBlockByNumber %d: %w", chunk[i], el.Error)
			}
			if raws[i] == nil {
				return nil, fmt.Errorf("eth_getBlockByNumber %d: no such block", chunk[i])
			}
			h, err := raws[i].parse()
			if err != nil {
				return nil, fmt.Errorf("block %d: %w", chunk[i], err)
			}
			if h.Number != chunk[i] {
				return nil, fmt.Errorf("asked for block %d, got %d", chunk[i], h.Number)
			}
			out = append(out, h)
		}
	}
	return out, nil
}

type rawLog struct {
	BlockNumber string `json:"blockNumber"`
	BlockHash   string `json:"blockHash"`
	TxHash      string `json:"transactionHash"`
	LogIndex    string `json:"logIndex"`
	Data        string `json:"data"`
	Removed     bool   `json:"removed"`
}

// Logs returns the logs with the given topic 0 emitted by contract in
// blocks from through to, inclusive.
func (r *RPC) Logs(ctx context.Context, contract [20]byte, topic [32]byte, from, to uint64) ([]Log, error) {
	filter := map[string]any{
		"fromBlock": quantity(from),
		"toBlock":   quantity(to),
		"address":   "0x" + hex.EncodeToString(contract[:]),
		"topics":    []string{"0x" + hex.EncodeToString(topic[:])},
	}
	var raws []rawLog
	if err := r.callContext(ctx, &raws, "eth_getLogs", filter); err != nil {
		return nil, fmt.Errorf("eth_getLogs %d-%d: %w", from, to, err)
	}
	return parseLogs(raws)
}

// LogsByBlockHash returns the logs with the given topic 0 emitted by
// contract in the block with the given hash. Filtering by hash, unlike by
// number, can't return another branch's block.
func (r *RPC) LogsByBlockHash(ctx context.Context, contract [20]byte, topic [32]byte, hash [32]byte) ([]Log, error) {
	filter := map[string]any{
		"blockHash": "0x" + hex.EncodeToString(hash[:]),
		"address":   "0x" + hex.EncodeToString(contract[:]),
		"topics":    []string{"0x" + hex.EncodeToString(topic[:])},
	}
	var raws []rawLog
	if err := r.c.CallContext(ctx, &raws, "eth_getLogs", filter); err != nil {
		return nil, fmt.Errorf("eth_getLogs %#x: %w", hash, err)
	}
	return parseLogs(raws)
}

func parseLogs(raws []rawLog) ([]Log, error) {
	out := make([]Log, len(raws))
	for i, l := range raws {
		var err error
		if out[i].BlockNumber, err = parseQuantity(l.BlockNumber); err != nil {
			return nil, fmt.Errorf("log blockNumber: %w", err)
		}
		if out[i].BlockHash, err = parseHash(l.BlockHash); err != nil {
			return nil, fmt.Errorf("log blockHash: %w", err)
		}
		if out[i].TxHash, err = parseHash(l.TxHash); err != nil {
			return nil, fmt.Errorf("log transactionHash: %w", err)
		}
		idx, err := parseQuantity(l.LogIndex)
		if err != nil || idx > 1<<31 {
			return nil, fmt.Errorf("log logIndex %q", l.LogIndex)
		}
		out[i].LogIndex = uint32(idx)
		if out[i].Data, err = hex.DecodeString(strings.TrimPrefix(l.Data, "0x")); err != nil {
			return nil, fmt.Errorf("log data: %w", err)
		}
		out[i].Removed = l.Removed
	}
	return out, nil
}

// LatestHeader returns the header of the latest block.
func (r *RPC) LatestHeader(ctx context.Context) (Header, error) {
	return r.header(ctx, "latest")
}

// HeaderByHash returns the header of the block with the given hash.
func (r *RPC) HeaderByHash(ctx context.Context, hash [32]byte) (Header, error) {
	h, err := r.header(ctx, "0x"+hex.EncodeToString(hash[:]))
	if err != nil {
		return Header{}, err
	}
	if h.Hash != hash {
		return Header{}, fmt.Errorf("asked for block %#x, got %#x", hash, h.Hash)
	}
	return h, nil
}

// header fetches one header by "latest" or by a 0x-prefixed hash.
func (r *RPC) header(ctx context.Context, id string) (Header, error) {
	method := "eth_getBlockByNumber"
	if id != "latest" {
		method = "eth_getBlockByHash"
	}
	var raw *rawHeader
	if err := r.c.CallContext(ctx, &raw, method, id, false); err != nil {
		return Header{}, fmt.Errorf("%s %s: %w", method, id, err)
	}
	if raw == nil {
		return Header{}, fmt.Errorf("%s %s: %w", method, id, ErrNotFound)
	}
	h, err := raw.parse()
	if err != nil {
		return Header{}, fmt.Errorf("block %s: %w", id, err)
	}
	return h, nil
}

// Senders returns the sender of each transaction, in order, batching
// eth_getTransactionByHash calls.
func (r *RPC) Senders(ctx context.Context, txs [][32]byte) ([][20]byte, error) {
	type rawTx struct {
		From string `json:"from"`
	}
	out := make([][20]byte, 0, len(txs))
	for start := 0; start < len(txs); start += batchSize {
		chunk := txs[start:min(len(txs), start+batchSize)]
		raws := make([]*rawTx, len(chunk))
		batch := make([]rpc.BatchElem, len(chunk))
		for i, h := range chunk {
			batch[i] = rpc.BatchElem{Method: "eth_getTransactionByHash", Args: []any{"0x" + hex.EncodeToString(h[:])}, Result: &raws[i]}
		}
		if err := r.batchCallContext(ctx, batch); err != nil {
			return nil, fmt.Errorf("eth_getTransactionByHash batch: %w", err)
		}
		for i, el := range batch {
			if el.Error != nil {
				return nil, fmt.Errorf("eth_getTransactionByHash %x: %w", chunk[i], el.Error)
			}
			if raws[i] == nil {
				return nil, fmt.Errorf("eth_getTransactionByHash %x: not found", chunk[i])
			}
			b, err := hex.DecodeString(strings.TrimPrefix(raws[i].From, "0x"))
			if err != nil || len(b) != 20 {
				return nil, fmt.Errorf("transaction %x: bad from %q", chunk[i], raws[i].From)
			}
			out = append(out, [20]byte(b))
		}
	}
	return out, nil
}

func quantity(n uint64) string { return "0x" + strconv.FormatUint(n, 16) }

func parseQuantity(s string) (uint64, error) {
	if !strings.HasPrefix(s, "0x") {
		return 0, fmt.Errorf("quantity %q has no 0x prefix", s)
	}
	return strconv.ParseUint(s[2:], 16, 64)
}

func parseHash(s string) ([32]byte, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil || len(b) != 32 {
		return [32]byte{}, errors.New("want 32 bytes of hex")
	}
	return [32]byte(b), nil
}
