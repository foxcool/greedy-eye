# Contributing to Greedy Eye

Everything you need is in this repository: no account, provider key or running instance is required.

## Pick a task

Take an open [issue](https://github.com/foxcool/greedy-eye/issues). [`good first issue`](https://github.com/foxcool/greedy-eye/labels/good%20first%20issue) needs little context; [`help wanted`](https://github.com/foxcool/greedy-eye/labels/help%20wanted) is larger. First check that nobody else has taken it: no assignee, no comment saying so, no open pull request. Then comment on the issue to say you are taking it, and we will assign it to you. A claim with no pull request after 7 days is free again. For an idea without an issue, open one first.

## Make the change

1. Fork the repository and create a branch from `main`: `feature/...` or `bugfix/...`.
2. Read [AGENTS.md](AGENTS.md): the rules for people and coding agents, and the project layout. [docs/development.md](docs/development.md) covers setup, [docs/architecture.md](docs/architecture.md) the design.
3. Solve one issue per pull request. Mention other problems you find in the description instead of fixing them.
4. Add a test that fails without your change, when the change affects behaviour.

Use invented data only. Never commit keys, real wallet addresses, balances or other personal data, including in tests and screenshots.

## Check it

You need Go 1.25+, Make and Docker. Integration tests also need the [Atlas CLI](https://atlasgo.io/getting-started).

| Command | When |
|---|---|
| `make check` | Always: vet, lint and unit tests |
| `make gosec` | Always: security scan |
| `make test-integration` | You changed the database, the store or an RPC |

Without Docker, run this instead and say so in the pull request; CI runs the rest:

```bash
make vet fmt-check tag-check test-unit
```

CI also runs the smoke tests; you do not need to.

## Open a pull request

Open it as a draft, and mark it ready when CI is green. In the description, write:

- `Closes #N`;
- **How verified**: the commands you ran and their results, and what you did not run and why;
- **Found debt**: problems you noticed and left alone.

Code written with an AI agent is welcome if you say so and have read and understood all of it yourself.

Commits on `main` are signed. Sign yours if you have a key; if not, the maintainer decides how to sign them when merging. For contributors without a key this replaces the signing rule in AGENTS.md.

## Report a vulnerability

Do not open an issue. Use [private vulnerability reporting](https://github.com/foxcool/greedy-eye/security/advisories/new).
