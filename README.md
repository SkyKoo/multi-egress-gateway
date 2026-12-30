# multi-egress-gateway

[English](#english) | [简体中文](#简体中文)

---

## English

Single-binary, zero-dependency Go gateway for multi-IP Linux hosts.

### What Problem It Solves

Cloud VMs can attach multiple secondary private/public IPv4 addresses, yet using them cleanly for both API clients and headless browsers hits two practical gaps:

- **TCP proxies break native UDP/QUIC (HTTP/3)**: passing `--proxy-server` (HTTP CONNECT or SOCKS5) to Chromium-based browsers disables QUIC, which triggers strict anti-bot / timeout checks on targets that expect native HTTP/3.
- **API and browser traffic must share the exact same public IP**: pairing a browser session with backend HTTP calls requires both sides to exit via the same slot IP without leaking onto the host's primary IP.

For each configured IPv4 slot, `multi-egress-gateway` exposes two matched exit paths that always resolve to the **same public IP**:

1. **Authenticated HTTP/HTTPS CONNECT proxy** (`<listen-host>:<proxy_port>`): binds every outbound dial strictly to the slot's IPv4 `LocalAddr`, with constant-time Basic Auth and SSRF blocking (rejects loopback, RFC 1918, CGNAT, link-local / cloud metadata `169.254.169.254`, and non-IPv4 destinations).
2. **Transparent Linux L3 network namespace (`ip netns` + `veth` + `iptables SNAT`)**: provisions isolated namespaces (`egress-1`, `egress-2`, ...) with deterministic `/30` links, dedicated `MULTI_EGRESS_FWD` / `MULTI_EGRESS_NAT` chains, and per-namespace `/etc/netns/<name>/resolv.conf`. Processes launched via `ip netns exec <name> ...` exit through the slot's public IP with **native UDP/QUIC (HTTP/3)** and no `--proxy-server`.

### How It Works

```mermaid
flowchart LR
  API["API Client (HTTP/2 TCP)"] -->|"Basic Auth CONNECT :18101"| Proxy["multi-egress-gateway Proxy (LocalAddr 10.0.0.11)"]
  Browser["Headless Browser (no --proxy-server, ip netns exec egress-1)"] -->|"TCP + UDP/QUIC"| Peer["egress-1 (meg1n: 10.200.0.2/30)"]
  Peer -->|"veth pair"| HostVeth["Host (meg1h: 10.200.0.1/30)"]
  HostVeth -->|"MULTI_EGRESS_FWD + SNAT"| NIC["Host NIC (10.0.0.11/32)"]
  Proxy -->|"TCP src=10.0.0.11"| NIC
  NIC -->|"Cloud 1:1 NAT"| PubIP["Slot 1 Reserved Public IP"]
  HostVeth -.->|"Optional INTERNAL_ALLOW_CIDR (RAW ACCEPT + MASQUERADE)"| Bridge["Local Container Bridge"]
```

- **Same public IP across both paths**: On startup (`serve` / `apply-netns`), `multi-egress-gateway` ensures each slot's secondary private IPv4 (`<bind_ipv4>/32`) is attached to `EGRESS_NIC` without altering the host's primary IP or default route.
  - **Proxy path (TCP)**: Every authenticated CONNECT or HTTP request resolves IPv4 destinations (blocking private/loopback/CGNAT/link-local addresses) and dials out with `net.Dialer{LocalAddr: <bind_ipv4>}`.
  - **Transparent L3 `netns` path (TCP + UDP/QUIC)**: Each netns-enabled slot gets a deterministic `/30` point-to-point subnet carved from `EGRESS_NETNS_CIDR_BASE` (slot 1 → `10.200.0.1` / `10.200.0.2` over `meg1h` / `meg1n`, `lo` set `UP`, default route via host veth). Outbound packets exit `EGRESS_NIC` after `SNAT --to-source <bind_ipv4>`, so both paths carry the exact same source IP into the cloud VPC's 1:1 public IP mapping.
- **Dedicated `iptables` chains (idempotently reconciled)**:
  - `MULTI_EGRESS_FWD` (inserted at `FORWARD #1`): drops link-local / cloud metadata (`169.254.0.0/16`), allows `<host_veth> <-> EGRESS_NIC` (`ESTABLISHED,RELATED` on return), allows any operator-configured `EGRESS_INTERNAL_ALLOW_CIDR`, and default-drops all other lateral traffic from `<host_veth>`.
  - `MULTI_EGRESS_NAT` (inserted at `POSTROUTING #1`): `SNAT --to-source <bind_ipv4>` for outbound traffic on `EGRESS_NIC`, plus `MASQUERADE` on internal bridge callbacks (`EGRESS_INTERNAL_ALLOW_CIDR`) so multi-homed containers never hit asymmetric routing or `rp_filter` drops.
  - `MULTI_EGRESS_RAW` (inserted at `raw PREROUTING #1` only when `EGRESS_INTERNAL_ALLOW_CIDR` is set): accepts strictly-scoped `<host_veth> -> <allowed_cidr>` packets ahead of Docker 28+'s non-bridge `raw PREROUTING` drop rules while leaving conntrack active and external NIC traffic protected.
- **Cross-container sharing & isolated DNS**: Mounting `/run/netns:/var/run/netns:rshared` and `/etc/netns:/etc/netns` propagates namespace handles and per-namespace `resolv.conf` files to the host and sibling containers (which mount both paths `:ro`). When a worker runs `ip netns exec <name> <cmd>`, `iproute2` enters the network namespace via `setns()` and bind-mounts `/etc/netns/<name>/resolv.conf` over `/etc/resolv.conf` in a private mount namespace — preserving native QUIC without modifying host DNS or passing `--proxy-server`.

### Quick Start (Docker)

Configuration lives in [.env.example](.env.example); container build and runtime definitions live in [Dockerfile](Dockerfile) and [compose.yaml](compose.yaml).

```bash
cp .env.example .env
# Edit EGRESS_SLOTS, EGRESS_AUTH_USER, EGRESS_AUTH_PASS, EGRESS_NIC, and EGRESS_LISTEN_HOST
docker compose up -d --build
```

Sibling worker containers can execute inside the same namespaces by mounting `/run/netns:/var/run/netns:ro` and `/etc/netns:/etc/netns:ro` (with `iproute2` installed, `CAP_SYS_ADMIN`, and `security_opt: [apparmor:unconfined]` on AppArmor-enabled hosts).

### Inspecting Managed IPs & Status

```bash
# 1. Health & full slot list (bind_ip, proxy_port, netns, veth, live stats; credentials redacted)
curl -s http://127.0.0.1:18090/healthz
curl -s http://127.0.0.1:18090/status

# 2. Check netns readiness via CLI (exits 0 when all slots are ready)
docker compose exec multi-egress-gateway multi-egress-gateway status

# 3. Verify live public egress IP for a slot (both netns and proxy port should match)
ip netns exec egress-1 curl -4 -s https://api.ipify.org
curl -4 -s -x http://<user>:<pass>@<listen-host>:<proxy_port> https://api.ipify.org

# 4. Inspect host NIC IPv4s, namespaces, and SNAT counters directly
ip -4 -o addr show dev <nic>
ip netns list
iptables -t nat -L MULTI_EGRESS_NAT -nv
```

*(Replace `127.0.0.1:18090` if you changed `EGRESS_HEALTH_ADDR` in `.env`.)*

### CLI Usage

```bash
multi-egress-gateway --help
multi-egress-gateway serve
multi-egress-gateway apply-netns
multi-egress-gateway status
multi-egress-gateway remove-netns
```

A systemd unit template is provided in [deploy/systemd/multi-egress-gateway.service](deploy/systemd/multi-egress-gateway.service) for direct host deployment.

### Slot Format

`EGRESS_SLOTS` accepts comma-separated entries:

```text
<name>:<proxy_port>:<bind_ipv4>[:<netns_name>]
```

- Set `EGRESS_NETNS_ENABLED=false` (and omit `:<netns_name>`) to run in pure HTTP/HTTPS CONNECT proxy mode with no Linux networking privileges.
- Set `EGRESS_INTERNAL_ALLOW_CIDR` to allow processes inside a netns to reach specific local callback subnets (e.g., an internal container bridge CIDR) while keeping link-local metadata and all other lateral traffic blocked.

### Build & Test

```bash
go vet ./...
go test -race -count=1 ./...
```

---

## 简体中文

零第三方依赖的单二进制 Go 多出口网关，适用于挂载了多个 IPv4 出口地址的 Linux 服务器。

### 解决什么问题

当一台云主机分配了多个辅助私网 IP / 预留公网 IP，希望把业务流量隔离到多个独立出口（不污染主 IP、避免单 IP 限流、支持多出口粘性分配）时，常见方案存在两个痛点：

- **常规代理会破坏原生 UDP / QUIC（HTTP/3）**：HTTP CONNECT / SOCKS5 代理仅转发 TCP；给 Chromium / Playwright 等无头浏览器传入 `--proxy-server` 后会自动关闭 QUIC，容易在强制校验 HTTP/3 的目标站点触发超时或风控。
- **后端请求与浏览器必须共用同一公网出口**：浏览器会话与后端 API 调用若落到不同出口 IP，容易出现会话失效或风控拦截。

`multi-egress-gateway` 为配置文件中的每个 IPv4 槽位同时提供**一一对应、出口完全一致的双通道**：

1. **认证 HTTP/HTTPS CONNECT 代理端口**（`<listen-host>:<proxy_port>`）：供 API 客户端使用，出站连接严格绑定到对应槽位的私网 IPv4（`LocalAddr`），内置 Basic Auth 与 SSRF 拦截（屏蔽环回、私网、CGNAT、云元数据 `169.254.169.254` 及非 IPv4 目标）。
2. **透明 Linux L3 网络命名空间（`ip netns` + `veth` + `iptables SNAT`）**：自动为每个槽位创建隔离命名空间（如 `egress-1`、`egress-2`）、`/30` 虚拟网卡对、独立 DNS（`/etc/netns/<name>/resolv.conf`）及专用 `iptables` 链。浏览器进程通过 `ip netns exec <name> ...` 启动，**无需传入 `--proxy-server`**，完整保留原生 TCP 与 UDP/QUIC（HTTP/3）并通过同一公网 IP 出网。

### 实现原理

```mermaid
flowchart LR
  API["API 客户端 (HTTP/2 TCP)"] -->|"Basic Auth CONNECT :18101"| Proxy["multi-egress-gateway 代理 (LocalAddr 10.0.0.11)"]
  Browser["无头浏览器 (无 --proxy-server, ip netns exec egress-1)"] -->|"TCP + UDP/QUIC"| Peer["egress-1 (meg1n: 10.200.0.2/30)"]
  Peer -->|"veth 虚拟网线"| HostVeth["宿主机 (meg1h: 10.200.0.1/30)"]
  HostVeth -->|"MULTI_EGRESS_FWD + SNAT"| NIC["宿主机出网网卡 (10.0.0.11/32)"]
  Proxy -->|"TCP 源地址=10.0.0.11"| NIC
  NIC -->|"云 VPC 1:1 NAT"| PubIP["槽位 1 独立公网 IP"]
  HostVeth -.->|"可选 INTERNAL_ALLOW_CIDR (RAW ACCEPT + MASQUERADE)"| Bridge["本机容器网桥"]
```

1. **双通道为何能精准落到同一个公网 IP**
   - 启动时（`serve` / `apply-netns`），程序幂等检查并把各槽位的辅助私网 IP（`<bind_ipv4>/32`）挂到 `EGRESS_NIC` 上，完全不改宿主机主 IP 和默认路由。
   - **代理通道（TCP）**：校验 Basic Auth 与 IPv4 SSRF 策略（拦截私网/环回/CGNAT/云元数据）后，底层通过 `net.Dialer{LocalAddr: <bind_ipv4>}` 强制以该槽位辅助私网 IP 发起出站连接。
   - **透明 L3 `netns` 通道（TCP + UDP/QUIC）**：从 `EGRESS_NETNS_CIDR_BASE` 为每个槽位按序号切出确定性 `/30` 点对点子网（例如槽位 1 分配 `meg1h` `10.200.0.1/30` ↔ `meg1n` `10.200.0.2/30`），在命名空间内拉起 `lo` 并将默认路由指向 `meg1h`。命名空间内的全部三层流量（TCP、UDP、QUIC、ICMP）经 `EGRESS_NIC` 离开宿主机时由 `SNAT --to-source <bind_ipv4>` 改写源地址。两端出网卡时的源私网 IP 完全一致，经云厂商 1:1 NAT 映射后即呈现为同一个独立公网 IP。

2. **三条专用 `iptables` 链的分工（启动时幂等清空重建，卸载时完整清理）**
   - **`MULTI_EGRESS_FWD`**（挂在 `filter FORWARD` 第 1 位）：按顺序拦截链路本地与云元数据 `169.254.0.0/16` → 放行已配置的 `EGRESS_INTERNAL_ALLOW_CIDR` 内部回调及其回包 → 放行 `<host_veth> <-> EGRESS_NIC` 公网流量与 `ESTABLISHED,RELATED` 回包 → 末尾对 `<host_veth>` 做默认 `DROP`，阻止任何未授权横向访问。
   - **`MULTI_EGRESS_NAT`**（挂在 `nat POSTROUTING` 第 1 位）：出 `EGRESS_NIC` 的流量做 `SNAT --to-source <bind_ipv4>`；发往 `EGRESS_INTERNAL_ALLOW_CIDR`（非外网网卡）的内部回调流量做 `MASQUERADE`，避免同时接入多个 Docker 网络的目标容器触发非对称路由或 `rp_filter` 丢包。
   - **`MULTI_EGRESS_RAW`**（仅配置 `EGRESS_INTERNAL_ALLOW_CIDR` 时挂在 `raw PREROUTING` 第 1 位）：Docker 28+ 默认在 `raw PREROUTING` 丢弃来自非网桥接口直达容器私网 IP 的报文；该链仅对 `<host_veth> -> <allowed_cidr>` 显式 `ACCEPT`（保留 conntrack，不影响外网网卡的原有防护）。

3. **跨容器复用 `netns` 与独立 DNS 机制**
   - 网关容器通过 `/run/netns:/var/run/netns:rshared` 与 `/etc/netns:/etc/netns` 将命名空间句柄与每命名空间 `resolv.conf` 传播到宿主机；同机工作容器只需以只读（`:ro`）挂载这两个目录即可看到全部 `egress-*`。
   - 执行 `ip netns exec <name> <cmd>` 时，`iproute2` 会通过 `setns()` 切换目标进程的网络命名空间，并在进程私有挂载命名空间内把 `/etc/netns/<name>/resolv.conf` 自动绑定覆盖到 `/etc/resolv.conf`——既不会污染宿主机或容器本身配置，又让浏览器无需 `--proxy-server` 直接完成原生 QUIC/HTTP3 建连。

### 快速启动（Docker）

配置模板见 [.env.example](.env.example)，构建与编排见 [Dockerfile](Dockerfile) 和 [compose.yaml](compose.yaml)：

```bash
cp .env.example .env
# 按需修改 EGRESS_SLOTS、EGRESS_AUTH_USER、EGRESS_AUTH_PASS、EGRESS_NIC、EGRESS_LISTEN_HOST
docker compose up -d --build
```

同机其他工作容器只需只读挂载 `/run/netns:/var/run/netns:ro` 与 `/etc/netns:/etc/netns:ro`（安装 `iproute2`、授予 `CAP_SYS_ADMIN`，启用 AppArmor 的宿主机补充 `security_opt: [apparmor:unconfined]`），即可直接通过 `ip netns exec <name>` 复用对应出口。

### 如何查看项目管理的 IP 与运行状态

> 以下示例中的 `127.0.0.1:18090` 为默认 `EGRESS_HEALTH_ADDR`，若在 `.env` 中改了监听端口请相应替换。

1. **查看全部槽位清单、绑定私网 IP、netns 状态与实时请求计数（推荐）**：

   ```bash
   curl -s http://127.0.0.1:18090/status
   ```

   返回 JSON（已自动脱敏，不含代理密码），包含每个槽位的 `name`、`proxy_port`、`bind_ip`（绑定私网 IP）、`netns`（命名空间名）、`host_veth`、`host_ip`/`peer_ip`、`netns_ready` 及实时统计 `stats`（`active_conns`、`total_requests`、`total_blocked`、`total_auth_fail`、`total_dial_err`）。健康探活可直接查：

   ```bash
   curl -s http://127.0.0.1:18090/healthz
   ```

2. **通过 CLI 自检各槽位 `netns` 是否就绪**：

   ```bash
   docker compose exec multi-egress-gateway multi-egress-gateway status
   ```

   全部就绪返回退出码 `0`，任一槽位缺失则返回 `1`。

3. **实测某个槽位实际映射出的公网 IP（核对代理口与 `netns` 一致）**：

   ```bash
   # 查看已创建的命名空间列表
   ip netns list

   # 实测透明 netns 的公网出口 IP
   ip netns exec egress-1 curl -4 -s https://api.ipify.org

   # 实测对应 HTTP 代理端口的公网出口 IP（应与上方结果完全相同）
   curl -4 -s -x http://<user>:<pass>@<listen-host>:<proxy_port> https://api.ipify.org
   ```

4. **在宿主机内核层直接核对网卡 IP 与 SNAT 映射及流量计数**：

   ```bash
   # 查看宿主机出网网卡上的全部 IPv4 地址
   ip -4 -o addr show dev <EGRESS_NIC>

   # 查看各槽位到目标私网 IP 的 SNAT 映射与命中包数
   iptables -t nat -L MULTI_EGRESS_NAT -nv
   ```

### 槽位配置格式

`EGRESS_SLOTS` 使用逗号分隔，每项格式为：

```text
<槽位名>:<代理端口>:<绑定私网IPv4>[:<netns名称>]
```

- 仅需 HTTP/HTTPS 代理时，可省略 `:<netns名称>` 并将 `EGRESS_NETNS_ENABLED=false`，此时无需任何 Linux 网络特权。
- 若 `netns` 内进程需要回调同机容器网段（例如内部 Webhook/OTP 回调），可通过 `EGRESS_INTERNAL_ALLOW_CIDR` 按 CIDR 白名单放行；云元数据 `169.254.0.0/16` 与其他横向访问默认拦截。

### 常用命令

```bash
multi-egress-gateway --help        # 查看完整参数、副作用与退出码
multi-egress-gateway serve         # 启动代理服务（启用 netns 时自动对齐命名空间与规则）
multi-egress-gateway apply-netns   # 仅幂等创建/修复辅助 IP、netns、veth、DNS 与 iptables
multi-egress-gateway status        # 检查本机 netns 就绪状态
multi-egress-gateway remove-netns  # 清理托管的 iptables 链、veth 与 netns（保留宿主机网卡 IP）
```

如需直接在宿主机运行，可参考 [deploy/systemd/multi-egress-gateway.service](deploy/systemd/multi-egress-gateway.service)。
