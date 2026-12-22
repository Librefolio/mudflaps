# Getting started

## Run with Docker

```sh
docker run --rm -p 4280:4280 ghcr.io/intentius/mudflaps:latest
```

## Run with Go

```sh
go install github.com/intentius/mudflaps/cmd/mudflaps@latest
mudflaps
```

By default mudflaps listens on `:4280`, echoing Fly's internal
`_api.internal:4280`. Change it with `-addr` or the `MUDFLAPS_ADDR` environment
variable:

```sh
mudflaps -addr :8080
# or
MUDFLAPS_ADDR=:8080 mudflaps
```

## Choose a backend

The backend is what realizes machines, volumes and apps behind the API. Pick it
with `-backend` or the `MUDFLAPS_BACKEND` environment variable:

```sh
mudflaps -backend memory
# or
MUDFLAPS_BACKEND=memory mudflaps
```

`memory` is the default: nothing runs behind a machine, states advance on short
timers, and `exec`/`ps`/`signal` answer deterministically. `docker` runs each
machine as a real container on a Docker Engine; see
[The docker backend](docker-backend.md) for its configuration and how to run it
in a container. An unknown name stops mudflaps at startup with the list of
available backends.

## Issue certificates

Nothing validates DNS here, so an ACME certificate
(`POST /v1/apps/{app}/certificates/acme`) stays `pending_validation` by
default. To test a client that waits for its certificate, have mudflaps issue
certificates after a delay with `-certificate-issue-delay` or the
`MUDFLAPS_CERTIFICATE_ISSUE_DELAY` environment variable, a Go duration:

```sh
mudflaps -certificate-issue-delay 5s
# or, issued at once:
MUDFLAPS_CERTIFICATE_ISSUE_DELAY=0s mudflaps
```

A certificate turns `active` and `configured` once the delay has passed since
it was requested; [Fidelity](fidelity.md#certificates) shows its shape.
A duration that does not parse, or a negative one, stops mudflaps at startup.

## Point a client at it

Machines-API clients read a base-URL override from the environment. Set it to
the address mudflaps listens on:

```sh
export FLY_FLAPS_BASE_URL=http://localhost:4280
```

All API paths are prefixed with `/v1`, exactly as against the real service.

## A quick tour with curl

```sh
BASE=http://localhost:4280

# Create an app.
curl -s -X POST "$BASE/v1/apps" \
  -d '{"app_name":"demo","org_slug":"personal"}'

# Create a machine and capture its id.
MID=$(curl -s -X POST "$BASE/v1/apps/demo/machines" \
  -d '{"region":"local","config":{"image":"nginx"}}' | jq -r .id)

# Block until it is running.
curl -s "$BASE/v1/apps/demo/machines/$MID/wait?state=started"
# => {"ok":true,"state":"started","event_id":"…","version":"…"}

# Inspect it.
curl -s "$BASE/v1/apps/demo/machines/$MID" | jq '{id, state, instance_id}'
```

## Check what is implemented

```sh
curl -s http://localhost:4280/_mudflaps/health | jq
```

The response reports the running version and backend, and lists implemented
and roadmap paths.
