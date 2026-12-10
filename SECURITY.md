# Security policy

## Reporting a vulnerability

Please **do not open a public issue** for security problems.

Report them privately through GitHub:
**[Security → Report a vulnerability](https://github.com/NikitaMakovey/jobpilot/security/advisories/new)**
(GitHub private vulnerability reporting). Include the affected version or commit, steps to reproduce
and the impact you expect. You should get a first response within a week.

If that form is not available, open a public issue titled "Security contact request" **without any
details** of the problem, and the maintainer will arrange a private channel with you.

## Never share secrets

- **Never paste API keys, bot tokens, passwords, `.env` contents or your personal CV data** into issues,
  pull requests, discussions or logs you share. Redact them (`sk-ant-…REDACTED`).
- If a key was exposed anywhere, revoke and rotate it immediately at the provider
  (Anthropic Console, Hirify, @BotFather), then update it with `make setup`.
  The rotation steps are in [`docs/SETUP.md`](docs/SETUP.md#шаг-6-ротация-и-отзыв-ключей).

## Scope

jobpilot is self-hosted: each user runs their own instance with their own keys. Relevant reports include
for example leaks of secrets or personal files into git, logs or the Docker image, authentication bypass
on `/queue`, guessable public CV links, or the Telegram bot accepting input from foreign chats.
Issues in Hirify, Anthropic or Telegram themselves should be reported to those services.

## Supported versions

Only the latest release (and `master`) receives fixes.
