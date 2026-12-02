# VibeBuildy SaaS edition (template)

Your SaaS edition of VibeChat as a Git repository: the repository is the control plane of your install
([ADR 0004](https://github.com/buildytech/vibechat-desktop/blob/main/docs/adr/0004-licenses-security-deploy.md)).
Change `edition.json` (or `VERSION`), push, and the `deploy` workflow runs
[`control-plane deploy`](https://github.com/buildytech/control-plane): it checks the edition and the license,
downloads the release and verifies `SHA256SUMS`, uploads everything over SSH, snapshots the data, restarts, checks
health and rolls back on failure. Daily operations (users, credits, moderation) stay in your cabinet at `/_cp/`.

## Start

1. **Use this template** (GitHub) to create your own private repository.
2. Make `edition.json` in the [configurator](https://buildytech.github.io/configurator/) (license tier extended) and
   commit it, or edit the example here. Check it locally: `control-plane edition check --license license.json edition.json`.
3. Prepare the server once (Debian 13): `curl -fsSL https://github.com/buildytech/control-plane/releases/latest/download/install.sh -o install.sh && sh install.sh --edition ./edition.json`
   installs the binary and lays out `/opt/vibebuildy` and the systemd unit (`User=vibebuildy`: create that user). Let the deploy user run
   `sudo systemctl stop|start control-plane` without a password.
4. Set the repository **Secrets** below (Settings, Secrets and variables, Actions).
5. Run the `deploy` workflow with **dry run** first, then without.

## Secrets

| Secret | Required | What |
| --- | --- | --- |
| `VPS_HOST` | yes | Server host name or IP. Without it the workflow runs as a dry run. |
| `VPS_USER` | yes | SSH user on the server. |
| `SSH_KEY` | yes | Private SSH key of that user (a deploy key used only here). |
| `VPS_KNOWN_HOSTS` | recommended | The server's line from `ssh-keyscan <host>`: pins the server key (else accepted on first use). |
| `LICENSE_FILE` | recommended | The content of your `license.json`. Without a valid license the server runs in base mode (one user). |
| `SECRETS_AGE` | optional | An env file encrypted with `age -r <server recipient> -a` (ASCII armor), decrypted on the server with `/etc/vibebuildy/age.key`. Preferred over raw secrets. |
| raw secret names | if no `SECRETS_AGE` | Named by your edition: every `providers[].keyEnv` (for example `VIBECHAT_CLOUDRU_KEY`, `VIBECHAT_YANDEX_KEY`), the payment keys (`CP_YOOKASSA_SHOP_ID`, `CP_YOOKASSA_SECRET_KEY` or `CP_ROBOKASSA_LOGIN`, `CP_ROBOKASSA_PASSWORD1`, `CP_ROBOKASSA_PASSWORD2`) `CURSOR_API_KEY` (only if the edition includes the Cursor SDK; SaaS editions do not) and `CP_MASTER_KEY` (`openssl rand -base64 32`; encrypts login provider secrets in the database). A keyEnv that is not listed in `deploy.yml` yet needs one more `env:` line there. |

Deploy writes the secrets to `/opt/vibebuildy/control-plane.env` (mode 0600) through SSH stdin; they never appear in
the logs or in a command line.

## Files

| File | What |
| --- | --- |
| `edition.json` | Your edition (schema: [schemas/edition.schema.json](https://github.com/buildytech/control-plane/blob/main/schemas/edition.schema.json)). |
| `VERSION` | The control-plane release to deploy. The `check-update` workflow tells you when a newer one exists in your channel (`channel` in `edition.json`: stable or edge). |
| `deploy.env` | Non-secret deploy settings: install folder, SSH port, stop and start commands, health URL, server settings. |
| `allowed_signers` | SSH keys that may sign `edition.json` changes. Checked when `security` is `hardware` or `max` (FIDO2 `ed25519-sk` keys recommended; `max` needs two). |

## Security levels

`security` in `edition.json`: `basic` (password + TOTP for critical actions), `hardware` (FIDO2 keys; edition changes
must be signed commits), `max` (two hardware keys + TPM). With `hardware` or `max`, sign your commits:
`git config gpg.format ssh && git config user.signingkey ~/.ssh/id_ed25519_sk.pub && git commit -S`.

## Other forges

The workflow is thin on purpose: on another forge (GitVerse, GitLab, Forgejo) install the binary the same way and run
`control-plane deploy` with the same variables.
