# epb_test_go

One of the `epb_test_*` applications that exercise the EndPointBlank client
libraries end to end. This one is the Go harness: a `net/http` application
that uses the Go SDK (`github.com/EndPointBlank/end_point_blank_go`) the way a
customer's service would, and serves the same demo routes and data as
`epb_test_js`, `epb_test_py`, `epb_test_rails`, `epb_test_java`, `epb_test_ex`
and `epb_test_dotnet`.

It listens on **3005** (rails 3000, java 3001, py 3002, js 3003, ex 3004,
go 3005, dotnet 3006).

## The two guards

The SDK has two guards, and this application exercises both. They ask intake
different questions, and confusing them is easy:

| Guard | SDK call | Routes here |
| --- | --- | --- |
| authorize | `endpointblank.Authorized` | everything but `/whoami` and `/status` |
| authenticate | `endpointblank.Authenticated` | `/whoami`, and nothing else |

Authorize asks intake whether the caller may use this endpoint, at this
version, on this host. Authenticate asks only whether the credential is valid,
so `/whoami` is registered with no versions.

## Routes

| Route | Guard | Notes |
| --- | --- | --- |
| `GET /status` | none | `200 ok`. Outside the SDK middleware: no credential, not recorded as traffic, never asks intake anything. |
| `GET /books`, `POST /books`, `DELETE /books/{id}` | authorize, version `1` | `POST` needs `title` and `author` (422 otherwise); `student_id` and `teacher_id` are optional whole numbers that fit the table's `INTEGER` column, -2147483648 to 2147483647 (422 outside it, naming the field). A body that is not a single JSON object, or a field of the wrong type, is a 400; so is an `{id}` that is not a whole number up to 2147483647. A missing book is a 404. A book that is added or removed is logged through the SDK as `Added book: <title>` or `Removed book: <title>`, as in `epb_test_js` and `epb_test_dotnet`; a request that changes nothing logs nothing. |
| `GET /computers`, `GET /projectors` | authorize, version `1` | Projectors are grouped by facility. |
| `GET /errors` | authorize, version `1` | Panics on purpose with `This is a test error for error tracking.` The SDK reports it to intake and re-panics, and the application answers `500 {"error":"This is a test error for error tracking."}`, the panic's message in the body as in `epb_test_js` and `epb_test_dotnet`. A failure of the data layer is the exception: it answers a fixed `500 {"error":"Internal Server Error"}` and logs the real error, so a driver message cannot reach a caller. |
| `GET /whoami` | **authenticate** | `{"application": "<EPB_APP_NAME>", "authenticated": true}`. |
| `POST /mesh/relay`, `POST /mesh/reports` | authorize, version `1` | One hop of the mesh ring, see below. |

Like its siblings it needs `Host: test-app.endpointblank.in` (intake
authorizes on the host the request arrives on) and a version in
`Accept: application/vnd.api.v1+json`:

```sh
curl -H 'Host: test-app.endpointblank.in' \
     -H 'Accept: application/vnd.api.v1+json' \
     http://localhost:3005/books
```

**A route registered without a version is never published to intake**, so it
could never be granted. The version here is the string `"1"`, which is what the
SDK derives from `application/vnd.api.v1+json` and what the other test
applications register (the request records in this suite carry
`endpoint_version: "1"`). The SDK's own README writes `"v1"` in its examples;
this application does not follow them, and whether they or the siblings are
right about the version string is worth a separate look.

### How the SDK is wired

* `internal/app/app.go`: every route goes through `endpointblank.Router`
  (published to intake by `Register` at start-up, with its version) and is
  wrapped in `Authorized` or `Authenticated`. The whole route tree sits inside
  `endpointblank.Middleware`, which reports each request, response, log and
  error; a recovery handler outside it turns a panic into a JSON 500.
  `/status` is on the outer mux, outside both.
* `ConfigureSDK` sets the credentials, the intake URL for both the
  authorization and the log plane, the app name, environment and version,
  `LogDelayed` (a request does not wait on the log plane; main flushes on
  shutdown), and `WithTrustProxyHeaders(false)`: nothing sits in front of this
  application, so a forwarding header is whatever the caller sent, and trusting
  it would let the caller choose the scheme, host and port written to its own
  request record. (The SDK's `target_hostname` for authorization is always the
  `Host` header, and its `source_ip` is the first `X-Forwarded-For` hop either
  way; that setting only changes the request record.)
* **A failed registration is logged loudly and does not stop the process.**
  Registration starts once the listener is bound. If publishing the routes to
  intake fails, the application writes an `ERROR [epb_test_go] endpoint
  registration with intake failed; serving anyway: <reason>` line and keeps
  serving. That is what the Go SDK documents for `RegisterEndpoints` ("a failed
  registration should not stop the application starting"), what
  `end_point_blank_py`'s registrar does (it logs and returns), and what
  `epb_test_dotnet` does (it registers in the background). Staging runs the test
  apps with `restart: "no"`, so exiting would keep this one down for the whole
  run whenever intake is merely still starting. **The cost is that nothing
  retries the registration**: the SDK makes three attempts 200 ms apart for a
  connection that never completes, and none for an HTTP answer of any status.
  After that, endpoints that were never published cannot hold grants, so intake
  is expected to refuse authorized requests for them, which would look like a
  grant problem, until the application is restarted with intake reachable (not
  exercised here: no real intake was running). Read the log, not the refusal. For an HTTP refusal the SDK logs intake's status **and** body at
  error level on its own logger (`Failed to update endpoints: 401 - ...`); the
  application's own line carries the error the SDK returns, which is the status
  only (`endpoint registration answered HTTP 401`). When intake is
  unreachable the SDK logs each failed attempt (`HTTP POST to ... failed
  (attempt 1/3): dial failed`), then `Endpoint update to EndPointBlank did not
  complete`, and the application's line carries the transport error. All of
  these lines were observed from the built image, run against a stub intake that
  answered 401 and against a closed port.

### The mesh

`POST /mesh/relay` and `POST /mesh/reports` implement the hop-budget contract
(`end_point_blank_deploy/docs/superpowers/specs/2026-09-08-hop-budget-contract.md`).
The budget is the `X-EPB-Test-Hops` header. At zero or less the hop answers
`terminated` and calls nobody; above zero it makes exactly one POST to the same
path on `EPB_MESH_DOWNSTREAM_URL` with the budget less one, carries
`X-EPB-Test-Run` unchanged, and nests the answer in its own. The outbound call
is authorized with a token the SDK mints for the downstream URL
(`endpointblank.AuthorizationHeader`); there is no fallback to a static
credential, and a failure to mint is a 502 naming the failure.

A hop with budget left and no `EPB_MESH_DOWNSTREAM_URL` answers 500
`downstream_not_configured` and logs it. A downstream that cannot be reached,
answers anything but 200, or answers 200 with a body that is not JSON is a 502
`downstream_failed`, with `origin` naming the first hop that saw the failure.
Timeouts are 10 seconds in total and 3 to connect; there are no retries. The
code is `internal/mesh`, which has no dependency on the rest of the
application.

## Configuration

Names are the ones the siblings use, because the deploy tooling sets the same
ones on every test app. An empty variable counts as unset: compose passes
`${VAR:-}` as an empty string when the operator set nothing.

| Variable | Default | |
| --- | --- | --- |
| `EPB_CLIENT_ID`, `EPB_CLIENT_SECRET` | **none: required** | This application's own credential. |
| `INTAKE_API_URL` | `http://localhost:4001` | Intake serves both the authorization plane and the log plane here. Must not end in `/api`. |
| `PORT` | `3005` | |
| `EPB_APP_NAME` | `epb-test-go` | The name the application reports to intake. |
| `APP_ENV` | `development` | The EndPointBlank environment name. **This is this application's own variable.** The siblings read their framework's (`NODE_ENV` in js, `DJANGO_ENV` in py, `ASPNETCORE_ENVIRONMENT` in dotnet), which staging's compose sets for py and js from `EPB_TEST_APPS_ENVIRONMENT_NAME`. Set it explicitly: unset, the application registers and reports as `development`, and nothing in the deploy repository sets it for this application yet. |
| `GIT_COMMIT` | the VCS revision `go build` stamped, else `0` | Reported to app_portal as the application version. `./start` fills it from git; the image has no git and is built with `-buildvcs=false`, so it reports `0` unless compose sets it. |
| `EPB_CACHE_TTL` | the SDK's (300 s) | Whole seconds, `0` disables caching. Staging's compose sets `0` (through `EPB_TEST_JS_CACHE_TTL`) for `epb_test_js` only, whose comment there says it is the only app exposing the knob; for this application it stays 300 s unless a compose entry sets it, and a grant revoked mid-run is not seen until the entry expires. |
| `EPB_MESH_DOWNSTREAM_URL` | unset | The next hop: an `http://` or `https://` URL with a host, or the application refuses to start. Blank means this application is not in a ring. A trailing slash is trimmed. |
| `EPB_MESH_APP_NAME` | `epb_test_go` | The `app` field of every mesh response. |
| `DATABASE_URL` | local, see below | A `postgres://` URL. Without an `sslmode` it gets `require`; `DATABASE_SSL=false` makes that `disable`. |

A value that is present but unusable (a `PORT` of `abc`, a negative
`EPB_CACHE_TTL`, a `DATABASE_URL` that is not a Postgres URL, an
`EPB_MESH_DOWNSTREAM_URL` that is not an http(s) URL) refuses to start, names
the variable, and exits 1; every problem is reported at once, and no message
repeats a value (a `DATABASE_URL` carries a password and a downstream URL can
carry userinfo; tests pin that for those two, the other messages are fixed
strings). So are
missing credentials: **there is no literal fallback credential**, as in
`epb_test_ex` and `epb_test_dotnet` and unlike rails, java, py and js, whose
fallbacks start as the wrong client and read like an authorization bug. There
could not be one here anyway: app_portal's `seeds.exs` has no application,
environment or credential for `epb_test_go` yet, so there is nothing true to
fall back to.

## Database

Postgres, through `database/sql` and pgx. The application creates its tables
(`books`, `computers`, `projectors`) if they do not exist and seeds them with
the siblings' rows when they are empty, so a fresh database needs only to
exist. Locally, with no `DATABASE_URL`, it uses
`postgres://postgres:postgres@localhost:5432/epb_test_go_development`
(`PGUSER`, `PGPASSWORD`, `PGHOST`, `PGPORT` override the pieces) with no TLS,
and `./build.sh` creates that database. The pool is bounded to 5 open
connections (`database/sql`'s default is no limit, so a burst of requests would
open a connection each); requests past the bound wait for one.

## Running it

```sh
./build.sh                      # creates the dev database, downloads modules, builds bin/epb_test_go
EPB_CLIENT_ID=... EPB_CLIENT_SECRET=... ./start
```

or as an image:

```sh
docker build -t epb_test_go .
docker run --rm -p 3005:3005 -e EPB_CLIENT_ID=... -e EPB_CLIENT_SECRET=... \
  -e INTAKE_API_URL=http://host.docker.internal:4001 \
  -e DATABASE_URL=postgres://... epb_test_go
```

The image is a static binary on `distroless/static:nonroot`. It takes no
`GIT_SHA` build argument; of the siblings only `epb_test_ex`'s image has one,
as a fallback for when `git rev-parse HEAD` cannot run. The version comes from
`GIT_COMMIT` in the environment at run time, and the binary reports `0` when it
is unset (it is built with `-buildvcs=false`, so there is no stamped revision to
fall back to). Staging's compose sets `GIT_COMMIT` from the run id for rails,
java, js and ex, and has no entry for this application yet.

## Building and testing

Needs Go 1.23 or later (`go.mod` says `go 1.23.0` with no toolchain line).

```sh
go vet ./...
go test ./...
```

Without a local Go, run the same thing in a container:

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.23 go test ./...
```

### What the tests do

Every socket the suite opens terminates on 127.0.0.1. `internal/app/helpers_test.go`
is a stub intake: a real loopback HTTP server that answers `/api/authorize`
(the SDK's authenticate guard calls it too, without a target host) as the test
directs, mints tokens at `/api/access_token`, accepts the log plane and the
registration, and records everything it is sent. The application under test
is the real one (`app.New`) on a real `httptest` server, with the real SDK
pointed at the stub. The assertions
are about the bytes the SDK puts on the wire (the body of each authorize call,
the records written to the log plane, the endpoints published), not about
doubles of SDK objects. The data layer is an in-memory `Store`, so nothing in a
plain `go test ./...` needs Postgres, AWS, intake or app_portal.

The wiring tests were checked by mutation, not by reading. In
`internal/app/app.go` these were each removed or altered on their own and a
test went red for each: the middleware, `Authorized` on each of the eight
guarded routes, `Authenticated` on `/whoami` (missing, and swapped for
`Authorized`), the registered versions, both URLs, the credentials, app name,
environment, version, cache TTL, log mode, the trust-proxy setting, the
recovery handler and its started-response tracking, the `/status` placement,
the mesh authorization function and its downstream arguments. The handlers
(each status code, each validation clause, the nil-to-empty normalisation,
the store-failure path), the configuration parsing (each default, each
refusal), `Serve`, and the mesh package were mutated the same way. The
Postgres store was mutated with `TEST_DATABASE_URL` set. Not every line was
mutated; the lines named below are known gaps.

The behaviour added after the first review was mutated one change at a time,
and a test went red for each: the `int32` bounds on `student_id` and
`teacher_id` (each bound, off by one at each end, each field, the status, the
message naming the field); the `Added book:` and `Removed book:` lines (removed,
retexted, written for a rejected add or a missing book); `Serve`'s handling of
a failed registration (the old fatal behaviour restored, the log call removed,
the level, the reason dropped, the `ctx.Err() == nil` guard removed, a line
written on success); the 500 body (the fixed text back, the wrong value,
`storeFailed` echoing the driver's message, the started-response guard, the
encode-failure fallback); the pool bound (removed, 0, 50); and the
`EPB_MESH_DOWNSTREAM_URL` check (disabled, blank refused, valid URLs refused,
the variable not named, the value echoed, `https` refused).

Stated so nobody reads more into the suite than is there:

* **The Postgres store is covered only when `TEST_DATABASE_URL` is set.**
  `internal/app/store_postgres_test.go` skips without it, so a plain
  `go test ./...` does not touch the SQL at all. Point it at any database you
  can create schemas in (each test works in a schema of its own and drops it):
  `TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable' go test ./...`.
  The CI workflow starts a Postgres service and sets it, but this repository
  has no remote yet, so that workflow has never run. Three tests in the file
  need no database and always run: an unreachable database and an unparseable
  DSN are each refused without echoing the password, and `TestThePoolIsBounded`
  checks the bound on the pool `openPool` returns. That `OpenPostgres` really
  runs on that pool is checked only by `TestPostgresStoreRunsOnTheBoundedPool`,
  which is gated: without `TEST_DATABASE_URL` it covers nothing.
* **`main.go` has no unit test.** It reads the environment and calls the
  tested pieces (`LoadConfig`, `ConfigureSDK`, `OpenPostgres`, `New`, `Serve`).
  What its own lines do (the exit code, the flush after `Serve`) was observed
  by running the image, not by a test.
* **Some `Serve` tests assert that something did not happen, which a time
  window can only approximate.** That `Serve` has not returned after a failed
  registration, and that nothing was logged after a successful or a cancelled
  one, are each checked over 200 ms. A fault that took longer than that to
  appear would pass. The `ctx.Err() == nil` guard, which this applies to, went
  red in five of five runs without it, and the four `Serve` tests plus the
  integration test were green under `-race -count=30`.
* **The `sql.Open` error branch in `OpenPostgres` is unreached.** With pgx a
  malformed DSN fails at the ping instead (a test pins that, and that pgx
  redacts the password); the fixed message in the unreached branch, and
  `openPool`'s own error return, are not tested.
* **One test is probabilistic.**
  `TestAStopThatBeatsTheServerGoroutineStillLeavesNothingListening` stops
  `Serve` before it starts and repeats 300 times, because whether the server's
  goroutine has started before `Serve` shuts it down depends on scheduling.
  Removing `Serve`'s wait for that goroutine was caught in six of six runs, at
  iterations 32, 70, 38, 43, 5 and 0, so it is a likely catch, not a certain
  one; on the unmutated code it was green over 40 runs of 300.

CI (`.github/workflows/ci.yml`) vets, checks formatting and runs the suite on
Go 1.23 and the current stable release with `-race`, and has a
`sdk-canary` job that builds against the SDK's `master` and is allowed to
fail. `build-and-push.yml` builds the image for ECR; it is manual-only here (the
siblings push on every merge to master) and cannot succeed until the deploy
repository has an ECR repository and an OIDC trust for this one.

## The SDK dependency

`go.mod` requires `github.com/EndPointBlank/end_point_blank_go v0.1.0`, a
published tag, so a clean clone builds with no `replace` directive. The first
cut of this application pinned the pseudo-version
`v0.0.0-20261217145157-f7e9134ff126` before the tag existed; `v0.1.0` is the
same commit (`f7e9134ff126`) and the two module trees are identical.

To try a newer SDK: `go get github.com/EndPointBlank/end_point_blank_go@<tag or master>`
then `go mod tidy` and `go test ./...`.

## Differences from the siblings, on purpose

* **No fallback credentials** (above), like `epb_test_ex`.
* **A failed registration does not stop the process**, as in `epb_test_py`
  (whose SDK only logs it) and `epb_test_dotnet`; see the first section.
  Note that `epb_test_py/epb_app/apps.py` has a comment saying a failure in
  its start-up hook "takes the boot down loudly". That holds for `db.setup()`,
  but not for the registration request: the SDK's `EndpointUpdate` catches the
  error and logs it, so the comment overstates what happens to registration.
  An earlier version of this README repeated it.
* **A data-layer failure's 500 does not carry its message.** The siblings put
  the message in the body (`{"error": "<message>"}` in js; "Class: message" in
  py and rails); here a handler panic, `/errors` included, does the same, but a
  failure of the database is a fixed `{"error":"Internal Server Error"}` (the
  real error goes to the log and to intake), so a driver message with a
  hostname or username in it cannot reach a caller.
* **Out-of-range ids are a 422.** `student_id` and `teacher_id` outside the
  `INTEGER` column are refused up front, naming the field, instead of reaching
  the database.
* **Stricter input.** A non-integer `{id}` is a 400 (js's `parseInt` turns
  `abc` into `NaN` and `1.5` into `1`), a body that is not valid JSON, has trailing data, or has a
  wrongly typed field is a 400, and a body over 1 MiB is read no further than
  that. A projector with no facility is grouped under `""`.
* **A static, non-root image** with no shell.
* **Graceful shutdown**: on SIGTERM the server drains and the SDK flushes its
  delayed log records before the process exits 0.
