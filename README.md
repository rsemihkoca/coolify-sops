# coolify-sops

Keep Coolify environment variables in git, with secrets encrypted by [SOPS](https://github.com/getsops/sops), and push them to Coolify with one command.

```
$ coolify-sops plan production
── production/api ──
  + NEW      STRIPE_WEBHOOK_SECRET
  ~ CHANGED  DATABASE_URL
  - EXTRA    OLD_FLAG
  summary: 1 new, 1 changed, 14 same, 1 extra, 2 external
```

## What it solves

Coolify keeps env vars in its own database. They are edited by hand in the UI, have no history, and are hard to copy between environments. Putting a plaintext `.env` in git leaks secrets.

With coolify-sops, git is the source of truth:

- `config.env` holds non-secret values in plaintext.
- `secrets.env` holds secret values, encrypted with SOPS. Key names stay readable, values look like `ENC[AES256_GCM,...]`, so diffs still make sense.
- `plan` compares those files with what Coolify has. `apply` makes Coolify match.

It only ever prints key names, never values. That makes it safe to run from CI logs or an AI agent session.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/rsemihkoca/coolify-sops/main/install.sh | sh
```

Linux and macOS, amd64 and arm64. Set `VERSION=v0.1.0` to pin a version and `BIN_DIR=...` to choose where it goes. Or use Go: `go install github.com/rsemihkoca/coolify-sops@latest`.

It needs two other tools on `PATH`:

- [`coolify` CLI](https://github.com/coollabsio/coolify-cli), with a context for your server: `coolify context add my-server https://coolify.example.com <api-token>`
- [`sops`](https://github.com/getsops/sops) 3.10 or newer, plus an [age](https://github.com/FiloSottile/age) key

## Quick start

```sh
# 1. Create a key (once per machine) and note its public key ("age1...")
age-keygen -o ~/.config/sops/age/keys.txt

# 2. In your infra repo: copy example/ as a starting point, then set the
#    age public key in .sops.yaml and the context name and app UUID in manifest.yaml
#    (UUIDs: coolify --context my-server app list)

# 3. Write the secrets. sops opens your $EDITOR and encrypts on save.
sops production/api/secrets.env

# 4. Check and sync
coolify-sops init               # tools, contexts and decryption all work?
coolify-sops plan production    # what would change
coolify-sops apply production   # push it
```

`apply` only updates the variables in Coolify. Running containers keep their old values until you redeploy the app.

## Layout

```
infra/
├── .sops.yaml                  # which files get encrypted, and for which age key
├── manifest.yaml
└── production/
    └── api/
        ├── config.env          # plaintext
        └── secrets.env         # sops-encrypted
```

The folder layout is up to you. Only the paths in `manifest.yaml` matter, and they are relative to the manifest file.

## manifest.yaml

```yaml
version: 1
environments:
  production:
    coolify_profile: my-server          # coolify context name
    applications:
      api:
        uuid: abc123...                 # Coolify application UUID
        sources:                        # merged in order, later wins
          - path: production/api/config.env
          - path: production/api/secrets.env
        platform_owned_keys: [PORT]
        platform_owned_prefixes: [SERVICE_FQDN_, SERVICE_URL_]
```

- Files whose name starts with `secrets` and ends with `.env` are decrypted with `sops`. All others are read as plain files.
- **Platform-owned** keys are ones Coolify or Docker set on their own (for example `SERVICE_FQDN_*`). They are never pushed or deleted, and `plan` lists them as `external`.
- Values are used exactly as written: `KEY=value`, `export KEY=value` and `#` comments work, but quotes are not removed.

## Commands

| Command | Does |
|---|---|
| `init` | Checks that `coolify` and `sops` exist, every `coolify_profile` is reachable, and every source file decrypts. |
| `plan <env>` | Read-only diff. Exit code 0 means in sync, 2 means drift, 1 means error, so CI can use it. |
| `apply <env>` | Syncs Coolify to the manifest. Refuses to run if Coolify has keys the manifest does not declare (`EXTRA`). |
| `apply <env> --force` | Same, and also deletes those `EXTRA` keys. |

Flags: `--app <name>` limits a command to one application. `--manifest <path>` uses a manifest other than `./manifest.yaml`.

## Where the age key comes from

If `SOPS_AGE_KEY_FILE`, `SOPS_AGE_KEY` or `SOPS_AGE_KEY_CMD` is set, sops uses that. Otherwise the tool uses `~/.config/sops/age/keys.txt` on both Linux and macOS (sops on its own looks somewhere else on macOS).

## Using it from an AI agent

Agents such as Claude Code or Codex can run `plan` and `apply` without seeing a secret value. Add the following to the infra repo's `CLAUDE.md` / `AGENTS.md`:

```md
Secrets: edit only via `sops <file>` by a human. Agents run `coolify-sops plan|apply`,
never `sops -d`, `sops exec-env`, or `coolify ... env list --show-sensitive`.
```

The tool cannot enforce this rule. If the agent can read the age key, it can decrypt the files on its own.

## How apply works

For each application it writes the merged env to a temporary file (mode 0600, inside the manifest directory), runs `coolify app env sync --file`, then overwrites the file with zeros and deletes it. If `--force` is set, it then deletes each `EXTRA` key.

## License

MIT
