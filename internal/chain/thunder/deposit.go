package thunder

import (
	"unicode/utf8"

	"github.com/octobocto/drivechain-esplora/internal/chain"
)

// DepositAddress reads the sidechain address that a deposit names. The node
// credits a deposit with an unreadable address to the all-zeros address.
func DepositAddress(raw []byte) chain.Address {
	if !utf8.Valid(raw) {
		return chain.Address{}
	}
	address, err := chain.ParseAddress(string(raw))
	if err != nil {
		return chain.Address{}
	}
	return address
}
