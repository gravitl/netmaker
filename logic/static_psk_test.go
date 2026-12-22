package logic

import (
	"context"
	"os"
	"testing"

	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/scope"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

func TestSealOpenStaticPSKRoundTrip(t *testing.T) {
	prev := os.Getenv("MASTER_KEY")
	t.Cleanup(func() { _ = os.Setenv("MASTER_KEY", prev) })
	_ = os.Setenv("MASTER_KEY", "test-master-key-for-static-psk")

	ctx := scope.WithContext(context.Background(), scope.TenantScope, "tenant-a")
	key, err := GenerateStaticPSK()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := SealStaticPSK(ctx, key[:])
	if err != nil {
		t.Fatal(err)
	}
	if enc == "" {
		t.Fatal("empty ciphertext")
	}
	pt, err := OpenStaticPSK(ctx, enc)
	if err != nil {
		t.Fatal(err)
	}
	var got wgtypes.Key
	copy(got[:], pt)
	if got != key {
		t.Fatal("roundtrip mismatch")
	}

	// Different tenant must not decrypt.
	ctxB := scope.WithContext(context.Background(), scope.TenantScope, "tenant-b")
	if _, err := OpenStaticPSK(ctxB, enc); err == nil {
		t.Fatal("expected decrypt failure across tenants")
	}
}

func TestEnsureAndClearStaticPSK(t *testing.T) {
	prev := os.Getenv("MASTER_KEY")
	t.Cleanup(func() { _ = os.Setenv("MASTER_KEY", prev) })
	_ = os.Setenv("MASTER_KEY", "test-master-key-for-static-psk")

	ctx := scope.WithContext(context.Background(), scope.TenantScope, "tenant-a")
	c := &models.ExtClient{ClientID: "c1"}
	ClearStaticPSK(c)
	if c.EnableStaticPQC || c.StaticPSKEnc != "" {
		t.Fatal("clear failed")
	}
	z, err := ExtClientStaticPSKKey(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if z == nil {
		t.Fatal("expected zero key pointer")
	}
	var zero wgtypes.Key
	if *z != zero {
		t.Fatal("expected zero key when disabled")
	}
}

func TestExtClientStaticPSKKeyEnabled(t *testing.T) {
	prev := os.Getenv("MASTER_KEY")
	t.Cleanup(func() { _ = os.Setenv("MASTER_KEY", prev) })
	_ = os.Setenv("MASTER_KEY", "test-master-key-for-static-psk")

	ctx := scope.WithContext(context.Background(), scope.TenantScope, "tenant-a")
	key, err := GenerateStaticPSK()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := SealStaticPSK(ctx, key[:])
	if err != nil {
		t.Fatal(err)
	}
	c := &models.ExtClient{
		EnableStaticPQC: true,
		StaticPSKEnc:    enc,
	}
	got, err := ExtClientStaticPSKKey(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || *got != key {
		t.Fatal("expected real PSK")
	}
	b64, err := ExtClientStaticPSKBase64(ctx, c)
	if err != nil || b64 == "" {
		t.Fatal("expected base64 psk")
	}

	got, err = ExtClientStaticPSKKey(ctx, &models.ExtClient{
		EnableStaticPQC: true,
		StaticPSKEnc:    "not-valid-ciphertext",
	})
	if err == nil {
		t.Fatal("expected decrypt error")
	}
	if got != nil {
		t.Fatal("decrypt failure must not return a zero key")
	}
}

func TestUniqueStaticPSKs(t *testing.T) {
	a, err := GenerateStaticPSK()
	if err != nil {
		t.Fatal(err)
	}
	b, err := GenerateStaticPSK()
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("PSKs must be unique")
	}
}

func TestRedactExtClientSecrets(t *testing.T) {
	c := &models.ExtClient{
		PrivateKey:      "priv",
		StaticPSKEnc:    "sealed",
		EnableStaticPQC: true,
	}
	RedactExtClientSecrets(c)
	if c.PrivateKey != "" || c.StaticPSKEnc != "" {
		t.Fatalf("secrets not redacted: %#v", c)
	}
	if !c.EnableStaticPQC {
		t.Fatal("EnableStaticPQC should remain for UI")
	}
}
