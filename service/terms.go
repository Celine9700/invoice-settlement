// Package service handles invoice requests, submits transactions, reads
// events and reconciles the journal with the chain.
package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"time"

	"settlement/chain"
	"settlement/fixtures"
)

const cashAsset = "CASH"

// request is the body of POST /instructions.
type request struct {
	Invoice   string `json:"invoice"`
	Buyer     string `json:"buyer"`
	Seller    string `json:"seller"`
	CashCents string `json:"cashCents"`
	ExpiresAt string `json:"expiresAt"`
}

// terms is a validated, normalized request.
type terms struct {
	Invoice   string
	InvoiceNo int64
	Buyer     string
	Seller    string
	Cents     int64
	ExpiresAt time.Time
}

var centsRE = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// ParseCents accepts positive whole cents up to the int64 limit.
// It rejects signs, decimal points, exponents and leading zeros.
func ParseCents(s string) (int64, error) {
	if !centsRE.MatchString(s) {
		return 0, fmt.Errorf("cashCents %q must be a positive whole number of cents", s)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("cashCents %q is out of range", s)
	}
	return n, nil
}

func (r request) parse() (terms, error) {
	var t terms
	var err error
	if t.InvoiceNo, err = fixtures.InvoiceNumber(r.Invoice); err != nil {
		return t, err
	}
	if t.Cents, err = ParseCents(r.CashCents); err != nil {
		return t, err
	}
	at, err := time.Parse(time.RFC3339, r.ExpiresAt)
	if err != nil || at.Nanosecond() != 0 || at.Unix() <= 0 || at.Year() > 9999 {
		return t, errors.New("expiresAt must be an RFC 3339 time in whole seconds")
	}
	t.Invoice, t.Buyer, t.Seller, t.ExpiresAt = r.Invoice, r.Buyer, r.Seller, at.UTC()
	return t, nil
}

// decodeStrict rejects unknown fields and trailing data.
func decodeStrict(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON body")
	}
	return nil
}

func (s *Service) onChain(id, requester string, t terms) (chain.Terms, error) {
	id32, err := chain.ID32(id)
	return chain.Terms{SettlementId: id32, Requester: s.fx.Actor(requester).Address(),
		Buyer: s.fx.Actor(t.Buyer).Address(), Seller: s.fx.Actor(t.Seller).Address(),
		InvoiceId: big.NewInt(t.InvoiceNo), CashCents: big.NewInt(t.Cents), ExpiresAt: uint64(t.ExpiresAt.Unix())}, err
}
