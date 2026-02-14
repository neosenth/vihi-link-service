package codegen

import (
	"crypto/rand"
	"math/big"
)

const alphanum = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// GenerateShortCode returns a random alphanumeric string of length n (unguessable).
func GenerateShortCode(n int) (string, error) {
	b := make([]byte, n)
	max := big.NewInt(int64(len(alphanum)))
	for i := range b {
		idx, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b[i] = alphanum[idx.Int64()]
	}
	return string(b), nil
}
