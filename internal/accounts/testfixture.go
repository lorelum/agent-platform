package accounts

import (
	"sync"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

var testDummyPasswordHash = sync.OnceValues(func() (string, error) {
	return makeDummyPasswordHash(bcrypt.MinCost)
})

// NewForTesting uses real bcrypt at its minimum cost for behavior tests.
func NewForTesting(store Store) (*Service, error) {
	if !testing.Testing() {
		panic("low-cost account hashing is only available in test binaries")
	}
	hash, err := testDummyPasswordHash()
	if err != nil {
		return nil, err
	}
	return &Service{store: store, dummyHash: hash, passwordCost: bcrypt.MinCost}, nil
}
