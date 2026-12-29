package common

import (
	"crypto/sha256"
	"fmt"
)

// KeySet remembers which keys it has seen. It keeps 16 bytes of the SHA-256 of
// a key and not the key, so its size depends only on how many there are.
type KeySet struct {
	seen  map[[keyDigestBytes]byte]struct{}
	limit int64
}

const (
	keyDigestBytes = 16
	keySetBytes    = 40 // of memory for a key, with its share of the map
)

// NewKeySet makes a set that takes at most limit bytes of memory. There is no
// limit when it is 0.
func NewKeySet(limit int64) *KeySet {
	return &KeySet{seen: map[[keyDigestBytes]byte]struct{}{}, limit: limit}
}

// Add adds a key, and reports whether it was not there before.
func (s *KeySet) Add(key string) (added bool, err error) {
	sum := sha256.Sum256([]byte(key))
	digest := [keyDigestBytes]byte(sum[:])
	if _, seen := s.seen[digest]; seen {
		return false, nil
	}
	if n := int64(len(s.seen)); s.limit > 0 && n*keySetBytes >= s.limit {
		return false, &TooManyKeysError{Keys: n, Limit: s.limit}
	}
	s.seen[digest] = struct{}{}
	return true, nil
}

// TooManyKeysError is the error of a KeySet that is full.
type TooManyKeysError struct {
	Keys, Limit int64
}

func (e *TooManyKeysError) Error() string {
	return fmt.Sprintf("more than %d different keys do not fit in %d bytes of memory", e.Keys, e.Limit)
}
