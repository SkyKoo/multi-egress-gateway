# multi-egress-gateway

Single-binary, zero-dependency Go gateway for multi-IP Linux hosts. For each configured egress IPv4 slot, it exposes two matching exit paths that resolve to the **same public IP**:

1. **Authenticated HTTP/HTTPS CONNECT proxy** (`<listen-host>:<proxy_port>`): binds every outbound dial strictly to the slot's IPv4 `LocalAddr`, with constant-time Basic Auth and strict SSRF blocking (rejects loopback, RFC 1918, CGNAT, link-local / cloud metadata `169.254.169.254`, and non-IPv4 destinations).
2. **Transparent Linux L3 network namespace (`ip netns` + `veth` + `iptables SNAT`)**: provisions isolated namespaces (`egress-1`, `egress-2`, ...) with deterministic `/30` links, dedicated `MULTI_EGRESS_FWD` / `MULTI_EGRESS_NAT` chains, and per-namespace `/etc/netns/<name>/resolv.conf`. Workloads such as headless browsers launched via `ip netns exec <name> ...` exit through the slot's public IP with **native UDP/QUIC (HTTP/3)** and no `--proxy-server`.

## Quick Start (Docker)

Configuration lives in [.env.example](.env.example); container build and runtime definitions live in [Dockerfile](Dockerfile) and [compose.yaml](compose.yaml).

```bash
cp .env.example .env
# Edit EGRESS_SLOTS, EGRESS_AUTH_USER, EGRESS_AUTH_PASS, EGRESS_NIC, and EGRESS_LISTEN_HOST
docker compose up -d --build
```

Verify health and slot status:

```bash
curl -s http://127.0.0.1:18090/healthz
curl -s http://127.0.0.1:18090/status
```

Run a command transparently through a provisioned namespace (preserves TCP, UDP, and QUIC):

```bash
ip netns exec egress-1 curl -s https://api.ipify.org
```

Sibling worker containers can execute inside the same namespaces by mounting `/run/netns:/var/run/netns:ro` and `/etc/netns:/etc/netns:ro` (with `iproute2` installed, `CAP_SYS_ADMIN`, and `security_opt: [apparmor:unconfined]` on AppArmor-enabled hosts).

## CLI Usage

```bash
multi-egress-gateway --help
multi-egress-gateway serve
multi-egress-gateway apply-netns
multi-egress-gateway status
multi-egress-gateway remove-netns
```

A systemd unit template is provided in [deploy/systemd/multi-egress-gateway.service](deploy/systemd/multi-egress-gateway.service) for direct host deployment.

## Slot Format

`EGRESS_SLOTS` accepts comma-separated entries:

```text
<name>:<proxy_port>:<bind_ipv4>[:<netns_name>]
```

- Set `EGRESS_NETNS_ENABLED=false` (and omit `:<netns_name>`) to run in pure HTTP/HTTPS CONNECT proxy mode with no Linux networking privileges.
- Set `EGRESS_INTERNAL_ALLOW_CIDR` to allow processes inside a netns to reach specific local callback subnets (e.g., an internal container bridge CIDR) while keeping link-local metadata and all other lateral traffic blocked.

## Build & Test

```bash
go vet ./...
go test -race -count=1 ./...
```
