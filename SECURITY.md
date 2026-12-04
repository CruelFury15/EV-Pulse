# EV-Pulse Security Configuration

## Trust boundaries

The Go ingestion service accepts MQTT telemetry, writes/reads InfluxDB, calls
the XModel API, serves `GET /api/scooters`, and upgrades `/ws`. `GET /health`
is intentionally unauthenticated and returns only a liveness response. CORS
and WebSocket origin checks restrict browser origins; they are not
authentication.

The dashboard is a public browser application. Never put service tokens in
`VITE_*` variables or frontend code. In production, place the dashboard and
ingestion service behind a trusted reverse proxy that authenticates browser
users, strips client-provided `X-EVPulse-Proxy-Auth` and
`X-Authenticated-User` headers, and injects its own values upstream, including
for WebSocket upgrades. Keep ingestion unreachable except through that proxy
and trusted service networks.

The XModel API is loopback-bound by default. The Go service sends
`XMODEL_API_TOKEN` as a bearer token when configured. MQTT credentials are
configured separately from the broker URL. InfluxDB credentials are supplied
only in `INFLUXDB3_TOKEN`, never in the URL.

## Environment variables

Copy `.env.example` to `.env`; its secret fields are intentionally empty. Keep
real `.env` files, keys, certificates, and secret-manager exports out of
version control.

| Variable | Purpose and requirements |
| --- | --- |
| `APP_ENV` | `development` or `production`. |
| `INFLUXDB3_URL` | InfluxDB base URL; HTTPS is required in production. Do not include credentials or token query parameters. |
| `INFLUXDB3_TOKEN` | Required in every mode; production requires at least 32 printable ASCII characters and rejects placeholder values. Scope it to the required database access. |
| `INFLUXDB3_DATABASE` | Database used for telemetry and prediction persistence. |
| `MQTT_BROKER` | `tcp://` for local development or `ssl://` for TLS. Production requires TLS. |
| `MQTT_USERNAME`, `MQTT_PASSWORD` | Configure together; both are required in production. The simulator and ingestion process may use different broker identities. |
| `MQTT_TLS` | Optional `true`/`false`; when set it must match the broker scheme. |
| `MQTT_CA_CERT` | Optional trusted CA bundle for broker certificate verification. |
| `MQTT_CLIENT_CERT`, `MQTT_CLIENT_KEY` | Optional mutual-TLS client certificate pair. Protect the private key. |
| `INGESTION_HTTP_ADDR` | Go bind address. Keep loopback when the reverse proxy is local; otherwise bind only to a private interface and firewall it. |
| `INGESTION_ALLOWED_ORIGINS` | Comma-separated exact HTTP(S) dashboard origins; required in production. Wildcards are rejected. |
| `INGESTION_API_TOKEN` | Direct Go API/WebSocket bearer credential; required in production and at least 32 characters. |
| `INGESTION_PROXY_AUTH_TOKEN` | Separate reverse-proxy shared secret; required in production and at least 32 characters. |
| `XMODEL_API_HOST`, `XMODEL_API_PORT` | XModel bind address and port; defaults to loopback. |
| `XMODEL_API_TOKEN` | Shared Go-to-XModel bearer secret; required in production and whenever XModel is network-bound. Production requires at least 32 characters. |
| `XMODEL_PREDICT_URL` | Go's XModel endpoint. HTTPS is required for non-loopback production endpoints. |
| `XMODEL_INFERENCE_ENABLED` | Enables/disables Go inference; production requires the XModel token when enabled. |
| `XMODEL_DEBUG` | Must be false in production; debug mode is only permitted on loopback in development. |
| `VITE_INGESTION_API` | Public ingestion URL embedded in the dashboard build; this is not a secret. |

The simulator reads the MQTT variables above and retains its existing topic
configuration (`MQTT_TOPIC` and `MQTT_PUBLISH_TOPIC_PREFIX`). Use broker ACLs
to allow the simulator to publish only to its telemetry topic and ingestion
to subscribe only to the required telemetry topic. Do not grant either
identity administrative broker permissions.

## Local development

1. Copy `.env.example` to `.env` and set `INFLUXDB3_TOKEN` to a valid local
   InfluxDB token. The ingestion service deliberately refuses an empty token.
2. Keep `APP_ENV=development`, use a local broker, and leave the Go API
   credentials and XModel token empty unless testing authenticated local
   access. If `XMODEL_API_TOKEN` is set, configure the same value for both Go
   and XModel; both sides then require it.
3. Start InfluxDB and the MQTT broker. From `ev-pulse-telementry/ingestion`,
   run `go run .`; from `XModel`, activate its existing Python environment and
   run `python app.py`; start the simulator with its configured Python
   environment; from `ev-pulse-telementry/dashboard`, run `npm run dev`.
4. The dashboard dev server binds to loopback. Do not expose local development
   services to an untrusted network.

## Production deployment

1. Set `APP_ENV=production` independently for each process. Inject secrets
   from a secret manager or protected process environment; do not copy real
   values into `.env.example`, source control, build arguments, or dashboard
   variables.
2. Configure unique, high-entropy values for `INFLUXDB3_TOKEN`,
   `INGESTION_API_TOKEN`, `INGESTION_PROXY_AUTH_TOKEN`, and
   `XMODEL_API_TOKEN`. Keep the Go and XModel token values in sync; keep the
   ingestion API and proxy credentials distinct.
3. Use an HTTPS InfluxDB endpoint, an `ssl://` MQTT broker with verified
   certificates, and HTTPS for remote XModel endpoints. TLS certificate
   verification is enabled; never disable it to work around certificate
   errors. Store private keys outside the repository with restrictive file
   permissions.
4. Run XModel's `app:app` through an organization-approved production WSGI
   server. The Flask development server is explicitly disabled when
   `APP_ENV=production`; this repository does not pin or install a WSGI server.
   Configure request/read/worker timeouts in that server and its reverse
   proxy; Flask enforces the request-size limit but does not impose an
   inference execution deadline itself.
5. Restrict InfluxDB credentials to the required database and read/write
   operations. Restrict MQTT ACLs to the telemetry topics and operations
   required by each service.
6. Set exact `INGESTION_ALLOWED_ORIGINS`. Terminate public TLS at the trusted
   reverse proxy, authenticate dashboard users there, and inject the proxy
   headers only after authentication. Strip any same-named client headers.
   Do not expose the Go listener or internal XModel API directly to the
   public network.
7. Configure `VITE_INGESTION_API` to the public proxy URL before building the
   dashboard. The built frontend contains URLs and public data only, never
   service credentials.
8. Rotate secrets by provisioning the replacement in the dependent services
   and proxy, validating authenticated connectivity, then revoking the old
   value. Avoid logging environment dumps or authorization headers during
   rotation.

## HTTP behavior and limitations

Go routes are: public `GET /health`; authenticated read-only
`GET /api/scooters`; authenticated `/ws` WebSocket upgrade. The API and
WebSocket accept either a direct bearer token or the trusted-proxy headers.
There are no role-separated or state-changing HTTP routes in this service.
Requests are size-limited, and server/client timeouts are configured.
XModel prediction routes require bearer authentication in production or when
bound beyond loopback; `/health` remains public. API errors avoid returning
internal exception details.

Authentication uses shared secrets rather than a user identity provider.
The proxy-header scheme is secure only when the proxy is trusted, strips
untrusted identity headers, and is the only public path to ingestion. Public
health checks reveal liveness. Local development intentionally permits
loopback XModel access without a token and may use a local non-TLS MQTT
broker. Production deployments must provide network isolation, TLS, broker
ACLs, database-scoped credentials, secret rotation, and monitoring.
