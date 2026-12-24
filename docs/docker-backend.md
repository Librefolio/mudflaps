# The docker backend

With `-backend docker` (or `MUDFLAPS_BACKEND=docker`) mudflaps runs every
machine as a real container on a Docker Engine. The Machines API in front stays
the same — states, leases, versions, `/wait`, errors — but `exec` runs a real
command, a machine's process can crash, and its files and volumes are real.
mudflaps talks to the Engine's HTTP API directly with the Go standard library;
it needs no Docker SDK and no `docker` CLI.

## Configuration

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `-backend docker` | `MUDFLAPS_BACKEND=docker` | `memory` | Select this backend. |
| `-docker-host` | `MUDFLAPS_DOCKER_HOST` | `unix:///var/run/docker.sock` | Engine endpoint: `unix://`, `tcp://` or `http://`. |
| `-docker-prefix` | `MUDFLAPS_DOCKER_PREFIX` | `mudflaps-` | Starts the name of every network, container and volume mudflaps creates. |
| `-docker-namespace` | `MUDFLAPS_DOCKER_NAMESPACE` | `default` | Value of the `mudflaps.namespace` label on everything mudflaps creates. |
| `-docker-platform` | `MUDFLAPS_DOCKER_PLATFORM` | `linux/amd64` | Platform images are pulled and containers created for. |
| `-docker-clean` | `MUDFLAPS_DOCKER_CLEAN=1` | off | Remove the namespace's leftovers at startup instead of refusing to start. |
| `-docker-clean-on-exit` | `MUDFLAPS_DOCKER_CLEAN_ON_EXIT=1` | off | Remove all of the namespace's resources when mudflaps stops. |
| `-docker-self` | `MUDFLAPS_DOCKER_SELF` | detected | The container mudflaps runs in (ID or name). |
| `-docker-ping-interval` | `MUDFLAPS_DOCKER_PING_INTERVAL` | `5s` | How often mudflaps pings the daemon (see [Host status](#host-status)). |
| `-docker-ping-failures` | `MUDFLAPS_DOCKER_PING_FAILURES` | `3` | Failed pings in a row before every host is `unreachable`. |
| `-docker-helper-image` | `MUDFLAPS_DOCKER_HELPER_IMAGE` | — | Image that copies a volume's data for [snapshots](#volume-snapshots) when no machine has run on the volume; never pulled. |
| `-docker-shared-containers` | `MUDFLAPS_DOCKER_SHARED_CONTAINERS` | — | Containers that join every app's network, as `name[:alias],…` (see [Shared containers](#shared-containers)). |
| `-docker-labels` | `MUDFLAPS_DOCKER_LABELS` | — | Extra labels on every container, network and volume mudflaps creates, as `key=value,…`. |
| `-data-dir` | `MUDFLAPS_DATA_DIR` | temp dir; `/var/lib/mudflaps` in the image | Where mudflaps keeps its files: the machines' `/.fly/api` sockets and the volume snapshots. |
| `-data-volume` | `MUDFLAPS_DATA_VOLUME` | — | In a container: the named volume mounted at `MUDFLAPS_DATA_DIR`. |

mudflaps negotiates the Engine API version (it speaks 1.41 to 1.48) and exits
at once when the daemon does not answer.

## Isolation

Every resource mudflaps creates carries the namespace label, and mudflaps only
ever lists, changes or removes resources with that label: containers, networks
and volumes of other tools, or of another mudflaps with another namespace, are
never touched. To run several instances against one daemon, give each its own
namespace **and** its own prefix (names must not collide either).

`MUDFLAPS_DOCKER_LABELS` adds labels of your own to everything mudflaps creates
— say, the label your other tooling cleans up by. The `mudflaps.*` keys are
mudflaps' own and refused there; mudflaps itself still goes by the namespace
label alone.

The store lives in memory; the containers do not. At startup mudflaps looks for
resources of its namespace left by an earlier run and, by default, **refuses to
start**, listing them. Remove them yourself, or start once with `-docker-clean`
to let mudflaps remove them. Stopping mudflaps leaves its containers, networks
and volumes in place, unless `-docker-clean-on-exit` asks it to remove them
all as it stops — handy when mudflaps runs in Compose and goes through
`down`/`up` cycles.

## What maps to what

| Machines API | Docker |
| --- | --- |
| App | A `bridge` network `<prefix><app>` (not internal: machines reach the Internet). |
| Machine | A container `<prefix><app>-<machine id>` on its app's network, hostname = machine ID. |
| Volume | A local volume `<prefix><app>-<volume id>`. |

A machine's container is built from its config:

- `image` — pulled for the configured platform when not present locally. A
  pull that fails settles the machine in `failed`; so does the
  `mudflaps/unpullable` sentinel, without asking any registry.
- `env`, plus the app's secrets (unless `skip_secrets`), plus `FLY_APP_NAME`,
  `FLY_MACHINE_ID`, `FLY_ALLOC_ID`, `FLY_REGION`, `FLY_PRIVATE_IP`,
  `FLY_IMAGE_REF`, `FLY_MACHINE_VERSION` and `FLY_VM_MEMORY_MB`. Later sources
  win: `FLY_*`, then `env`, then secrets. The secrets are those the app had when
  the machine's version was made: a restart or a stop and start keeps them, an
  update takes the current ones. Their values are passed when the container is
  (re)created and never written to disk by mudflaps.
- `init.exec` replaces the image's entrypoint and command; otherwise
  `init.entrypoint` and `init.cmd` set them (Docker's rule: overriding the
  entrypoint drops the image's command). `init.tty` allocates a TTY.
- `guest.memory_mb` and `guest.cpus` become memory and CPU limits.
- `mounts` mount the machine's volumes at their paths.
- `files` are copied into the container before it starts: `raw_value` and
  `secret_name` (both base64 content); `image_config` is not supported.
- `stop_config.signal` and `stop_config.timeout` become the container's stop
  signal and timeout, used by stop, restart and update for what the request
  itself does not say (see [Lifecycle](#lifecycle)).
- `restart.policy` (`no`, `always`, `on-failure` with `max_retries`) is applied
  by mudflaps when the machine's process ends on its own (see
  [Lifecycle](#lifecycle)); without one the machine is not started again. The
  container's own policy is always `no`.
- Labels name the app, machine, instance and region; network aliases resolve
  the machine as `<id>`, `<id>.vm.<app>.internal`, `<region>.<app>.internal`
  and `<app>.internal` from the app's other containers.

## Lifecycle

| Operation | Docker |
| --- | --- |
| create | Create the container and start it (`skip_launch`: nothing until the first start). |
| start | Unpause a suspended one, keeping its root filesystem; otherwise remove the stopped container and create a new one on the same volumes, as Fly gives a machine started again a fresh root filesystem. |
| stop | Stop it with the `signal` and `timeout` of the request's body, or else its own. |
| restart | Stop the container with the `signal` and `timeout` of the request's query, or else with `SIGINT`, as Fly does whatever `stop_config` says, and its own timeout; then create a new one on the same volumes, as Fly boots a restarted machine with a fresh root filesystem. |
| suspend | `docker pause`; start resumes it, root filesystem and all. |
| update | Stop and remove the container, create a new one from the new config on the same volumes, start it (`skip_launch`, or a machine that was not running: no new container until the next start). |
| destroy | Remove the container forcibly, then reap the machine. |
| exec | Run the command (argv, or `cmd` split on spaces) as root in `/`, with `HOME=/`, whatever the image's `USER` and `WORKDIR`, as Fly does, and return stdout, stderr and the exit code; `timeout` (default 30s) bounds it; `stdin` is not supported. |
| signal | Send the signal to the main process. |
| ps | `docker top`: PID, RSS and command. |

Operations on one machine run one at a time, in the order they were asked for;
the API answers at once and the machine settles when the container does.

mudflaps follows the daemon's events for its namespace. When a container stops
on its own — its process exited, or it was killed for running out of memory —
the machine gets an `exit` event with the exit's detail, and its restart policy
decides:

- it applies (`always`, or `on-failure` after a non-zero exit code or an OOM
  kill, at most `max_retries` times; `0` or none is no limit): the machine
  reads `stopped` for a pause, then boots on a new container, with a fresh root
  filesystem and the secrets of its version, as Fly does. The pauses are those
  of Docker's own policies: 100 ms, doubling up to a minute, and starting over
  once the machine has run for 10 s. A start asked for during the pause ends it
  at once, and the pauses go on growing from there; a restart, update or destroy
  takes the machine over; a stop is ignored, as on Fly (see
  [fidelity](fidelity.md#stopping-a-machine-that-keeps-crashing));
- it does not: the machine settles in `stopped` (exit code 0) or `failed` (any
  other code, or an OOM kill).

A suspended machine's `CLOCK_MONOTONIC` goes on counting here, while on Fly it
stands still (measured 2026-12-22): presumably because Fly suspends the whole
machine, and `docker pause` only the container's processes.

The machine's process is PID 1 of its container, so a signal it does not handle
does not end it: it is killed, with exit code 137, when the timeout is over. On
Fly a process with no handler for the `SIGINT` of a restart ended at once, with
130 (measured 2026-12-21).

A stop or a restart asked of a running machine records an `exit` too, with the
container's exit code and `requested_stop` set, and the restart policy leaves it
alone. An exit while mudflaps had no event stream (the daemon was restarted) is
found when the stream opens again.

A volume's size is a record only (Docker volumes have none), so `extend` changes
the record; deleting a volume removes the Docker volume. Deleting an app
removes its containers, then its volumes and its network. When the daemon is
already removing a container — say, the machine was just destroyed with
`force` — mudflaps waits for that removal instead of failing on the daemon's
`409`, so the app's `DELETE` still answers `202`. From the moment an app's
deletion starts its machines take no more operations: those queued are
dropped, and the one under way ends before the containers go.

mudflaps creates a container only while the volumes it mounts exist: for a
missing named volume Docker would create an empty one, without mudflaps'
labels, which no cleanup by namespace would find. A machine whose volume is
gone settles in `failed` instead.

## Volume snapshots

A snapshot copies the volume's files, and a volume created with
`snapshot_id` gets them back, owners and modes included. mudflaps does both
with the Engine's archive API through a short-lived helper container that
mounts the volume (read-only for a snapshot) and is never started, so a
machine may be running on the volume, stopped, or gone. The helper runs the
image of the last machine booted on the volume, which is on the daemon
already; for a volume no machine has used, it runs `MUDFLAPS_DOCKER_HELPER_IMAGE`.
mudflaps pulls neither: without an image present, the snapshot fails with a
message that says so.

The snapshot is the tar archive the daemon returns, kept as
`<data dir>/<namespace>/snapshots/<app>/<snapshot id>.tar`. Its `size` is the
bytes of the files in it, its `digest` the archive's `sha256:…`. It is removed
when it expires (`retention_days`, on mudflaps' clock), when its app is
deleted, and with the data dir when mudflaps stops or starts again. A
snapshot copies files while the machine may write them: it is not a
point-in-time image of a block device, as on Fly.

## Reaching the machines

`MachineAddr` — what the [proxy](proxy.md) uses — is the container's IP on its
app's bridge network. From the host that address is reachable directly (on
Linux). When mudflaps itself runs in a container, it joins every app's network
as the app is created and leaves it before the network is removed. It knows
its own container from `MUDFLAPS_DOCKER_SELF`, or finds it on its own from
`/proc/self/mountinfo` (Docker bind-mounts `/etc/hostname` from the container's
directory).

## Shared containers

Machines sometimes need a service that runs next to mudflaps rather than on
Fly — in tests, say, a mail server that catches what the app sends. List such
containers, by name or ID, in `MUDFLAPS_DOCKER_SHARED_CONTAINERS`
(`name[:alias],…`): each joins every app's network as the app is created, with
its alias when one is given, so the machines reach it by its container name
or by that alias:

```sh
MUDFLAPS_DOCKER_SHARED_CONTAINERS=myproject-mailpit-1:mailpit
```

mudflaps does not manage those containers: it only attaches them, and detaches
them — with anything else still attached — before it removes the network. A
shared container that does not exist when an app is created fails that
creation (`500`) and leaves nothing behind; mudflaps warns at start about one
it cannot find yet.

## /.fly/api

Each machine gets the socket Fly gives it: `/.fly/api`, an HTTP server on a
Unix socket that speaks a few routes of the Machines API without a token (see
[What it serves](#what-it-serves)). `FLY_APP_NAME` and `FLY_MACHINE_ID` say which
machine it is:

```sh
curl --unix-socket /.fly/api \
  -X POST "http://flaps/v1/apps/$FLY_APP_NAME/machines/$FLY_MACHINE_ID/suspend"
```

Only root can use it, as on Fly, where the socket is `root:root 0755` and a
process of user 1000 gets `permission denied` (measured 2026-12-22): connecting
to a Unix socket takes write permission. A process that drops to another user
must be given the socket first, by the machine's root:

```sh
chown -h 1000 /.fly/api   # in the entrypoint, before it drops to user 1000
```

The socket is new at every boot, so the entrypoint gives it each time; a
suspension leaves it as it is. On Fly this was measured for a start, a restart
and a suspension; that an update and the restart policy also bring a new one is
inferred. One difference from Fly remains: the socket belongs to mudflaps' own
user, which root in the machine does not notice. In the image that is `nonroot`
(65532); mudflaps run on the host by user 1000 lets a machine's user 1000 in,
where Fly refuses it.

Give away the socket, not the `/.fly` directory: mudflaps could not replace the
socket in it at the next boot, which then fails.

mudflaps creates the socket in
`<data dir>/<namespace>/flyapi/<app>-<machine id>/api`, and mounts that directory
at `/.fly` in the machine:

- mudflaps on the host: a bind mount; the data dir is `MUDFLAPS_DATA_DIR`, by
  default a directory under the system temp dir;
- mudflaps in a container: the data dir must be the mount point of a named
  volume, given as `MUDFLAPS_DATA_VOLUME`, which machines mount with a subpath
  (Engine API 1.45 or later). The image sets `MUDFLAPS_DATA_DIR=/var/lib/mudflaps`
  and owns that directory as `nonroot`, so a fresh volume mounted there is
  writable. Without the volume, `/.fly/api` is off (mudflaps says so at start).

### What it serves

Whoever has the socket can send only requests that Fly accepted there (measured
2026-12-22 and 2026-12-23):

| Request | About |
|---|---|
| `POST …/machines/{id}/suspend`, `POST …/machines/{id}/stop` | the machine itself |
| `GET …/machines/{id}/metadata`, `POST …/machines/{id}/metadata/{key}` | the machine itself |
| `GET …/secrets` | its own app |

Everything else answers `403` with `{"error":"unauthorized"}`, before the request
is looked at. These refusals were measured on Fly:

- reading, updating or destroying the machine itself, and an `exec` in it;
- listing the app's machines or volumes, and creating a machine, also an invalid
  one;
- writing or deleting a secret;
- reading, suspending or stopping a machine of another app, and its metadata and
  secrets.

Two reads differ: Fly also answers `GET …/secrets/{name}` there, and gives the
values of the app's secrets with `show_secrets=true`. mudflaps refuses both.

The others are mudflaps' choice, to refuse what Fly has not been seen to accept:
`start` and `restart`, deleting a metadata key, another machine of the same app,
and any route not named here.

## Host status

The daemon is every machine's and volume's host, and mudflaps derives
`host_status` from it:

- it pings the daemon (`/_ping`) every `MUDFLAPS_DOCKER_PING_INTERVAL`; after
  `MUDFLAPS_DOCKER_PING_FAILURES` failures in a row every machine and volume
  — including any created meanwhile — is `unreachable`, and `ok` again at the
  first ping that answers. mudflaps then checks every `started` machine's
  container again, since exits during the outage sent it no event;
- when inspecting one machine's container or one volume fails with anything
  but a 404, that machine or volume is `unknown`, until a later inspect —
  each ping retries — succeeds. A 404 says the container or volume is gone,
  not that the host is unhealthy.

The operations that need the host then answer `503`, as with an injected
status (see [fidelity](fidelity.md#host-status-injection)). An injected
status always wins over the daemon's view, until `DELETE` withdraws it.

## The data directory

`MUDFLAPS_DATA_DIR` holds, per namespace, what mudflaps keeps on disk: the
`/.fly/api` sockets and the volume snapshots. Like the store, it only makes
sense for one run: mudflaps empties `<data dir>/<namespace>` at start and
removes it when it stops.

## Running mudflaps in a container

mudflaps needs the daemon's socket. Mount it, and let the image's `nonroot`
user use it by adding the socket's group:

```sh
docker run --rm -p 4280:4280 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  --group-add "$(stat -c %g /var/run/docker.sock)" \
  -e MUDFLAPS_BACKEND=docker \
  -e MUDFLAPS_DOCKER_NAMESPACE=dev \
  mudflaps:local
```

With Compose, put the group in `group_add` (the socket's numeric GID, here read
from `DOCKER_GID` in the environment or an `.env` file). A complete setup,
with the [proxy](proxy.md) and `/.fly/api` (the volume's `name:` keeps Compose
from prefixing it, so `MUDFLAPS_DATA_VOLUME` can name it):

```yaml
services:
  mudflaps:
    image: mudflaps:local
    ports: ["4280:4280", "8080:8080"]
    networks:
      default:
        gw_priority: 1 # keep the default gateway, and the ports, here
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - data:/var/lib/mudflaps
    group_add:
      - "${DOCKER_GID}"
    environment:
      MUDFLAPS_BACKEND: docker
      MUDFLAPS_DOCKER_NAMESPACE: dev
      MUDFLAPS_PROXY_ADDR: ":8080"
      MUDFLAPS_DATA_VOLUME: mudflaps-data
      MUDFLAPS_DOCKER_CLEAN_ON_EXIT: "1"
volumes:
  data:
    name: mudflaps-data
```

mudflaps finds its own container, joins the apps' networks, and the proxy
answers on port 8080 (`curl http://<app>.localhost:8080/`).

### The default gateway

A container on several networks takes its default gateway from the one with
the highest `gw_priority` (`0` unless set) and, among equals, from the one
whose name sorts first — and Docker moves the ports it publishes to that
network. So when mudflaps joins the network of a new app whose name sorts
before the Compose project's (`mudflaps-demo` before `myproject_default`,
say), its published ports would move there at once: the request creating the
app drops, and for a second or two the port refuses connections. The same
holds for a [shared container](#shared-containers) with published ports.

mudflaps avoids it on Engine API 1.48 and later (Docker 28+): it joins app
networks, for itself and for the shared containers, with priority `-1`, below
everything else. Giving the project's network `gw_priority: 1`, as in the
example above, guards against it too, independently of mudflaps.

Without the group, mudflaps exits with `dial unix /var/run/docker.sock:
connect: permission denied`.

!!! warning
    Access to the Docker socket is root-equivalent on the host: whoever can
    talk to mudflaps can run containers there. Bind its port to localhost or a
    private network, and run it only on hosts meant for tests.

## Not modeled yet

- Ports in `services` are not published on the host: traffic comes in through
  the [proxy](proxy.md), HTTP only.
- `private_ip` is mudflaps' address in the app's `network_cidr`, not the
  container's Docker address.
- Real Fly runs microVMs; isolation here is a container's.

## Integration tests

The backend's integration tests run against the local daemon, behind a build
tag so that `go test ./...` does not need Docker:

```sh
just test-docker   # go test -tags docker -count=1 -run Integration ./internal/backend/docker/ ./internal/server/
```

They build their workload image `FROM scratch` from
`internal/backend/docker/testdata/machine`, running as `1000:1000` (nothing is
pulled), use a namespace of their own, and fail if any container, network or
volume of it is left at the end. The backend's tests drive it directly; the
server's run the whole stack — API, backend, proxy and `/.fly/api`, a
snapshot restored into a new volume and read by a new machine, a daemon
that goes away (a TCP relay to its socket that the test cuts) and comes back,
an update with `skip_launch`, an app deleted while its machine's container is
being removed or replaced, and a shared container that a machine reaches by
its alias.
