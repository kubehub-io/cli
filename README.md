# kubehubcli

`kubehubcli` is the command-line tool for KubeHub: it prepares hosts as
Kubernetes nodes and operates clusters through the KubeHub API. Use it to
inspect a host, join it to a cluster (with optional sandbox runtimes),
create and inspect clusters, download cluster credentials such as the CA
certificate, and tear everything down cleanly — interactively or from
scripts and CI.

## Features

- **Cluster lifecycle** — create (from a JSON/YAML spec file or flags),
  inspect, reconcile, delete, and download the cluster CA, with
  machine-readable `-o json|yaml` output and `--wait` readiness polling.
- **Node preparation** — host inspection, one-shot `setup` (create a
  cluster and join this host), `node join`, software reconcile, and
  `reset`/`destroy` teardown, all gated behind an explicit join plan.
- **Sandbox runtimes** — gVisor (runsc) installed by default, CRI-O via
  `--container-runtime-endpoint`, and opt-in smolvm (KVM-based) via
  `--install-smolvm`.
- **Script-friendly** — stdout carries only the result document, logs go
  to stderr, structured output is stable across releases, and
  `--yes`/`--token` make every command non-interactive-capable.

## Installation

Download the release binary for your architecture:

```sh
ARCH="$(uname -m | sed 's/aarch64/arm64/')"
curl -fsSL -o kubehubcli \
  "https://github.com/kubehub-io/cli/releases/latest/download/cli_Linux_${ARCH}"
chmod +x kubehubcli
sudo install -m 0755 kubehubcli /usr/local/bin/kubehubcli
kubehubcli --version
```

Or build from source (Go 1.26+):

```sh
go build -o kubehubcli ./cmd/kubehubcli
```

## Authentication and configuration

Most commands talk to the KubeHub API. Authentication options, in order
of precedence:

- `--token <token>` — pass a bearer token directly (ideal for CI).
- Browser OAuth2 flow (default when no token is configured).
- `--device-mode` — force the device authorization flow instead of
  opening a browser (e.g. on headless hosts).

Server settings are read from `~/.config/kubehubcli/config.yaml`:

```yaml
server: https://api.kubehub.io   # KubeHub API server
issuer: https://login.kubehub.io/realms/Kubehub
client_id: cli
```

The values above are also the built-in defaults, so the file is only
needed for non-default deployments.

## Quick start

### Create a cluster

From a spec file (JSON or YAML, detected by extension):

```yaml
# spec.yaml
metadata:
  name: demo
spec:
  region: us-west-2
  network:
    cni: cilium
  storageProfile:
    backend: local-path-provisioner
  monitoringProfile:
    enabled: true
  managedControllerProfile:
    enabledControllers: ["cnpg"]
```

```sh
kubehubcli cluster create --from-spec spec.yaml --wait -o json | jq -r .status.publicDns
```

Or with flags (mutually exclusive with `--from-spec`):

```sh
kubehubcli cluster create --name demo --location us-west-2 --cni cilium \
  --storage longhorn --wait -o json | jq -r .status.publicDns
```

`--wait` polls until `status.publicDns` is populated (timeout via
`--wait-timeout`, default `10m`). Add `--reconcile` to merge the
requested settings onto an already-existing cluster instead of failing.

### Inspect a cluster and talk to its API server

```sh
kubehubcli cluster info --cluster demo -o json | jq -r .status.publicDns

# Download the cluster CA and point kubectl at it (no insecure flags):
kubehubcli cluster download-ca --cluster demo --out ca.crt
kubectl --server "https://$(kubehubcli cluster info --cluster demo -o json | jq -r .status.publicDns):6443" \
  --certificate-authority=ca.crt get nodes
```

### Prepare and join a node

```sh
# What does this host look like?
kubehubcli inspect
kubehubcli inspect -o json | jq '.kubelet.version'

# One-shot: create a cluster and join this host to it
sudo kubehubcli setup --cluster demo --region us-west-2 --yes

# Or join this host to an existing cluster
sudo kubehubcli node join --cluster demo --yes
```

Joining shows a plan (network setup, configuration, software installs)
and asks for confirmation; pass `--yes` to skip prompts in automation.
Useful join options:

- `--label k=v` / `--annotation k=v` — node labels/annotations (repeatable).
- `--disable-gvisor` — skip the default gVisor (runsc) runtime install
  and its `runtime/gvisor=enabled` label.
- `--install-smolvm` — opt-in smolvm KVM sandbox runtime (labels the node
  `runtime/smolvm=enabled`; requires `/dev/kvm`, e.g. nested
  virtualization on cloud VMs).
- `--container-runtime-endpoint <endpoint>` — use a non-containerd CRI
  runtime, e.g. CRI-O: `--container-runtime-endpoint unix:///var/run/crio/crio.sock`
  (a bare socket path is treated as a unix socket).
- `--bootstrap-only` — minimal join for a host with a pre-installed
  kubelet: writes only PKI, kubeconfigs, kubelet config, and static pod
  manifests, then restarts kubelet. Installs no software and fails early
  when kubelet is not installed. Runtime installs (gVisor/smolvm) are
  forced off in this mode.

### Day-2 operations

```sh
kubehubcli node info --cluster demo                 # list nodes
kubehubcli node info --cluster demo --node <name>   # one node
kubehubcli node reconcile --cluster demo --node <name> --yes
kubehubcli cluster reconcile --cluster demo
kubehubcli cluster delete --cluster demo
kubehubcli reset --cluster demo --yes               # reset this host only
sudo kubehubcli destroy --cluster demo --yes        # reset this host + delete the cluster
```

`reset` removes Kubernetes components from this host (a reboot is
recommended afterwards to clear leftover state). `destroy` additionally
deregisters the node and deletes the cluster, and must run on a joined
node of that cluster.

## Commands

| Command | Description |
|---|---|
| `cluster create` | Create a cluster from flags or a `--from-spec` file |
| `cluster info` | Show cluster information (text, or `-o json\|yaml`) |
| `cluster delete` | Delete a cluster |
| `cluster download-ca` | Download a cluster CA certificate (`ca.crt`) |
| `cluster reconcile` | Reconcile an existing cluster's spec |
| `node join` | Join this host to a cluster |
| `node info` | Show node information (one node, or list all) |
| `node reconcile` | Reconcile node software and state |
| `node delete` | Delete a node from a cluster |
| `setup` | Create a cluster and join this node to it |
| `inspect` | Inspect host information (OS, runtimes, kubelet) |
| `server-info` | Show server metadata, including available regions |
| `reset` | Reset this node (kubeadm-reset equivalent) |
| `destroy` | Reset this node and delete its cluster |

Run `kubehubcli <command> --help` for the full flag list of any command,
and `kubehubcli completion <bash|zsh|fish|powershell>` for shell
completions.

## Global flags

These flags are available on every command, in any position
(before the subcommand, after the group, or after the leaf):

| Flag | Description |
|---|---|
| `-o, --output text\|json\|yaml` | Output format (default `text`) |
| `--token <token>` | Bearer token; skips interactive auth |
| `--device-mode` | Force OAuth2 device flow instead of browser |
| `-v, --verbose` | Verbose output |
| `-y, --yes` / `--accept-all` | Skip all confirmation prompts |
| `--version` | Print the kubehubcli version |

## Output formats and scripting

- **stdout carries only the result.** In `-o json|yaml` mode, stdout
  contains exactly one document — the full API object in wire format
  (e.g. `status.publicDns`, `status.state` for clusters; YAML preserves
  the same canonical keys). Progress, success, deprecation, and error
  messages go to stderr. Human-readable text is the default and may
  evolve; the JSON/YAML shapes are a stable contract.
- Commands exit non-zero on error, with the error printed to stderr and
  stdout left clean, so pipelines fail loudly:

  ```sh
  kubehubcli cluster create --from-spec spec.yaml --reconcile --wait -o json | jq -r .status.publicDns
  kubehubcli -o json cluster info --cluster demo | jq -r .status.publicDns
  ```

- Machine output follows the API wire format, so field names are exactly
  as returned by the KubeHub API (e.g. `status.publicDns` — note the
  lowercase `Dns`).
- `cluster create --from-json` is a deprecated alias of `--from-spec`
  and remains supported; it warns on stderr.

## Component version tracking

Pinned runtime components are re-scanned regularly (with the biweekly
module updates) and adjusted per component strategy — not simply
"latest everything":

| Component | Strategy | Current pin |
|---|---|---|
| containerd | LTS line: stay on 2.3.x, take its max patch | 2.3.9 |
| runc | Previous minor at max patch (upstream `latest-1` support tier: security + significant fixes) | 1.5.4 |
| crictl | Aligned with the mainline Kubernetes version | v1.37.0 (1.37.x) |
| gVisor | Installs from the `latest` channel; minimum-release security floor raised to the latest release at scan time | release-20261225.0 floor |
| smolvm | Fast-evolving: previous minor at its max patch (let the newest minor bake) | 1.44.3 |

Pins live in `pkg/kubehubcli/const.go`. Kubelet/kubectl versions are not
pinned here — they follow the cluster's advertised component version.

## Development

```sh
go build ./...
go vet ./...
go test ./...
```

The API client in `pkg/clientlib/v202611` is generated from
`pkg/clientlib/swagger.yaml` — regenerate and publish with:

```sh
oapi-codegen --package=v202611 --generate types,client \
  -o pkg/clientlib/v202611/client.go pkg/clientlib/swagger.yaml
# then re-apply the manual patch in NewClient: Server: normalizeAPIServer(server),
```

Pull requests are gated by build/vet/test first, then by the E2E
workflow (`.github/workflows/e2e.yaml`), which builds kubehubcli from
the PR head and runs it against a real cluster + VM (requiring the
`Kubehub_TOKEN` and `Instabox_TOKEN` repository secrets). The E2E job is
skipped on Dependabot PRs (GitHub does not pass Actions secrets to
Dependabot-triggered runs); those are gated by build-and-test/CodeQL.
