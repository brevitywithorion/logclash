# logclash: find Go log keys logged with different JSON types before Elasticsearch rejects them

[![CI](https://github.com/GillMacedo/logclash/actions/workflows/ci.yml/badge.svg)](https://github.com/GillMacedo/logclash/actions/workflows/ci.yml) [![MIT license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

**A Claude Code skill and Go CLI for Go teams whose JSON logs go to Elasticsearch, OpenSearch or another store that fixes a field's type from the first value it sees. `logclash` reads your Go source with `go/types` and finds every key that `log/slog`, `go.uber.org/zap` or `github.com/go-logr/logr` code logs as a string in one place and a number, bool or object in another, every key that is both a value and the parent of a dotted or grouped key, and every key that collides with the logger's own `msg`, `level` or `time`. Code that doesn't build is refused with exit code 2 instead of being called clean.**

When `"status"` is `200` in one log line and `"ok"` in another, the store maps the field from whichever line it indexes first. Lines with the other type fail with `mapper_parsing_exception` (or, with `ignore_malformed`, lose the field) and are missing from searches and dashboards. Nothing fails in the Go program. The same happens when `"user"` is an email string in one handler and a struct in another, or when one line has `"http": "ok"` and another has `"http.status": 503`. Linters such as `sloglint` and `loggercheck` check key names and key-value pairing in one call; they don't compare the type of a key across the code base.

## What you can ask Claude

- "Our logs in OpenSearch have mapping conflicts. Which of our Go log keys have more than one type?"
- "Is any slog key in this service a string in one place and a number in another?"
- "Elasticsearch says `failed to parse field [code] of type [long]`. Where do we log `code` as a string?"
- "Do any of our zap fields collide with `msg`, `level` or `ts`?"
- "Add a CI check that fails when a log key changes type."

## Install

As a Claude Code plugin:

    claude plugin marketplace add GillMacedo/logclash
    claude plugin install logclash@logclash-marketplace

Or as a CLI with Go 1.22 or newer. It has no dependencies:

    go install github.com/GillMacedo/logclash/plugin/scripts@v0.1.0

That installs a binary named `scripts`; `go build -o logclash ./plugin/scripts` in a clone gives it its own name.

## How to use it

Run it in the root of a Go module, the directory with `go.mod`:

    logclash ./...

It runs `go list -export` on the packages, which compiles them like `go build` does but doesn't run them, then type-checks their source and follows every `slog`, `zap` and `logr` call. Use `-C dir` to check another directory and `-fail` in CI.

## Examples

`examples/shop` is a small made-up order service. Its `applog` package wraps `slog.Logger`, so `logclash` follows the wrapper's `args ...any` to every call site:

    $ go run ./plugin/scripts -C examples/shop
    logclash: examples/shop: ./...
      3 packages, 8 slog calls, 14 typed values under 9 keys
      wrappers followed: (*applog.Logger).Info (slog), (*applog.Logger).Warn (slog)
    
    4 findings
    
    "order" is logged as a string and an object
      string  internal/orders/orders.go:74  slog: "order", o.ID (string)
      object  internal/orders/orders.go:65  slog: "id", o.ID (string) (as the parent of "order.id")
              internal/orders/orders.go:65  slog: "carrier", "ups" (string) (as the parent of "order.carrier")
              internal/orders/orders.go:67  (*applog.Logger).Warn: "order.id", o.ID (string) (as the parent of "order.id")
      A field can't be both an object and a value. Elasticsearch and OpenSearch reject the lines that disagree with the field's first mapping, and they treat a dot in a key as nesting.
    
    "took" is logged as a string and a number
      string  internal/orders/orders.go:68  (*applog.Logger).Warn: "took", took.String() (string)
      number  internal/orders/orders.go:49  (*applog.Logger).Info: "took", took (time.Duration)
      Log stores that set a field's type from the first value they see, such as Elasticsearch and OpenSearch, reject or drop the lines that disagree. Use one type for the key, or give the other one its own key.
    
    "user" is logged as a string and an object
      string  internal/orders/orders.go:57  slog: slog.String("user", o.User.Email)
      object  internal/orders/orders.go:47  (*applog.Logger).Info: "user", o.User (User)
      A field can't be both an object and a value. Elasticsearch and OpenSearch reject the lines that disagree with the field's first mapping, and they treat a dot in a key as nesting.
    
    "msg" is written by log/slog's handlers and also logged by hand in 1 place
      internal/orders/orders.go:74  slog: "msg", reason
      With the default slog handlers the line then has two "msg" keys. JSON parsers disagree on which one wins, and some log stores reject the line. Rename the key, or nest it with slog.Group.

`"order"` is an object because of `log.WithGroup("order")` at line 64 and the dotted key `"order.id"`. `status` is not reported: `Status` has a `String` method, but slog's JSON handler doesn't call it, so both places log a number. Running the program shows the same thing in its real output: `"user":{"id":7,...}` in one line and `"user":"buyer@example.com"` in another, `"took":1500000000` and `"took":"3s"`, and two `"msg"` keys in one line. The integration tests run every example program and check that the reported keys are exactly the keys whose type clashes in its output.

A worker whose keys keep one type each stays quiet, and `-fail` exits 0:

    $ go run ./plugin/scripts -fail -C examples/clean
    logclash: examples/clean: ./...
      1 package, 7 slog calls, 11 typed values under 8 keys
      wrappers followed: main.logf (slog)
    
    No clashes in the keys that were checked.

### zap

`tests/testdata/zapsvc` uses zap's production logger (zap v1.28.0 is vendored, so this runs offline). The first finding is the case behind a fix merged in topfreegames/maestro in May 2026, after Logz.io rejected its lines with `mapper_parsing_exception`: `zap.Any` on a named `uint32` with a `String` method, like gRPC's `codes.Code`, logs a string, while `zap.Uint32` logs a number:

    $ go run ./plugin/scripts -C tests/testdata/zapsvc | head -n 10
    logclash: tests/testdata/zapsvc: ./...
      1 package, 12 zap calls, 14 typed values under 8 keys
    
    5 findings
    
    "code" is logged as a string and a number
      string  main.go:46  zap: zap.Any("code", code) (Code): String method, used by zap.Any
      number  main.go:45  zap: zap.Uint32("code", uint32(code))
      Log stores that set a field's type from the first value they see, such as Elasticsearch and OpenSearch, reject or drop the lines that disagree. Use one type for the key, or give the other one its own key.

The other four: `"http.status"` as a number under `zap.Namespace("http")` and as a string, `"job"` as `zap.Object` and as a sugared string, `"took"` as `zap.Duration` and as `took.String()`, and a hand-written `"level"`.

### Code that doesn't build

    $ go run ./plugin/scripts -C tests/testdata/broken 2>&1 | head -n 3
    logclash: nothing was checked: tests/testdata/broken: ./...: go list can't load or build example.com/broken: # example.com/broken
    ./main.go:8:40: undefined: orderID
    exit status 2

## Real projects

`scripts/check-real-projects.sh` clones these open-source projects at fixed commits (from December 2026) and saves the output in `examples/real-projects/`. These projects log as logfmt or console text by default; the findings matter when their logs are written as JSON (`--log.format=json` for the Prometheus projects, Caddy's default JSON output when not on a terminal).

| Project | Library | Result |
|---|---|---|
| caddyserver/caddy | zap | 2 findings: `not_after` (`zap.String` of `NotAfter.String()` and `zap.Time`, a number with Caddy's default JSON encoder) and `tls` (`zap.Bool` and `zap.Reflect` of the TLS app) |
| prometheus/alertmanager | slog | Refused: the `ui` package embeds `app/dist`, which isn't built in a fresh clone. Run on the other packages: 8 findings, such as `alert` as a name string and as an `*alert.Alert` object, `now` as a `time.Time` and an `int`, and `"msg"` logged by hand |
| prometheus/node_exporter | slog | 4 findings (linux build): `cpu` as a string and an `int64`, `device` as a string and a struct, `metric`, `type` |
| prometheus/pushgateway | slog | 2 findings: `url` as a string and a `*url.URL` (an object in JSON), and `source` logged by hand, which collides with slog's `source` key when `AddSource` is on |
| prometheus/blackbox_exporter | slog | 1 finding: `rcode` as a string and an `int` in `prober/dns.go` |
| prometheus/statsd_exporter | slog | No clashes; 5 values not checked (`os.Signal`, `net.Addr` interfaces and one non-constant key) |
| prometheus/mysqld_exporter | slog | No clashes |

I read the code behind the Caddy findings and the `rcode` finding and they are as reported. I haven't reported them to the projects, and I haven't run these programs to see the lines.

Output from Caddy at the commit above:

    logclash: ./...
      49 packages, 253 zap calls, 254 typed values under 94 keys
      not checked: 25 values or calls whose key or type isn't known before run time (-v lists them)

    2 findings

    "not_after" is logged as a string and a number
      string  modules/caddypki/ca.go:252  zap: zap.String("not_after", issuerCert.NotAfter.String())
      number  modules/caddytls/internalissuer.go:129  zap: zap.Time("not_after", issuerCert.NotAfter): number with zap's production encoder, a string with the development encoder
      Log stores that set a field's type from the first value they see, such as Elasticsearch and OpenSearch, reject or drop the lines that disagree. Use one type for the key, or give the other one its own key.

    "tls" is logged as a bool and an object
      bool    modules/caddyhttp/app.go:628  zap: zap.Bool("tls", useTLS)
      object  modules/caddyhttp/autohttps.go:509  zap: zap.Reflect("tls", app.tlsApp)
      A field can't be both an object and a value. Elasticsearch and OpenSearch reject the lines that disagree with the field's first mapping, and they treat a dot in a key as nesting.

## Usage

    logclash [-fail] [-v] [-json] [-C dir] [-tags tags] [packages]
    logclash -version

- `packages`: package patterns for `go list`, `./...` by default.
- `-C dir`: check the module in `dir`. File positions are shown relative to it.
- `-tags tags`: build tags, passed to `go list`.
- `-v`: list every value or call that couldn't be checked, with the reason.
- `-json`: print the result as JSON (`findings`, `unchecked`, counts).
- `-fail`: exit 1 when there are findings.

Exit codes: 0 done, 1 with `-fail` when there are findings, 2 when nothing could be checked. `go run` turns every non-zero exit code into 1, so build the tool if you need to tell them apart.

## What it reports

| Finding | When |
|---|---|
| Logged as two types | The same key path has values that end up as more than one of string, number, bool and object in JSON. Arrays count as their elements, as Elasticsearch treats them |
| A value and an object | A key path holds a value in one place and is an object in another: a struct or map, `slog.Group`, `WithGroup`, `zap.Namespace`, `zap.Dict`, `zap.Object`, or the parent of a dotted key such as `"http.status"` |
| Written by the logger and by hand | A top-level key named `time`, `level`, `msg` or `source` (slog), or `ts`, `level`, `msg`, `caller`, `stacktrace` or `logger` (zap's production config, also assumed for `logr` with `zapr`) |

### How it works out a value's JSON type

| Value | log/slog JSON handler | zap JSON encoder |
|---|---|---|
| strings, named string types | string | string, or the `String` method's string under `zap.Any` |
| integers, floats, named numeric types | number | number for built-in types; a named type with a `String` method is a string under `zap.Any` |
| `time.Duration` | number (nanoseconds) | number with the production encoder (seconds), string with the development encoder |
| `time.Time` | string | number with the production encoder, string with the development encoder |
| `error` | string (its message) | string (its message) |
| type with `MarshalText` | string | string through `zap.Reflect` or `zap.Any` |
| struct, map, `[]slog.Attr`, `zap.Object`, type with `MarshalLogObject` | object | object |
| `[]byte` | string (base64) | string (base64) |
| `any`, other interfaces, `slog.Value`, `LogValuer`, `MarshalJSON` | not checked | not checked |

`github.com/go-logr/logr` (`Info`, `Error` and `WithValues`) delegates JSON encoding to its `LogSink`; `logclash` assumes the `zapr` sink (`github.com/go-logr/zapr`), which encodes values with `zap.Any` rules and resolves `logr.Marshaler` at run time (counted as not checked). `TestSlogKindsMatchRealOutput`, `TestZapKindsMatchRealOutput` and `TestLogrKindsMatchRealOutput` log one key per row of this table through the real loggers and compare the type in the output with the prediction.

### What it refuses

Each of these exits 2 with nothing on standard output, with and without `-fail` and `-json`:

- A package that doesn't build: a syntax error, a file cut off partway, a type error, garbage or binary data in a `.go` file, a missing import, or a dependency that doesn't compile. One broken package refuses the whole run; pass narrower patterns to check the rest.
- A directory with no `go.mod`, an invalid `go.mod`, a missing directory, a file passed to `-C`, a pattern that matches nothing, or files all excluded by build constraints.
- Code with no `slog`, `zap` or `logr` calls it understands, or calls where no key has both a constant name and a value of known type.

## Limits

- **JSON output with default key names.** With `slog.TextHandler`, logfmt, or a `ReplaceAttr` or encoder config that renames keys, the findings may not apply.
- **One module per run.** Services that write to the same index need a run each, and clashes between them aren't found.
- **Struct contents aren't compared.** A struct logged under `"user"` is an object; its fields aren't matched against `"user.id"` elsewhere.
- **Logger prefixes.** `WithGroup` and `zap.Namespace` are followed through call chains and local or package variables. A logger stored in a struct field or passed as a parameter is assumed to have no prefix.
- **Only direct calls.** Calls through a custom `Logger` interface in your code are not followed. Wrappers are found when they pass their own `...any` or `...zap.Field` parameter straight to a supported call.
- **Run-time types.** Values of interface type and types with `LogValue` or `MarshalJSON` methods are counted as not checked (`-v` lists them).
- **Test files** (`_test.go`) aren't read.
- **zap's time and duration encoders** are assumed to be the production defaults (numbers). Caddy and others change them. For `logr`, the `zapr` sink (`zap.Any` rules with zap's production encoder) is assumed; other sinks such as `slogr` or `stdr` may encode types differently.
- **The go command must match.** `logclash` reads compiler export data, so it runs `go list` with the Go that built it (`GOTOOLCHAIN=local`). A module that needs a newer Go is refused with go's message; run `logclash` with that Go.
- **Not tested** on Windows or macOS, with zap versions other than 1.28.0, with Go versions other than 1.22.12 and 1.27.4, against a running Elasticsearch or OpenSearch, through `go install ...@v0.1.0` (that needs the published repo), or in a live Claude Code session.

## FAQ

**What causes `mapper_parsing_exception: failed to parse field [x] of type [long]`?** The index mapped `x` as a number from an earlier document, and this document has a value that isn't a number. In Go services this is often the same log key used with two types in different places. `logclash` lists those places.

**What does "can't merge a non object mapping with an object mapping" mean?** A field is a plain value in some documents and an object in others, for example `"user": "alice"` and `"user": {"id": 7}`, or `"http": "ok"` and `"http.status": 503`. `logclash` reports these as "logged as a string and an object".

**Does slog use my type's `String` method in JSON logs?** No. `slog.NewJSONHandler` uses `MarshalJSON`, then `Error` for errors, then `MarshalText`, then `encoding/json`. A named int with a `String` method is logged as a number. zap's `zap.Any` does use `String`.

**Does it run my program or send my code anywhere?** It doesn't run your program and has no network code. It runs `go list -export`, which compiles your packages and may download modules the way `go build` does.

**Does it support zerolog, logrus or logr?** `log/slog`, `go.uber.org/zap` (including `SugaredLogger`) and `github.com/go-logr/logr` (`Info`, `Error`, `WithValues`, assuming the `zapr` sink) are supported. zerolog and logrus are not yet supported.

**How is this different from sloglint or loggercheck?** Those check each call: key naming, constant keys, attributes vs key-value pairs, odd argument counts. `logclash` compares every place a key is logged across the module and reports keys whose JSON type differs.

## Tested on

- **The example programs** in `examples/` and `tests/testdata/zapsvc`. The integration tests run each program and check that the keys `logclash` reports equal the keys whose type clashes in the real output.
- **The type table above**, against the real `log/slog` JSON handler and real zap v1.28.0 output, in `plugin/scripts/testdata/`.
- **Real projects:** the seven listed above, on linux/arm64 with Go 1.27.4.
- **Go 1.22.12 and Go 1.27.4** on linux/arm64. All tests pass on both.
- **Bad input,** each with and without `-fail` and with `-json`: an empty directory, `go.mod` only, an invalid `go.mod`, random bytes, NUL bytes, gzip and JSON in a `.go` file, a type error, a missing import, a failing dependency, a failed build log in place of source, a log file passed as a pattern or to `-C`, a missing directory, test files only, build constraints that exclude everything, no log calls, only values of unknown type, one broken package among good ones, and a real source file cut at 25 points (each cut that leaves invalid Go).

## Contributing

Contributions are welcome, from people and from people working with AI agents. See [CONTRIBUTING.md](CONTRIBUTING.md). Good first issues are [listed here](https://github.com/GillMacedo/logclash/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22).

### How pull requests work

1. **Open a PR.** Fork the repo, work on a branch, and keep it to one change. Write a title that says what changes for users, because it becomes the changelog line: `feat:` goes under Added and `fix:` under Fixed.
2. **Automatic check.** Code changes need tests, and `make test` must pass. Changes over 30 lines need a linked open issue (`Closes #<number>`), and a PR can have at most 800 changed lines. If something is missing, a comment tells you what to fix.
3. **Review.** Claude reviews each PR automatically. Code PRs also get a security review and are tested in a sandbox. The review then merges the PR or asks for changes, and a small problem may become a follow-up issue instead. A PR with no new commit 14 days after a change request is closed, and you can reopen it. PRs that change CI, agent settings, npm or Python dependencies, vendored code or build files can't be merged this way, and a comment says so. The same goes for anything the security review doesn't clear.
4. **Release.** A merge that changes what users install becomes a new version within about two hours, with a GitHub Release and, if the project has one, its npm package. Docs and CI changes wait for the next release.

## AI disclosure

This project was largely generated with Claude Code and reviewed by its maintainer.

## About me

I'm Giulliano Macedo, and I build developer tools at GoTech Solutions. Follow along or get in touch:

- GitHub: [GillMacedo](https://github.com/GillMacedo)
- LinkedIn: [giulliano](https://www.linkedin.com/in/giulliano/)
- X: [@giumacedo](https://x.com/giumacedo)

If `logclash` saved you some prompts, a star helps others find it.

---

Built by [Giulliano Macedo](https://github.com/GillMacedo), GoTech Solutions · [LinkedIn](https://www.linkedin.com/in/giulliano/) · [X](https://x.com/giumacedo)
