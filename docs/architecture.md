# NOCA CLI Architecture

## System Overview

NOCA CLI is a Go/Cobra-based operational CLI for the NOCA computer-use agent. It provisions managed sandboxes and BYOVM targets through OpenShell, manages multi-model inference routing through the NOCA Model Router with optional NeMo Guardrails input checks, and provides a persisted harness task surface through `noca task`.

It has two distinct roles:

- **Operator / admin surface** — provisioning sandboxes, managing BYOVM targets, configuring inference routing, viewing logs, and using Lite direct-service commands.
- **Machine-oriented task surface** — in the current managed flow, launching `python3 -m noca_agent` (native) or `/app/run_with_harness.py` (Codex) inside a sandbox via `openshell sandbox exec`, tracking the active task ID locally, and enforcing a single active task per sandbox.

The managed task-execution path is `noca task start <target> --task-id <id> [--query "..."]`, which runs the harness inside the sandbox and stores task metadata in the local sandbox registry.

![Implemented NOCA architecture](architecture.svg)

The `architecture.svg` diagram shows the implemented command, sandbox, VM-service, and inference paths. Task control uses scoped OpenShell execution and persisted agent state.

### OpenShell v0.1.4 gateway boundary

NOCA provisions and manages exactly one OpenShell `v0.1.4` gateway and uses the default workspace for sandbox creation. Its manifest accepts only `ownership: owned` and binds all gateway and sandbox operations to the recorded name and endpoint, independent of OpenShell's externally selected registration. The isolated launchd or systemd user service uses a persisted Unix `DOCKER_HOST`, TLS and mTLS user RPC authorization and OpenShell-managed sandbox bearer tokens, file-backed gateway JWT signing keys, and the digest-pinned supervisor image.

The service identity is deterministically derived from the canonical managed gateway directory. Manifest schema 1 records that directory's full hash, the canonical SQLite database path, and the exact service-definition hash. Lifecycle commands reconcile the real service, process, listener, and database holders under one mutation lock. They accept ownership only after exact executable, UID, configuration, database, port, and root checks; foreign or ambiguous processes fail closed. A stopped state is written only after the service, PID, listener, and database handle have all disappeared.

New gateway creation is manifest-first. NOCA renders and hashes the config, environment, and platform service definition in memory, atomically publishes a create-only `provisioning` manifest, and only then materializes those files. A provisioning manifest permits a planned artifact to be absent so a crash can resume, but any artifact that exists must match its recorded hash; later lifecycle states require the complete recorded file set.

Manifest schema 1 is specific to this NOCA implementation and is independent of OpenShell’s gateway TOML schema 2. Validation requires the exact supported OpenShell version and complete ownership metadata. Incompatible manifests and unowned services are rejected.

The same binding covers harness tasks, managed log refreshes, router probes and OpenShell provider/settings configuration, and VM unlink cleanup. Sandbox records with both gateway fields absent derive their scope from the manifest without being rewritten. One-sided or conflicting bindings are treated as drift and rejected before OpenShell runs. The router itself remains independently usable: if no valid managed gateway can be resolved, OpenShell configuration is skipped with a warning.

Sandbox ownership labels and the local installation ID remain recovery and drift-detection metadata. After confirmation, gateway destroy inventories every workspace, deletes every sandbox hosted by the managed gateway, clears the local registry, then removes the exact service, registration, and gateway state. The pinned binary cache remains.

OpenShell `sandbox create --output json` waits for the upstream Ready transition. NOCA waits synchronously, verifies the returned object with one structured read-back, and persists `sandboxes.yaml` only after identity, labels, workspace, and phase match.

## Three-Layer Architecture

### Harness Layer (External)

External automation or a human operator can invoke NOCA commands with arguments and read command output and exit status. Task read commands return formatted JSON payloads; the CLI does not expose a general-purpose streaming stdout event protocol.

An external orchestrator may launch separate CLI processes. The agent persists execution events in SQLite; task read commands retrieve those records. Raw process output is stored separately in each task's `agent.log`.

### NOCA CLI Layer

The CLI product is broader than the currently implemented managed task surface. Its responsibilities are:

- **Cobra command surface** — structured commands for task execution, sandbox lifecycle, inference routing, log viewing, and Lite actions.
- **Managed Task Launcher** — launches `/app/run_with_harness.py` inside a sandbox via `openshell sandbox exec`, waits for harness status, and records active task metadata locally.
- **Single-Task Guard / Stop Flow** — rejects conflicting task starts on the same sandbox and can stop the tracked task with `noca task stop`.
- **Sandbox Manager** — provisions, edits, destroys, and inspects managed sandbox targets through OpenShell.
- **Inference Control Plane** — manages the NOCA Model Router, provider credentials, route aliases, and optional NeMo Guardrails input checks for multi-model inference through the fixed HTTP router endpoint.
- **Parser Enablement Control** — stores per-sandbox parser state and rewrites only `[parser].enabled` in the sandbox agent config.
- **Service Proxy / Lite Interface** — exposes a direct operator path to computer/browser/terminal services for `task view` / `task send` workflows.
- **Interactive UX** — Bubbletea/Lipgloss TUI for logs and operator-oriented inspection.

At the current managed-task boundary, the CLI does **not** own the in-sandbox workflow itself, but it does own the local record of linked VM metadata and active task metadata in `~/.noca/sandboxes.yaml`.

### OS Execution Layer

Two target modes are supported for task execution, plus a shared inference plane:

#### Managed Sandboxes (via OpenShell)

```
┌─────────────────────────────────────────────────┐
│  OpenShell Sandbox Manager                      │
│                        provisions (setup phase) │
│  ┌─────────────────┐  ┌─────────────────┐      │
│  │ Sandbox 1       │  │ Sandbox 2       │ ...  │
│  │ ┌─────────────┐ │  │ ┌─────────────┐ │      │
│  │ │ NOCA         │ │  │ │ NOCA         │ │      │
│  │ │ Agent       │ │  │ │ Agent       │ │      │
│  │ ├─────────────┤ │  │ ├─────────────┤ │      │
│  │ │ Tool Svcs   │ │  │ │ Tool Svcs   │ │      │
│  │ └─────────────┘ │  │ └─────────────┘ │      │
│  └─────────────────┘  └─────────────────┘      │
└─────────────────────────────────────────────────┘
```

[NVIDIA OpenShell](https://github.com/NVIDIA/OpenShell) provisions isolated sandboxes. Each sandbox contains:

- A **NOCA Agent** runtime
- Sandbox-local config pointing tool traffic at either `services-vm` or a linked VM IP
- Optional sandbox-local parser enablement through `[parser].enabled`
- **Tool Services** connectivity that is expected to terminate on a separate services VM

Sandbox provisioning is a setup-phase operation (`noca sandbox create` or equivalent). New default sandboxes record `agent_runtime: native`; task commands run `python3 -m noca_agent` through scoped `openshell sandbox exec`. Lite sandboxes are native too and run the agent's `lite-*` commands. Existing unmarked sandboxes keep `/app/run_with_harness.py`, and Codex uses `/app/run_with_harness.py` with the native SQLite task-store command envelope. The services VM is provisioned separately and is not part of `sandbox create`.

Before `openshell sandbox create`, the CLI prepares Docker access for the sandbox base image. By default this is `ghcr.io/nvidia/noca:latest`; `noca sandbox create --base-tag v0.0.1` pins it to `ghcr.io/nvidia/noca:v0.0.1`. When a pull is required for a `ghcr.io` image and `NOCA_REGISTRY_USERNAME`/`NOCA_REGISTRY_TOKEN` are set, Docker logs into `ghcr.io` with them using a temporary `DOCKER_CONFIG`; otherwise the pull uses the operator's Docker credentials. If the GHCR package is private, operators need a GitHub token with `read:packages` or a `gh`-based Docker login. Repository and package visibility are separate settings. The optional Codex image uses the locally built `noca-codex:local` with a default pull policy of `never`; build it before creating a Codex sandbox. The default pull policy always refreshes an untagged image or `:latest`, while a versioned tag or digest is pulled only when absent. `--pull-policy always|missing|never` overrides that choice. The temporary Docker config is passed to OpenShell only after registry authentication and is removed after creation, while pulled image layers remain in the local Docker daemon cache. This registry flow is independent of the VM service-package credentials. When `AWS_ENV=1`, the CLI instead uses the pre-pulled local image `noca-agent:latest` and skips registry login and pulling for default native creation. Lite sandboxes use `noca-agent:latest` too; Codex mode uses `noca-codex:local` too. An explicit `--agent-image` uses the selected registry and normal pull policy.

Before native sandbox creation, Cosign verifies the selected manifest digest with the embedded `security/cosign.pub`. The build's `FROM` and sandbox record use that verified digest. Signature failure stops creation before OpenShell is called; cached images are also checked. Registry credentials remain available to Cosign until creation finishes and are then removed. Lite sandboxes use the native image and are verified the same way; the Codex image is outside this key's scope. See [Signed agent setup](signed-agent.md) for signature repositories and the explicit private-signature transparency-log limitation.

VM service packages are GitHub Release assets in `NVIDIA/NOCA`. Release tags use `services-v<version>` or `v<version>`, while assets use `noca-controllers-<platform>-v<version>.<extension>` plus `.manifest.json`. An unset or `latest` version selects the newest published service version containing both assets for the target platform, including prereleases. Drafts, unrelated tags, and releases without the required pair are skipped. An explicit version looks up its matching release tag after the cache is checked. Requests start anonymously; a GitHub `401`, `403`, or `404` permits one retry using `GH_TOKEN`, `GITHUB_TOKEN`, or the active GitHub CLI credential. Authenticated asset downloads use the asset API with `Accept: application/octet-stream`. Tokens are limited to HTTPS `api.github.com` and `github.com` on the default HTTPS port and stripped on redirects elsewhere. Advertised SHA-256 digests are checked before mandatory signed-manifest verification. `service_release_api_url` or `SERVICE_RELEASE_API_URL` can override the default release API.

The VM service-package resolver also branches on `AWS_ENV=1`. Cache hits continue to use `~/.noca/cache/services`. On a cache miss, AWS mode builds the platform-specific archive name from the explicitly pinned version and downloads it and its `.manifest.json` sidecar with `aws s3 cp` from `service_package_s3_base_uri` (no default; set it or `NOCA_SERVICE_PACKAGE_S3_BASE_URI` to an `s3://` URI). The AWS CLI obtains credentials from the EC2 instance profile. The alternate environment and config settings remain supported. AWS mode does not contact the release API; it requires an explicit version because the S3 layout has no latest-version index.

Both GitHub and S3 service-package flows require signed Ed25519 manifests. The CLI embeds `security/service-package-signing-public.pub` as the trust anchor, verifies the signature and the requested artifact identity, then checks the archive digest and size before publishing the pair to its private cache. Cache hits and the deployment boundary verify the pair again. Signed build fields provide provenance metadata, not an independent attestation of build safety; the build provider does not select a download source or trust key. Missing or invalid manifests prevent deployment. Existing installed services and cloned bases are not retroactively attested by this archive check.

Managed Multipass VM creation is base-clone driven. The durable `noca-vm-base` instance remains stopped and is not stored in `vms.yaml`. Linux service packages are installed under `/opt/noca/services/<version>` so their launchers survive the cloned guest's boot-time cleanup of `/tmp`; after a verified installation, `/opt/noca/services/active-stage.json` records the exact version and path used by later refreshes. When the base exists, `vm create` clones and starts it, rotates the clone's SSH/VNC/service credentials, validates the clone, and registers only the generated clone name. When it is absent, the normal cloud-init, desktop, and service deployment sequence targets `noca-vm-base`; after successful deployment the CLI stops the base, clones it to the generated name, starts and validates the clone, restarts the cloned NOCA service processes with the clone's auth token, and registers that clone. Failures before the base is complete remove the partial base; failures after the base is stopped preserve it and clean up only a partially created clone.

Parser enablement is sandbox state, not VM-link state. `noca sandbox create --parser` and `noca sandbox edit <sandbox> --parser/--no-parser` rewrite only `[parser].enabled` in `/app/config/config.toml`. VM link/unlink rewrites `[services].base_host` and must preserve parser state. Parser endpoint, model, credentials, and timeout remain owned by the packaged NOCA agent config.

**Flag validation:**
- `--lite` cannot be combined with `--codex`. `--base-tag` and `--agent-image` work with `--lite`; `--agent-image` must be `noca-codex:local` when combined with `--codex`; `--base-tag` and `--parser` cannot be combined with `--codex`.
- `--byovm` is not implemented in `sandbox create` and is rejected in every mode; Lite requests run through the managed sandbox with `openshell sandbox exec`.

#### BYOVM — Bring Your Own VM

```
┌──────────────────────────┐     ┌────────────────────────┐
│ Agent Sandbox            │     │ External VM            │
│ (OpenShell-managed)      │────▶│                        │
│                          │ API │ ┌────────────────────┐ │
│ ┌──────────────────────┐ │     │ │ computer_use       │ │
│ │ NOCA Agent            │ │     │ ├────────────────────┤ │
│ │ runtime              │ │     │ │ browser_use        │ │
│ └──────────────────────┘ │     │ ├────────────────────┤ │
└──────────────────────────┘     │ │ terminal_use       │ │
                                 │ └────────────────────┘ │
                                 └────────────────────────┘
```

For users who provide their own VMs:

- All three tool-service APIs (computer use, browser use, terminal use) are deployed to the target VM.
- A NOCA Agent sandbox is still provisioned through OpenShell.
- The agent runtime remains in the OpenShell-managed sandbox and calls the linked VM's computer, browser, and terminal service APIs directly over HTTPS on ports 8000, 8001, and 8002 with the VM CA installed in the sandbox. The CLI uses SSH separately for VM provisioning, validation, and the local noVNC tunnel.
- The desktop tunnel defaults to browser -> local loopback HTTP -> verified SSH -> VM `localhost:6080` (noVNC).
- The CLI exposes the same operator-level VM-link and sandbox-management model regardless of target mode.

Managed VM creation applies an explicit SSH cipher/KEX/MAC baseline to a newly created base and every clone; BYOVM daemon configuration remains owner-managed. Host-key verification uses TOFU with mismatch rejection, with optional out-of-band pre-pinning through `vm trust`. `vm test --ssh-details` reports the negotiated algorithms and verified fingerprint. See [SSH transport security](ssh-transport.md).

#### Inference Routing (NOCA Model Router)

Agents call `http://host.openshell.internal:8090/v1` directly. OpenShell authorizes the binary, host, port, and HTTP method/path through the generated `noca_router` policy block. It does not redirect inference or rewrite models. The NOCA router owns model aliases, protocol translation, guardrails, and upstream credentials.

```text
Agent: model alias in JSON or X-Model-Id
  → OpenShell HTTP policy enforcement
  → host.openshell.internal:8090 (native host HTTP router)
  → alias lookup, optional guardrails, protocol translation and credentials
  → configured upstream provider
```

The Model Router is:

- **OpenAI-compatible** — standard chat-completions style proxy
- **Parser-capable** — optional parser-capability routing through `POST /v1/completions` for image-in/parser-JSON-out providers such as NVCF
- **Stateless and config-driven** — route table + provider credentials from `~/.noca/router.yaml`
- **Low overhead** — HTTP rewrite + forward only
- **Hot-reloadable** — route table changes do not require sandbox recreation

Parser execution still happens in the NOCA agent: the computer-control screenshot flow decides whether parser is enabled, calls its configured parser endpoint, and combines parsed elements with vision analysis. When the agent is configured to use the NOCA router, it sends parser requests to `/v1/completions` with `X-Model-Id: noca/parser`; OpenShell permits that standard inference path, and the router uses the alias header to select the parser-capability route. The router posts directly to the parser provider `base_url`, forwards only the screenshot image, and returns parser JSON unchanged. For parser providers, `base_url` is the exact upstream POST target. NOCA services provide raw desktop control and do not contain NVCF/parser client logic.

#### NeMo Guardrails input preflight

Guardrails runs as a separate, operator-managed Python 3.12 Docker service on host loopback, not part of OpenShell, the agent sandbox, or the router process. When enabled, the Go router sends user text from `/v1/chat/completions` and `/v1/responses` to its `/v1/checks` endpoint before forwarding to the selected inference provider. NeMo Guardrails calls a separately configured safety model at a **direct** API endpoint; sending that check back through the NOCA router would create a loop. The route's inference model and the Guardrails safety model are independent.

A passed check allows the original request to continue to the upstream provider. A blocked check returns HTTP 403; a modified, unknown, failed, or unavailable check returns HTTP 503 instead of forwarding unchecked text. Non-text user content returns HTTP 400 while input checks are enabled; requests without a user message, such as tool continuations, are outside this input-check scope. This integration does not inspect model output, tool arguments, tool results, images, parser completions, or embeddings.

The `noca guardrail` commands install and manage the container and update the router's Guardrails settings; no manual `router.yaml` edit is required. The service mounts an editable policy from `~/.noca/guardrails/policy/`, publishes only to `127.0.0.1` (port 8000 by default), and takes its safety-model endpoint and API key from the Guardrails configuration. `start` and `enable` verify a real input check before enabling router checks. `disable` deliberately bypasses checks without stopping the service; `stop` leaves an enabled router policy in place, so inference fails closed until the service restarts or checks are explicitly disabled.

## Target controllers

The target runs independent computer, browser, and terminal HTTPS services on ports 8000–8002. Computer input is bound to retained observation state; browser requests use session IDs; terminal operations share a persistent shell. See the [controller overview](controllers.md) and [implementation guides](../controllers/README.md) for request flow, configuration, package compatibility, and lifecycle.

## Command Architecture (Go / Cobra)

The CLI exposes managed task commands plus richer operator/admin commands.



```
noca
├── version                        Print version
├── gateway
│   ├── status                                  Show current OpenShell connectivity
│   ├── start                                   Start the active OpenShell gateway
│   ├── stop                                    Stop the active OpenShell gateway
│   ├── destroy                                 Destroy the active OpenShell gateway
│   ├── info                                    Show managed gateway details
│   └── select <gateway>                        Select the active OpenShell gateway
├── task
│   ├── list    <target>                            List persisted tasks for a target
│   ├── start   <target> --task-id <id> [--query "..."]
│   ├── status  <target> --task-id <id>
│   ├── result  <target> --task-id <id>
│   ├── events  <target> --task-id <id> [--limit N]
│   ├── logs    <target> --task-id <id> [--limit N]
│   ├── pause   <target> --task-id <id>
│   ├── stop    <target> --task-id <id>
│   ├── inject  <target> --task-id <id> --message "..."
│   ├── respond <target> --task-id <id> --request-id <id> --message "..."
│   ├── feedback list|show ...
│   ├── session
│   │   ├── start <target> [--session-id <id>] [--force]        Start Lite session; rejects a running session unless --force ends it as interrupted
│   │   ├── status <target> [--session-id <id>] [--limit <n>]   Show a Lite session and its recent requests
│   │   └── terminate <target> [--status succeeded|failed|interrupted]
│   ├── view    <target>                          Lite screenshot with state_id
│   └── send    <target> --service ... --method ... --path ... [--json] [--param key=value]... [--timeout N] Lite service request
├── router
│   ├── start [--foreground]                       Start the NOCA Model Router
│   ├── stop                                       Stop the router
│   ├── status                                     Show router health + route table
│   ├── route add --alias ... --provider ... --model ... [--capability chat|parser] [--timeout]
│   ├── route list
│   ├── route remove <alias>
│   ├── provider create --name ... --type ... [--base-url] [--api-key-env] [--from-existing] [--api-key-stdin]
│   ├── provider update <name> [--type] [--base-url] [--api-key-env] [--api-key-stdin]
│   ├── provider list
│   ├── provider delete <name>
│   └── probe <sandbox-id>                         Repair policy and probe the host-local router
├── guardrail
│   ├── setup                                      Build the Guardrails image and install its policy
│   ├── configure [--model] [--endpoint] [--api-key-env | --api-key-stdin] [--port] [--timeout-seconds]
│   ├── start                                      Start and verify the service; enable router checks
│   ├── status                                     Show service and router-policy state
│   ├── stop                                       Stop the service; retain fail-closed router policy
│   ├── enable                                     Verify the service and enable router checks
│   └── disable                                    Disable router checks without stopping the service
├── mcp
│   ├── add <name> --summary ... [--url ... | --command ...]
│   ├── check <name> [--sandbox <target>]
│   ├── login <name> [--client-id ...] [--scope ...]
│   ├── logout <name>
│   ├── list
│   └── remove <name>
├── actions                                        Describe Lite service actions and request shapes
└── sandbox
    ├── create [--lite | --codex] [--parser]
    ├── destroy <target>
    ├── edit <target> --parser|--no-parser
    ├── link <sandbox> <vm>                       Persist sticky sandbox-to-VM mapping
    ├── mcp
    │   └── sync <target>                         Synchronize local MCP policy and discovery
    ├── list                                      List tracked sandboxes in a compact table
    ├── status <target>                           Print the parsed live state only (for example `ready`)
    ├── info <target>                             Print the full single-sandbox detail view
    ├── tools <target>                            Print the sandbox tool catalog (Lite: allowed route catalog)
    ├── log <target>
    └── unlink <sandbox>
```

All levels support `--help`. Global flags include `--config`, `--verbose`, and `--output json|text`.

In this branch, the implemented task-execution surface is `noca task ...`.

### Command Surface Conventions

| Surface | Audience | Purpose | Runtime path |
|---|---|---|---|
| `noca task start` | Orchestrators / automation | Start or resume a persisted harness task | `openshell sandbox exec` + `/app/run_with_harness.py`, plus local VM-link preflight |
| `noca task status/result/events` | Orchestrators / automation | Read persisted harness state, result, and events | Harness JSON read commands |
| `noca task pause/stop/inject/respond/destroy` | Orchestrators / automation | Cooperative task control | Harness control commands |
| `noca task feedback/plan` | Orchestrators / automation | Inspect feedback requests and persisted plans | Harness JSON read commands |
| `noca task session/view/send` | Operators / external harnesses | Lite direct-service interface | `openshell sandbox exec` + `python3 -m noca_agent lite-*` |
| `noca gateway ...` | Operators / admin | OpenShell gateway lifecycle and selection | OpenShell gateway operations |
| `noca sandbox create` | Operators / admin | Provision sandbox and exit once creation succeeds | OpenShell sandbox create |
| `noca sandbox mcp sync` | Operators / admin | Strictly reconcile local MCP policy and discovery for an existing sandbox | Host MCP registry + OpenShell policy/registry operations |
| `noca sandbox list` | Operators / admin | Compact table of live sandboxes with reconciled local metadata and regular/Lite interface | OpenShell sandbox list + local registry reconciliation |
| `noca sandbox status` | Operators / admin | Fast state, interface, and parser check | OpenShell refresh + NOCA state parsing |
| `noca sandbox info` | Operators / admin | Full single-sandbox detail dump including regular/Lite interface | OpenShell refresh + rendered metadata |
| `noca sandbox tools` | Operators / harness authors | Discover the tool catalog reported by a specific sandbox image | `openshell sandbox exec` + the Codex wrapper's `tools` command or the native Lite agent's `lite-tools` command; unsupported for full native sandboxes |
| `noca sandbox ...` | Operators / admin | Provisioning, editing, inspection, teardown | OpenShell lifecycle operations |
| `noca router ...` | Operators / admin | Model-router and provider management | Local Go router + OpenShell inference config |
| `noca guardrail ...` | Operators / admin | Manage the separate input-safety service and router check state | Local Docker container + router configuration |
| `noca actions` | Operators / harness authors | Describe Lite service actions and request shapes | Static command metadata |

## Internal Components

```
┌──────────────────────────────────────────────────────────────┐
│                        NOCA CLI                                │
│                     (Go + Cobra command app)                  │
│                                                              │
│  ┌──────────────┐  ┌────────────────────┐  ┌──────────────┐  │
│  │ Auth Manager │  │ Config Store       │  │ TUI / Logs   │  │
│  │              │  │ config.yaml        │  │ Bubbletea    │  │
│  └──────────────┘  │ router.yaml        │  └──────────────┘  │
│                    └────────────────────┘                    │
│                                                              │
│  ┌────────────────────┐  ┌──────────────────────────────┐    │
│  │ Sandbox Manager    │  │ Managed Task Launcher        │    │
│  │ OpenShell create   │  │ sandbox exec + task metadata │    │
│  │ destroy/edit/info  │  │ kill flow + concurrency gate │    │
│  └────────────────────┘  └──────────────────────────────┘    │
│                                                              │
│  ┌────────────────────┐  ┌──────────────────────────────┐    │
│  │ Inference Manager  │  │ Service Proxy / VM Manager   │    │
│  │ router lifecycle   │  │ Lite view/send        │    │
│  │ route table        │  │ SSH provisioning + noVNC     │    │
│  └────────────────────┘  └──────────────────────────────┘    │
└──────────────────────────────────────────────────────────────┘
```

<!-- | **Auth Manager** | Login/logout and credential handling for operator-facing CLI usage. | -->
| Component | Responsibility |
|---|---|
| **Config Store** | Local config under `~/.noca/`, including `config.yaml` and `router.yaml`. `NOCA_REGISTRY_USERNAME` and `NOCA_REGISTRY_TOKEN` provide optional GHCR image credentials; custom registries use the operator's Docker login. `service_release_api_url` selects the GitHub API used for VM packages. Does not store task records. |
| **Gateway Manager** | Wraps OpenShell gateway operations (`status`, `start`, `stop`, `destroy`, `info`, `select`) for operator/admin workflows. |
| **Sandbox Manager** | Wraps OpenShell for sandbox lifecycle (`create`, `destroy`, `edit`, `list`, `status`, `info`) and sandbox metadata (stored in `~/.noca/sandboxes.yaml`). `create` resolves the image pull policy, prepares registry access only when a pull is required, then invokes OpenShell and exits after successful provisioning. Mutable `:latest` defaults to refresh; versioned tags and digests default to cache-on-hit. After provisioning, creation performs best-effort local MCP synchronization: failures are warnings and do not discard the sandbox. `list` treats `openshell sandbox list` as the source of truth for live sandbox inventory, then reconciles `~/.noca/sandboxes.yaml` by merging preserved local metadata for matching sandbox names, importing newly discovered live sandboxes, and pruning stale local-only records that no longer exist in OpenShell. `status` renders the parsed live state only, while `info` renders the full single-sandbox detail view. Sandbox-to-VM link metadata is persisted per sandbox; model aliases are managed with `router route`. In the managed NOCA agent flow, the sandbox manager provisions the sandbox and launches the in-sandbox runtime, while the services VM lifecycle is handled separately. |
| **Sandbox Linker** | Links or unlinks a managed sandbox to a registered VM, persists that relationship in the sandbox registry, rewrites `/app/config/config.toml` inside the sandbox so `[services]` points at the linked VM using HTTPS for Computer, Browser, and Terminal services, uploads the public VM CA, incrementally updates the OpenShell network policy for VM tool-service ports `8000-8002`, and restores the unlinked `services-vm` defaults on unlink. VM records without the required transport are rejected. VM ownership is exclusive at the CLI layer: one VM, one linked sandbox. VM occupancy is derived from sandbox records rather than persisted in both registries. |
| **Managed Task Launcher** | Runs `python3 -m noca_agent` (native) or `/app/run_with_harness.py` (Codex) inside a managed sandbox via `openshell sandbox exec`, records active task metadata, rejects conflicting starts on the same sandbox, and supports cooperative cleanup. |
| **Inference Manager** | Starts/stops the NOCA Model Router, manages provider credentials, and edits alias-to-upstream model routes. |
| **Guardrails Manager** | Builds and runs the separate NeMo Guardrails service, manages its policy and safety-model credentials, verifies checks, and enables or disables the router's input preflight. |
| **MCP Registry and Discovery** | Registers HTTP/SSE endpoints or stdio commands in `~/.noca/mcp/servers.yaml` and reconciles sandbox access from that configuration. The native agent indexes full descriptions locally, exposes server summaries and searches with BM25 through Pydantic AI's deferred loading mechanism. Tool schemas, dispatch, approvals and observations follow the same path for every server. Existing host-side adapters use this registry like any other MCP server. |
| **Lite Request Runner** | Executes Lite `session` / `view` / `send` commands and the Lite tool catalog by invoking the native agent's `lite-*` commands inside managed Lite sandboxes. |
| **Action Catalog** | Static description of Lite service actions and request shapes exposed by `noca actions` (e.g. `POST /mouse/click` with a `state_id` and target). |
| **VM Manager** | Deploys and validates VM/BYOVM service endpoints over SSH. The separate noVNC tunnel forwards desktop traffic; sandbox-to-service calls do not use that tunnel. |
| **TUI / Log Viewer** | Bubbletea/Lipgloss interface for container logs and persisted execution logs. |

### Conditional Local MCP Access

The packaged sandbox policy contains no `allow_local_mcp` grant. The host registry is the source of truth: HTTP/SSE entries produce endpoint permissions and a sandbox discovery file; stdio entries only require the discovery file. A missing or empty registry removes the discovery file before revoking the policy block. Unrelated policy sections, network rules, and registry entries are preserved.

`noca sandbox mcp sync <target>` is strict and intended for existing sandboxes after MCP setup or any registry change. All entries are validated before the first sandbox runtime call, so an invalid registry cannot partially mutate sandbox state. For nonempty state, synchronization applies policy before uploading discovery credentials. Sandbox creation invokes the same operation best-effort and continues with a warning if synchronization fails.

### MCP Transports and Authentication

Server names are identifiers. URLs determine HTTP/SSE transport and network
permissions; commands determine stdio transport on the agent host. Ordinary
hostnames resolve on the CLI host, while the platform's `host.openshell.internal`
alias resolves inside the sandbox. Each endpoint retains its own resolved IP
permission. No server name or tool name selects a special policy.

Registrations can reference environment variables for HTTP headers or stdio
environment settings. These values resolve on the agent host at execution time.
The MCP client uses the selected NOCA registry and standard MCP transports;
it does not read another application's configuration or reuse its login.
OAuth login runs on the CLI host (macOS, Linux or Windows) using the MCP SDK's PKCE flow.
The agent's `mcp_host.py` adapter handles browser launching and OS key protection;
the OAuth protocol and loopback callback are shared across platforms. Its encrypted
credential store stays beside the host registry; sync transfers public OAuth
client settings only. POSIX hosts use owner-only key permissions; Windows uses
current-user DPAPI key protection. Task/check clients refresh local credentials and never
open a browser. Host-to-sandbox credential brokering is not implemented.

## Execution Interfaces

### Autonomous Mode

The currently implemented managed autonomous path is `noca task start <target> --task-id <id> [--query "..."]`.

- `noca task start <target> --task-id <id> [--query "..."]` launches the native module or Codex entrypoint inside the sandbox with `openshell sandbox exec`.
- Managed sandbox query launches require a linked VM first. This is a local preflight check against sandbox metadata, not a live VM reachability guarantee.
- The CLI stores `active_task_id`, `active_task_runs_dir`, and `last_task_start_at` in `~/.noca/sandboxes.yaml`.
- The current CLI implements cooperative task reads and controls through the harness entrypoint.

**Task concurrency model:** One autonomous task reserves a sandbox at a time.
A conflicting start is rejected. A paused or interrupted task retains its
reservation until resumed or stopped; the CLI does not enqueue new tasks.
Use separate sandbox/target pairs for independent concurrent work.

### Lite Mode

Lite mode is the direct-service path for harnesses or operators that want to do their own reasoning.

- Enabled at sandbox creation time with `--lite` (managed sandboxes only). The sandbox runs the native agent image (`ghcr.io/nvidia/noca:latest` by default, Cosign-verified) and records `agent_runtime: native` plus `lite: true`
- Each command runs `python3 -m noca_agent ... lite-<command>` inside the sandbox through `openshell sandbox exec`, the same path as other native commands; the CLI prints the agent's `data` and reports errors as `noca-agent: <code>: <message>`
- `noca task session start <target> [--session-id <id>] [--force]` runs `lite-start`; one session runs at a time, and `--force` ends the running session as `interrupted` before starting a replacement
- `noca task view <target>` runs `lite-view`, which captures a screenshot, saves it under `<state_dir>/lite/<session>/screenshots/<seq>.png`, and returns its `state_id`
- `noca task send <target> --service <computer|browser|terminal> --method <GET|POST|DELETE> --path <service-path> [--json '<body>'] [--param key=value]... [--timeout <seconds>]` runs `lite-request`; `--path` must be a route listed by `noca sandbox tools <target>` (`lite-tools`), and unlisted routes fail with `unknown_route`
- `noca task session status <target> [--session-id <id>] [--limit <n>]` runs `lite-status` and returns the session with its request and error counts and recent requests
- `noca task session terminate <target> [--status succeeded|failed|interrupted]` runs `lite-terminate` (default `succeeded`)
- Sessions and requests are stored in `<state_dir>/lite.sqlite3` inside the sandbox; request bodies are redacted and truncated, and response bodies are not stored
- The external client supplies reasoning and action selection
- Lite sandboxes require `agent_runtime: native` and the native `lite-*` commands
- In the current managed NOCA agent flow, `noca task start <target> --task-id <id> [--query "..."]` launches work inside the sandbox and writes process output to `<runs-dir>/<task-id>/agent.log`
- Before a managed sandbox query launch, the CLI requires a linked VM and uses the sticky host written into `/app/config/config.toml` by the sandbox linker
- The current CLI enforces the single-task-per-target rule by rejecting a new `--query` launch when the target already has a live autonomous task. A conflicting start is refused; there is no target-local task queue.

#### Lite Response Shape

`task view` returns `session_id`, `seq`, `path`, `width`, `height`, `state_id`, `media_type`, and the base64 `screenshot`. `task send` returns:

| Field | Type | Presence | Description |
|---|---|---|---|
| `session_id` | string | always | Running Lite session |
| `seq` | number | always | Request sequence number within the session |
| `service` | string | always | Service group: `computer`, `browser`, or `terminal` |
| `method` | string | always | HTTP method used for the service request |
| `path` | string | always | Service endpoint path |
| `route` | string | always | Name of the matched route in the allowed route catalog (for example `browser.navigate`) |
| `mutating` | boolean | always | Whether the route changes state |
| `status_code` | number | always | HTTP status returned by the service; error statuses are data, not command errors |
| `headers` | object | always | Response headers from the service |
| `body` | any | always | Response body: parsed JSON, text, or `{media_type, base64}` for binary content |

**Session context ownership:** In Lite mode, the CLI maintains no session memory; the agent records the session and its requests inside the sandbox. Each `view` / `send` invocation is independent. The harness is responsible for tracking its own action history, visual context, and reasoning state across calls. In the current managed autonomous path, the workflow runs inside the sandbox and the CLI only tracks local sandbox metadata such as the active task ID.

## Inference Layer

### The Problem

OpenShell network policy permits access to the router; the router selects the upstream model per request. The default router setup used by this repo defines two primary aliases: `noca/planning` and `noca/general`.

### The Solution: NOCA Model Router

A lite, config-driven Go HTTP proxy that presents a single OpenAI-compatible endpoint to OpenShell while routing requests to multiple upstream models based on the `model` alias in the request.

```bash
# Configure upstream providers
noca router provider create --name nvidia-prod --type nvidia --base-url https://integrate.api.nvidia.com --from-existing

# Define alias routes
noca router route add --alias noca/planning --provider nvidia-prod --model '<available-vision-model-id>' --timeout 120
noca router route add --alias noca/general --provider nvidia-prod --model '<available-vision-model-id>' --timeout 60

# Start the host-local HTTP router on fixed port 8090
noca router start

# Verify inference reachability from a sandbox
noca router probe <sandbox-id>
```

### Route Table

The route table lives in `~/.noca/router.yaml`:

```yaml
listen: "127.0.0.1:8090"
routes:
  noca/planning:
    provider: openai-prod
    model: gpt-5
    timeout: 120
  noca/general:
    provider: nvidia-prod
    model: <available-vision-model-id>
    timeout: 60
providers:
  nvidia-prod:
    type: nvidia
    base_url: https://integrate.api.nvidia.com
    api_key_env: NVIDIA_API_KEY
  openai-prod:
    type: openai
    api_key_env: OPENAI_API_KEY
```

The managed router listener is fixed at **127.0.0.1:8090** (loopback only) and the sandbox URL is fixed at **`http://host.openshell.internal:8090/v1`**. Wildcard and LAN listeners fail validation; existing `listen: ":8090"` configurations must be updated. Sandbox access requires the container runtime to forward its host alias to the host loopback. Occupied ports do not trigger fallback or unverified process termination. Model/backend changes remain router-only; they do not require policy changes while this endpoint stays fixed.

### How It Works

1. `noca router start` starts the HTTP proxy on fixed port `8090`, independently of gateway state.
2. Sandbox creation supplies the router access rule through `--policy` and writes `http://host.openshell.internal:8090/v1` into workload configuration. No OpenShell provider/profile attachment is used.
3. OpenShell enforces the originating binary, destination, and HTTP rules without changing the model alias.
4. The router reads `X-Model-Id` first (falls back to body `model` if absent) and looks up the alias in `router.yaml`.
5. For chat and Responses requests, if Guardrails is enabled, the router checks user text through the separate NeMo Guardrails service. That service calls its safety model directly. Only a passed check continues; blocked and failed checks never reach the inference provider.
6. The router rewrites the `model` field to the upstream model ID, injects the correct credentials, and forwards the request.
7. For Anthropic providers, the router performs full protocol translation (OpenAI format ↔ Anthropic format, including streaming).
8. The response returns through the same chain to the sandbox.

### Optional NeMo Guardrails

Guardrails is opt-in and applies to text input on chat and Responses routes, not to parser or embeddings routes. Its managed service is a pinned NeMo Guardrails `0.24.1` image with Python 3.12 and the editable `noca-input` policy. The CLI controls its lifecycle and writes the router check settings; a safety-model endpoint must be independent of the inference router to avoid recursive checks. The router configuration contains the enabled state, local checks URL, policy ID, safety-model ID, and timeout, but not the safety-model API key.

```bash
noca guardrail setup
noca guardrail configure --model <safety-model> --endpoint <direct-api-base-url> --api-key-env NVIDIA_API_KEY
noca guardrail start
noca guardrail status
# To intentionally allow inference without checks:
noca guardrail disable
```

`configure` also accepts `--api-key-stdin`, `--port`, and `--timeout-seconds`; stop the service before reconfiguration. For NVIDIA's hosted endpoint, the API base URL includes `/v1` (for example, `https://integrate.api.nvidia.com/v1`). An environment-backed key must be set when starting the service, while `--api-key-stdin` stores the key in a `0600` file under a `0700` directory. The router receives no safety-model credential. On Unix, start Guardrails as a non-root user: the container uses that user's UID/GID to read the private, read-only policy mount. `start` and `enable` require a working `/v1/checks` call before switching on checks. Once enabled, an unavailable check returns HTTP 503 (fail closed), a blocked check returns HTTP 403, and only a passed check reaches the inference provider. Stopping the container does not silently disable checks; use `noca guardrail disable` only when intentionally accepting unguarded inference. If startup verification fails, the stopped container remains available for `docker logs noca-guardrail`; inspect it before retrying because the next start removes an existing stopped container.

### Provider Types

- **NVIDIA API Catalog** — credentials sourced from `NVIDIA_API_KEY`
- **NVIDIA Cloud Functions** — credentials sourced from `NVCF_API_KEY`
- **OpenAI-compatible** — arbitrary base URL plus API key
- **Anthropic** — credentials sourced from `ANTHROPIC_API_KEY`
- **Local server** — Ollama, vLLM, LM Studio, or host-backed inference reachable from the host

By default, the sandbox package in this repo points its primary LLM calls at `noca/general` and its planning-oriented calls at `noca/planning`.

### Model Alias Ownership

Model aliases are configured router-wide through `noca router route`. The sandbox config selects which aliases its models use. `noca sandbox model` is reserved and does not implement per-sandbox overrides.

```bash
noca router route add --alias noca/planning --provider openai-prod --model gpt-5
noca router route list
```

Inside a sandbox, agent code uses aliases with the `X-Model-Id` header for multi-model routing:

```python
from openai import OpenAI

client = OpenAI(base_url="http://host.openshell.internal:8090/v1", api_key="unused")

# The optional X-Model-Id header takes precedence over the body model
plan = client.chat.completions.create(
    model="noca/planning",
    messages=[...],
    extra_headers={"X-Model-Id": "noca/planning"}
)
general = client.chat.completions.create(
    model="noca/general",
    messages=[...],
    extra_headers={"X-Model-Id": "noca/general"}
)
```

### Design Properties

- **No direct model selection in sandbox code** — agents see aliases only
- **Multi-model routing** — selects aliases from `X-Model-Id` or the JSON `model` field
- **Full protocol translation** — Anthropic requests/responses translated to/from OpenAI format automatically
- **Low overhead** — simple HTTP rewrite and forward, no inference workload inside the router
- **Hot-reloadable** — route and provider updates do not require recreating sandboxes
- **Multi-provider** — different aliases can map to different upstream vendors
- **Policy-authorized** — sandbox creation automatically includes router access
- **Operator-managed** — controlled through the `noca router ...` command group

### Router Command Tree

```
noca router
│
├── start [--foreground]           Start the Model Router proxy
│                                  • Daemonized by default (spawns background process, writes PID file)
│                                  • --foreground runs in the current terminal (Ctrl+C to stop)
│                                  • Independent of gateway; sandbox policy grants access
│                                  • Hot-reloads ~/.noca/router.yaml via fsnotify
│
├── stop                           Stop the Model Router
│                                  • Verifies PID file, listener ownership, and router health
│                                  • Sends SIGTERM, waits 5s, escalates to SIGKILL
│
├── status                         Show router health and configuration
│                                  • Reports: running/stopped, PID, listen address, uptime
│                                  • Prints route table and provider list from router.yaml
│                                  • Supports --output json
│
├── route                          Manage model alias routes
│   │
│   ├── add                        Add a route mapping alias → provider/model
│   │   --alias <alias>              Model alias (e.g. noca/planning)
│   │   --provider <name>            Provider name (must exist in config)
│   │   --model <model-id>           Upstream model ID (e.g. '<available-vision-model-id>')
│   │   [--timeout <seconds>]        Per-request timeout (default: 60)
│   │
│   ├── list                       List all alias-to-model mappings
│   │                              Shows: ALIAS, PROVIDER, MODEL, CAPABILITY, TIMEOUT
│   │
│   └── remove <alias>             Remove a route by alias
│
├── provider                       Manage upstream inference providers
│   │
│   ├── create                     Create a new provider
│   │   --name <name>                Provider name (e.g. nvidia-prod)
│   │   --type <type>                nvidia | nvcf | openai | anthropic | local
│   │   [--base-url <url>]           Override default base URL (required for local)
│   │   [--api-key-env <var>]        Override default env var name for API key
│   │   [--api-key-stdin]            Read a process-local key from stdin, not argv
│   │   [--from-existing]            Validate that the API key env var is already set
│   │
│   │   Preset defaults by type:
│   │     nvidia    → https://integrate.api.nvidia.com   NVIDIA_API_KEY
│   │     nvcf      → https://api.nvcf.nvidia.com        NVCF_API_KEY
│   │     openai    → https://api.openai.com             OPENAI_API_KEY
│   │     anthropic → https://api.anthropic.com          ANTHROPIC_API_KEY
│   │     local     → (must provide --base-url)          (no key needed)
│   │
│   ├── update <name>              Update an existing provider's configuration
│   │   [--type <type>]              Change provider type
│   │   [--base-url <url>]           Change base URL
│   │   [--api-key-env <var>]        Change API key env var name
│   │   [--api-key-stdin]            Read a key from stdin; a restarted router inherits it
│   │                              Only non-empty values are applied; others unchanged.
│   │                              Errors if provider does not exist (no upsert).
│   │
│   ├── list                       List providers with credential status
│   │                              Shows: NAME, TYPE, KEY SOURCE, CREDENTIALS (ok/missing/n/a)
│   │
│   └── delete <name>              Remove a provider
│                                  Blocked if any route still references the provider
│
└── probe <sandbox-id>             Repair policy and probe sandbox-to-router access
                                   • Ensures router is running (auto-starts if needed)
                                   • Execs curl inside the sandbox via openshell sandbox exec
                                   • Sends noca/_probe request with X-Model-Id header
                                   • Reports OK if router responds with "pong"
```

### Configuration File (`~/.noca/router.yaml`)

```yaml
listen: "127.0.0.1:8090"                              # Mandatory port; no automatic fallback
public_url: http://host.openshell.internal:8090/v1  # Fixed sandbox-facing API base
                                             # (fixed default when omitted)
routes:
  noca/planning:
    provider: nvidia-prod
    model: <available-vision-model-id>
    timeout: 120
  noca/general:
    provider: nvidia-prod
    model: <available-vision-model-id>
    timeout: 60

providers:
  nvidia-prod:
    type: nvidia
    base_url: https://integrate.api.nvidia.com
    api_key_env: NVIDIA_API_KEY
```

## Data Flows

### Inference Setup (one-time or infrequent)

```text
router provider/route commands → router.yaml and host-side credentials
router start                  → HTTP listener on fixed 127.0.0.1:8090
sandbox create                → verified Docker build + --policy + fixed agent URL
router probe <sandbox>        → repair owned router rule + wait + sandbox HTTP probe
```

### Inference Request from a Sandbox

```text
Sandbox → HTTP host.openshell.internal:8090/v1/<supported-path>
        → OpenShell binary/destination/HTTP-rule enforcement
        → NOCA router: X-Model-Id or body model → alias lookup
        → optional guardrails → upstream adapter and credentials → provider
        ← provider response (translated/streamed where supported)
```

The sequence above shows the successful provider path. When input checks are enabled, the router performs this preflight before the request arrow to the upstream provider:

```text
NOCA Model Router ── user text /v1/checks ──▶ NeMo Guardrails ── direct API ──▶ Safety model
                     ◀──── passed/blocked/error ─ NeMo Guardrails ◀─────────────── response
```

Only `passed` continues to the inference provider. A block or check failure returns to the sandbox without calling that provider.

### Managed Sandbox Creation

```
User                    CLI                   OpenShell
 │                       │                       │
 │ noca sandbox create │                       │
 │ --lite         │                       │
 │──────────────────────▶│ validate flags        │
 │                       │ verify image (Cosign) │
 │                       │ docker build image    │
 │                       │ create sandbox        │
 │                       │──────────────────────▶│
 │                       │◀──────────────────────│
 │                       │                       │
 │                       │ persist metadata      │
 │                       │ (native + lite)│
 │                       │ offer VM-link prompt  │
 │                       │                       │
 │  sandbox-id: abc123   │                       │
 │◀──────────────────────│                       │
```

### Register and link an existing target

```bash
noca vm add
noca sandbox create --name my-sandbox
noca sandbox link my-sandbox <registered-target>
```

Target registration deploys and verifies controllers independently of sandbox
creation. Linking configures the target address, bearer credential, CA trust,
and sandbox network access. See [controller deployment](../controllers/docs/deployment.md).

### Sandbox Config Edit

```
User                    CLI
 │                       │
 │ sandbox edit abc123   │
 │ --parser              │
 │──────────────────────▶│ validate toggle rules
 │                       │ rewrite sandbox config
 │                       │ update parser metadata
 │◀──────────────────────│
```

### Task Execution — Managed Query Flow

```
User / Harness             CLI                    Sandbox                Services VM
  │                          │                       │                       │
  │ sandbox create abc123    │                       │                       │
  │─────────────────────────▶│ provision sandbox     │                       │
  │                          │──────────────────────▶│                       │
  │◀─────────────────────────│ sandbox ready         │                       │
  │                          │                       │                       │
  │ task start abc123        │                       │                       │
  │ --task-id task-1         │ sandbox exec + nohup  │                       │
  │─────────────────────────▶│──────────────────────▶│ connect via config    │
  │◀─────────────────────────│ task ID recorded      │──────────────────────▶│
```

In the native managed flow, `sandbox create` provisions only the sandbox. A separate services VM may be created out-of-band, and the sandbox connects to it through the config in the image. `noca task start <target> --task-id <id> [--query "..."]` launches `python3 -m noca_agent` through scoped `openshell sandbox exec`, writes logs to `<runs-dir>/<task-id>/agent.log`, and stores active task metadata locally. Codex uses `/app/run_with_harness.py --config /app/config/config.toml --state-dir <runs-dir>` with the same task-store command contract.

### Task Control — Managed Query Flow

#### Prevent Concurrent Launches

```
User / Harness             CLI                    Sandbox
  │                          │                       │
  │ task start abc123        │                       │
  │ --task-id task-2         │                       │
  │─────────────────────────▶│ ask harness for       │
  │                          │ active task on target │
  │                          │──────────────────────▶│
  │                          │ active task exists    │
  │                          │◀──────────────────────│
  │◀─────────────────────────│ reject if task exists │
```

The CLI enforces one active managed query task per sandbox. Before a start, it asks the harness for active tasks on that target. If another task is active, the new start is rejected. If the active task ID matches the requested task ID, the command follows the resume path.

#### Stop an Active Task

```
User / Harness             CLI                    Sandbox
  │                          │                       │
  │ task stop abc123         │                       │
  │ --task-id task-1         │                       │
  │─────────────────────────▶│ read task metadata    │
  │                          │──────────────────────▶│
  │                          │ run harness stop      │
  │                          │──────────────────────▶│
  │◀─────────────────────────│ clear active task     │
```

`noca task stop <target> --task-id <id>` uses the harness stop command and clears matching local active-task metadata after the harness command succeeds.

### Interactive Log Viewer

```
User                    CLI (TUI)           OpenShell       Log Storage / DB
 │                       │                     │                  │
 │ sandbox log abc123    │                     │                  │
 │──────────────────────▶│ fetch container logs│                  │
 │                       │────────────────────▶│                  │
 │                       │ lookup log_path     │                  │
 │                       │───────────────────────────────────────▶│
 │                       │ tail NDJSON exec log                  │
 │                       │◀───────────────────────────────────────│
 │  container logs +     │                                        │
 │  execution events     │                                        │
 │◀──────────────────────│                                        │
```

## External State

The current managed implementation stores task-related state in local sandbox metadata plus in-sandbox log files:

| Store | Contents | Lifetime |
|---|---|---|
| **Local Sandbox Registry (`~/.noca/sandboxes.yaml`)** | Sandbox IDs, state, linked VM metadata, model aliases, `active_task_id`, `active_task_runs_dir`, `last_task_start_at` | Persists across CLI invocations on the same machine |
| **In-Sandbox Log File** | Native/Codex: `<runs-dir>/<task-id>/agent.log` | Persists until sandbox teardown or manual cleanup |
| **OpenShell Sandbox Runtime** | The live native agent or Codex wrapper process and current sandbox filesystem/config | Exists while the sandbox exists |

Local CLI configuration remains under `~/.noca/`:

```text
~/.noca/
├── config.yaml          # Credentials, defaults, CLI settings
├── credentials.json     # VM credential records or protected-store references, depending on platform
├── sandboxes.yaml       # Local sandbox registry (IDs, states, linked VM metadata, model aliases, active task metadata)
├── vms.yaml             # Non-secret VM metadata and Multipass details
├── router.yaml          # Model-router routes, provider config, and Guardrails check settings
└── guardrails/          # Managed safety service config, editable policy, and optional private API key
```

The VM store separates durable metadata from credentials. `vms.yaml` stores VM metadata as a `vms:` sequence, while the `vms` object in `credentials.json` is keyed by `Record.ID`. Loads join each metadata record with its credentials through `Record.ID`, producing the existing in-memory VM record so callers do not handle storage details. Saves stage credentials first, atomically replace the metadata, and then prune credentials for removed VMs; this ordering favors recoverability if a write is interrupted. On Linux, the store uses protected-backend references rather than literal credential values. See [credential storage](credential-storage.md) for backend and recovery behavior.

## Technology Stack

| Technology | Purpose |
|---|---|
| **Go** | NOCA CLI implementation language |
| **spf13/cobra** | Command framework |
| **spf13/viper** | Configuration management |
| **charmbracelet/bubbletea** | Interactive TUI |
| **charmbracelet/lipgloss** | TUI styling |
| **golang.org/x/crypto/ssh** | VM/BYOVM provisioning, validation, and noVNC forwarding |
| **net/http** / `httputil` | Model Router HTTP handling |
| **NVIDIA OpenShell** | Sandbox provisioning, lifecycle, and `openshell sandbox exec` for managed task launches and Lite requests |
| **Python (asyncio)** | Task runner implementation inside the sandbox, such as `/app/run_with_harness.py` |
| **FastAPI** | Tool-service API implementation behind the required HTTPS endpoints |
| **In-sandbox filesystem** | Persisted harness task state, run metadata, and logs under the harness runs directory |
| **GitHub Actions** | Go and documentation checks, plus cross-platform CLI release packaging |

## Installation and Release

The GitHub Actions release workflow builds Linux and macOS CLI archives for x86-64 and ARM64 when a stable or development GitHub Release is published. It uploads `noca_<version>_<os>_<arch>.tar.gz` archives and `checksums.txt`, with legal notices and third-party licenses in each archive. Go builds inject the version, source commit, and build date.

The [NVIDIA/NOCA releases](https://github.com/NVIDIA/NOCA/releases) include signed controller packages alongside CLI archives under `v<version>` tags. Controller-only releases use `services-v<version>`. Native and Lite agent images use `ghcr.io/nvidia/noca` with signature verification enabled by default (`--skip-image-verification` permits unsigned development images); the optional Codex image uses the locally built `noca-codex:local` tag with a default pull policy of `never`.

The release workflow also publishes checksummed installer scripts and a `noca-cli.tar.gz` skill archive. The installers use GitHub release paths and versioned CLI archive names. Pin a CLI release with `NOCA_INSTALL_VERSION` or `NOCA_AGENT_SKILL_VERSION` when the repository's latest release is not a CLI release. The [operator handbook](../hosted_docs/README.md) uses Fern for previews, staging and production publishing. Repository access, image access, and model-provider credentials are separate.

## Protocol Reference

The [CLI task reference](cli-protocol-spec.md) describes how the CLI launches, controls and inspects managed tasks. The [native task flow](noca-message-schema.png) shows how to answer a request and resume the same task.

![NOCA native task flow from launch through feedback and completion](noca-message-schema.svg)
