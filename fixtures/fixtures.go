// Package fixtures holds the synthetic actors, their test keys and the opening
// balances shared by the local chain, the service and the tests.
package fixtures

import (
	"crypto/ecdsa"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"settlement/chain"
)

//go:embed actors.json
var actorsJSON []byte

type Actor struct {
	Alias       string   `json:"alias"`
	Institution string   `json:"institution"`
	Roles       []string `json:"roles"`
	Token       string   `json:"token"`
}

func (a Actor) Is(role string) bool { return slices.Contains(a.Roles, role) }

// Key derives a disposable test key from a public alias. Anyone can
// reproduce it. Never use it outside this fixture.
func (a Actor) Key() *ecdsa.PrivateKey {
	k, err := crypto.ToECDSA(crypto.Keccak256([]byte("settlement-fixture/" + a.Alias)))
	if err != nil {
		panic(err)
	}
	return k
}

func (a Actor) Address() common.Address { return crypto.PubkeyToAddress(a.Key().PublicKey) }

type Fixture struct {
	Network         string            `json:"network"`
	ChainID         int64             `json:"chainId"`
	Clock           time.Time         `json:"clock"`
	Actors          []Actor           `json:"actors"`
	OpeningCash     map[string]string `json:"openingCash"`
	OpeningInvoices map[string]string `json:"openingInvoices"`
}

func Load() Fixture {
	var f Fixture
	if err := json.Unmarshal(actorsJSON, &f); err != nil {
		panic(err)
	}
	return f
}

func (f Fixture) Actor(alias string) Actor {
	for _, a := range f.Actors {
		if a.Alias == alias {
			return a
		}
	}
	panic("fixture has no actor " + alias)
}

// Deployment is written by the local chain and read by the service.
type Deployment struct {
	Network   string            `json:"network"`
	ChainID   int64             `json:"chainId"`
	Contracts chain.Addresses   `json:"contracts"`
	Opening   chain.Ref         `json:"opening"`
	Cash      map[string]string `json:"cash"`     // alias to cents
	Invoices  map[string]string `json:"invoices"` // invoice to alias
}

func ReadDeployment(path string) (Deployment, error) {
	var d Deployment
	raw, err := os.ReadFile(path)
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, fmt.Errorf("deployment file %s: %w", path, err)
	}
	return d, nil
}

var invoiceRE = regexp.MustCompile(`^INV-[0-9]{2,9}$`)

// InvoiceNumber maps INV-07 to token 7. Each token has one valid
// spelling, so INV-007 fails.
func InvoiceNumber(s string) (int64, error) {
	if !invoiceRE.MatchString(s) {
		return 0, fmt.Errorf("invoice %q must look like INV-07", s)
	}
	n, err := strconv.ParseInt(s[4:], 10, 64)
	if err != nil {
		return 0, err
	}
	if InvoiceName(n) != s {
		return 0, fmt.Errorf("invoice %q is not in its canonical form %s", s, InvoiceName(n))
	}
	return n, nil
}

func InvoiceName(n int64) string { return fmt.Sprintf("INV-%02d", n) }

//go:embed scenarios.json
var scenariosJSON []byte

// Scenario describes one settlement test. Each Accepted row gives the ID,
// buyer, seller, invoice and price in cents. We calculated the expected
// Cash and Invoices totals by hand.
type Scenario struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Test          string            `json:"test"`
	ExtraInvoices map[string]string `json:"extraInvoices"`
	Accepted      [][5]string       `json:"accepted"`
	Cash          map[string]string `json:"cash"`
	Invoices      map[string]string `json:"invoices"`
}

func Scenarios() []Scenario {
	var s []Scenario
	if err := json.Unmarshal(scenariosJSON, &s); err != nil {
		panic(err)
	}
	return s
}
