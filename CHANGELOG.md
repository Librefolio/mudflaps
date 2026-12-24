# Changelog

All notable changes to this project are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Machine backends. The machine lifecycle (create, start, stop, restart,
  suspend, update, destroy), `exec`/`signal`/`ps`, volumes and apps now go
  through a backend interface (`internal/backend`), so a backend that runs real
  workloads can sit behind the same API. The existing in-memory state machine
  is the `memory` backend: the default, with unchanged behavior. Select a
  backend with `-backend` or `MUDFLAPS_BACKEND`; an unknown name fails at
  startup. `/_mudflaps/health` reports the running backend.
- `POST /v1/apps/{app}/secrets` sets and deletes secrets in bulk
  (`{"values": {name: value}}`, `null` deletes), atomically and under a single
  new secrets version. As on Fly, its answer lists only the secrets it named
  (those it set with their values, in clear) and carries the version twice,
  as `version` and `Version`.
- `?min_version=` on the reads of an app's secrets (the list and a single one),
  which was ignored: a version not reached yet is waited for up to
  `-secrets-wait` (`MUDFLAPS_SECRETS_WAIT`, a Go duration; unset or `0`, not at
  all), then answers `500` with `unavailable: 502 Bad Gateway`, as on Fly.
- `-secrets-version-rate` (`MUDFLAPS_SECRETS_VERSION_RATE`): the secrets version
  grows by this many a second on its own, as on Fly (about 8 there). Unset or
  `0`, it moves only when secrets change. An update whose `min_secrets_version`
  is still to come is then accepted, as on Fly: the machine reads `replacing`,
  its old version running, until that version is due, and only then takes the new
  config and secrets. Without the setting it answers `412`.
- `PUT /v1/apps/{app}/volumes/{vol}/extend` grows a volume (never shrinks it,
  `400` otherwise) and answers `{needs_restart, volume}`; as on Fly,
  `needs_restart` is set when the volume is attached to a machine that is not
  started (a started machine's filesystem grows online).
- Volume creation honors `snapshot_retention` (default 5 days),
  `auto_backup_enabled` (default `true`), `require_unique_zone` (default
  `true`: same-named volumes land in different zones) and
  `unique_zone_app_wide`.
- Pagination as in the spec: the certificate list always pages (25 by
  default, at most 500, `next_cursor`, `total_count`, `filter`); the app list
  pages with `limit`/`cursor` (`next_cursor`, `total_apps`); the machine and
  volume lists page with `limit` and return the cursor in the
  `fly-next-cursor` header.
- Volume snapshots: `GET`/`POST /v1/apps/{app}/volumes/{vol}/snapshots` list
  and take snapshots, which expire after the volume's `snapshot_retention`
  days on the injected clock; `snapshot_id` at volume creation restores from
  one.
- Snapshot timing as on Fly: with `-snapshot-delay`
  (`MUDFLAPS_SNAPSHOT_DELAY`, a Go duration) the list shows a new snapshot
  `waiting`, then `running` (with `created_at` zero, `size` 0 and no
  `retention_days`), and `created` only that long after the request, after a
  short while in which both rows, `running` and `created`, share its `id`.
  The data are still taken at once. Unset or `0`, it is listed `created` at
  once, as before. Listed snapshots carry Fly's `state: null`.
- `host_status` on machines and volumes (`ok` from creation), with control
  routes to inject `unknown` or `unreachable`:
  `PUT /_mudflaps/apps/{app}/machines/{id}/host_status` and
  `PUT /_mudflaps/apps/{app}/volumes/{vol}/host_status`. A machine whose host
  is not `ok` answers its config as `incomplete_config`, as flaps does.
  The store keeps what a client injects apart from what the backend observes;
  the injected status wins until `DELETE` on the same route withdraws it.
  `/_mudflaps/health` lists these routes under `control`.
- Fly's delays for one app: `PUT /_mudflaps/apps/{app}/delays` sets, by name,
  the delays that otherwise hold for every app (`update_promote_delay`,
  `created_settle_delay`, `volume_destroy_delay`, `snapshot_delay`,
  `certificate_issue_delay`, `secrets_wait`, `proxy_refused_retry`), so a test
  can wait as on Fly while the others stay fast. It can be sent before the app
  exists; `GET` reads the delays set, `DELETE` withdraws them, and deleting the
  app does too.
- Machines carry `version` (the same value as `instance_id`), and an update
  with a `current_version` that is no longer the machine's answers `409`
  without changing it. `lease_ttl` on create takes a lease and returns its
  `nonce` in the create response. `checks` report the config's checks
  (`config.checks` by name, service checks as `servicecheck-NN-<type>-<port>`),
  `passing` while the machine is started and `warning` otherwise.
- Machine `events`, with Fly's types, statuses, sources, order and `request`:
  what the API asks of a machine and what then happens to it, from `launch
  pending` to the `exit` of its process, which says whether a stop was asked
  for, the exit code, OOM kill and time, whether the restart policy starts the
  machine again, and how many times it already had. As on Fly, a machine read
  carries the newest 5 of its current version.
- `GET /v1/apps/{app}/machines/{id}/events` lists a machine's events, newest
  first: 20 by default, up to 50 with `limit`, those of its current version. As
  on Fly a higher `limit` answers `400`, and 0 is no limit.
- `min_secrets_version` and `skip_secrets` on machine create and update; a
  `min_secrets_version` newer than the secrets version answers `412`, unless an
  update can wait for it (see `-secrets-version-rate`).
- The `docker` backend (`-backend docker` / `MUDFLAPS_BACKEND=docker`): machines
  run as real containers on a Docker Engine, driven through its HTTP API with
  the standard library. Apps are bridge networks, volumes are Docker volumes;
  a machine's image (pulled for `linux/amd64` when missing), `env` plus the
  app's secrets, `init`, `guest`, `mounts`, `files` and `stop_config` shape
  its container, and create/start/stop/restart/suspend
  (`docker pause`)/update (container recreated on the same volumes)/destroy,
  exec, signal and ps act on it. Every resource carries the
  `MUDFLAPS_DOCKER_PREFIX` name prefix and the `MUDFLAPS_DOCKER_NAMESPACE`
  label, and only resources with that label are touched; mudflaps exits when
  the daemon (`MUDFLAPS_DOCKER_HOST`) does not answer, and refuses to start
  over a namespace's leftovers unless `-docker-clean` removes them.
- `-docker-clean-on-exit` / `MUDFLAPS_DOCKER_CLEAN_ON_EXIT`: the docker backend
  removes all of its namespace's resources when mudflaps stops (off by
  default), so a `compose down`/`up` cycle starts clean.
- The docker backend knows where each machine listens (its IP on the app's
  network). When mudflaps runs in a container — `MUDFLAPS_DOCKER_SELF`, or
  detected from `/proc/self/mountinfo` — it joins every app's network as the
  app is created and leaves it before the network is removed.
- mudflaps' Fly Proxy (`MUDFLAPS_PROXY_ADDR`, off when empty): routes HTTP by
  the `Host` header — `<app>.<MUDFLAPS_PROXY_DOMAIN>` (default `localhost`) or
  any hostname with a certificate on an app — to the app's started machines,
  round-robin, on the internal port of their HTTP service. It streams
  (server-sent events, large uploads, WebSocket and other upgrades), sets
  Fly's request headers (`Fly-Client-IP`, `X-Forwarded-For`/`-Proto`/`-Port`/
  `-SSL`, `Fly-Forwarded-Port`, `Fly-Region`, `Via`), and closes connections
  idle for 60 s. It needs a backend that runs machines (docker).
- Proxy: `-proxy-refused-retry` (`MUDFLAPS_PROXY_REFUSED_RETRY`, a Go
  duration) tries a started machine that refuses the connection again for
  that long before the `502`, as Fly's proxy does (about 36 s there); unset or
  `0`, the `502` comes at once. That `502` now has no body, as on Fly (its
  `PC01` code goes to the log), and the proxy's own answers carry Fly's
  `Server: Fly/…` and `Via: 1.1 fly.io` headers.
- Proxy autostart and autostop. A request to an app with nothing running
  wakes one machine — a suspended one first — exactly once however many
  requests arrive together, then waits (up to 60 s) for it to be started and
  for its port to answer. Every `MUDFLAPS_PROXY_IDLE` (default 5 minutes, after
  Fly's "every few minutes" stop loop) the proxy stops or suspends, per its
  service's `autostop`, at most one machine per region that has had no traffic
  for that long, keeping `min_machines_running`. Services that say nothing
  autostart and never autostop, as on Fly.
- `/.fly/api` for docker machines: each machine gets a Unix socket mounted at
  `/.fly/api` that serves only what Fly's does: the machine may suspend and stop
  itself, read and write its metadata and list its app's secrets, and anything
  else answers `403` (`unauthorized`). As on Fly only root can use it, until it
  gives the socket to another user, and every boot gets a new one. It lives in
  mudflaps' data directory (`MUDFLAPS_DATA_DIR`, `/var/lib/mudflaps`
  in the image, emptied per namespace at start and stop): on the host it is
  bind-mounted; in a container the directory is a named volume
  (`MUDFLAPS_DATA_VOLUME`) that machines mount with a subpath (Engine API
  1.45+).
- The docker backend derives `host_status` from the daemon: it pings it every
  `MUDFLAPS_DOCKER_PING_INTERVAL` (5 s) and, after
  `MUDFLAPS_DOCKER_PING_FAILURES` (3) failures in a row, reports every machine
  and volume `unreachable`, then `ok` when it answers again (and checks the
  started machines' containers, whose exits sent no event meanwhile); a
  machine or volume whose inspect fails with anything but a 404 is `unknown`
  until an inspect succeeds. An injected status still wins.
- Deleted volumes as on Fly: with `-volume-destroy-delay`
  (`MUDFLAPS_VOLUME_DESTROY_DELAY`, a Go duration) a deleted volume can still
  be read, `waiting_for_detach` (the list: `scheduling_destroy`) for that long
  and then `pending_destroy`, until a day after the delete; a second delete
  answers it `destroyed` again, without destroying anything. Unset or `0`, it
  is gone at once, as before.
- Docker volume snapshots hold the volume's data: a snapshot copies its files
  (through a helper container, also while a machine runs on it) into
  `<data dir>/<namespace>/snapshots/`, with the real `size` and `sha256:`
  digest, and `snapshot_id` restores them into the new volume. Helpers run
  the image of the volume's last machine, or `MUDFLAPS_DOCKER_HELPER_IMAGE`
  (never pulled). The data goes when the snapshot expires, with its app, and
  with the namespace's data dir.
- Asynchronous machine updates: with `-update-promote-delay`
  (`MUDFLAPS_UPDATE_PROMOTE_DELAY`, a Go duration) an update takes effect that
  long after it is accepted, as on Fly. The response carries the new version,
  `created`; until the delay ends reads show the old version and config,
  `replacing`, a `wait` for the old version ends with `409` when the new one
  takes over, and a `wait` for the new one waits for it. An update that would
  mount a volume another machine holds is still refused at once. Unset or
  `0`, an update swaps the version within the request, as before.
- Docker backend: `-docker-shared-containers` (`MUDFLAPS_DOCKER_SHARED_CONTAINERS`,
  `name[:alias],…`) attaches containers mudflaps does not manage — a mail
  server of the same Compose project, say — to every app's network as it is
  created, with an optional alias, so the machines reach them by name. They
  are detached before the network is removed.
- Docker backend: `-docker-labels` (`MUDFLAPS_DOCKER_LABELS`, `key=value,…`)
  puts labels of your own on every container, network and volume mudflaps
  creates, next to its `mudflaps.*` ones (whose keys it refuses).
- Certificate issuance on demand: with `-certificate-issue-delay`
  (`MUDFLAPS_CERTIFICATE_ISSUE_DELAY`, a Go duration) every ACME certificate
  is issued that long after it was requested (`0s`: at once), worked out at
  each read on the clock. An issued certificate is `active` and `configured`,
  with Fly's `certificates` entry (`source: "fly"`, `created_at`,
  `expires_at`, an `ecdsa` key from `lets_encrypt`); the list shows
  `configured`, `acme_requested` and `has_fly_certificate`. Unset, nothing
  changes: certificates stay pending. Asking again for a hostname's
  certificate does not restart its issuance.
- `created` as a phase, a Fly behavior to turn on: with
  `-created-settle-delay` (`MUDFLAPS_CREATED_SETTLE_DELAY`, a Go duration;
  3.2 s measured on Fly on 2026-12-21) a machine created with `skip_launch`
  moves by itself to `stopped` that long after its creation, with an `update`
  event and the same version, and a `start` while it is `created` answers
  `412` (`failed_precondition: unable to start machine from current state:
  'created'`). Unset, nothing changes: such a machine stays `created` and a
  `start` boots it.
- `GET …/wait?state=settled` waits for a resting state: `started`, `stopped`,
  `suspended` or `failed`. A `created` machine is not settled yet.

### Changed

- The `Dockerfile` pins its base images by digest, as the build arguments
  `BUILD_IMAGE` and `RUNTIME_IMAGE` (pass others to override them), and drops
  the `# syntax=` line, so a build fetches no Dockerfile frontend.
- Error bodies follow the spec: `{"error": "..."}`, with a `status` word only
  for a classified failure instead of the HTTP code as a number (which
  clients such as fly-go, reading `status` as a string, could not decode).
  Creating an app whose name is taken answers `422` with
  `"status": "name_taken"` and `Name has already been taken` (was `409`).
- Apps read back with the spec's App shape: `id`, `internal_numeric_id`,
  `organization` as an object (`slug`, `name`, `internal_numeric_id`) instead
  of the slug string, `network`, `network_cidr`, and live `machine_count` and
  `volume_count`.
- `POST /v1/apps` takes the spec's body: `name` (with `app_name` still accepted
  as an alias), `network` (kept on the app, `default` when omitted) and
  `enable_subdomains` (accepted, not modeled). An `idempotency_key` makes a
  retry return the app the first request created — also when the retry omits
  the name — and rejects the same key with another name with `422`.
- `services[].autostop` answers like real Fly: `"off"` and `"stop"` read back
  as the legacy booleans `false` and `true`, as the Machines API still does for
  older clients; `"suspend"` and booleans read back unchanged.
- `POST /v1/apps/{app}/secrets/{name}` answers `201`, as in the spec (was
  `200`).
- Volumes always carry `snapshot_retention` and `auto_backup_enabled` (even
  when zero or `false`) and `attached_alloc_id`, as fly-go's Volume does.
- `DELETE` of a certificate or an IP assignment answers `204` with no body, as
  in the spec (was `200 {}`).
- `DELETE /v1/apps/{app}/machines/{id}` refuses a machine that is not stopped,
  suspended or failed with `412` and a `failed_precondition` message, as Fly
  does, unless the request carries `?force=true` (or `?kill=true`, which
  fly-go sends). It used to destroy a machine in any state.
- Regions carry fly-go's `deprecated` member. `ams`, deprecated on Fly, is
  marked so, and a machine or volume created there answers `400` with Fly's
  message ("Region ams is deprecated and cannot have new resources
  provisioned. Please consider using an alternate region such as fra").
- Lists answer in a stable order (apps, secrets, certificates by name;
  machines and volumes by ID; IPs by address) instead of Go's random map
  order.
- `GET /v1/apps` requires `org_slug`, as in the spec, and lists only that
  organization's apps.
- Certificates are created at `POST /v1/apps/{app}/certificates/acme`, which
  answers `201`, as on Fly; `POST /v1/apps/{app}/certificates` now answers
  `404` like the real router instead of creating one (#69).
- Creating or updating a machine so that it mounts a volume another machine
  holds answers `412` (`failed_precondition`) and changes nothing; it used to
  succeed and leave the volume with its holder.
- Deleting a volume that is attached to a machine answers `412`
  (`failed_precondition`) and leaves the volume; it used to delete it.
- While a machine's or volume's `host_status` (injected, or observed by the
  backend) is not `ok`, the operations that need the host answer `503`
  (`unavailable: …`) and change nothing: start, stop, restart, suspend,
  update, exec, signal, ps and a destroy without `force` on a machine;
  extend, snapshot and delete on a volume. Reads and a forced destroy still
  work.
- `GET /v1/orgs/{org}/machines` and `/volumes` answer the spec's objects
  instead of bare arrays: machine overviews (with `app_name`, `version` and a
  reduced config) oldest `updated_at` first with `next_cursor`,
  `last_machine_id`, `last_updated_at` and `error_regions`, and volumes (with
  `app_name`) with `next_cursor` and `last_volume_id`. Both page with `limit`
  (default and cap 1000); the machine list takes `updated_after`.
- Destroying a machine that is already `destroying` succeeds without doing
  anything, as the spec describes (it answered `412` without `force`).
- Secret values are now kept in memory (never returned by a read, never
  written to disk), so a backend that runs workloads can inject them. As on
  Fly, a machine runs with those the app had when its version was made: a
  restart or a stop and start keeps them, and an update brings the new ones.
- `POST /v1/apps/{app}/volumes/{vol}/snapshots` answered with no body, as the
  spec documents. Fly answers with the backup record of the snapshot it
  starts, and mudflaps now does too: `{"Msg": {"backup": {...}}}`, the
  snapshot's ID in `graph_id`, `state: "prepare"`. fly-go ignores the body.
- A stop honors the `signal` and `timeout` of its body, and a restart those of
  its query, which were read and ignored: the docker backend stops the container
  with them, and with `stop_config`'s for what they leave out. A restart that
  names no signal uses `SIGINT`, whatever `stop_config` says, as measured on
  Fly. A signal outside the spec's list, or a timeout that is neither a duration
  nor a number of seconds, answers `400`.
- A successful `wait` answers with `state`, `event_id` and `version` besides
  `ok`, and one that times out with `deadline_exceeded: machine failed to reach
  desired state, <state>, currently <state>`, as on Fly. `state` also takes
  several states separated by commas, as in the spec.
- While an update waits to be promoted (`-update-promote-delay`), a second one
  whose `current_version` is the version still read answers `409`, as on Fly: it
  must name the pending version, or none.
- `ps` on a machine that is `replacing` answers `412`, as `exec` does.
- The proxy's answers carry a `fly-request-id`, as Fly's do.
- The proxy answered `503` to a request for an app with no machine, or whose
  machines have no service. As on Fly, it now closes the connection without an
  answer.
- As on Fly, a stop and a suspension answer `{"ok": true}`, as a restart does,
  instead of `{}`; writing a metadata key records a `metadata_update` event; and
  creating a machine whose config has no `image` answers `400` (`config.image
  required`) instead of making one that cannot boot.

### Fixed

- The OpenAPI links in `CONTRIBUTING.md`, the API coverage page and the
  `internal/flaps` package doc pointed at
  `https://docs.machines.dev/spec/openapi3.json`, which now redirects to a 404;
  they point at `https://docs.fly.io/api/machines/openapi.json`.
- A machine's `config` now reads back as the client sent it. Members mudflaps
  does not model — `files`, `init`, `stop_config`, `checks`, `dns`,
  `processes`, `services[].autostop`/`autostart`/`min_machines_running`/
  `checks`, `ports[].force_https`/`tls_options`/`http_options`, extra `guest`,
  `restart` and `mounts` members, and anything the API adds later — were
  dropped on decode, so a deployed config looked drifted on every read. They
  are now kept verbatim on the object they belong to and echoed by create,
  get, list, org list and update; an update still replaces the config whole.
- A `wait` for the machine's current version ran to its timeout (`408`) when
  an update replaced that version meanwhile. As on Fly, it now ends with
  `409` (`aborted: machine version was replaced while waiting for desired
  state, <state>`).
- Deleting a volume answered it with the state it had. As on Fly, the delete
  now answers it `destroyed`.
- A volume's `attached_machine_id` was always `null`. It now follows the
  `config.mounts` of the app's machines: set when a machine that mounts the
  volume is created or updated, cleared when the mount is dropped or the
  machine is destroyed.
- Every machine had the same `private_ip`. Each now gets a distinct address
  inside its app's `network_cidr`.
- A restart went ahead from any state. As on Fly, it is now accepted only from
  `started` or `stopped`; otherwise it answers `412` (`failed_precondition:
  unable to restart machine, not currently started or stopped`).
- An update ignored `skip_launch` and always booted the new version. With
  `skip_launch` the new version is recorded without booting: the machine goes
  through `replacing` and rests in `stopped` (an `update` event, no `start`),
  or stays `created` if it never booted. This holds for both backends.
- An update without `skip_launch` booted the new version whatever the
  machine's state. As on Fly, it now boots it only if the machine was running:
  a machine that is `created`, `stopped` or `suspended` is replaced and rests
  in `stopped` with the new version, and a `start` boots it.
- A machine started while an update that does not boot it was still replacing it
  read `stopped` for a moment before `started`, on both backends, so a client
  that polled it took the new version for one that had ended. It now reads
  `starting` until it is `started`, with no `update stopped` event.
- A start asked for while an update waited to be promoted (`-update-promote-delay`,
  or a `min_secrets_version` still to come) answered `200`, booted the old version
  and was lost: the promotion left the machine `stopped`. As on Fly it now answers
  `412`, `machine getting replaced, refusing to start`.
- The proxy could leave a connection it was to close, such as one whose request
  says `Connection: close`, open until the idle timeout, 60 s.
- Docker backend: deleting an app right after destroying one of its machines
  with `force` answered `500`, because the daemon was still removing the
  machine's container and refused a second removal (`409`, "removal … already
  in progress"). mudflaps now waits for a removal already under way, here and
  wherever it removes a container, and removes the app's volumes and network
  only once its containers are gone.
- `exec` ran in a machine that was not started: the memory backend echoed the
  command, the docker backend answered `500` for a suspended (paused) one. As
  Fly does for a suspended machine, it now answers `412`
  (`failed_precondition: machine not running`) unless the machine is
  `started`.
- Docker backend: an `exec` whose executable does not exist answered `200`
  with exit code 127 and the runtime's error on stdout. As on Fly, it now
  answers `412` with `failed_precondition: exec request failed: No such file
  or directory (os error 2)`, and the machine stays `started`. A command that
  runs and exits 127 by itself (a shell that finds no such command) is still
  an ordinary result.
- Docker backend: an operation queued on a machine (an update, a restart)
  could run while its app was being deleted, or after its volume was, and
  create a container mounting a volume mudflaps had removed. Docker then
  created that volume again, empty and without labels, out of reach of the
  cleanup by namespace. Once an app's deletion starts its machines' queued
  operations are dropped, and a container is created only after checking that
  its volumes still exist (a machine whose volume is gone settles in
  `failed`).
- Docker backend, mudflaps in a container: joining the network of a new app
  whose name sorted before mudflaps' own network moved mudflaps' default
  gateway, and its published ports, to the app's network (Docker 28+), so the
  request creating the app dropped. mudflaps now negotiates up to Engine API
  1.48 and, from that version on, joins app networks — for itself and the
  shared containers — with gateway priority `-1`. The Compose example in the
  docs also gives the project's network `gw_priority: 1`.
- A new ACME certificate answered `status: "pending"` and no `certificates`
  member. As on Fly, it is now `pending_validation`, with an empty
  `certificates` list.
- A snapshot of a volume attached to a machine that had never started on it
  was taken. As on Fly, it now answers `400` (`invalid_argument: unable to
  perform backup against uninitialized volume`): a volume is initialized once
  a machine starts with it attached, or when it is restored from a snapshot.
- Docker backend: `exec` started in the image's `WORKDIR`. On Fly it starts
  in `/`, and now does here too.
- Docker backend: `exec` ran as the image's `USER`. On Fly it runs as root,
  with `HOME=/`, whatever the image declares; it now does here too.
- Docker backend: a machine started again after a stop (or an exit) kept its
  root filesystem, because the stopped container was started again. On Fly a
  stop and a start give a fresh root filesystem, and the volumes keep their
  data; start now removes the stopped container and boots a new one. A
  suspend and a resume still keep it, as on Fly.
- Docker backend: Docker applied a machine's restart policy, starting the same
  container again: the root filesystem stayed, no event told of the exit and
  the machine read `started` throughout. mudflaps now applies the policy
  itself, as Fly does: `exit` with its detail, `stopped` for a pause (Docker's:
  100 ms, doubling up to a minute), then a new container on the same volumes,
  with the secrets of the machine's version. The proxy waits for such a machine
  without starting it.
- Docker backend: a stop asked for in the pause between a crash and the restart
  of the machine's policy held the machine. Fly answers `{"ok": true}` there and
  ignores it: no event, and the machine starts again. So does mudflaps now; a
  stop holds the machine only if it comes while the machine runs.
- Docker backend: a start asked for in that pause booted the machine at once, as
  on Fly, but without the `restart starting` event of its policy, and with
  `restart_count` and the pauses starting over. As on Fly, the event is there
  and they go on.
- Docker backend: an exit during a short restart of the daemon went unnoticed,
  and the machine read `started` with nothing running. Every started machine is
  now checked when the daemon's event stream opens again.
- Each app counted its secrets versions from its own zero. As on Fly, all apps
  now share one count, so an app deleted and created again does not go back.
- A restart answered `{}` and the machine read `restarting`, a state Fly does
  not have. As on Fly it now answers `{"ok": true}` and the machine reads
  `starting` until it is `started` again. Docker backend: a restart kept the
  root filesystem; as on Fly, it now replaces the container (stopped as
  `stop_config` says), so only the volumes keep their data.

## [0.5.0] - 2026-07-16

### Added

- Deploy-failure injection: a machine whose `config.image` is the sentinel
  `mudflaps/unpullable` (bare, or with a `:tag`/`@digest`) settles into `failed`
  instead of `started` on its next boot transition (create/start/restart/update),
  modeling a boot-time image-pull failure ("unable to pull image, not found,
  canceling deploy"). A client that waits for `started` sees a deploy that never
  comes up — `.../wait?state=started` times out (`408`, never a false `started`)
  and `GET .../machines/{id}` reports `state: failed`. The decision is read from
  the machine's latest config when the boot transition fires, so an update back
  to a real image before then still boots. This is the single injection point
  that lets a Machines-API client (e.g. an IaC applier) exercise its
  deploy-failure/cancel path offline and deterministically — real flaps has no
  such magic image (#61).

## [0.4.1] - 2026-07-14

### Fixed

- Machine `config.mounts` is now persisted and echoed back. Previously
  `MachineConfig` had no `mounts` field, so a create body's mounts were dropped
  on unmarshal and `GET .../machines` returned `config.mounts: null` — making a
  mounting machine look drifted on every reconcile (it never no-op'd). The field
  now mirrors fly-go's `MachineMount` and round-trips through create → GET
  (INTENTIUS/chant#868, #59).

## [0.4.0] - 2026-07-12

### Added

- `POST /v1/apps/{app}/machines/{id}/signal` — validates the signal name against
  the Machines API enum (`400` on an invalid name); like stop, mudflaps does not
  model real signal delivery.
- `POST /v1/apps/{app}/machines/{id}/exec` — returns a deterministic
  `ExecResponse` (exit 0, stdout echoes the command); mudflaps runs no real
  command.
- `GET /v1/apps/{app}/machines/{id}/ps` — returns a deterministic process list.

This clears the roadmap: every documented Machines endpoint mudflaps targets is
now implemented, so `/_mudflaps/health` reports an empty `unimplemented` list.

## [0.3.1] - 2026-07-12

### Fixed

- `POST /v1/apps` now requires `org_slug`, returning `400` to match real Fly,
  which rejects app creation without it; the emulator was previously too lenient
  and accepted the request, letting a plan that would fail against Fly pass
  offline.

## [0.3.0] - 2026-07-11

Breadth: the full app-resource surface (volumes, secrets, IPs, certificates) plus
regions, machine version history, and org-scoped listing.

### Added

- Volume endpoints (`GET`/`POST /v1/apps/{app}/volumes`, `GET`/`PUT`/`DELETE
  /v1/apps/{app}/volumes/{vol}`).
- Apply-only secret endpoints (`GET`/`POST`/`DELETE /v1/apps/{app}/secrets[/{name}]`);
  mudflaps stores a digest, never the value.
- IP assignment endpoints (`GET`/`POST /v1/apps/{app}/ip_assignments`, `DELETE
  .../ip_assignments/{ip}`).
- Certificate endpoints (`GET`/`POST /v1/apps/{app}/certificates`, `GET`/`DELETE
  .../certificates/{hostname}`); shape only, no real ACME issuance.
- `GET /v1/apps/{app}/machines/{id}/versions` exposes a machine's instance-ID history.
- Org-scoped listing: `GET /v1/orgs/{org}/machines` and `GET /v1/orgs/{org}/volumes`.
- `GET /v1/platform/regions` returns a static, representative list of Fly regions
  (unblocks region validation for clients).

## [0.2.0] - 2026-07-10

Fidelity and correctness pass from an adversarial audit against `superfly/fly-go`.

### Fixed

- `stop` accepts `timeout` as a duration string (`"0s"`/`"10s"`), matching
  fly-go, instead of rejecting every real client's stop body with `400`.
- `skip_launch` machines rest in `created` rather than the transient `creating`.
- Destroyed machines are reaped from the store, and mutating operations on a
  destroying/destroyed machine are rejected (`400`) instead of resurrecting it.
- `cloneMachine` deep-copies nested service ports/handlers; `clampTimeout` clamps
  non-positive/garbage values to the 1s floor; the update response carries a
  fresh `updated_at`.
- App deletion clears its machines' leases; graceful shutdown cancels in-flight
  `/wait` long-polls so it drains promptly and exits cleanly.

### Changed

- `/wait` honors fly-go's `version` filter and a repeatable `state` param (any
  requested state satisfies the wait); `instance_id` still accepted.
- `cordoned` is surfaced on the machine object (`json:"cordoned"`).
- `signal`, `exec`, and `ps` answer a plain `501` and appear in
  `/_mudflaps/health` instead of falling through to a bare `404`.
- Response shapes match flaps: create-machine returns `200`, `start` returns a
  `MachineStartResponse`, and stop/restart/suspend/cordon/delete return an empty
  body; the non-fly-go `description` field is dropped from lease data.
- Documentation site (`api-coverage`, `fidelity`) synced with the implemented
  surface; added a `RELEASING.md` and a `just release` recipe.

## [0.1.0] - 2026-07-10

### Added

- Stateful in-memory store of apps and machines with full CRUD.
- Asynchronous machine lifecycle state machine driven by an injected clock:
  create → `creating` → `starting` → `started`, plus stop, restart, destroy, and
  suspend/resume (`suspending` → `suspended`, resume via start) transitions.
- Synchronous version churn on update: the update response carries the new
  `instance_id` and the prior version is marked `replaced` (only the boot is
  async), matching flaps.
- Machine leases with nonce, TTL, owner, and expiry; mutations by a non-holder
  are rejected with `409` while a lease is held. A conflicting acquire returns a
  `MachineLease` envelope with the holder's owner/expiry (never the nonce).
- Cordon/uncordon endpoints, and `stop`/`restart` honor their request inputs
  (signal/timeout, `force_stop`).
- Machine metadata endpoints (`GET`/`POST`/`DELETE .../metadata[/{key}]`) — the
  ownership-marker surface.
- `/wait` long-poll endpoint that blocks until a target state or returns `408`
  on timeout (clamped to [1s, 60s]); the deadline is measured on the injected
  clock, so timeouts are deterministic in tests.
- HTTP server covering apps, machines, wait, lease, and metadata endpoints using
  the standard library router.
- `/_mudflaps/health` endpoint reporting version and implemented vs.
  unimplemented paths; volumes, secrets, certificates, and IP assignments return
  `501` (on the Breadth roadmap).
- `mudflaps` command with `-addr` / `MUDFLAPS_ADDR` configuration, structured
  logging, and graceful shutdown.
- Distroless container image, GoReleaser configuration, mkdocs-material doc site,
  and CI.

[Unreleased]: https://github.com/intentius/mudflaps/compare/v0.5.0...HEAD
[0.5.0]: https://github.com/intentius/mudflaps/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/intentius/mudflaps/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/intentius/mudflaps/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/intentius/mudflaps/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/intentius/mudflaps/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/intentius/mudflaps/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/intentius/mudflaps/releases/tag/v0.1.0
