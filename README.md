## multiverse

Multipass cluster manager for homelabs (compatible with Multipass `v1.17.2+`).

## build & test

```shell
go build -o multiverse ./cmd/multiverse
./multiverse --help
go test -race ./...
```

Run real Multipass end-to-end tests on a host with Multipass installed:

```shell
go test -race -tags=multipass -v ./test/integration/...
```

## example

```text
λ multipass start
Launched: primary
Mounted '/Users/username' into 'primary:Home'
```

```text
λ multiverse -master
master.go: master addr: localhost:1337
master.go: api server addr: localhost:1338
```

```text
λ multiverse -worker
worker.go: master to connect addr: localhost:1337
client.go: joined with uuid: $uuid
```

```text
λ multiverse -client -shell -shell-instance-name=primary
ubuntu@primary:~$
```

```text
λ multiverse -client -nodes
Node Name     IPv4                Cpu       Mem                Disk                  Labels           Last Sync
hostname      127.0.0.1:*****     4/8       8.0GiB/16.0GiB     50.0GiB/100.0GiB      disk=nvme        2026-01-01 00:00:00 UTC
```

```text
λ multiverse -client -instances
Node Name     Instance Name     State       IPv4              Image
hostname      primary           Running     xxx.xxx.xxx.xxx   24.04 LTS
```

```text
λ multiverse -client -info
Node Name     Instance Name     State       Cpu       Load               Disk                      Memory
hostname      primary           Running     1         0.07 0.02 0.00     2.5GiB out of 5.0GiB      1.3GiB out of 4.0GiB
```

```text
λ multiverse -client -launch -launch-instance-name=dev01 -launch-num-cores=2 -launch-mem-size=2G -launch-disk-space=10G
instance dev01 launched on node hostname
```

### VM Allocation & Scheduling

`multiverse` schedules VM launches using Kubernetes-style allocatable accounting and atomic in-flight reservations:

- **Master policies & overcommit**: `-scheduling-policy=spread|binpack` (`LeastAllocated` vs `MostAllocated`), `-cpu-overcommit`, `-mem-overcommit`, `-disk-overcommit` (all default to `1.0`).
- **Worker reserves, labels & cordon**: `-reserve-cpu`, `-reserve-mem`, `-reserve-disk` (host OS headroom), `-labels=env=prod,disk=nvme`, `-unschedulable`.
- **Per-launch requests vs limits & selectors**: `-launch-num-cores`/`-launch-mem-size`/`-launch-disk-space` (VM limits), optional `-launch-request-cores`/`-launch-request-mem`/`-launch-request-disk` (scheduling requests `<=` limits), `-launch-node-selector=disk=nvme`, `-launch-policy=binpack`.

### Security (multi-host clusters)

When binding non-loopback addresses (e.g. `-master-addr=0.0.0.0:1337`, `-api-server-addr=0.0.0.0:1338`, `-multipass-proxy-bind=0.0.0.0`), configure TLS (`-tls-cert`, `-tls-key`, `-tls-ca`) and either `-auth-token` / `MULTIVERSE_AUTH_TOKEN` (server-TLS + bearer auth) or `-tls-client-auth` (mTLS), or pass `-insecure` explicitly.

## design

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".assets/design-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset=".assets/design-light.svg">
  <img alt="Multiverse Architecture" src=".assets/design-dark.svg">
</picture>

## licensing note

`proto/multipass/multipass.proto` (and the generated protobuf bindings in `proto/multipass/`) are derived from Canonical Multipass under GPLv3.
