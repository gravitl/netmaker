package ncutils

import (
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"

	"golang.org/x/crypto/nacl/box"
)

// LastClassicTrafficKeyVersion is the last release, of both server and client,
// without hybrid (X25519 + ML-KEM-768) traffic keys. Later versions support them.
const LastClassicTrafficKeyVersion = "v1.8.5"

// HKDF labels for DeriveHybridKey. Each direction gets its own key because the
// two directions use different ciphers.
const (
	HybridServerToHost = "netmaker-hybrid-traffic-key-v1 server-to-host"
	HybridHostToServer = "netmaker-hybrid-traffic-key-v1 host-to-server"
)

// DeriveHybridKey derives a 256-bit key from both the X25519 shared secret of
// the two traffic keys and an ML-KEM-768 shared secret, so recovering it
// requires breaking both. ciphertext is the ML-KEM ciphertext that carried
// mlkemSecret, and direction is one of the Hybrid* labels.
func DeriveHybridKey(localPrivate, remotePublic *[32]byte, mlkemSecret, ciphertext []byte, direction string) (*[32]byte, error) {
	if len(mlkemSecret) != mlkem.SharedKeySize || len(ciphertext) != mlkem.CiphertextSize768 {
		return nil, fmt.Errorf("invalid ML-KEM secret or ciphertext size: %d, %d", len(mlkemSecret), len(ciphertext))
	}
	var shared [32]byte
	box.Precompute(&shared, remotePublic, localPrivate)

	secret := make([]byte, 0, len(mlkemSecret)+len(shared))
	secret = append(secret, mlkemSecret...)
	secret = append(secret, shared[:]...)
	key, err := hkdf.Key(sha256.New, secret, ciphertext, direction, 32)
	if err != nil {
		return nil, err
	}
	return (*[32]byte)(key), nil
}

// BoxSealWithKey seals message as a single NaCl box with an already derived
// key: the nonce followed by the box. This is the layout of a one-chunk Chunk
// message. It is never split, so pieces of a message cannot be dropped or
// reordered without detection.
func BoxSealWithKey(message []byte, key *[32]byte) ([]byte, error) {
	var nonce [24]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		return nil, err
	}
	return box.SealAfterPrecomputation(nonce[:], message, &nonce, key), nil
}

// BoxOpenWithKey opens a message sealed by BoxSealWithKey.
func BoxOpenWithKey(encrypted []byte, key *[32]byte) ([]byte, error) {
	if len(encrypted) < 24 {
		return nil, fmt.Errorf("encrypted message too short: %d bytes", len(encrypted))
	}
	decrypted, ok := box.OpenAfterPrecomputation(nil, encrypted[24:], (*[24]byte)(encrypted[:24]), key)
	if !ok {
		return nil, fmt.Errorf("could not decrypt message")
	}
	return decrypted, nil
}
