// Package deposit decodes the deposit contract's DepositEvent logs and
// verifies deposit signatures.
package deposit

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/accounts/abi"
	blst "github.com/supranational/blst/bindings/go"
)

// eventABI is the deposit contract's only event. None of its fields are
// indexed, so everything is in the log data.
const eventABI = `[{"anonymous":false,"inputs":[
	{"indexed":false,"name":"pubkey","type":"bytes"},
	{"indexed":false,"name":"withdrawal_credentials","type":"bytes"},
	{"indexed":false,"name":"amount","type":"bytes"},
	{"indexed":false,"name":"signature","type":"bytes"},
	{"indexed":false,"name":"index","type":"bytes"}],
	"name":"DepositEvent","type":"event"}]`

var event = func() abi.Event {
	parsed, err := abi.JSON(strings.NewReader(eventABI))
	if err != nil {
		panic(err)
	}
	return parsed.Events["DepositEvent"]
}()

// EventTopic is topic 0 of a DepositEvent log.
var EventTopic = [32]byte(event.ID)

// Event is a decoded DepositEvent.
type Event struct {
	Pubkey                phase0.BLSPubKey
	WithdrawalCredentials [32]byte
	Amount                phase0.Gwei
	Signature             phase0.BLSSignature
	Index                 uint64 // the deposit's position in the contract's tree
}

// Encode ABI-encodes e as the deposit contract's DepositEvent data.
func (e Event) Encode() ([]byte, error) {
	le := func(n uint64) []byte { return binary.LittleEndian.AppendUint64(nil, n) }
	return event.Inputs.Pack(e.Pubkey[:], e.WithdrawalCredentials[:], le(uint64(e.Amount)), e.Signature[:], le(e.Index))
}

// Decode decodes a DepositEvent log's data and checks every field's length.
func Decode(data []byte) (Event, error) {
	values, err := event.Inputs.Unpack(data)
	if err != nil {
		return Event{}, fmt.Errorf("decode DepositEvent: %w", err)
	}
	fields := make([][]byte, len(values))
	for i, v := range values {
		b, ok := v.([]byte)
		if !ok {
			return Event{}, fmt.Errorf("decode DepositEvent: field %d is %T", i, v)
		}
		fields[i] = b
	}
	for i, want := range []int{48, 32, 8, 96, 8} {
		if len(fields[i]) != want {
			return Event{}, fmt.Errorf("decode DepositEvent: %s is %d bytes, want %d", event.Inputs[i].Name, len(fields[i]), want)
		}
	}
	return Event{
		Pubkey:                phase0.BLSPubKey(fields[0]),
		WithdrawalCredentials: [32]byte(fields[1]),
		Amount:                phase0.Gwei(binary.LittleEndian.Uint64(fields[2])),
		Signature:             phase0.BLSSignature(fields[3]),
		Index:                 binary.LittleEndian.Uint64(fields[4]),
	}, nil
}

// domainDeposit is DOMAIN_DEPOSIT.
var domainDeposit = phase0.DomainType{0x03, 0x00, 0x00, 0x00}

// dst is the BLS ciphersuite of Ethereum signatures.
var dst = []byte("BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_")

// Domain returns the deposit signing domain for a network's genesis fork
// version: compute_domain(DOMAIN_DEPOSIT, fork_version, zero root).
func Domain(genesisForkVersion [4]byte) phase0.Domain {
	fd := &phase0.ForkData{CurrentVersion: phase0.Version(genesisForkVersion)}
	root, err := fd.HashTreeRoot()
	if err != nil {
		panic(err) // fixed-size input: cannot fail
	}
	var d phase0.Domain
	copy(d[:4], domainDeposit[:])
	copy(d[4:], root[:28])
	return d
}

// Verify reports whether the deposit's signature is valid for its pubkey,
// withdrawal credentials and amount under domain. A pubkey or signature
// that fails to decompress, or is not in its group, is invalid.
func (e Event) Verify(domain phase0.Domain) bool {
	msg := &phase0.DepositMessage{
		PublicKey:             e.Pubkey,
		WithdrawalCredentials: e.WithdrawalCredentials[:],
		Amount:                e.Amount,
	}
	msgRoot, err := msg.HashTreeRoot()
	if err != nil {
		return false
	}
	signingRoot, err := (&phase0.SigningData{ObjectRoot: msgRoot, Domain: domain}).HashTreeRoot()
	if err != nil {
		return false
	}
	pk := new(blst.P1Affine).Uncompress(e.Pubkey[:])
	if pk == nil {
		return false
	}
	sig := new(blst.P2Affine).Uncompress(e.Signature[:])
	if sig == nil {
		return false
	}
	// Check both points' group membership as part of verification.
	return sig.Verify(true, pk, true, signingRoot[:], dst)
}
