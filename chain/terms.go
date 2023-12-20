// Package chain defines the terms each party signs and the ledger
// interface the service uses. It also provides a JSON-RPC client.
package chain

import (
	"bytes"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"settlement/artifacts"
)

var settlementABI = artifacts.Load("Settlement").ABI

// Terms mirrors Settlement.Terms. Field order and types must match the ABI.
type Terms struct {
	SettlementId [32]byte
	Requester    common.Address
	Buyer        common.Address
	Seller       common.Address
	InvoiceId    *big.Int
	CashCents    *big.Int
	ExpiresAt    uint64
}

// Domain ties a signature to one contract on one chain.
type Domain struct {
	ChainID  *big.Int
	Contract common.Address
}

var (
	domainType = crypto.Keccak256([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	termsType  = crypto.Keccak256([]byte("Terms(bytes32 settlementId,address requester,address buyer,address seller,uint256 invoiceId,uint256 cashCents,uint64 expiresAt)"))
	cancelType = crypto.Keccak256([]byte("Cancel(bytes32 termsHash)"))
)

func word(n *big.Int) []byte { return common.LeftPadBytes(n.Bytes(), 32) }

func addr(a common.Address) []byte { return common.LeftPadBytes(a[:], 32) }

func (d Domain) digest(structHash []byte) common.Hash {
	sep := crypto.Keccak256(domainType, crypto.Keccak256([]byte("InvoiceSettlement")), crypto.Keccak256([]byte("1")),
		word(d.ChainID), addr(d.Contract))
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, sep, structHash)
}

// TermsHash is the EIP-712 digest both counterparties and the approver sign.
func (d Domain) TermsHash(t Terms) common.Hash {
	return d.digest(crypto.Keccak256(termsType, t.SettlementId[:], addr(t.Requester), addr(t.Buyer), addr(t.Seller),
		word(t.InvoiceId), word(t.CashCents), word(new(big.Int).SetUint64(t.ExpiresAt))))
}

// CancelHash returns a separate digest so consent cannot double as cancellation.
func (d Domain) CancelHash(termsHash common.Hash) common.Hash {
	return d.digest(crypto.Keccak256(cancelType, termsHash[:]))
}

// Sign returns r||s||v with v in {27,28}, the form the contract expects.
func Sign(digest common.Hash, key *ecdsa.PrivateKey) ([]byte, error) {
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		return nil, err
	}
	sig[64] += 27
	return sig, nil
}

func SettleCall(t Terms, buyerSig, sellerSig, approverSig []byte) ([]byte, error) {
	return settlementABI.Pack("settle", t, buyerSig, sellerSig, approverSig)
}

func CancelCall(t Terms, sig []byte) ([]byte, error) { return settlementABI.Pack("cancel", t, sig) }

// ID32 packs an ID such as SET-042 into a bytes32 value for the contract.
func ID32(id string) ([32]byte, error) {
	var out [32]byte
	if id == "" || len(id) > 32 || bytes.IndexByte([]byte(id), 0) >= 0 {
		return out, fmt.Errorf("settlement id %q does not fit bytes32", id)
	}
	copy(out[:], id)
	return out, nil
}

func idString(b [32]byte) string { return string(bytes.TrimRight(b[:], "\x00")) }

var errorABIs = []abi.ABI{settlementABI, artifacts.Load("Policy").ABI, cashABI, invoiceABI}

// RevertName decodes a custom error from any of the contracts.
func RevertName(data []byte) string {
	if len(data) < 4 {
		return "reverted without a reason"
	}
	for _, a := range errorABIs {
		for name, e := range a.Errors {
			if bytes.Equal(e.ID[:4], data[:4]) {
				return name
			}
		}
	}
	return fmt.Sprintf("revert 0x%x", data[:4])
}

var ErrNotFound = errors.New("not found")
