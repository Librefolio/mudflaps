# The Fly Proxy

With the [docker backend](docker-backend.md), mudflaps can also play Fly's
proxy: the front door that routes a request for an app to one of its
machines, starts a machine when none runs, and stops idle ones. It turns on
when `MUDFLAPS_PROXY_ADDR` is set.

```sh
MUDFLAPS_BACKEND=docker MUDFLAPS_PROXY_ADDR=:8080 mudflaps
curl http://web.localhost:8080/      # app "web"
```

## Configuration

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `-proxy-addr` | `MUDFLAPS_PROXY_ADDR` | off | Address the proxy listens on. |
| `-proxy-domain` | `MUDFLAPS_PROXY_DOMAIN` | `localhost` | App `<name>` answers on `<name>.<domain>`. |
| `-proxy-idle` | `MUDFLAPS_PROXY_IDLE` | `5m` | Autostop period (see below). |
| `-proxy-refused-retry` | `MUDFLAPS_PROXY_REFUSED_RETRY` | `0` | How long a machine that refuses the connection is tried again before the `502` (Fly: about 36 s). It can also be [set for one app](fidelity.md#flys-delays-for-one-app). |

The proxy needs a backend that runs machines; with `memory` mudflaps refuses to
start.

## Routing

The `Host` header picks the app: `<app>.<domain>`, or — as on Fly — any
hostname with a certificate on an app (`POST .../certificates/acme`). An
unknown host answers `404`, and an app with no machine that has a service gets
[no answer](#errors).

A machine is a candidate when its config has an HTTP service — a port with
the `http` handler, one published on port 80 preferred — and it is not
cordoned. Requests go round-robin to the started candidates, on the service's
`internal_port`. Only HTTP is proxied: TLS (`tls` handlers, `force_https`)
is not simulated, and TCP-only services are not routed.

Requests carry Fly's headers: `Fly-Client-IP`, `X-Forwarded-For` (prior
value, client, then the proxy's address), `X-Forwarded-Proto: http`,
`X-Forwarded-Port`, `X-Forwarded-SSL: off`, `Fly-Forwarded-Port`, `Fly-Region`
(the machine's region) and `Via: 1.1 fly.io`; the app sees the original
`Host`. Responses get `Via: 1.1 fly.io` and a `fly-request-id`, a ULID followed
by `-local`, in place of any the app sets.

Bodies stream both ways: server-sent events arrive as they are written, large
uploads are not buffered, and WebSocket (any `Upgrade`) works. A connection
with no traffic in either direction for 60 seconds is closed, as on Fly.

## Autostart

When no candidate is started, the proxy wakes one — a machine already
booting first, then a suspended one (resuming is faster), then a stopped one —
unless its service sets `autostart: false`. Concurrent requests share a single
wake: the machine is started once. The proxy then waits, up to 60 seconds,
for the machine to be `started` and for its port to accept connections, and
forwards the request. Services that say nothing about autostart are started,
as Fly does for apps without autostop/autostart settings.

A machine whose process has just ended, and which its restart policy is about
to start again, is waited for in the same way but not started: a request does
not shorten that pause. On Fly a machine with autostart sat out a pause of 10 s
while a request waited for it (measured 2026-12-18).

## Autostop

Every `MUDFLAPS_PROXY_IDLE` the proxy runs a pass, like Fly's stop loop that
runs "every few minutes" — hence the 5-minute default; lower it for quicker
dev cycles. For each app and region it stops or suspends, per the service's
`autostop` (`"stop"`/`true`, `"suspend"`), **at most one** started machine
that has had no traffic for a whole period and none in flight, as long as the
app keeps more started machines than its `min_machines_running`. A machine is
stopped between one and two periods after its last request. Services without
`autostop` (or `"off"`/`false`) are never stopped.

## Errors

The proxy answers in plain text, starting with Fly's proxy error code where
one fits, with Fly's `Server: Fly/…` and `Via: 1.1 fly.io` headers; the HTTP
statuses are mudflaps' choice (Fly documents the codes, not the statuses):

| Status | Body | When |
| --- | --- | --- |
| none | none, as on Fly (the reason in the log) | The app has no machine, or none of its machines has a service: the connection is closed. |
| 404 | `mudflaps proxy: no app answers for host …` | Unknown host. |
| 503 | `PR04: no candidate machines found …` | No machine with an HTTP service that is not cordoned, or none started and none can be woken. |
| 503 | `PM03: machine wake timeout …` | A woken machine did not answer in time. |
| 503 | `PM07: machine state change failed …` | The machine could not be started, or failed. |
| 502 | none, as on Fly (`PC01` in the log) | Nothing listens on the internal port, also after `-proxy-refused-retry`. |
| 502 | `PM05` / `PU02` | The machine cannot be reached, or the request failed midway. |

Without an answer a client sees the connection closed: `curl` says `Empty reply
from server`. Fly closes it too, but only after about 2 s on HTTP and 5 s on
HTTPS, before the TLS handshake ends (measured 2026-12-23); mudflaps closes it
at once. For machines without a service only HTTPS was measured.

## Not modeled

TLS and HTTPS redirects, TCP services, `concurrency` limits and the
soft-limit excess-capacity rule (for an app with one machine it stops the
same machines as the idle period; see [fidelity](fidelity.md#fly-proxy)),
`fly-replay`, the primary region (the `min_machines_running` floor counts the
whole app), and private (Flycast) routing.
