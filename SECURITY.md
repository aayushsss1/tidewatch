# Security policy

## Reporting a vulnerability

Please report security issues privately through GitHub's
[private vulnerability reporting](https://github.com/aayushsss1/tidewatch/security/advisories/new)
rather than in a public issue or pull request.

Include what you found, how to reproduce it, and the version or commit you tested. You should get an
acknowledgement within a few days. Fixes are released as a patch version with a GitHub security advisory.

## Supported versions

Tidewatch is pre-1.0. Security fixes land on `main` and in the latest release only.

## Scope and hardening

The operator's threat model and the settings that limit what a namespace user can do (cross-namespace
policies, the Prometheus URL allowlist, approver identity) are described in
[docs/concepts.md](docs/concepts.md#multi-tenancy-and-security). What the optional agent sends to an
LLM provider is listed in [docs/agent.md](docs/agent.md).
