# API coverage

mudflaps implements the subset of flaps that an infrastructure-as-code applier
exercises: apps, machines (full lifecycle), metadata, wait, leases, volumes,
secrets (apply-only), IP assignments, and certificates.
Every documented endpoint mudflaps targets is now implemented, so the roadmap is
empty and `/_mudflaps/health` reports an empty `unimplemented` list. Any endpoint
staged there in future answers `501 Not Implemented` with a clear JSON error
rather than a misleading success.

## Implemented

| Method | Path | Notes |
| --- | --- | --- |
| GET | `/v1/apps` | List an organization's apps (`org_slug` required; pages with `limit`/`cursor`). |
| POST | `/v1/apps` | Create an app (`name` or `app_name`, `network`, `idempotency_key`). |
| GET | `/v1/apps/{app}` | Get an app. |
| DELETE | `/v1/apps/{app}` | Delete an app and its machines. |
| POST | `/v1/apps/{app}/machines` | Create a machine; starts the lifecycle (`skip_launch` rests at `created`). |
| GET | `/v1/apps/{app}/machines` | List machines (pages with `limit`; cursor in `fly-next-cursor`). |
| GET | `/v1/apps/{app}/machines/{id}` | Get a machine. |
| POST | `/v1/apps/{app}/machines/{id}` | Update a machine; churns `instance_id` and boots the new version only if the machine was running (otherwise, or with `skip_launch`, it rests at `stopped`). |
| DELETE | `/v1/apps/{app}/machines/{id}` | Destroy a machine (reaped once settled); `412` unless stopped, suspended or failed, or `?force=true`. |
| POST | `/v1/apps/{app}/machines/{id}/start` | Start a stopped or suspended machine. |
| POST | `/v1/apps/{app}/machines/{id}/stop` | Stop a machine; the optional body names a `signal` and a `timeout`. |
| POST | `/v1/apps/{app}/machines/{id}/restart` | Restart a machine, stopping it with `?signal=` (`SIGINT` by default) and `?timeout=`; `?force_stop=` is accepted and ignored. |
| POST | `/v1/apps/{app}/machines/{id}/suspend` | Suspend a machine (resume via start). |
| POST | `/v1/apps/{app}/machines/{id}/cordon` | Cordon a machine. |
| POST | `/v1/apps/{app}/machines/{id}/uncordon` | Uncordon a machine. |
| POST | `/v1/apps/{app}/machines/{id}/signal` | Send a signal (validated; not delivered). |
| POST | `/v1/apps/{app}/machines/{id}/exec` | Exec — deterministic fake result (exit 0). |
| GET | `/v1/apps/{app}/machines/{id}/ps` | List processes (deterministic fake); `412` while the machine is `replacing`. |
| GET | `/v1/apps/{app}/machines/{id}/wait` | Block until a target state (or any resting one, `settled`) or `408`. |
| GET | `/v1/apps/{app}/machines/{id}/versions` | The machine's instance-ID history. |
| GET | `/v1/apps/{app}/machines/{id}/events` | The events of the machine's current version, newest first (20 by default, at most 50 with `limit`). |
| GET | `/v1/apps/{app}/machines/{id}/metadata` | Read machine metadata. |
| POST | `/v1/apps/{app}/machines/{id}/metadata/{key}` | Set a metadata key. |
| DELETE | `/v1/apps/{app}/machines/{id}/metadata/{key}` | Delete a metadata key. |
| GET | `/v1/apps/{app}/machines/{id}/lease` | Read the active lease. |
| POST | `/v1/apps/{app}/machines/{id}/lease` | Acquire or refresh a lease. |
| DELETE | `/v1/apps/{app}/machines/{id}/lease` | Release a lease. |
| GET | `/v1/apps/{app}/volumes` | List volumes (pages with `limit`; cursor in `fly-next-cursor`). |
| POST | `/v1/apps/{app}/volumes` | Create a volume. |
| GET | `/v1/apps/{app}/volumes/{vol}` | Get a volume. |
| GET | `/v1/apps/{app}/volumes/{vol}/snapshots` | List a volume's live snapshots, oldest first (through Fly's phases with `-snapshot-delay`). |
| POST | `/v1/apps/{app}/volumes/{vol}/snapshots` | Take a snapshot (expires after `snapshot_retention` days); answers with Fly's backup record, the snapshot's ID in `Msg.backup.graph_id`. |
| PUT | `/v1/apps/{app}/volumes/{vol}/extend` | Grow a volume (never shrink); answers `{needs_restart, volume}`. |
| PUT | `/v1/apps/{app}/volumes/{vol}` | Update a volume. |
| DELETE | `/v1/apps/{app}/volumes/{vol}` | Delete a volume; answers it `destroyed` (readable for a while with `-volume-destroy-delay`). |
| GET | `/v1/apps/{app}/secrets` | List secrets (names + digests; never values); `?min_version=` waits for a secrets version. |
| POST | `/v1/apps/{app}/secrets` | Set and delete secrets in bulk, atomically, under one new version; answers with the values it set, as Fly does. |
| GET | `/v1/apps/{app}/secrets/{name}` | Get a secret's metadata (never its value); `?min_version=` as above. |
| POST | `/v1/apps/{app}/secrets/{name}` | Set a secret (apply-only; stores a digest); `201`. |
| DELETE | `/v1/apps/{app}/secrets/{name}` | Delete a secret. |
| GET | `/v1/apps/{app}/ip_assignments` | List allocated IPs. |
| POST | `/v1/apps/{app}/ip_assignments` | Allocate an IP. |
| DELETE | `/v1/apps/{app}/ip_assignments/{ip}` | Release an IP (`204`). |
| GET | `/v1/apps/{app}/certificates` | List certificates (always paged: 25 by default, at most 500; `filter`). |
| POST | `/v1/apps/{app}/certificates/acme` | Request an ACME certificate (`201`; no real ACME: pending, or issued after `MUDFLAPS_CERTIFICATE_ISSUE_DELAY`). |
| GET | `/v1/apps/{app}/certificates/{hostname}` | Get a certificate. |
| DELETE | `/v1/apps/{app}/certificates/{hostname}` | Delete a certificate (`204`). |
| GET | `/v1/orgs/{org}/machines` | Machine overviews across the org's apps, oldest `updated_at` first (paged, `updated_after`). |
| GET | `/v1/orgs/{org}/volumes` | Volumes across the org's apps, by ID (paged). |
| GET | `/v1/platform/regions` | List Fly regions (a static, representative set), with `deprecated`. |
| GET | `/_mudflaps/health` | Version, backend and coverage report (mudflaps-only). |
| PUT | `/_mudflaps/apps/{app}/machines/{id}/host_status` | Inject a machine's host status (mudflaps-only). |
| DELETE | `/_mudflaps/apps/{app}/machines/{id}/host_status` | Withdraw it: back to what the backend observes (mudflaps-only). |
| PUT | `/_mudflaps/apps/{app}/volumes/{vol}/host_status` | Inject a volume's host status (mudflaps-only). |
| DELETE | `/_mudflaps/apps/{app}/volumes/{vol}/host_status` | Withdraw it (mudflaps-only). |
| GET | `/_mudflaps/apps/{app}/delays` | The delays set for one app (mudflaps-only). |
| PUT | `/_mudflaps/apps/{app}/delays` | Set Fly's delays for one app, in place of those set before (mudflaps-only). |
| DELETE | `/_mudflaps/apps/{app}/delays` | Withdraw them (mudflaps-only). |

## Roadmap

Empty — every documented Machines endpoint mudflaps targets is implemented,
including `signal`, `exec`, and `ps` (each a deterministic stateful-fake result;
mudflaps runs no real processes). New endpoints are staged here as fly-go / the
OpenAPI grows.

## Wire fidelity

The wire types live in `internal/flaps/types.go`. Their JSON tags are
hand-mirrored against [github.com/superfly/fly-go](https://github.com/superfly/fly-go)
and the [OpenAPI document](https://docs.fly.io/api/machines/openapi.json), which
are the conformance oracles. mudflaps does not import fly-go, so the tags are the
contract: a client must be able to marshal into and unmarshal out of these types
unchanged.
