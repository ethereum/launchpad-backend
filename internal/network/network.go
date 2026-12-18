// Package network holds the per-network parameters the deposit indexer
// needs: built-in presets, overrides, and a check against what a beacon
// node reports.
package network

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	eth2client "github.com/attestantio/go-eth2-client"
	"github.com/attestantio/go-eth2-client/api"
)

// Params are one network's deposit parameters.
type Params struct {
	Name               string
	ChainID            uint64
	DepositContract    [20]byte
	StartBlock         uint64 // first block that can hold a deposit
	GenesisForkVersion [4]byte
}

// Presets are the built-in networks, from presets.json.
var Presets = mustPresets(presetsJSON)

//go:embed presets.json
var presetsJSON []byte

// presetJSON is one network in presets.json. Note is for maintainers and
// is ignored.
type presetJSON struct {
	ChainID            uint64 `json:"chain_id"`
	DepositContract    string `json:"deposit_contract"`
	StartBlock         uint64 `json:"start_block"`
	GenesisForkVersion string `json:"genesis_fork_version"`
	Note               string `json:"note"`
}

// parsePresets decodes and checks presets.json: every field is set and
// well-formed, and no two networks share a chain ID.
func parsePresets(data []byte) (map[string]Params, error) {
	var raw map[string]presetJSON
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("presets: %w", err)
	}
	presets := make(map[string]Params, len(raw))
	chains := make(map[uint64]string, len(raw))
	for name, r := range raw {
		if r.ChainID == 0 {
			return nil, fmt.Errorf("preset %s: chain_id is required", name)
		}
		if other, ok := chains[r.ChainID]; ok {
			return nil, fmt.Errorf("presets %s and %s share chain_id %d", other, name, r.ChainID)
		}
		chains[r.ChainID] = name
		contract, err := parseAddress(r.DepositContract)
		if err != nil {
			return nil, fmt.Errorf("preset %s: deposit_contract: %w", name, err)
		}
		fork, err := parseForkVersion(r.GenesisForkVersion)
		if err != nil {
			return nil, fmt.Errorf("preset %s: genesis_fork_version: %w", name, err)
		}
		presets[name] = Params{
			Name:               name,
			ChainID:            r.ChainID,
			DepositContract:    contract,
			StartBlock:         r.StartBlock,
			GenesisForkVersion: fork,
		}
	}
	if len(presets) == 0 {
		return nil, errors.New("presets: none defined")
	}
	return presets, nil
}

func mustPresets(data []byte) map[string]Params {
	p, err := parsePresets(data)
	if err != nil {
		panic(err) // embedded at build time; the tests load it
	}
	return p
}

// Overrides replace preset values. An empty string keeps the preset's.
type Overrides struct {
	ChainID            string
	DepositContract    string
	StartBlock         string
	GenesisForkVersion string
}

// Chain is what a beacon node reports about its network.
type Chain struct {
	ChainID            uint64
	DepositContract    [20]byte
	GenesisForkVersion [4]byte
}

// Beacon is the part of a beacon node client that FromBeacon uses.
type Beacon interface {
	eth2client.DepositContractProvider
	eth2client.GenesisProvider
}

// FromBeacon reads the chain ID, deposit contract and genesis fork version
// from a beacon node.
func FromBeacon(ctx context.Context, b Beacon) (Chain, error) {
	dc, err := b.DepositContract(ctx, &api.DepositContractOpts{})
	if err != nil {
		return Chain{}, fmt.Errorf("read deposit contract from beacon node: %w", err)
	}
	if dc.Data == nil || len(dc.Data.Address) != 20 {
		return Chain{}, errors.New("read deposit contract from beacon node: want a 20-byte address")
	}
	g, err := b.Genesis(ctx, &api.GenesisOpts{})
	if err != nil {
		return Chain{}, fmt.Errorf("read genesis from beacon node: %w", err)
	}
	if g.Data == nil {
		return Chain{}, errors.New("read genesis from beacon node: empty response")
	}
	return Chain{
		ChainID:            dc.Data.ChainID,
		DepositContract:    [20]byte(dc.Data.Address),
		GenesisForkVersion: [4]byte(g.Data.GenesisForkVersion),
	}, nil
}

// Resolve returns the network's parameters: the named preset with overrides
// applied. beacon, if not nil, is what a beacon node reports: Resolve
// refuses parameters that disagree with it. With no name, it picks the
// preset with the beacon node's chain ID or, if there is none, takes the
// beacon node's values with a start block of 0.
func Resolve(name string, o Overrides, beacon *Chain) (Params, error) {
	var p Params
	switch {
	case name != "":
		var ok bool
		if p, ok = Presets[name]; !ok {
			return Params{}, fmt.Errorf("unknown network %q: want one of %s", name, names())
		}
	case beacon != nil:
		p = byChainID(*beacon)
	default:
		return Params{}, fmt.Errorf("network or beacon-url is required: network is one of %s", names())
	}
	p, err := o.apply(p)
	if err != nil {
		return Params{}, err
	}
	if beacon != nil {
		if err := p.check(*beacon); err != nil {
			return Params{}, err
		}
	}
	return p, nil
}

// byChainID is the preset with c's chain ID, or else c's values.
func byChainID(c Chain) Params {
	for _, p := range Presets {
		if p.ChainID == c.ChainID {
			return p
		}
	}
	return Params{
		Name:               "custom",
		ChainID:            c.ChainID,
		DepositContract:    c.DepositContract,
		GenesisForkVersion: c.GenesisForkVersion,
	}
}

func (o Overrides) apply(p Params) (Params, error) {
	var err error
	if o.ChainID != "" {
		if p.ChainID, err = strconv.ParseUint(o.ChainID, 10, 64); err != nil {
			return Params{}, fmt.Errorf("chain-id: %w", err)
		}
	}
	if o.DepositContract != "" {
		if p.DepositContract, err = parseAddress(o.DepositContract); err != nil {
			return Params{}, fmt.Errorf("deposit-contract: %w", err)
		}
	}
	if o.StartBlock != "" {
		if p.StartBlock, err = strconv.ParseUint(o.StartBlock, 10, 64); err != nil {
			return Params{}, fmt.Errorf("start-block: %w", err)
		}
	}
	if o.GenesisForkVersion != "" {
		if p.GenesisForkVersion, err = parseForkVersion(o.GenesisForkVersion); err != nil {
			return Params{}, fmt.Errorf("genesis-fork-version: %w", err)
		}
	}
	return p, nil
}

// check refuses parameters that disagree with the beacon node.
func (p Params) check(c Chain) error {
	mismatch := func(setting string, ours, theirs any) error {
		return fmt.Errorf("network %s has %s %v but the beacon node reports %v: check network, %s and beacon-url",
			p.Name, setting, ours, theirs, setting)
	}
	switch {
	case p.ChainID != c.ChainID:
		return mismatch("chain-id", p.ChainID, c.ChainID)
	case p.DepositContract != c.DepositContract:
		return mismatch("deposit-contract", fmt.Sprintf("%#x", p.DepositContract), fmt.Sprintf("%#x", c.DepositContract))
	case p.GenesisForkVersion != c.GenesisForkVersion:
		return mismatch("genesis-fork-version", fmt.Sprintf("%#x", p.GenesisForkVersion), fmt.Sprintf("%#x", c.GenesisForkVersion))
	}
	return nil
}

// names lists the presets, sorted.
func names() string {
	return strings.Join(slices.Sorted(maps.Keys(Presets)), ", ")
}

func parseAddress(s string) ([20]byte, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil || len(b) != 20 {
		return [20]byte{}, fmt.Errorf("want a 20-byte hex address, got %q", s)
	}
	return [20]byte(b), nil
}

func parseForkVersion(s string) ([4]byte, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil || len(b) != 4 {
		return [4]byte{}, fmt.Errorf("want 4 bytes of hex, got %q", s)
	}
	return [4]byte(b), nil
}
