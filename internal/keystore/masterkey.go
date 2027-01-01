package keystore

import (
	"encoding/binary"
	"fmt"
)

// Master keys that card keys are derived from (table master_keys, package
// derive) are wrapped like the card keys, under the key store's master key.

// WrapMasterKey encrypts a master key for storage, bound to its label and
// algorithm. wrapKeyID names the key it is wrapped with.
func (s *Store) WrapMasterKey(label, alg string, value []byte) (wrapped []byte, wrapKeyID string, err error) {
	w, err := s.wrap.Wrap(value, masterAAD(label, alg))
	if err != nil {
		return nil, "", fmt.Errorf("keystore: wrap master key %s: %w", label, err)
	}
	return w, s.wrap.KeyID(), nil
}

// UnwrapMasterKey is the reverse. The caller zeroizes the value.
func (s *Store) UnwrapMasterKey(label, alg, wrapKeyID string, wrapped []byte) ([]byte, error) {
	v, err := s.wrap.Unwrap(wrapKeyID, wrapped, masterAAD(label, alg))
	if err != nil {
		return nil, fmt.Errorf("keystore: master key %s: %w", label, err)
	}
	return v, nil
}

// TransportValue decrypts a key that came encrypted under a named transport
// key. The caller zeroizes the value.
func (s *Store) TransportValue(w TransportWrapped) ([]byte, error) {
	return s.keyValue(&Key{Wrapped: &w})
}

// masterAAD differs from the label of card keys (aad), so neither decrypts as
// the other.
func masterAAD(label, alg string) []byte {
	b := append([]byte{}, "ota-keystore/master/v1\x00"...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(label)))
	b = append(b, label...)
	return append(b, alg...)
}
