# Contributing

Thanks for helping to improve the Omni TrueNAS provider.

This is a fork of [bearbinary/omni-infra-provider-truenas](https://github.com/bearbinary/omni-infra-provider-truenas). A problem that also exists there is best reported [upstream](https://github.com/bearbinary/omni-infra-provider-truenas/issues), so that both projects get the fix. The original project takes issues only, no pull requests.

## Pull requests

Open a pull request against `main`. Say what it changes and why, and how you tested it. If you ran it against a real TrueNAS, mention the version: the maintainers' own tests run against recorded and simulated responses.

Before you push:

```bash
CASSETTE_MAX_AGE_DAYS=400 make test   # see docs/testing.md for the variable
make lint lint-concurrency
```

A change that users notice needs an entry under `## [Unreleased]` in [CHANGELOG.md](CHANGELOG.md).

## Reporting a bug

Include:

- TrueNAS SCALE version
- Provider version or image tag
- How you deploy it (Docker Compose on TrueNAS, Kubernetes, Docker Compose elsewhere)
- Logs with `LOG_LEVEL=debug`, without keys and host names

Report security problems as described in [SECURITY.md](SECURITY.md), not in public.

## Code of Conduct

This project follows the [Contributor Covenant](CODE_OF_CONDUCT.md). Be respectful and constructive.
