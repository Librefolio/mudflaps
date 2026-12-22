# mudflaps

A standalone, stateful local emulator of the Fly.io Machines API (flaps). Like LocalStack, but for Fly Machines.

mudflaps is the local target for [chant](https://intentius.io/chant)'s Fly lexicon — its `flyApply` applier deploys against mudflaps for offline, accountless runs. See the [chant docs](https://intentius.io/chant) and the [Fly deploy tutorial](https://intentius.io/chant/tutorials/fly-deploy-rollback/) it powers.

[![CI](https://github.com/intentius/mudflaps/actions/workflows/ci.yml/badge.svg)](https://github.com/intentius/mudflaps/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/intentius/mudflaps.svg)](https://pkg.go.dev/github.com/intentius/mudflaps)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](./LICENSE)
[![Release](https://img.shields.io/github/v/release/intentius/mudflaps)](https://github.com/intentius/mudflaps/releases)
[![GHCR](https://img.shields.io/badge/ghcr.io-intentius%2Fmudflaps-blue)](https://github.com/intentius/mudflaps/pkgs/container/mudflaps)

## Purpose

Testing a Machines-API client, such as an infrastructure-as-code applier, requires testing against state: a machine that moves through `creating` to `started`, a lease held by another caller, an update that mints a new `instance_id` and retires the prior version. A schema mock (Prism or WireMock pointed at the OpenAPI spec) validates request and response shapes but holds no state, so it cannot model these behaviors. mudflaps maintains apps, machines, leases, and version history in memory and advances machines through their lifecycle over short, deterministic delays, providing a stateful target for client test suites.

`superfly/fly-go` is the wire-shape reference; JSON field parity with it is the fidelity contract.

## Features

- Stateful in-memory store of apps and machines with full CRUD.
- Asynchronous lifecycle state machine on an injected clock: transient states (`creating`, `starting`, `stopping`, `suspending`, `replacing`, `destroying`) settle into resting states.
- Suspend/resume, cordon/uncordon, and machine metadata endpoints.
- Machine leases with nonce, TTL, owner, and expiry; a mutation by a non-holder returns `409`, and a conflicting acquire returns the holder's lease envelope (without the nonce).
- Synchronous version churn: an update mints a new `instance_id`, marks the prior version `replaced`, and returns the new version in the response.
- Deploy-failure injection: a machine whose `config.image` is the sentinel `mudflaps/unpullable` settles into `failed` instead of `started`, modeling a boot-time image-pull failure ("unable to pull image, canceling deploy"). A client that waits for `started` observes a deploy that never comes up — its failure path, tested offline.
- `/wait` long-poll that blocks until a target state or returns `408`; the deadline is measured on the injected clock, so timeouts are deterministic in tests.
- Host-status injection: `PUT /_mudflaps/apps/{app}/machines/{id}/host_status` (and the same for volumes) sets `host_status` to `unknown` or `unreachable` (`DELETE` withdraws it); a machine on such a host answers its config as `incomplete_config`, as flaps does.
- Fly's delays for one app: `PUT /_mudflaps/apps/{app}/delays` makes its updates, snapshots, volume deletes and the like take the time they take on Fly, while every other app stays fast.
- A `/_mudflaps/health` endpoint that reports the running backend and the implemented paths; the roadmap is currently empty — every documented endpoint mudflaps targets is built.
- Two backends: `memory` (the default; nothing runs) and `docker`, which runs every machine as a real container on a Docker Engine — real images, `exec`, files, volumes and crashes — through the Engine API, with no Docker SDK. Docker machines get Fly's `/.fly/api` socket, volume snapshots hold the real data, and `host_status` follows the daemon's health.
- A Fly Proxy (with the docker backend): routes HTTP by `Host` to an app's machines, autostarts and autostops them, streams SSE, uploads and WebSocket. See the [proxy docs](./docs/proxy.md).
- Single static binary and distroless container image; no runtime dependencies.

## Quick start

Run the container:

```sh
docker run --rm -p 4280:4280 ghcr.io/intentius/mudflaps:latest
```

Or install with Go:

```sh
go install github.com/intentius/mudflaps/cmd/mudflaps@latest
mudflaps            # listens on :4280 by default
```

Point a Machines-API client at it with the same environment variable the real
client uses:

```sh
export FLY_FLAPS_BASE_URL=http://localhost:4280
```

The listen address is configurable with `-addr` or `MUDFLAPS_ADDR` (default
`:4280`, matching Fly's internal `_api.internal:4280`).

What sits behind the machines is chosen with `-backend` or `MUDFLAPS_BACKEND`.
`memory`, the default, runs nothing: it moves machines through their states on
short timers. `docker` runs every machine as a real container on a Docker
Engine (see the [docker backend docs](./docs/docker-backend.md)). An unknown
name stops mudflaps at startup.

ACME certificates stay pending, since nothing validates DNS here. To have them
issued, set `-certificate-issue-delay` or `MUDFLAPS_CERTIFICATE_ISSUE_DELAY` to
a Go duration: `0s` issues each certificate at once, `5s` five seconds after it
was requested.

## Usage example

```sh
BASE=http://localhost:4280

# Create an app.
curl -s -X POST "$BASE/v1/apps" \
  -d '{"app_name":"demo","org_slug":"personal"}'

# Create a machine.
MID=$(curl -s -X POST "$BASE/v1/apps/demo/machines" \
  -d '{"region":"local","config":{"image":"nginx"}}' | jq -r .id)

# Block until it reaches "started".
curl -s "$BASE/v1/apps/demo/machines/$MID/wait?state=started"
# => {"ok":true}

# Take a lease, then observe a mutation without the nonce being rejected.
curl -s -X POST "$BASE/v1/apps/demo/machines/$MID/lease" -d '{"ttl":30}'
curl -s -o /dev/null -w '%{http_code}\n' \
  -X POST "$BASE/v1/apps/demo/machines/$MID/stop"
# => 409
```

## Comparison

| Capability | mudflaps | Prism / WireMock | Real Fly |
| --- | --- | --- | --- |
| State machine (create → started, stop, suspend, destroy) | Yes | No | Yes |
| Leases and nonce conflicts | Yes | No | Yes |
| Version churn (new `instance_id`, old `replaced`) | Yes | No | Yes |
| Machine metadata (ownership markers) | Yes | No | Yes |
| Runs fully offline | Yes | Yes | No |
| Cost | Free | Free | Billed |
| Real microVMs, images, networking | No | No | Yes |

## API coverage

Implemented: the apps and machines endpoints (start, stop, restart, suspend,
cordon/uncordon, metadata, signal, exec, ps), `/wait`, the lease endpoints, and
volumes, secrets (apply-only), IP assignments, and certificates. The roadmap is
empty — every documented endpoint mudflaps targets is built, so `/_mudflaps/health`
reports an empty `unimplemented` list. The full table is in the
[API coverage docs](https://intentius.github.io/mudflaps/api-coverage/).

## Roadmap

mudflaps is the local target for the `chant` fly lexicon's `flyApply` applier.
Tracking epic: [chant #736](https://github.com/intentius/chant/issues/736). The
Machines surface an IaC applier exercises is complete; new endpoints are staged
here as fly-go / the OpenAPI grows.

## Development

The primary task runner is [`just`](https://github.com/casey/just); a `Makefile`
mirrors the same targets.

```sh
just build      # compile
just test       # go test ./...
just race       # go test -race ./...
just lint       # golangci-lint
just cover      # coverage profile
just docs-serve # preview the doc site
```

## Contributing

Contributions are welcome. See [CONTRIBUTING.md](./CONTRIBUTING.md) and the
[Code of Conduct](./CODE_OF_CONDUCT.md).

## License

Licensed under the [MIT License](./LICENSE). Copyright (c) 2026 Intentius.
