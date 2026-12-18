package network

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/attestantio/go-eth2-client/api"
	apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

func TestResolvePresets(t *testing.T) {
	m, err := Resolve("mainnet", Overrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.ChainID != 1 || m.StartBlock != 11052984 || m.GenesisForkVersion != [4]byte{} {
		t.Errorf("mainnet %+v", m)
	}
	h, err := Resolve("hoodi", Overrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if h.ChainID != 560048 || h.StartBlock != 0 || h.GenesisForkVersion != [4]byte{0x10, 0x00, 0x09, 0x10} {
		t.Errorf("hoodi %+v", h)
	}
	if m.DepositContract != h.DepositContract || m.DepositContract[0] != 0 || m.DepositContract[19] != 0xfa {
		t.Errorf("deposit contract %x", m.DepositContract)
	}
}

func TestResolveOverrides(t *testing.T) {
	p, err := Resolve("hoodi", Overrides{ChainID: "7", DepositContract: "0x" + strings.Repeat("ab", 20), StartBlock: "42", GenesisForkVersion: "0x01020304"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.ChainID != 7 || p.DepositContract[0] != 0xab || p.StartBlock != 42 || p.GenesisForkVersion != [4]byte{1, 2, 3, 4} {
		t.Errorf("overridden %+v", p)
	}
}

func TestResolveErrors(t *testing.T) {
	tests := []struct {
		name    string
		network string
		o       Overrides
		want    string
	}{
		{"missing", "", Overrides{}, "network or beacon-url is required"},
		{"unknown", "sepolia", Overrides{}, "unknown network"},
		{"chain id", "mainnet", Overrides{ChainID: "one"}, "chain-id"},
		{"contract", "mainnet", Overrides{DepositContract: "0x1234"}, "deposit-contract"},
		{"start block", "mainnet", Overrides{StartBlock: "-1"}, "start-block"},
		{"fork version", "mainnet", Overrides{GenesisForkVersion: "0x0102"}, "genesis-fork-version"},
	}
	for _, tt := range tests {
		if _, err := Resolve(tt.network, tt.o, nil); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error %v, want %q", tt.name, err, tt.want)
		}
	}
}

var (
	mainnetChain = Chain{ChainID: 1, DepositContract: Presets["mainnet"].DepositContract}
	sepoliaChain = Chain{
		ChainID:            11155111,
		DepositContract:    [20]byte{0x7f, 0x02, 0xc3, 0xe3, 0xc9, 0x8b, 0x13, 0x30, 0x55, 0xb8, 0xb3, 0x48, 0xb2, 0xac, 0x62, 0x56, 0x69, 0xed, 0x29, 0x5d},
		GenesisForkVersion: [4]byte{0x90, 0x00, 0x00, 0x69},
	}
)

func TestResolveWithBeacon(t *testing.T) {
	// A preset that agrees with the beacon node.
	p, err := Resolve("mainnet", Overrides{}, &mainnetChain)
	if err != nil || p != Presets["mainnet"] {
		t.Errorf("mainnet: %+v, %v", p, err)
	}
	// No network: the preset with the beacon node's chain ID, start block
	// included.
	p, err = Resolve("", Overrides{}, &mainnetChain)
	if err != nil || p != Presets["mainnet"] {
		t.Errorf("mainnet by chain ID: %+v, %v", p, err)
	}
	// No network and no preset: the beacon node's values.
	p, err = Resolve("", Overrides{StartBlock: "1273020"}, &sepoliaChain)
	if err != nil {
		t.Fatal(err)
	}
	want := Params{Name: "custom", ChainID: sepoliaChain.ChainID, DepositContract: sepoliaChain.DepositContract,
		GenesisForkVersion: sepoliaChain.GenesisForkVersion, StartBlock: 1273020}
	if p != want {
		t.Errorf("custom %+v, want %+v", p, want)
	}
}

func TestResolveRefusesDisagreement(t *testing.T) {
	tests := []struct {
		name    string
		network string
		o       Overrides
		beacon  Chain
		want    string
	}{
		{"wrong network", "mainnet", Overrides{}, sepoliaChain, "chain-id 1 but the beacon node reports 11155111"},
		{"contract", "mainnet", Overrides{}, Chain{ChainID: 1, DepositContract: sepoliaChain.DepositContract}, "deposit-contract"},
		{"fork version", "mainnet", Overrides{}, Chain{ChainID: 1, DepositContract: mainnetChain.DepositContract, GenesisForkVersion: [4]byte{1}}, "genesis-fork-version"},
		{"override", "", Overrides{DepositContract: "0x" + strings.Repeat("ab", 20)}, mainnetChain, "deposit-contract"},
	}
	for _, tt := range tests {
		if _, err := Resolve(tt.network, tt.o, &tt.beacon); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error %v, want %q", tt.name, err, tt.want)
		}
	}
}

type fakeBeacon struct {
	contract *apiv1.DepositContract
	genesis  *apiv1.Genesis
	err      error
}

func (f fakeBeacon) DepositContract(context.Context, *api.DepositContractOpts) (*api.Response[*apiv1.DepositContract], error) {
	return &api.Response[*apiv1.DepositContract]{Data: f.contract}, f.err
}

func (f fakeBeacon) Genesis(context.Context, *api.GenesisOpts) (*api.Response[*apiv1.Genesis], error) {
	return &api.Response[*apiv1.Genesis]{Data: f.genesis}, f.err
}

func TestFromBeacon(t *testing.T) {
	b := fakeBeacon{
		contract: &apiv1.DepositContract{ChainID: sepoliaChain.ChainID, Address: sepoliaChain.DepositContract[:]},
		genesis:  &apiv1.Genesis{GenesisForkVersion: phase0.Version(sepoliaChain.GenesisForkVersion)},
	}
	c, err := FromBeacon(context.Background(), b)
	if err != nil || c != sepoliaChain {
		t.Errorf("chain %+v, %v", c, err)
	}
	b.contract.Address = []byte{1, 2}
	if _, err := FromBeacon(context.Background(), b); err == nil {
		t.Error("accepted a 2-byte address")
	}
	if _, err := FromBeacon(context.Background(), fakeBeacon{err: errors.New("down")}); err == nil || !strings.Contains(err.Error(), "down") {
		t.Errorf("error %v", err)
	}
}

func TestParsePresetsErrors(t *testing.T) {
	const contract = `"deposit_contract": "0x00000000219ab540356cBB839Cbe05303d7705Fa"`
	tests := []struct {
		name, json, want string
	}{
		{"empty", `{}`, "none defined"},
		{"unknown field", `{"a": {"chain_id": 1, ` + contract + `, "genesis_fork_version": "0x00000000", "chainid": 2}}`, "unknown field"},
		{"no chain id", `{"a": {` + contract + `, "genesis_fork_version": "0x00000000"}}`, "chain_id is required"},
		{"bad contract", `{"a": {"chain_id": 1, "deposit_contract": "0x12", "genesis_fork_version": "0x00000000"}}`, "deposit_contract"},
		{"bad fork version", `{"a": {"chain_id": 1, ` + contract + `, "genesis_fork_version": "0x00"}}`, "genesis_fork_version"},
		{"shared chain id", `{"a": {"chain_id": 1, ` + contract + `, "genesis_fork_version": "0x00000000"},
			"b": {"chain_id": 1, ` + contract + `, "genesis_fork_version": "0x00000000"}}`, "share chain_id 1"},
	}
	for _, tt := range tests {
		if _, err := parsePresets([]byte(tt.json)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error %v, want %q", tt.name, err, tt.want)
		}
	}
}

func TestNames(t *testing.T) {
	if got := names(); got != "hoodi, mainnet" {
		t.Errorf("names %q", got)
	}
}
