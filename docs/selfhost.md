# Self-host a service

## Requirements
- Linux
- The service needs delegated writable cgroups v2

## Bare NixOS

Use the module as a regular Github input. See `packaging/nixos` for reference.

The module writes `/etc/webshot/config.toml`, loads credentials through systemd,
and runs the Go controller with s6 supervision. State lives in `/var/lib/webshot`.
Set `services.webshot.secdistPath` and, for local storage,
`services.webshot.seaweedfsS3ConfigPath`. External PostgreSQL endpoints must be
writable primaries. The public listener remains separate from the administrative
listener; only the public listener is exposed by the managed nginx virtual host.

The three shipped Go executables are fully static. Chromium and managed database
or storage services are separate runtime dependencies supplied by Nix.

## Docker and OCI

No easy way to run atm. Technically possible.

## VM image

No easy way to run atm. Technically possible.

## Official instance

The official instance runs on a bare NixOS host as a systemd service.
