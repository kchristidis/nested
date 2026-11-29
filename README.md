# nested

This prototype demonstrates how to embed one gRPC server (`common`) inside another (`extended`) so that no `extended` concepts leak into `common`.

## Motivation

A proof of concept for the design suggested in [FAB-7069](https://jira.hyperledger.org/browse/FAB-7069?focusedCommentId=36034&page=com.atlassian.jira.plugin.system.issuetabpanels:comment-tabpanel#comment-36034):

![](https://user-images.githubusercontent.com/14876848/33777738-f75a2ee2-dc13-11e7-88ba-09ed6d200be4.png)

## Layout

- `lib/common`: Defines the `common.Get` protobuf service, server (`Server`, `GRPCServer`), and client (`Client`). It has no dependency on `lib/extended`.
- `lib/extended`: Defines the `extended.Get` protobuf service, server (`Server`), client (`Client`), and `EmbeddedServer`, which starts an embedded `common` server, connects to it over gRPC, forwards the `common` portion of each request, and applies the `extended` transformation when `extra` is set.
- `cmd/extended-server`: CLI that runs `EmbeddedServer` and performs ordered graceful shutdown on `SIGINT`/`SIGTERM` (draining `extended` before closing the `common` client and stopping `common`).
- `cmd/extended-client`: CLI that sends a `common` or `extended` `Get` request to `extended-server`.

## Building and Installing

From the repository root:

```bash
go build ./...
```

To install `extended-server` and `extended-client` into your Go bin directory:

```bash
go install ./cmd/...
```

## Usage

Start the server (defaults to `127.0.0.1:5051` for `common` and `127.0.0.1:5052` for `extended`):

```bash
extended-server
```

Available flags:

- `-common-addr` (default `127.0.0.1:5051`): TCP address for the embedded `common` server (supports `:0` for an ephemeral port).
- `-extended-addr` (default `127.0.0.1:5052`): TCP address for the `extended` server.
- `-dial-timeout` (default `3s`): timeout for connecting `extended` to `common`.
- `-shutdown-timeout` (default `5s`): timeout for graceful shutdown on `SIGINT`/`SIGTERM`.

In another terminal, send an `extended` or `common` request:

```bash
extended-client 127.0.0.1:5052 extended
extended-client 127.0.0.1:5052 common
```

Optional client flags:

- `-value` (default `42`): `int32` value for `common.Payload.Value`.
- `-extra` (default `"hello world"` in `extended` mode): string for `extended.Payload.Extra`.
- `-timeout` (default `5s`): RPC timeout.

Example with custom values:

```bash
extended-client -value 99 -extra "custom" 127.0.0.1:5052 extended
```

## Testing

```bash
go test -race -v ./...
```
