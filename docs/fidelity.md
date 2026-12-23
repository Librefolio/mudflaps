# Fidelity

This page describes what mudflaps models faithfully and, just as importantly,
what it deliberately does not.

## Machine lifecycle

A machine moves through transient states into a resting state. mudflaps sets the
transient state as soon as a request arrives, then advances to the resting state
after a short, configurable delay driven by an injected clock. In tests the
clock is a fake, so transitions are instantaneous and deterministic.

```mermaid
stateDiagram-v2
    [*] --> creating: POST machines
    [*] --> created: POST machines (skip_launch)
    creating --> starting
    starting --> started
    starting --> failed: unpullable image
    started --> stopping: POST stop
    stopping --> stopped
    stopped --> starting: POST start
    started --> starting: POST restart
    stopped --> starting: POST restart
    started --> suspending: POST suspend
    suspending --> suspended
    suspended --> starting: POST start (resume)
    started --> replacing: POST update
    stopped --> replacing: POST update
    replacing --> started: new instance_id
    replacing --> stopped: new instance_id (skip_launch)
    started --> destroying: DELETE ?force=true
    stopped --> destroying: DELETE
    suspended --> destroying: DELETE
    failed --> destroying: DELETE
    destroying --> [*]: reaped
```

The states the emulator actually enters fall into three groups:

- Resting: `created`, `started`, `stopped`, `suspended`, and `failed` (see
  [Deploy-failure injection](#deploy-failure-injection)).
- Transient: `creating`, `starting`, `stopping`, `suspending`,
  `replacing`, `destroying`.
- Terminal: `destroyed` (a destroyed machine is reaped from the store), and
  `replaced` for a superseded version.

A `skip_launch` create rests directly at `created` rather than booting. An
update with `skip_launch` records the new version without booting it: the
machine is replaced and rests in `stopped`, or stays `created` if it never
booted. Without `skip_launch` the new version boots only if the machine was
running, as on Fly: from `created`, `stopped` or `suspended` the machine is
replaced and rests in `stopped`, with the new version, until a start boots it.
From the other states it boots as before (Fly's behavior there has not been
measured). A destroyed machine is removed, so a subsequent operation returns
`404` rather than resurrecting it.

While an update waits to be promoted (`-update-promote-delay`, or a
`min_secrets_version` still to come) the machine reads `replacing`, at its old
version, and a start answers `412` with `failed_precondition: machine getting
replaced, refusing to start. Retry the start request after the replacement
finishes`. So does Fly (measured 2026-12-23, in one update with `skip_launch`: two
starts refused, the next one taken as soon as the new version read `stopped`).

mudflaps also shows the new version `replacing`: at once without those delays,
after the promotion with them. Fly has never been seen to, so there is no answer
of its to copy, and a start is accepted: a client that waits for the new version
and then starts it works on both. The machine then reads `starting` until the new
version is `started`, and the replacement records no `update stopped` event.

A stop, a suspension and a restart answer `{"ok": true}`, as on Fly. After a
restart the machine reads `starting` until it is `started` again. On Fly a
restart boots the machine afresh: its root filesystem is the image's again and
only its volumes keep their data, which the docker backend does too.

A restart is accepted only from `started` or `stopped`, as on Fly; from any
other state (`created`, a transient state, `suspended`, `failed`) it answers
`412` with `failed_precondition: unable to restart machine, not currently
started or stopped`, and the machine stays as it was.

On Fly `created` is a phase: a machine created with `skip_launch` moves by
itself to `stopped` 3.2 s later (measured on 2026-12-21), with an `update`
event and the same version, and a start before then answers `412` with
`failed_precondition: unable to start machine from current state: 'created'`.
mudflaps keeps its own behavior by default, so that a machine stays `created`
and a start boots it. Fly's is there to turn on: with `-created-settle-delay`
(`MUDFLAPS_CREATED_SETTLE_DELAY`, a Go duration; `3.2s` for Fly's timing, `0s`
to settle at once) the machine settles in `stopped` that long after its
creation and a start while it is `created` answers that `412`. An update with
`skip_launch` meanwhile does not keep it `created`.

A bare `DELETE` destroys only a machine at rest — `stopped`, `suspended` or
`failed`, the states of the spec's list that mudflaps has (it has no `pending`
or `archived`). Any other state, `created` and the transient states included,
answers `412` with a `failed_precondition: …` message, as on Fly, unless the
request carries `?force=true`; `?kill=true`, which fly-go sends, counts too.
Destroying a machine that is already `destroying` succeeds without doing
anything, as the spec describes; once reaped the machine is gone, so a further
`DELETE` answers `404` where Fly, which keeps `destroyed` machines for a while,
would succeed.

`exec` runs only in a `started` machine. Fly answers `412` with
`failed_precondition: machine not running` for a suspended one; mudflaps gives
the same answer for every other state (`created`, a transient state,
`stopped`, `suspended`, `failed`), which has not been measured on Fly, and the
backend never sees the command.

An `exec` whose executable does not exist is refused too: Fly answers `412`
with `failed_precondition: exec request failed: No such file or directory (os
error 2)`. The docker backend gives the same answer when the runtime cannot
find the executable; the memory backend runs nothing, so it cannot tell.

A destroy answers `200 {}`, while the spec's response is `{"ok": true}`.
mudflaps keeps `{}` on purpose: upstream's `TestResponseShapesMatchFlaps`
asks for an empty object with no `ok` member. That assertion runs
against a machine the test holds a lease on, so it sees the `409`, never a
successful body; `TestDestroyBody` pins the `{}` of a real destroy. fly-go
ignores the body either way.

## Deploy-failure injection

Real deploys don't always succeed: a machine flaps accepts can still fail to
pull its image at boot ("unable to pull image, not found, canceling deploy") and
never reach `started`. mudflaps models the Machines-API state layer, not an image
registry, so that failure can't arise on its own — but a client's deploy-failure
handling still needs testing.

A machine whose `config.image` is the sentinel **`mudflaps/unpullable`** (bare,
or with a `:tag`/`@digest`) settles into `failed` instead of `started` on its
next boot transition — create, start, restart, or an update to that image. The
decision is read from the machine's latest config at the moment the boot
transition fires, so an update back to a real image before then still boots
normally.

For a client that polls `.../wait?state=started`, this is a deploy that never
comes up: the wait returns `408` (it never falsely reports `started`), and a
`GET` of the machine shows `state: failed`. Everything stays deterministic on the
injected clock. Real flaps has no such magic image; the sentinel is the single
injection point that lets an applier exercise its failure/cancel/rollback path
offline.

## Host status injection

Machines and volumes carry `host_status`, the health of their host: `ok` from
creation. A real host can become `unknown` or `unreachable` on its own; in
mudflaps the condition is injected through its control routes:

```sh
curl -X PUT "$BASE/_mudflaps/apps/demo/machines/$MID/host_status" -d '{"host_status":"unreachable"}'
curl -X PUT "$BASE/_mudflaps/apps/demo/volumes/$VOL/host_status" -d '{"host_status":"unknown"}'
curl -X DELETE "$BASE/_mudflaps/apps/demo/machines/$MID/host_status"   # withdraw
```

A backend may also observe its hosts: the [docker backend](docker-backend.md)
derives `host_status` from the Docker daemon, the memory backend never changes
it. The store keeps the two sources apart, and an injected status — `ok`
included — always wins over what the backend observes, until `DELETE`
withdraws it and the backend's view shows again.

While a machine's host is not `ok`, the machine answers its config as
`incomplete_config` and leaves `config` out, as flaps does when it cannot read
the full config from the host; setting `ok` again brings `config` back.

Operations that need the host fail while it is not `ok`: on a machine, start,
stop, restart, suspend, update, exec, signal, ps and a destroy without
`force`; on a volume, extend, snapshot and delete. They answer `503` with an
`unavailable: the machine's host is unreachable` message and change nothing.
The spec documents no code for this; mudflaps follows the gRPC-style
`unavailable` flaps uses in its messages. Reads (get, list, wait, metadata,
versions, leases) and a destroy with `?force=true` still work. Creating a
machine that mounts a volume on such a host is not refused yet.

## Fly's delays for one app

On Fly many operations answer before they are done. mudflaps does them at once
unless a setting says otherwise, and a setting slows down every app. To test how
a client waits without slowing down the rest, a control route sets the same
delays for one app:

```sh
curl -X PUT "$BASE/_mudflaps/apps/demo/delays" -d '{"update_promote_delay":"3s","secrets_wait":"29s"}'
curl "$BASE/_mudflaps/apps/demo/delays"             # what is set for this app
curl -X DELETE "$BASE/_mudflaps/apps/demo/delays"   # withdraw
```

| Name | Same as | Measured on Fly |
| --- | --- | --- |
| `update_promote_delay` | `-update-promote-delay` | about 3 s |
| `created_settle_delay` | `-created-settle-delay` | 3.2 s |
| `volume_destroy_delay` | `-volume-destroy-delay` | 10.5 s |
| `snapshot_delay` | `-snapshot-delay` | 35–39 s |
| `certificate_issue_delay` | `-certificate-issue-delay` | — |
| `secrets_wait` | `-secrets-wait` | 29 s |
| `proxy_refused_retry` | `-proxy-refused-retry` | about 36 s |

The values are Go durations, `0s` included, and win over the settings; a delay
not named keeps the setting's value. A `PUT` replaces what was set before. The
app need not exist yet, so the delays can hold from its creation, and they go
away when it is deleted. An operation keeps the delay it was requested with,
whatever is set or withdrawn meanwhile. The pace of the secrets version
(`-secrets-version-rate`) has no value of its own per app, since all apps share
that version.

## Machine config

A machine's `config` reads back as the client sent it. mudflaps models the
members it acts on (`image`, `env`, `metadata`, `guest`, `services`, `ports`,
`restart`, `mounts`); every other member — `files`, `init`, `stop_config`,
`checks`, `services[].autostop`, `ports[].force_https`, and fields the API adds
later — is kept verbatim on the object it belongs to and written back
unchanged by create, get, list and update. An update replaces the whole config,
as on Fly.

A create whose `image` is empty answers `400` with `config.image required`, as
on Fly (measured 2026-12-22), and so does one without `image` or `config`. An
update without an image is taken: what Fly does with it has not been measured.

Three details follow real Fly rather than the bytes sent:

- Modelled fields carry fly-go's `omitempty`, so a zero value such as
  `"max_retries": 0` is not echoed.
- Member names of modelled fields match case-insensitively (`"Image"` fills
  `image` and reads back as `image`).
- `services[].autostop` answers like real Fly: `"off"` and `"stop"` come back
  as the legacy booleans `false` and `true` (the OpenAPI spec keeps them for
  backward compatibility), `"suspend"` stays a string, and a boolean sent by
  an older client reads back unchanged.

## Leases and nonces

A lease grants its holder exclusive rights to mutate a machine. The holder
proves ownership by echoing the lease nonce in the `fly-machine-lease-nonce`
header.

- Acquire (`POST .../lease`) returns a nonce and an expiry.
- A second acquire while a lease is held returns `409`.
- A mutating operation (update, start, stop, restart, suspend, cordon, destroy)
  by a caller that does not present the held nonce is rejected `409`.
- Leases carry a TTL and expire on the injected clock; after expiry the machine
  is unguarded again.
- Refresh and release require the matching nonce.
- `lease_ttl` on machine creation takes a lease on the new machine; the
  create response carries its `nonce`, as the spec describes, and no other
  response does.

## Stopping a machine that keeps crashing

Between a crash and the restart of its policy a machine reads `stopped`, but it
is not at rest. A stop asked for in that pause answers `200` with `{"ok": true}`,
as any other, and does nothing: it records no event, and the machine starts
again when the pause is over. So does Fly (measured 2026-12-23, four times out
of four, after 3, 4, 7 and 8 crashes in a row). A stop holds such a machine only
if it comes while the machine runs. To tell the pause from a machine at rest, look
at its newest `exit` event: `restarting` is `true` in the pause, and `false`
after a stop that was carried out.

An update holds it whenever it comes, if it has `skip_launch`. In the pause it
does so without `skip_launch` too, as for any machine that reads `stopped`: the
new version waits for a start. A start in the pause answers `200`, with
`previous_state` `stopped`, and ends it at once: the machine records `start
starting`, then the `restart starting` of its policy, and `restart_count` and the
pauses go on from there. So does Fly (measured 2026-12-23: five updates with
`skip_launch`, one without, two starts).

A lease that is not the caller's, an unreachable host or a body that is not valid
is refused in the pause as at any other time; Fly's answers there have not been
measured. Only the Docker backend has such a pause: the memory backend's
processes never end on their own.

## The wait endpoint

`GET /v1/apps/{app}/machines/{id}/wait?state=&version=&timeout=` blocks until the
machine reaches a target state, then returns `200` with `ok`, the `state` it
found, the `version` of the machine and the `event_id` of its newest event, as
on Fly (that Fly's is the newest event is inferred). `state` may be repeated, or
list states separated by commas — any of the requested states satisfies the
wait — and defaults to `started`. `version` scopes the wait to a specific machine version
(`instance_id`); `instance_id` is also accepted. If the timeout elapses first it
returns `408` with Fly's message, `deadline_exceeded: machine failed to reach
desired state, <state>, currently <state>`. The timeout is given in seconds and clamped to the range
[1s, 60s], matching the real service. `state=settled` accepts any resting
state but `created` (`started`, `stopped`, `suspended`, `failed`): on Fly a
wait for `settled` on a `created` machine ends when it moves to `stopped`.

A wait for the machine's current version ends with `409` and `aborted: machine
version was replaced while waiting for desired state, <state>` when an update
replaces that version before the state is reached, as on Fly. A wait for a
version that was already replaced when the wait began still runs to its
timeout: Fly's answer there has not been measured.

## Version churn

Updating a machine mints a fresh `instance_id` unique to the new version,
synchronously, so the update response already carries the new identity (only the
boot to `started` is async). The prior version is marked `replaced`, and mudflaps
keeps the instance-ID history internally.

On Fly the update itself is asynchronous: its response already carries the new
version, `created`, but for a few seconds the machine still reads with the old
version and config, `replacing`. mudflaps does the same with
`-update-promote-delay` (`MUDFLAPS_UPDATE_PROMOTE_DELAY`; about 3 s measured on
Fly). Until the delay ends a `wait` for the new version waits, one for the old
version ends with `409` when the new version takes over, and `exec` and `ps`
answer `412`, though the old version still runs. A second update replaces the
pending one; its `current_version`, if any, must be the pending version: as on
Fly, one that names the version still read gets `409`. The new config's mounts are checked when the update arrives. Unset or `0`, the version
churns within the request as described above.

Every machine read carries `version`, the same value as `instance_id` (which
the spec deprecates). An update whose `current_version` is no longer the
machine's version is rejected with `409` and changes nothing, as the spec
describes.

## Health checks

A machine reports `checks` derived from its config: one per entry of
`config.checks`, by name, then one per check of each service, named
`servicecheck-NN-<type>-<port>` (the `servicecheck-` prefix is what fly-go uses
to tell service checks apart; the rest of the name is mudflaps' own). mudflaps
runs no check: they are `passing` while the machine is `started` and `warning`
— a check that has not run yet — in any other state; `critical` is never
reported, and `output` is empty.

## Machine events

A machine carries its newest 5 `events`, newest first, and only those of its
current version, as on Fly (measured 2026-12-22): an update starts them anew.

`GET …/machines/{id}/events` lists more of them: 20 unless `?limit=` asks for up
to 50, the most a machine keeps. As on Fly (measured 2026-12-22), a limit of 100
answers `400` with `invalid_argument: invalid ListMachineEventsRequest.Limit:
value must be inside range (0, 50]`, and a limit of 0 counts as none. Fly was
asked with nine events, so its own default could not be seen there: 20 is the
spec's. A negative limit gets the same `400` here, by the range the message
names.

The events are the ones Fly records, captured on 2026-12-18, 2026-12-21 and
2026-12-22, with its types, statuses, sources and order. The API's requests have
`user` as `source`, also when the machine itself asks, through `/.fly/api`; what
happens to the machine has `flyd`:

| Operation | Events, oldest first (`type` `status`; *user* in italics) |
|---|---|
| Create | `launch pending`, `promote pending`, *`launch created`*, then `start started` |
| Create with `skip_launch` | the same three, then `update stopped` if it settles in `stopped` (`-created-settle-delay`) |
| Update, on the old version | *`update replacing`*, seen only while an update takes time (`-update-promote-delay`) |
| Update, on the new version | `launch pending`, *`launch created`*, `promote created`, then `start started`, or `update stopped` if it does not boot |
| Start, or resume | *`start starting`*, `start started` |
| Stop | *`stop stopping`*, `exit stopped` |
| Restart | *`restart stopping`*, `exit stopped`, `restart starting`, `start started` |
| Suspend | *`suspension suspending`*, `suspension suspended` |
| Write of a metadata key | `metadata_update started`: the status is the state the machine is in |
| The process ends and the restart policy starts it again | `exit stopped`, `restart starting`, `start started` |
| The same, with a start asked for in the pause | `exit stopped`, *`start starting`*, `restart starting`, `start started` |

An event's `id` is a ULID: events sort by it as they were recorded, also within
one millisecond. `request` has Fly's members, but for `rootfs_usage`:

- an `exit` has `exit_event` (`exit_code`, `oom_killed`, `exited_at`,
  `requested_stop`, `true` when a stop or a restart ended the process, and
  `restarting`, whether the restart policy starts the machine again) and
  `restart_count`. The memory backend's processes always end with code `0`; the
  Docker backend's with their container's;
- `promote` has `previous_version`, `update replacing` has `new_version`, `stop`
  has an empty `reason`, and `start started` has nothing in it.

Not measured on Fly, and so mudflaps' own:

- a start, stop or suspension that the proxy decides (autostart, autostop)
  records only what then happens, not the request, whose source is not known;
  the `exit` of such a stop has no `request`;
- a machine that cannot boot (its image cannot be pulled) records the operation
  with the status `failed`: `launch failed`, `start failed`, `restart failed` or
  `update failed`. So does a process that ends when no restart policy starts it
  again, if it crashed: `exit failed`;
- a stop or a restart of a machine that is not running records no `exit`;
- a `metadata_update` was seen on a `started` machine only, so its status in any
  other state is inferred; deleting a key records nothing;
- `restart_count` is how many times the policy had already started the machine,
  so `0` at a first exit;
- the state read while the machine waits for its restart policy is `stopped`, the
  status of its `exit`.

## Apps

`POST /v1/apps` takes the spec's body: `name` (the older `app_name` is still
accepted), `org_slug`, `network` and `enable_subdomains`. The network is kept
on the app (`default` when omitted); `enable_subdomains` is accepted but no
wildcard certificate is modeled.

An `idempotency_key` makes a retry safe: a second create with the same key and
the same name, or with no name at all, answers `201` with the app the first
request created. The same key with a different name is rejected (`422`).
Once that app is deleted the key no longer answers for it.

A deleted app is gone at once, as on Fly, where however a read of an app just
deleted takes about 5 s to answer `404` (15 deletions of 15, measured
2026-12-21); mudflaps answers without delay.

An app reads back with the spec's App shape: an opaque `id`, an
`internal_numeric_id`, `organization` as an object (`slug`, `name`,
`internal_numeric_id`; the name is the slug, since mudflaps knows no
organization names), `status`, `network` and its `network_cidr` (one `/48` per
organization and network, `fdaa:0:N::/48`), and `machine_count` and
`volume_count` computed at read time. Each machine's `private_ip` is a distinct
address inside its app's `network_cidr` (`fdaa:0:N:a7b::K`); nothing routes
to it.

The spec gives the create response as `{id, created_at}`; mudflaps answers with
the whole App, which carries the `id` and is what fly-go decodes it into.
`created_at` is not modeled.

## Volumes

A volume's `attached_machine_id` follows the `config.mounts` of the machines
in its app: creating or updating a machine that mounts a free volume (by its
`volume` id) attaches it, an update that drops the mount releases it, and the
volume is released once the machine is destroyed and reaped. Creating or
updating a machine so that it mounts a volume another machine holds answers
`412` with a `failed_precondition: volume … is attached to machine …` message
and changes nothing; the spec documents no code for this, so mudflaps uses the
`failed_precondition` flaps gives a refused destroy. A mount that names no
volume of the app is still ignored, where real Fly would reject it. Deleting a
volume that is attached to a machine is refused the same way (`412`,
`failed_precondition`) until the machine is destroyed and reaped.

A delete answers `200` with the volume, `state: "destroyed"`, as Fly does. On
Fly the volume can then still be read: a `GET` answers `waiting_for_detach`
(the list, at the same moment, `scheduling_destroy`) for about 10 s, then
both `pending_destroy`, which Fly's documentation keeps for a day; a second
delete answers `200` and `destroyed` again. mudflaps does the same with
`-volume-destroy-delay` (`MUDFLAPS_VOLUME_DESTROY_DELAY`, a Go duration; 10.5 s
measured), forgetting the volume a day after the delete. For everything else
it is a volume the app no longer has: a snapshot or an extend answers `404`,
the org's list leaves it out, and a machine that mounts it is accepted like
one that mounts any unknown volume (see above). What Fly does there has not
been measured. Unset or `0`, the volume is gone at once and a `GET` answers
`404`.

At creation `snapshot_retention` (days, default 5) and `auto_backup_enabled`
(default `true`) are kept and always present on the wire, as in fly-go;
`attached_alloc_id` is always `null`. Zones are `local-1`, `local-2`, …:
`require_unique_zone` (default `true`) puts a volume in a zone no other volume
of the app with the same name uses, `unique_zone_app_wide` in a zone no volume
of the app uses, and `require_unique_zone: false` takes the first zone. Zones
never run out, so the capacity errors real placement can hit are not modeled.
Values are not range-checked.

Snapshots: `POST .../volumes/{vol}/snapshots` takes one now and `GET` lists
the volume's snapshots oldest first, each with
`retention_days` from the volume's `snapshot_retention`. A snapshot expires
that many days after it was taken, on the injected clock, and disappears from
the list. `snapshot_id` at volume creation restores from a live snapshot of
the app (also after its volume was deleted): the new volume is at least the
snapshot's `volume_size`; an unknown or expired snapshot is a `404`. With the
memory backend no data is modeled, so `size` is `0` and the digest is random;
the [docker backend](docker-backend.md#volume-snapshots) copies the volume's
files, reports their real `size` and digest, and restores them byte for byte.
`volume_size` is taken to be in GB. `auto_backup_enabled` does not take daily
snapshots.

The spec documents no body for the `POST`, and fly-go ignores it; Fly answers
`200` with the backup record of the snapshot it starts, and so does mudflaps:
`{"Msg": {"backup": {...}}}`, whose `graph_id` is the snapshot's ID (the one
the list shows), with `state: "prepare"`, `type: "BACKUP_TYPE_ON_DEMAND"`,
`finished_at: null` and its sizes, as strings, still `"0"`. The record is that
of a snapshot just started even though mudflaps has already taken it: on Fly
the snapshot is `created` some 40 seconds later, here at once. Its numeric
`id`, `app_id` and `volume_id` are mudflaps' own.

On Fly the list shows the snapshot at once, `waiting` and then `running`, with
`created_at` `0001-01-01T00:00:00Z`, `size` 0 and `retention_days` `null`. At
35–39 s a second row with the same `id` appears, `created`, with its size and
a `created_at` about halfway through; some 4 s later the `running` row is
gone. Listed snapshots carry `state: null`; the phase is in `status`. With
`-snapshot-delay` (`MUDFLAPS_SNAPSHOT_DELAY`, a Go duration) mudflaps lists
these phases, scaled to the delay: `waiting` for a fifth of it, `running`
until it ends, both rows for an eighth more, and a `created_at` at its half.
The data are still taken at the request, so a restore from the snapshot works
before it is listed `created`; whether Fly allows that has not been measured.

A volume has no filesystem until a machine first starts with it attached, and
Fly refuses to snapshot it before that: a volume attached to a machine that
has never started on it (created with `skip_launch`) answers `400` with
`invalid_argument: unable to perform backup against uninitialized volume`.
Once a machine has started on it the volume stays initialized, also after the
machine is gone. A volume restored from a snapshot counts as initialized, and
a volume no machine mounts is snapshotted as before: what Fly answers in these
two cases has not been measured.

`PUT .../extend` with `{size_gb}` grows a volume and answers
`{needs_restart, volume}`; a size that is not larger than the current one is a
`400`. `needs_restart` is `true` when the volume is attached to a machine that
is not `started`, and `false` otherwise. On Fly a started machine's filesystem
grows online (`false`) and a stopped one needs a restart (`true`); the other
states of the machine are not measured and follow the stopped case.

## Secrets

Secrets are apply-only on read: reads return a digest, never the value
(`show_secrets` is not modeled). The answer of `POST .../secrets` lists, as
on Fly, only the secrets that call named, by name: one it set with its value,
in clear, and its digest, one it deleted with its name alone, and no
timestamps; it carries the new version twice, as `version` and `Version`.
The values themselves stay in memory, never
on disk, so a backend that runs workloads can inject them into machines.
`min_secrets_version` on a machine create or update must not be newer than the
secrets version (`412` otherwise, but see below for an update); `skip_secrets`
runs the machine without them. `POST .../secrets/{name}` answers `201`. `POST .../secrets`
takes `{"values": {name: value}}`, where a `null` value deletes that secret, and
applies the whole batch atomically under a single new version; an invalid batch
(no values, an empty name) changes nothing.

As on Fly, the secrets version is one count for all apps: each change to any
app's secrets moves it by one, so the versions one app is given are not
consecutive. On Fly it also moves on its own: +1268 in about 3 minutes and
+1000 in 113–116 s, measured 2026-12-21.
`-secrets-version-rate` (`MUDFLAPS_SECRETS_VERSION_RATE`, versions a second;
about `8` for Fly's pace) does the same here; unset or `0`, only changes move
it.

An update whose `min_secrets_version` is still to come is accepted by Fly, which
holds the machine in `replacing`, the old version still running, until the
secrets version gets there: 113–116 s for one 1000 ahead. mudflaps does the same
when the version moves on its own (`-secrets-version-rate`): the update is
promoted when the version it asks for is due, or after `-update-promote-delay`
if that is longer. When that is, is worked out at the request, so secrets
changed meanwhile do not bring it forward. Without a rate the version might
never come, and the update answers `412`. So do, at any rate, a create, and an
update with `skip_launch` of a machine still `created`: what Fly does there has
not been measured.

A read of the secrets with `?min_version=N` (the list, or one secret) answers
at once if the version has reached `N`. If not, Fly holds the call and in the
end gives up with `500` and `{"error": "unavailable: 502 Bad Gateway"}`: after
28.8 and 29.1 s on 2026-12-22. mudflaps gives up at once, or after
`-secrets-wait` (`MUDFLAPS_SECRETS_WAIT`, a Go duration; `29s` for Fly's
timing). A version that comes while the call is held answers it with `200`;
that is inferred, as the calls measured on Fly ended before theirs came. Only
the list was measured; the spec gives both reads the parameter. A `min_version`
that is not a number is ignored, which is not measured either.

A machine runs with the secrets the app had when its version was made. As on Fly
(measured 2026-12-21 and 2026-12-22), a restart, a stop and start, or a process
that exits and is started again, all boot it with those same values, however
many secrets have changed since: only an update brings the new ones. Two cases
have not been measured: in mudflaps a create or update with `skip_launch` takes
the secrets of its own moment, not those of the start that follows, and an
update that waits (`-update-promote-delay`, or a `min_secrets_version` still to
come) takes them when it is promoted.

## Lists and pagination

Every list answers in a stable order: apps, secrets and certificates by name,
machines and volumes by ID, IP assignments by address. Pagination follows the
spec, with opaque cursors that survive inserts and deletes between pages:

- `GET /v1/apps` requires `org_slug` (`400` without it) and lists that
  organization's apps. With `?limit=` it pages, giving the next page's
  `next_cursor` in the body; `total_apps` always counts every match. The
  `app_role` filter is not modeled.
- `GET .../certificates` always pages, as Fly does: `limit` defaults to 25 and
  is capped at 500, `next_cursor` is absent on the last page, `total_count`
  counts every page, and `filter` keeps hostnames that contain it.
- `GET .../machines` and `GET .../volumes` answer everything at once unless
  `?limit=` (1–1000) is given; the next page's cursor then comes in the
  `fly-next-cursor` header. A cursor without a limit is a `400`.

- `GET /v1/orgs/{org}/machines` answers the spec's object: `machines` as
  overviews (`app_name`, `version`, and a `config` reduced to `image`, `guest`
  and `metadata`), oldest `updated_at` first, with `next_cursor`,
  `last_machine_id`, `last_updated_at` and an empty `error_regions`. `limit`
  defaults to 1000 and is capped there; `updated_after` keeps later machines
  unless a cursor is given.
- `GET /v1/orgs/{org}/volumes` answers `volumes` (each with `app_name`) by ID,
  with `next_cursor` and `last_volume_id`, paged the same way. mudflaps keeps
  no `updated_at` on volumes, so `updated_after` and `last_updated_at` are not
  modeled there.

A malformed limit or cursor is a `400`. Cursors never expire (Fly's expire
after 30 minutes). The machine lists' filters (`state`, `region`,
`metadata.{key}`, `include_deleted`, `summary`) are not modeled.

## Certificates

Certificates are created where Fly creates them, `POST .../certificates/acme`
with `{hostname}`, which answers `201` with a pending ACME certificate. A
`POST` on the bare `.../certificates` collection answers `404`, as the real
router does. mudflaps models the certificate's shape, not ACME: nothing
validates DNS, so by default a certificate stays `pending_validation` (the
status Fly gives a new ACME certificate) and unconfigured, with an empty
`certificates` list.

With `-certificate-issue-delay` or `MUDFLAPS_CERTIFICATE_ISSUE_DELAY` set to a
duration, every ACME certificate is issued that long after it was requested
(`0s`: at once, already in the `201`), with either backend. The status is
worked out at each read from the time of the request, on mudflaps' clock, with
no timer. An issued certificate reads as in Fly's documented example:
`status: "active"`, `configured: true`, and one `certificates` entry with
`source: "fly"`, `status: "active"`, `created_at` (when it was issued),
`expires_at` 90 days later (Let's Encrypt's lifetime) and one `issued` key,
`ecdsa` from `lets_encrypt`. In the list, `status`, `configured`,
`acme_requested` and `has_fly_certificate` follow it. The spec does not list
the statuses: `pending_validation` and `active`, like the single `ecdsa` key,
come from Fly's API documentation.

The detail carries only `hostname`, `configured`, `acme_requested`, `status`
and `certificates` (`validation`, `dns_requirements` and `dns_provider` are not
modeled); the list summary has no `dns_provider`, `acme_*_configured`,
`ownership_txt_configured`, `has_custom_certificate`, `created_at` or
`updated_at`. Requesting a hostname that already has a certificate answers
`201` with it rather than `422`, and does not restart its issuance. Custom
certificates (`.../certificates/custom`) and the per-hostname `acme`, `custom`
and `check` routes are not implemented.

## Fly Proxy

With the docker backend, mudflaps' [proxy](proxy.md) routes HTTP by `Host`,
autostarts and autostops machines, and sets Fly's request headers. It does not
simulate TLS: `tls` handlers and `force_https` are ignored and everything is
plain HTTP (`X-Forwarded-Proto: http`). TCP services, `concurrency` limits,
`fly-replay` and the primary region are not modeled either; autostop stops a
machine after a period without traffic rather than by the soft-limit rule, and
`min_machines_running` counts the whole app. Fly stops a machine when the
region's load would fit on one machine fewer, under their `soft_limit`; with
a single machine that means no load at all, so for an app with one machine
the two rules stop it alike. They differ when several machines share light
traffic: Fly stops some of them, mudflaps only those with none. The proxy's error statuses are
mudflaps' choice; its bodies start with Fly's proxy error codes (`PR04`,
`PM03`, …). A started machine that does not listen gets, as on Fly, a `502`
with no body; Fly answers it only after some 36 s of trying, mudflaps after
`-proxy-refused-retry` (`MUDFLAPS_PROXY_REFUSED_RETRY`, default `0`). An app
with no machine, or whose machines have no service, gets no answer: the
connection is closed, as on Fly, which does so after about 2 s on HTTP and 5 s
on HTTPS (measured 2026-12-23), mudflaps at once.
Every answer carries a `fly-request-id` of the shape of Fly's, a ULID and a
region; the region is always `local`, where Fly names the edge that took the
request.

## Errors

Every non-2xx answer is a JSON body `{"error": "<message>"}`, as on Fly. A
`status` member appears only when the failure is classified with one of the
spec's status words (`unknown`, `insufficient_capacity`,
`volume_placement_capacity`, `name_taken`); it is never the HTTP code. Today
mudflaps classifies one failure: creating an app whose name is taken answers
`422` with `"status": "name_taken"` and the message `Name has already been
taken`, which older clients match on.

The spec documents only `200` and `400` for `/wait`; mudflaps answers a timeout
with `408` and a replaced version with `409`, as the real service does in
practice. Unknown apps, machines and
other resources answer `404`, which the spec leaves implicit.

## What mudflaps does not do

mudflaps is an API emulator, not a virtualization platform. It does not:

- Run real microVMs. With the default `memory` backend it runs nothing at all
  and stores the image reference you send; the
  [docker backend](docker-backend.md) runs each machine as a container.
- Provide real networking, private IPs that route, or service load balancing.
- Enforce quotas, billing, regions, or authentication. The one region rule it
  keeps is Fly's refusal of new resources in a deprecated region: `ams`,
  marked `deprecated` in `GET /v1/platform/regions`, answers a machine or
  volume create with `400` and Fly's message (`Region ams is deprecated and
  cannot have new resources provisioned. Please consider using an alternate
  region such as fra`). Any other region, unknown ones included, is
  accepted.
- Persist across restarts; all state is in memory.

These boundaries are intentional. The goal is a faithful model of the API's
stateful behavior, which is what a client needs to test against, without the
weight of the real platform.
