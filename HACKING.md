# Developing Uncloud

A short guide on setting up your local development environment.

## Prerequisites

- [mise](https://mise.jdx.dev/) (development environment setup tool)
- [Docker](https://docs.docker.com/get-docker/) with BuildKit (for running end-to-end tests). Make sure the
  [`docker buildx`](https://docs.docker.com/build/concepts/overview/) plugin is installed.

## Setup

Uncloud uses `mise` to install and manage development tools and dependencies. It makes it easy to create reproducible
development environments on developer machines and CI.

Follow the [Installing Mise](https://mise.jdx.dev/installing-mise.html) guide to get it set up on your machine.

Mark the project as trusted and install all required tools (Go, `protoc`, `golangci-lint`, etc.) by running from the
project root:

```shell
mise trust
mise install
```

This reads [`mise.toml`](mise.toml) and installs the exact versions of tools specified there. They will be available in
your `PATH` when you are in the project directory, so you can run `go` or `golangci-lint` directly. The tools won't be
available outside the project, so they don't interfere with system packages.

## Building

This branch uses [Waypost](https://github.com/nick-potts/waypost). Install Cargo and OpenSSH.
For a Linux build, check out the matching Waypost revision and build the bundle.

```shell
git clone https://github.com/nick-potts/waypost.git ../waypost
git -C ../waypost checkout "$(go list -m -f '{{.Version}}' github.com/nick-potts/waypost/go | cut -d- -f3)"
scripts/build-linux.sh dist
tar -C dist -xzf "dist/uncloud-linux-$(uname -m).tar.gz"
export PATH="$PWD/dist:$PATH"
```

Keep the binaries, install scripts and checksum file together. Machine setup copies them over SSH.
Use a fresh host. The installer stores machine data in `/var/lib/uncloud-waypost`.

Build just the CLI:

```shell
go build -o uc ./cmd/uc
```

Or build and run the CLI with mise. It forwards arguments, including help flags, directly to the CLI:

```shell
mise uc --help
mise uc image rm -h
```

The Uncloud daemon (`uncloudd`) only supports Linux, so you need to cross-compile it if you're developing on macOS or
Windows:

```shell
GOOS=linux GOARCH=amd64 go build -o uncloudd ./cmd/uncloudd
```

## Testing

Follow the [Uncloud-in-Docker setup](#uncloud-in-docker-ucind) first. The ingress tests run a local
Caddy process. These commands run the unit and end-to-end tests with the same tools as CI.

```shell
export UNCLOUD_TEST_WAYPOST="$(command -v post)"
mise exec caddy@2.11.9 -- make test
```

To exercise certificate transfers and HTTP-01 forwarding, put the matching `post` and `caddy` binaries on
your path. The process tests use local peers and temporary data directories.

```shell
UNCLOUD_TEST_WAYPOST="$(command -v post)" go test -race ./internal/machine/caddyconfig
```

### End-to-end tests

Follow the [Uncloud-in-Docker setup](#uncloud-in-docker-ucind) to build the image and put `post` on your path.

⚠️ NOTE: You need to rebuild the `ucind` image every time you make changes to the daemon code if you want to test them
in e2e tests.

Then run the tests:

```shell
make test-e2e
```

If tests leave leftover containers, clean them up with:

```shell
make test-clean
```

### Manual testing on dev machines

After making changes to the daemon code, you may want to test them in your dev cluster. Build and install `uncloudd` on
one or multiple dev machines over SSH with:

```shell
mise run dev:install user@host1 user@host2/arm64
```

It will also restart the `uncloud.service` daemon on those machines to pick up the new version. The host format is
`[user@]host[/arch]`. The architecture of a machine defaults to `amd64` if not specified.

To stop the daemon and wipe all Uncloud data on the dev machines, run:

```shell
mise run dev:reset user@host1 user@host2
```

## Linting and formatting

Check the code and formatting without changing files:

```shell
mise run lint
```

Apply formatting and available lint fixes:

```shell
mise run lint:fix
```

## Code generation

Update the generated Go code for the gRPC API after modifying files in [`api/pb`](./api/pb):

```shell
mise run proto
```

Regenerate mocks:

```shell
mise run mocks
```

## Documentation

Regenerate the CLI reference docs after changing commands or flags:

```shell
mise run docs:cli
```

To preview the documentation website, install its dependencies from the project root:

```shell
npm ci --prefix website
```

Then start the local development server:

```shell
mise run docs:dev
```

The server opens the site (http://localhost:3000/) in your browser and reloads it as you edit files in `website/`.

## Uncloud in Docker (UCinD)

The [`ucind`](./cmd/ucind) CLI lets you run Uncloud clusters locally using Docker containers instead of real machines.
Each cluster machine runs as a Docker container connected to a shared Docker network.

Follow [Building](#building) on Linux, then build the local image before running `ucind` or the e2e tests.

```shell
mise ucind:image
export PATH="$PWD/../waypost/target/release:$PATH"
```

You can also run `scripts/docker/build-ucind.sh ghcr.io/psviderski/ucind:latest` directly. Keep this image private.

Create a cluster with 3 machines:

```shell
mise ucind cluster create -m 3
```

This also sets the new cluster as the active context, so you can interact with it using the `uc` CLI right away.

Remove the cluster when you're done:

```shell
mise ucind cluster rm
```

Sometimes crashed tests or interrupted runs can leave orphaned containers and networks behind. Clean them all up with:

```shell
mise ucind:cleanup
```
