# Netmaker v1.8.5 Release Notes 🚀

## 🚀 What’s New

### 🔐 Post-Quantum Protection (Experimental)

Opt-in **Post-Quantum Protection** adds ML-KEM based WireGuard preshared-key negotiation between netclients. This feature is **experimental** in v1.8.5.

- Enable it tenant-wide (`enable_pqc`) or per host. New hosts follow the tenant setting when the client version supports PQC.
- **Force** on the tenant setting enables PQC on every supported host; turning the tenant setting off disables it everywhere.
- WireGuard PSKs rotate automatically while Post-Quantum Protection is enabled.
- The server relays the PQC handshake between peers. Host-to-host PSK and KEM material stay on the clients.
- **Compatibility** — Post-Quantum Protection requires **netclient v1.8.5 or later**. Older clients keep standard WireGuard peering.
- Defaults to **off**. Existing meshes keep classical WireGuard until you enable it.

### 🔑 WireGuard Preshared Keys for Config Files

Configuration and QR **ExtClients** can opt in to a server-managed **WireGuard Preshared Key (PSK)**.

- Enable per client (`enable_static_pqc`). Existing clients stay without a PSK until you turn it on.
- The PSK is written into the downloaded config / QR and installed on the ingress gateway.
- Requires **Post-Quantum Protection** on the ingress gateway host.
- Regenerating a PSK drops the live session; the client must use the updated config.
- After enabling, **re-download** the config so the client and gateway share the same PSK.
- In the UI this is labeled **WireGuard Preshared Key**. Config-file PSKs use classical entropy. Host-to-host Post-Quantum Protection is a separate setting.

### 🛡️ Hybrid Post-Quantum Control Plane

v1.8.5 hardens the paths clients use to talk to the server.

- **MQTT / traffic keys** — Server and netclient **v1.8.5+** use hybrid **X25519 + ML-KEM-768** keys for encrypted control messages. Older clients keep the previous traffic-key scheme, so mixed-version meshes stay connected.
- **HTTPS / WSS** — Self-hosted compose now ships **Caddy 2.11.9**, which enables **X25519MLKEM768** by default and still falls back to classical TLS.
- Update the Caddy image with the rest of the stack so browsers and clients can negotiate hybrid TLS.

### 📊 Traffic Session Aggregation & User Activity Analytics

Netmaker now turns raw traffic logs into **activity sessions**, so administrators can see who accessed which resources, for how long, and how much data moved — without reading every individual connection log.

- **Sessions instead of raw noise** — Related TCP/UDP connections from the same user or device to the same destination are grouped into one session.
- **What a session shows** — Source, destination, first and last activity, activity duration, number of connections, and uploaded/downloaded bytes.
- **Drill down when needed** — Raw connection logs are kept. Open a session to inspect the underlying flows.
- **Search and filter** — Sessions can be listed by user, device, network, destination, time range, and active/inactive status.
- **When a new session starts** — If the same user or device stays quiet toward that destination for **5 minutes**, the next connection starts a new session. Ongoing traffic, such as a long download, keeps the current session open.

- **Requirements** — Flow logs must be enabled, and ClickHouse must be configured. Session data is built from traffic collected after upgrade.

**Note:** Activity duration is the window of observed network traffic. It is not the time a user spent looking at a website or app. HTTPS page-level activity cannot be determined from these logs.

### 📄 Paginated List APIs

Large inventories can be listed in pages, with search and filters.

These endpoints return `{ data, page, per_page, total, total_pages }`:

- `GET /api/v2/tags` (Pro)
- `GET /api/v2/nameserver`
- `GET /api/v2/dns`
- `GET /api/v2/egress`
- `GET /api/v2/pending_hosts`
- `GET /api/v2/posture_check` (Pro)
- `GET /api/v1/tenants/{tenant_id}/users` (MSP)

The previous unpaginated list endpoints remain available. Egress search also matches peer and tag names.

### 🔎 Device Version Search

Host lists can be filtered and searched by **netclient version**, so you can find devices that still need an upgrade before enabling v1.8.5 features.

### 🔁 Auto-Relay Reset

Administrators can recover auto-relayed connections without resetting the whole network.

- Reset every auto-relayed peer for a node.
- Clear a single auto-relayed peer pair.
- Existing network-wide auto-relay reset remains available.

---

## 🗄️ Database Schema Migration

This release runs **`migration-v1.8.5`**. It backfills **tag membership** into the new `tag_members` table from existing node and ExtClient tag maps.

**What `migration-v1.8.5` does:**

- Creates the `tag_members` table (also auto-migrated with the rest of the schema).
- Copies current node and config-client tag assignments into membership rows.
- Skips remote-access clients (they are not tagged) and missing tags such as the CE gateways tag.

**Upgrade requirement (existing deployments):**

- You **must** run **Netmaker v1.8.0** successfully **before** upgrading to v1.8.5.
- v1.8.5 will **refuse to start** if `migration-v1.8.0` has not completed on a prior v1.8.0 deployment.
- Recommended path: deploy v1.8.0 → confirm the server starts cleanly → then upgrade to v1.8.5.
- Existing databases must already be on **v1.8.0** before this upgrade.

**Also on startup:**

- Schema auto-migration adds PQC, static PSK, and ML-KEM columns.
- When flow logs are licensed, connections/sessions tables and views are created with `IF NOT EXISTS`.
- ClickHouse must support **refreshable materialized views** (the sessions rollup refreshes every 5 minutes). Use a current ClickHouse server.

**Impact:**

- Schema and data are updated automatically on successful startup.
- Downgrades may not be supported after migration.

**👉 Action Required:**

- Confirm `migration-v1.8.0` completed on v1.8.0 before moving to v1.8.5.
- Upgrade netclients to **v1.8.5** before enabling Post-Quantum Protection or expecting hybrid traffic keys.
- If you self-host with compose, update **Caddy** to **2.11.9**.
- Ensure migrations complete, then validate tags, ACLs, config clients, and (if used) flow-log sessions.

For detailed upgrade steps, refer to the official upgrade documentation:

[Server Upgrades](https://learn.netmaker.io/getting-started/server-and-client-management/upgrading-your-client-and-server)

---

## 🧰 Improvements & Fixes

- **API keys on MSP** — API key auth now binds tenant scope from the key on multi-tenant installs, so requests succeed when `X-Tenant-ID` is omitted.

- **Host registration** — Host join proceeds independently of zombie-host checks. New tenants start zombie management; tenant delete stops the worker cleanly.

- **IP pools** — Deleting a network also removes its IP pool and allocations.

- **Node lifecycle** — Node delete is scoped to the node’s tenant. Deleted peers are dropped from node metrics and peer state.

- **Host / ExtClient inventory** — Host list metadata includes OS and version filter values. Config-client responses omit private keys for callers who are neither the owner nor a network admin.

- **Security hardening** — Tighter checks on user create/update, API key network scope, bulk ExtClient access, and host identity. Network graph responses mask ExtClient private keys. Audit logs redact enrollment-key values and other secret fields. The unused server logs API was removed.

- **v1.8.0 maintenance** — This release also includes post-v1.8.0 fixes already published on the v1.8.0 line: host register responses omit the host password hash; ExtClients can reach `ExtraAllowedIPs` of allowed peers; config files stay reachable when All Users is disabled; overlapping egress ACL pairs are de-duplicated.

- **Swagger** — API docs updated for paginated lists, flow sessions, PQC fields, and related filters.

---

## 🐞 Known Issues

- **IPv6-only machines**  
  Netclients cannot currently **auto-upgrade** on IPv6-only systems.

- **Multi-network join performance**  
  Multi-network netclient joins using an **enrollment key** still require optimization.

- **systemd-resolved DNS limitation**  
  On systems using **systemd-resolved in uplink mode**, only the **first 3 entries** in `resolv.conf` are honored; additional entries are ignored. This may cause DNS resolution issues. **Stub mode is recommended**.

- **Post-Quantum Protection is experimental**  
  Post-Quantum Protection for WireGuard is experimental in v1.8.5. Hosts on netclient older than **v1.8.5** cannot enable it. Upgrade those clients first.
  - When it is enabled, clients connected to an **exit node** can run into connectivity issues. Leave Post-Quantum Protection off on exit-node paths until this is resolved.


