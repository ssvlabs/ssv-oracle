package wallet

import (
	"crypto/ecdsa"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	typeEnv      = "env"
	typeKeystore = "keystore"
)

// Config holds wallet configuration.
type Config struct {
	Type          string `yaml:"type"`
	PrivateKeyEnv string `yaml:"private_key_env"`
	KeystorePath  string `yaml:"keystore_path"`
	PasswordEnv   string `yaml:"password_env"`
	PasswordFile  string `yaml:"password_file"`
}

// Signer signs Ethereum transactions.
type Signer interface {
	Sign(tx *types.Transaction, chainID *big.Int) (*types.Transaction, error)
	Address() common.Address
	Close() error
}

// zeroKey overwrites the words backing the private scalar D, then sets D to 0.
// D.SetInt64(0) alone would only truncate D, leaving the old words in memory.
//
//nolint:staticcheck // SA1019: clearing D in place has no non-deprecated alternative.
func zeroKey(key *ecdsa.PrivateKey) {
	if key == nil || key.D == nil {
		return
	}
	clear(key.D.Bits())
	key.D.SetInt64(0)
}
