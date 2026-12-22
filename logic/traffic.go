package logic

import (
	"bytes"
	"context"
	"crypto/mlkem"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/netclient/ncutils"
	"github.com/gravitl/netmaker/schema"
)

// RetrievePrivateTrafficKey retrieves private key of server
func RetrievePrivateTrafficKey() ([]byte, error) {
	mqPrivateKey := &schema.Internal{
		Key: schema.InternalKey_MqPrivateKey,
	}
	err := mqPrivateKey.Get(db.WithContext(context.TODO()))
	if err != nil {
		return nil, err
	}

	return base64.StdEncoding.DecodeString(mqPrivateKey.Value)
}

// RetrievePublicTrafficKey retrieves public key of server
func RetrievePublicTrafficKey() ([]byte, error) {
	mqPublicKey := &schema.Internal{
		Key: schema.InternalKey_MqPublicKey,
	}
	err := mqPublicKey.Get(db.WithContext(context.TODO()))
	if err != nil {
		return nil, err
	}

	return base64.StdEncoding.DecodeString(mqPublicKey.Value)
}

// ErrInvalidMLKEMCiphertext is returned for a host-reported ciphertext of the wrong size.
var ErrInvalidMLKEMCiphertext = errors.New("invalid ML-KEM ciphertext")

// RetrieveMLKEMKey retrieves the server's ML-KEM-768 private key.
func RetrieveMLKEMKey() (*mlkem.DecapsulationKey768, error) {
	seed := &schema.Internal{
		Key: schema.InternalKey_MqMLKEMSeed,
	}
	err := seed.Get(db.WithContext(context.TODO()))
	if err != nil {
		return nil, err
	}

	seedBytes, err := base64.StdEncoding.DecodeString(seed.Value)
	if err != nil {
		return nil, err
	}
	return mlkem.NewDecapsulationKey768(seedBytes)
}

// RetrieveMLKEMPublicKey returns the server's ML-KEM-768 public key, or nil if
// there is none yet. Hosts need it only in register and pull responses.
func RetrieveMLKEMPublicKey() []byte {
	key, err := RetrieveMLKEMKey()
	if err != nil {
		return nil
	}
	return key.EncapsulationKey().Bytes()
}

// SaveMLKEMCiphertext stores the ML-KEM ciphertext reported by host, if it changed.
func SaveMLKEMCiphertext(ctx context.Context, host *schema.Host, ciphertext []byte) error {
	if len(ciphertext) == 0 || bytes.Equal(ciphertext, host.MLKEMCiphertext) {
		return nil
	}
	if len(ciphertext) != mlkem.CiphertextSize768 {
		return fmt.Errorf("%w: size %d", ErrInvalidMLKEMCiphertext, len(ciphertext))
	}
	host.MLKEMCiphertext = ciphertext
	return host.SetMLKEMCiphertext(ctx)
}

// UsesHybridTrafficKey reports whether messages to and from host are encrypted
// with a hybrid key. The version check keeps a downgraded host reachable, and
// the ciphertext check covers a host that upgraded before the server did.
func UsesHybridTrafficKey(host *schema.Host) bool {
	supported, err := VersionLessThan(ncutils.LastClassicTrafficKeyVersion, host.Version)
	return err == nil && supported && len(host.MLKEMCiphertext) > 0
}
