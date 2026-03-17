// Package artifacts embeds the compiled contracts so the Go service can run without Node.js.
package artifacts

import (
	"embed"
	"encoding/json"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

//go:embed *.json
var files embed.FS

var loaded sync.Map // Cache contracts by name. Parsing the same ABI twice gets expensive.

type Contract struct {
	ABI      abi.ABI
	Bytecode []byte
}

// Load panics if an embedded artifact is missing or corrupt. That means the build is broken.
func Load(name string) Contract {
	if c, ok := loaded.Load(name); ok {
		return c.(Contract)
	}
	raw, err := files.ReadFile(name + ".json")
	if err != nil {
		panic(err)
	}
	var f struct {
		ABI      json.RawMessage `json:"abi"`
		Bytecode string          `json:"bytecode"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		panic(err)
	}
	parsed, err := abi.JSON(strings.NewReader(string(f.ABI)))
	if err != nil {
		panic(err)
	}
	c := Contract{ABI: parsed, Bytecode: common.FromHex(f.Bytecode)}
	loaded.Store(name, c)
	return c
}
