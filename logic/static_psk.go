package logic

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
	"golang.org/x/crypto/hkdf"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const (
	staticPSKInfo = "netmaker/static-extclient-psk/v1"
	staticPSKLen  = 32
)

var (
	ErrStaticPSKNotEnabled    = errors.New("static PSK is not enabled for this extclient")
	ErrStaticPSKMissing       = errors.New("static PSK ciphertext missing")
	ErrStaticPSKDecrypt       = errors.New("failed to decrypt static PSK")
	ErrMasterKeyMissing       = errors.New("server master key is required to seal static PSKs")
	ErrIngressHostPQCDisabled = errors.New("static PSK requires Post-Quantum Protection enabled on the ingress gateway host")
)

// GenerateStaticPSK returns a cryptographically random 32-byte WireGuard PSK.
func GenerateStaticPSK() (wgtypes.Key, error) {
	return wgtypes.GenerateKey()
}

// SealStaticPSK encrypts a PSK for at-rest storage (base64(nonce||ciphertext)).
func SealStaticPSK(ctx context.Context, plaintext []byte) (string, error) {
	if len(plaintext) != staticPSKLen {
		return "", fmt.Errorf("static psk must be %d bytes", staticPSKLen)
	}
	key, err := deriveStaticPSKKEK(ctx)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nil, nonce, plaintext, nil)
	out := make([]byte, 0, len(nonce)+len(ct))
	out = append(out, nonce...)
	out = append(out, ct...)
	return base64.StdEncoding.EncodeToString(out), nil
}

// OpenStaticPSK decrypts a sealed static PSK.
func OpenStaticPSK(ctx context.Context, enc string) ([]byte, error) {
	if enc == "" {
		return nil, ErrStaticPSKMissing
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, ErrStaticPSKDecrypt
	}
	key, err := deriveStaticPSKKEK(ctx)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return nil, ErrStaticPSKDecrypt
	}
	nonce, ct := raw[:ns], raw[ns:]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, ErrStaticPSKDecrypt
	}
	if len(pt) != staticPSKLen {
		return nil, ErrStaticPSKDecrypt
	}
	return pt, nil
}

func deriveStaticPSKKEK(ctx context.Context) ([]byte, error) {
	master := servercfg.GetMasterKey()
	if master == "" {
		return nil, ErrMasterKeyMissing
	}
	tenant := scope.ID(ctx)
	r := hkdf.New(sha256.New, []byte(master), []byte(tenant), []byte(staticPSKInfo))
	out := make([]byte, 32)
	if _, err := io.ReadFull(r, out); err != nil {
		return nil, err
	}
	return out, nil
}

// RequireIngressHostEnablePQC ensures the ExtClient's ingress gateway host has EnablePQC.
func RequireIngressHostEnablePQC(ctx context.Context, ingressGatewayID string) error {
	if ingressGatewayID == "" {
		return ErrIngressHostPQCDisabled
	}
	node, err := GetNodeByID(ingressGatewayID)
	if err != nil {
		return fmt.Errorf("lookup ingress gateway: %w", err)
	}
	host := &schema.Host{ID: node.HostID}
	if err := host.Get(ctx); err != nil {
		return fmt.Errorf("lookup ingress host: %w", err)
	}
	if !host.EnablePQC {
		return ErrIngressHostPQCDisabled
	}
	return nil
}

// EnsureStaticPSK generates and seals a PSK when enabling static PQ for a client.
func EnsureStaticPSK(ctx context.Context, client *models.ExtClient) error {
	if client == nil {
		return errors.New("nil extclient")
	}
	if err := RequireIngressHostEnablePQC(ctx, client.IngressGatewayID); err != nil {
		return err
	}
	key, err := GenerateStaticPSK()
	if err != nil {
		return err
	}
	enc, err := SealStaticPSK(ctx, key[:])
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	client.EnableStaticPQC = true
	client.StaticPSKEnc = enc
	client.StaticPSKVersion++
	if client.StaticPSKVersion < 1 {
		client.StaticPSKVersion = 1
	}
	client.StaticPSKUpdatedAt = &now
	return nil
}

// ClearStaticPSK removes sealed static PSK material from the client.
func ClearStaticPSK(client *models.ExtClient) {
	if client == nil {
		return
	}
	client.EnableStaticPQC = false
	client.StaticPSKEnc = ""
	client.StaticPSKUpdatedAt = nil
	// Keep version so UI/audit can show regenerate count history if desired.
}

// RegenerateStaticPSK mints a new sealed PSK for an already-enabled client.
func RegenerateStaticPSK(ctx context.Context, client *models.ExtClient) error {
	if client == nil {
		return errors.New("nil extclient")
	}
	if !client.EnableStaticPQC {
		return ErrStaticPSKNotEnabled
	}
	return EnsureStaticPSK(ctx, client)
}

// ApplyStaticPSKLifecycle applies enable/disable/regenerate rules around an update.
// Returns true if sealed PSK material or enable flag changed (caller should peer-update).
func ApplyStaticPSKLifecycle(ctx context.Context, old, newClient *models.ExtClient, wantEnable *bool) error {
	if newClient == nil {
		return errors.New("nil extclient")
	}
	enable := newClient.EnableStaticPQC
	if wantEnable != nil {
		enable = *wantEnable
	}

	wasEnabled := old != nil && old.EnableStaticPQC
	ingressChanged := old != nil && old.IngressGatewayID != "" &&
		newClient.IngressGatewayID != "" &&
		old.IngressGatewayID != newClient.IngressGatewayID
	pubChanged := old != nil && old.PublicKey != "" &&
		newClient.PublicKey != "" &&
		old.PublicKey != newClient.PublicKey

	if enable {
		if err := RequireIngressHostEnablePQC(ctx, newClient.IngressGatewayID); err != nil {
			return err
		}
	}

	switch {
	case enable && (!wasEnabled || ingressChanged || pubChanged || newClient.StaticPSKEnc == ""):
		return EnsureStaticPSK(ctx, newClient)
	case !enable && wasEnabled:
		ClearStaticPSK(newClient)
		return nil
	case enable && wasEnabled:
		// Preserve sealed material from old if update path did not carry it.
		if newClient.StaticPSKEnc == "" && old != nil {
			newClient.StaticPSKEnc = old.StaticPSKEnc
			newClient.StaticPSKVersion = old.StaticPSKVersion
			newClient.StaticPSKUpdatedAt = old.StaticPSKUpdatedAt
		}
		newClient.EnableStaticPQC = true
		return nil
	default:
		ClearStaticPSK(newClient)
		return nil
	}
}

// ExtClientStaticPSKKey returns the WireGuard PSK pointer for peer configure:
// non-nil real key when STATIC is on; non-nil zero key when off (clears device PSK).
// Decrypt failures return an error so callers do not push a zero key and wipe
// an installed gateway PSK.
func ExtClientStaticPSKKey(ctx context.Context, client *models.ExtClient) (*wgtypes.Key, error) {
	var zero wgtypes.Key
	if client == nil || !client.EnableStaticPQC || client.StaticPSKEnc == "" {
		z := zero
		return &z, nil
	}
	pt, err := OpenStaticPSK(ctx, client.StaticPSKEnc)
	if err != nil {
		return nil, err
	}
	var k wgtypes.Key
	copy(k[:], pt)
	return &k, nil
}

// ExtClientStaticPSKBase64 returns base64 PSK for conf/QR, or empty if disabled.
func ExtClientStaticPSKBase64(ctx context.Context, client *models.ExtClient) (string, error) {
	if client == nil || !client.EnableStaticPQC || client.StaticPSKEnc == "" {
		return "", nil
	}
	pt, err := OpenStaticPSK(ctx, client.StaticPSKEnc)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(pt), nil
}

// RedactExtClientSecrets clears private key and sealed PSK from API responses.
func RedactExtClientSecrets(c *models.ExtClient) {
	if c == nil {
		return
	}
	c.PrivateKey = ""
	c.StaticPSKEnc = ""
}

// StaticPSKVersionU32 is a helper for stable encoding in tests.
func StaticPSKVersionU32(v int) uint32 {
	if v < 0 {
		return 0
	}
	return uint32(v)
}

// EncodeStaticPSKMeta packs version for optional future AAD (unused currently).
func EncodeStaticPSKMeta(version int) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, StaticPSKVersionU32(version))
	return b
}

// SchemaStaticPSKFields copies sealed fields onto a schema extclient.
func SchemaStaticPSKFields(dst *schema.Extclient, src *models.ExtClient) {
	if dst == nil || src == nil {
		return
	}
	dst.EnableStaticPQC = src.EnableStaticPQC
	dst.StaticPSKEnc = src.StaticPSKEnc
	dst.StaticPSKVersion = src.StaticPSKVersion
	dst.StaticPSKUpdatedAt = src.StaticPSKUpdatedAt
}

// ModelStaticPSKFields copies sealed fields onto a models extclient.
func ModelStaticPSKFields(dst *models.ExtClient, src *schema.Extclient) {
	if dst == nil || src == nil {
		return
	}
	dst.EnableStaticPQC = src.EnableStaticPQC
	dst.StaticPSKEnc = src.StaticPSKEnc
	dst.StaticPSKVersion = src.StaticPSKVersion
	dst.StaticPSKUpdatedAt = src.StaticPSKUpdatedAt
}
