# Static ExtClient PSK (Phase 1 extension)

## Modes

| Mode | Who owns PSK | Storage | Rotation |
|------|--------------|---------|----------|
| NONE | none | — | — |
| STATIC | server | AES-256-GCM ciphertext on ExtClient (`StaticPSKEnc`) | manual regenerate only |
| DYNAMIC | netclient ML-KEM / X-Wing | memory only on hosts | interval / invalidate |

STATIC is an intentional exception to “no server PSK storage.” It applies only to configuration/QR ExtClients that opt in. Host-to-host DYNAMIC PQC remains unchanged and is gated by tenant `EnablePQC` / host `EnablePQC`.

## Naming

In the UI this is labeled **WireGuard Preshared Key (PSK)**, not Post-Quantum. It is classical entropy; host DYNAMIC PQC (ML-KEM) remains a separate feature.

## Opt-in

STATIC PSK is enabled **per ExtClient** via `EnableStaticPQC` (default `false`). There is no org-wide gate for config files. Existing clients stay NONE until explicitly enabled and the config is re-downloaded.

## At-rest crypto

- Plaintext: 32-byte WireGuard PSK (`crypto/rand` / `wgtypes.GenerateKey`)
- KEK: HKDF-SHA256 from server master key + fixed info string + tenant ID
- Ciphertext: base64(nonce || AES-GCM ciphertext) in `StaticPSKEnc`
- Plaintext exists only in memory during generate, decrypt, conf/QR emit, and ingress peer build

List/get APIs redact `PrivateKey` and never expose sealed or plaintext PSK material.

## Distribution

- Conf/QR: when enabled, `[Peer]` includes `PresharedKey = <base64>` (same material the gateway installs)
- Ingress `GetExtPeers`: `PeerConfig.PresharedKey` is the real key when STATIC is on, otherwise a zero key so the gateway clears a previously installed STATIC PSK
- Ingress reassignment or client public-key change rotates to a new PSK and peer-updates both gateways as needed
- Regenerating a STATIC PSK peer-updates the ingress gateway in two steps: first the ExtClient peer is removed so the live WireGuard session is dropped, then a normal peer update adds it back with the new PSK

## Netclient / DYNAMIC interaction

Peers with a non-zero installed PSK are treated as having an external PSK (`HasExternalPSK`). DYNAMIC establish/rotate/invalidate must skip those ExtClient peers. `MergeInstalledPSKs` must not overwrite a non-zero server PSK. STATIC→NONE peer updates send a zero PSK so the gateway clears device state without injecting DYNAMIC material.

## Threat model notes

- STATIC PSK is classical entropy; it is not ML-KEM and has no automatic ~2m rotation
- Conf download and MQTT peer-update channels remain HNDL-exposed unless already protected by TLS / E2E; document residual risk for operators
- Audit events for config download and regenerate must omit secret values (client id, network, user, action, version only)
- Multi-ingress / HA: PSK follows the ExtClient’s single `IngressGatewayID` peer relationship; there is no shared PSK across unrelated peer identities

## Out of scope

- Auto-enabling existing ExtClients
- ML-KEM or automatic rotation for config clients
- Storing DYNAMIC PSKs on the server
- Encrypting the existing ExtClient `PrivateKey` column (follow-up)
