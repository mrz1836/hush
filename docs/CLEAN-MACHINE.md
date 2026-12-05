# CLEAN-MACHINE — agent machine cleanup checklist

> hush's goal is zero secret files at rest on agent machines. This
> checklist is the executable form of that goal, and
> [Pragmatic exceptions](#pragmatic-exceptions) defines the narrow cases
> where a credential may stay. Run it on every agent machine before
> deploying hush, and re-run it periodically as a hygiene check.

---

## What "clean" means

After applying this checklist, an agent machine should have **no API keys,
OAuth tokens, or service credentials in any file the OS will let a
same-user process read**. Secrets only ever appear as environment
variables in processes started by hush.

That includes **copies**: tool backups, agent transcripts, logs, chat
attachments and the Trash, not just the live config file a tool reads.

The list below is not exhaustive — it covers the high-frequency targets
that commodity malware grep for first. New tools that store credentials
in files require equivalent treatment.

### Pragmatic exceptions

Zero secrets at rest is the goal. A credential may stay on disk only if
**all** of these hold:

- **The consuming tool can't use hush.** It has no way to take the value
  from an environment variable or a command; for example, a login
  session that the tool refreshes itself.
- **It is minimally scoped:** the narrowest permissions and the shortest
  lifetime the provider offers.
- **It lives in an owner-only file (mode `0600`) or the OS keyring.**
- **It has a documented revoke/rotate path:** where to revoke it, how to
  issue a replacement, and what stops working in between.

Write each exception down with its location, scope and revoke/rotate
steps. The scans in this checklist will find the file-based ones;
anything they find that is not on your list is a finding. Everything
else is held to zero at rest.

---

## Pre-flight

Before starting:

1. Note which secrets you need to keep. Move them into the vault on the
   trusted host via `hush secret add` (interactive TTY only).
   **Rotate as you migrate** where you can: issue a new value at the
   provider, vault the new value, and revoke the old one. Every copy you
   miss (tool backups, transcripts, attachments, machine backups) then
   holds a dead credential, and §11 becomes cleanup instead of a hunt.
2. Confirm the agent machine has Tailscale running and is reachable from
   the vault host on port 7743.
3. Confirm `hush init --client --machine-index N` has been run on the
   agent (the client key is stored in the OS keychain with ACL).
4. **Inventory scheduled jobs before you delete anything** (§5). launchd,
   cron and systemd jobs do not inherit your interactive shell. A job
   that gets a secret by sourcing a dotfile fails at its next run once §1
   removes the export, often overnight and unnoticed.

---

## Checklist

Every section below is a separate hardening step. Run them in order.
Most steps are reversible (you can copy your secrets back into a dotfile
later if you decide hush isn't for you); rotating a credential and
emptying the Trash are not.

The scans share one pattern of common token shapes. Set it once in the
shell you run the checklist from:

```bash
# sk-…           OpenAI, Anthropic and other generic `sk-` keys
# gh[pousr]_…    GitHub classic PAT, OAuth, user, server and refresh tokens
# github_pat_…   GitHub fine-grained PATs
# xox[abopr]-…   Slack tokens
# AIza…          Google API keys
# AKIA…          AWS access key IDs (aws_secret_access_key: the secret's key name)
# last pattern   Discord bot tokens (three dot-separated base64url parts)
SECRET_RE='sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abopr]-[A-Za-z0-9-]{10,}|AIza[0-9A-Za-z_-]{35}|AKIA[0-9A-Z]{16}|aws_secret_access_key|[MNO][A-Za-z0-9_-]{23,27}\.[A-Za-z0-9_-]{6}\.[A-Za-z0-9_-]{27,}'
```

Every scan prints **file paths (or `file:line`) only, never the matching
text**. A command that prints a matched line copies the secret into your
scrollback, terminal logs and, if an agent runs it, the agent's
transcript (§12).

### 1. Shell dotfiles — remove `export FOO=...` lines for secrets

If pre-flight step 4 found a scheduled job that relies on one of these
exports, migrate that job first (§5).

```bash
# Inspect first — do NOT pipe to a removal tool blindly.
# Prints file:line only, never the line itself.
grep -HnE "$SECRET_RE"'|(KEY|TOKEN|SECRET|PASSWORD)[A-Z0-9_]*=' \
  ~/.zshrc ~/.zshenv ~/.zprofile ~/.zlogin ~/.bashrc ~/.bash_profile \
  ~/.profile 2>/dev/null | cut -d: -f1,2
```

If matches appear: edit each file, delete the matching `export` lines.
**Restart any open shells** (or `unset $VAR` in each one) so the secrets
disappear from existing process environments.

Files to check (edit/remove the secret lines manually — these are
hand-edits, NOT bulk-delete commands):

- `~/.zshrc`, `~/.bashrc`, `~/.bash_profile`, `~/.profile`
- `~/.zshenv`, `~/.zprofile`, `~/.zlogin`, `~/.zlogout`
- `~/.config/fish/config.fish` (if you use fish)
- `/etc/profile.d/*.sh` (system-wide; usually empty of secrets, but check)

### 2. Tool-specific credential stores

**GitHub CLI:**

```bash
gh auth status   # lists each account and where its token is stored
gh auth logout   # one account per run; repeat for each account listed
gh auth status   # expect: "You are not logged into any GitHub hosts"
```

Don't judge this by `~/.config/gh/hosts.yml`. Current `gh` stores the
token in the OS credential store (`gh auth status` shows `(keyring)`), so
`hosts.yml` can list your account and settings with no token in it. `gh`
writes the token into that file only with `--insecure-storage`, or when
no credential store is usable. A non-empty `hosts.yml` doesn't prove a
token is present, and an empty one doesn't prove the machine is clean.

Recent `gh` releases also revoke the token at GitHub on logout, so every
copy of it stops working, and remove the host's saved HTTPS credentials
from Git credential helpers (`--no-revoke` makes it local-only; see
`gh auth logout --help`). Vault a separately issued token, scoped to what
the machine needs, rather than the one `gh` created.

If an account is still listed after you have logged out of each one, it
is labelled `(GH_TOKEN)` or `(GITHUB_TOKEN)`: that token comes from the
environment. Find where the variable is exported (§1, §5).

After this, `gh` works via the `GH_TOKEN` / `GITHUB_TOKEN` env var only —
exactly what `hush request --scope GITHUB_TOKEN` will inject.

**AWS CLI:**

```bash
# If you have non-secret config (region, output format), keep it.
# Remove the credentials file specifically:
test -e ~/.aws/credentials && rm ~/.aws/credentials
test -e ~/.aws/config && grep -qE 'aws_access_key|aws_secret' ~/.aws/config && \
  echo "edit ~/.aws/config to remove credential keys"
```

After this, AWS SDK / CLI works via env vars: `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY`, optional `AWS_SESSION_TOKEN`. Inject via
`hush request --scope AWS_ACCESS_KEY_ID,AWS_SECRET_ACCESS_KEY`.

**AI SDKs and agent CLIs:**

SDKs read API keys from environment variables (`ANTHROPIC_API_KEY`,
`OPENAI_API_KEY`, `GOOGLE_API_KEY` / `GEMINI_API_KEY`), which hush can
inject. Inspect tool-specific config directories too:

```bash
ls -la ~/.config/anthropic ~/.config/openai 2>/dev/null
# If config dirs hold credentials, remove the credential files specifically.
```

Agent CLIs that sign in with OAuth are different: they keep the login
session, including a long-lived refresh token, on disk or in the OS
keyring. At the time of writing:

| Tool | Where the login is stored | Keyring option |
|------|---------------------------|----------------|
| Codex CLI | `$CODEX_HOME/auth.json` (default `~/.codex/auth.json`, mode `0600`) | `cli_auth_credentials_store = "keyring"` in `config.toml` |
| Gemini CLI | `~/.gemini/oauth_creds.json` (mode `0600`) | `GEMINI_FORCE_ENCRYPTED_FILE_STORAGE=true` |
| Claude Code | Linux: `~/.claude/.credentials.json` (mode `0600`). macOS: the Keychain, or that same file if the Keychain refuses the write (for example, locked in an SSH session). `CLAUDE_CONFIG_DIR` moves the file. | The Keychain is the macOS default |

```bash
# Names and modes only:
ls -la ~/.codex/auth.json ~/.gemini/oauth_creds.json \
  ~/.claude/.credentials.json 2>/dev/null
```

Storage locations change between releases, so check each tool's current
docs. These sessions can't simply move into the vault, because the tool
rewrites them every time it refreshes the login. For each tool, pick one:
log out on machines that don't need it; switch to its keyring option;
run it with an API key from the environment under `hush request --exec`,
if the tool supports that; or record it as a
[pragmatic exception](#pragmatic-exceptions). Agent tools may also keep
OAuth tokens for the MCP servers they connect to (Codex has a separate
`mcp_oauth_credentials_store` setting).

**Docker registry credentials:**

```bash
# Docker stores registry creds in ~/.docker/config.json (often base64,
# not encrypted). If you have CI registry credentials there, rotate them
# and store them in the vault.
grep -l '"auth":' ~/.docker/config.json 2>/dev/null
```

If you keep docker credentials on the machine, ensure they are
short-lived (use `docker login` + `docker logout` per session, or use
ephemeral tokens via your registry's auth proxy).

### 3. `.env` files anywhere under `$HOME`

```bash
# Find them — review each one before deleting.
find ~ -maxdepth 6 -name '.env' -type f 2>/dev/null
find ~ -maxdepth 6 -name '.env.*' -type f 2>/dev/null
```

For each `.env` file:

- If it's in a project repo, decide whether the project really needs
  it on disk, or whether you can run the project under
  `hush request --exec "<command>"` instead.
- If you keep it, ensure the project's `.gitignore` excludes it.

### 4. Key files (`*.key`, `*.pem`)

```bash
# Inspect — do NOT bulk-delete; some are legitimate (SSH host keys, TLS certs).
find ~ -maxdepth 5 \( -name '*.key' -o -name '*.pem' -o -name 'id_rsa' -o -name 'id_ed25519' \) -type f 2>/dev/null
```

Decide per file:

- SSH user keys (`~/.ssh/id_*`) — keep, but ensure passphrase-protected.
- Project signing keys, JWT signing keys, app-specific PEMs — move into
  the vault as base64-encoded secrets if needed at runtime, then remove
  the file.

### 5. Cron / launchd / systemd jobs

Scheduled jobs **do not inherit your interactive shell**. launchd, cron
and systemd start them with a minimal environment, so a job sees a
dotfile export only if the job, or a script it runs, sources the dotfile
itself or starts a login shell. Delete the export and the job fails at
its next run, often overnight with nobody watching. Inventory first
(pre-flight step 4), migrate, and only then remove the exports in §1.

Where to look:

- macOS launchd plists (`EnvironmentVariables`, `ProgramArguments`):
  `~/Library/LaunchAgents/*.plist`, plus `/Library/LaunchAgents/*.plist`
  and `/Library/LaunchDaemons/*.plist` (system-wide).
- systemd user units (`Environment=`, `EnvironmentFile=`, `ExecStart=`):
  `~/.config/systemd/user/*.service`; list timers with
  `systemctl --user list-timers`.
- crontab entries: `crontab -l`.

```bash
# Job definitions that carry env or source a dotfile (paths only):
grep -lE 'EnvironmentVariables|Environment(File)?=|source |\. ~/|zshrc|bashrc|profile|zsh -l|bash -l' \
  ~/Library/LaunchAgents/*.plist ~/.config/systemd/user/*.service 2>/dev/null
# crontab lines that set env or source a dotfile (line numbers only):
crontab -l 2>/dev/null | grep -nE '^[A-Za-z_][A-Za-z0-9_]*=|source |\. ~/|zshrc|bashrc|profile' | cut -d: -f1
```

Follow each job to the script it runs, and check that script the same
way, including for the variable names you are about to remove.

Then migrate each job:

- Replace inline secrets and dotfile sourcing with a
  `hush request --exec` or `hush supervise` invocation. The
  `hush supervise` model is preferred for long-running jobs (see
  [`docs/DAEMONS.md`](DAEMONS.md)).
- A job that must run unattended on a schedule can't wait for a human
  approval on every run. Run it under a supervisor with a **standing
  lease**: one human approval, then machine-bound, scoped, audited and
  revocable reissue with no further taps (see
  [`docs/STANDING-LEASE.md`](STANDING-LEASE.md) and
  [`docs/DAEMONS.md`](DAEMONS.md) §6).
- After migrating, start each job once by hand
  (`launchctl kickstart gui/$(id -u)/<label>`,
  `systemctl --user start <unit>`) and check that it worked, instead of
  waiting for its next scheduled run.

### 6. Editor / IDE plugin caches

Some editor plugins cache API keys (LLM autocomplete, AI assistants):

- `~/.config/Code/User/settings.json` (VS Code)
- `~/.config/JetBrains/*/options/*.xml`
- `~/Library/Application Support/{Cursor,Code,JetBrains}/`

Inspect for fields named `apiKey`, `token`, `secret`. Replace with the
plugin's mechanism for reading from env vars (most modern plugins
support this); inject the env via `hush request --exec`.

### 7. Browser / extension storage

Browsers may store dev API keys in profile databases (rare but possible).
This is typically not a hush concern — treat browser credential storage
as out of scope unless your threat model demands it.

### 8. macOS Keychain (if applicable)

Two cases:

- **hush-managed entries** — keep these. They are ACL-restricted to the
  hush binary's path, set with `-T "$(command -v hush)"` on
  `security add-generic-password`. That path depends on how hush was
  installed (`deploy/install.sh` uses `$PREFIX/bin/hush`; `go install`
  and package managers use their own locations), so check that
  `command -v hush` prints the binary your service actually runs. The
  three canonical entries are:
  - `hush-vault-passphrase` — vault passphrase, on the **vault host**
    only. Created by the operator with
    `security add-generic-password -a <hush-user> -s hush-vault-passphrase -T "$(command -v hush)" -U -w`
    after `deploy/install.sh` completes (the installer's banner prints
    the command with the installed binary path). With `-w` last and no
    value, `security` prompts for the passphrase without echoing it, so
    it stays out of shell history and the process list.
  - `hush-discord` — Discord bot token, on the **vault host** only.
    Referenced by server config `[discord].bot_token_keychain_item`.
  - `hush-client` — per-machine client-key derivation marker, on
    each **agent host**. Created by `hush init --client --machine-index N`.

  If the binary moves, the ACL no longer matches its path.
  `hush keychain doctor` and `hush keychain repair` check and refresh
  the bot-token item; for the passphrase item, re-run the
  `security add-generic-password … -U -w` command above.
- **Tool-specific entries** (e.g. `gh:github.com` for the GitHub CLI,
  `git`, AWS CLI) — these may bypass the file-based credential stores
  you just cleaned up. If a tool caches a token in Keychain at login
  time, decide whether to:
  - Disable the tool's Keychain integration (preferred for hush model).
  - Leave it (acceptable if the Keychain ACL prevents non-tool processes
    reading it; verify with `security dump-keychain` and Access Control
    panel).

### 9. Shell history

History files often contain secrets that were typed inline:

```bash
# Prints file:line only.
grep -HnE "$SECRET_RE" ~/.zsh_history ~/.bash_history \
  ~/.local/share/fish/fish_history 2>/dev/null | cut -d: -f1,2
```

If matches appear, redact the file (open in editor, delete the lines)
or rotate the corresponding secrets in the vault.

### 10. Team / shared notes

This is the human checkpoint: search the team's shared notes (Notion,
Confluence, shared 1Password vault for non-hush secrets, etc.) for any
keys that were once distributed to the agent machine. Rotate anything
that may have been exposed in plaintext during the previous workflow.

### 11. Backup copies of credential stores

Moving a secret into the vault does not touch the copies that already
exist. Tools make these without asking:

- config backups: `*.bak`, `*.bak.N`, `*.orig`, `*.old`, `*~`,
  last-known-good snapshots and timestamped pre-change copies;
- upgrade tools and migrations: state-directory backups, pre-migration
  database copies, and `*.bak` copies of auth-profile files;
- copies you made yourself before editing a config.

```bash
# Backup-shaped files that contain a token shape (paths only):
find ~ -maxdepth 6 -type f \( -name '*.bak*' -o -name '*.backup*' \
  -o -name '*.orig' -o -name '*.old' -o -name '*.last-good' -o -name '*~' \) \
  -exec grep -lE "$SECRET_RE" {} + 2>/dev/null
# Backup directories kept by upgrade or migration tools:
grep -rlE "$SECRET_RE" <tool-backup-dir> 2>/dev/null
```

OAuth tokens and passwords have no fixed shape, so the pattern misses
them. Use the [known-secret search](#find-copies-of-a-known-secret) for
those.

- **Rotate rather than hunt.** If you rotated on migration (pre-flight
  step 1), every copy is already inert and removing them is hygiene. If
  you didn't, rotate now: you won't find every copy, and machine backups
  and snapshots keep their own.
- **Purge means Trash, then empty.** A file moved to the Trash is still
  on disk, and still readable, until the Trash is emptied. Empty it, or
  rotate first so the copies are inert.
- **Check before removing a tool's live rollback copies**, such as a
  last-known-good config it restores after a bad edit. The tool may
  need them, and they carry the same value as the live config, so the
  same rotation or exception covers them.
- Re-run this section after upgrading any tool that holds credentials.

### 12. Agent transcripts, session logs and attachments

AI agents keep what they read. When an agent opens a config file, runs
`env` or prints a diagnostic, the output lands in its session transcript,
usually a plain file under the tool's directory (for example
`~/.claude/projects/` for Claude Code and `~/.codex/sessions/` for
Codex). Transcripts then get synced, exported into notes or memory
archives, or committed. Chat apps keep attachments the same way: a
config file shared in a chat is one more copy.

Search:

- agent transcripts and session logs, and every archive or export of
  them;
- chat attachments and download folders;
- terminal logs (`script`, tmux or screen logging).

```bash
grep -rlE "$SECRET_RE" ~/.claude/projects ~/.codex/sessions \
  <other-transcript-or-archive-dir> 2>/dev/null
```

Then run the [known-secret search](#find-copies-of-a-known-secret) over
the same places.

- **Rotate on discovery.** If a live secret turns up in a transcript,
  log or attachment, rotate it first, then redact or delete the copy.
  Redaction alone is not enough: synced, pushed or shared copies, and
  git history, keep the value.
- **Truncated key labels are partial secrets.** Some status and
  diagnostic commands "mask" a key by printing its first and last few
  characters (`<prefix>…<suffix>`). That is real key material from both
  ends, and it identifies the credential. Keep these labels out of
  shared logs, issue reports and transcripts, as you would the full
  value.
- **Prevent the next copy.** Don't let agents read credential files or
  print environments, and check what a session will persist before you
  share or commit it.

---

## Verification

After running the checklist:

```bash
# Re-scan the high-frequency targets. Paths only.
grep -rlE "$SECRET_RE" \
  ~/.zshrc ~/.zshenv ~/.zprofile ~/.bashrc ~/.bash_profile ~/.profile \
  ~/.zsh_history ~/.bash_history \
  ~/.config ~/.aws ~/.docker ~/.codex ~/.gemini ~/.claude \
  2>/dev/null
find ~ -maxdepth 6 \( -name '.env' -o -name '.env.*' \) -type f \
  -exec grep -lE "$SECRET_RE" {} + 2>/dev/null

# Expect only the files on your exceptions list.
```

If anything else shows up, repeat the relevant section.

### Find copies of a known secret

Token shapes don't cover OAuth tokens, passwords or keys with no fixed
prefix. To find every copy of a value you know, compare against the
value itself without ever printing it.

**With `hush request --scan`** (check that `hush request --help` lists
`--scan`), hush does the comparison in memory. It fetches the values
through the normal approval, compares file contents against them without
writing them anywhere, and prints matching file paths only:

```bash
hush request --server <server-url> --machine-index <N> \
  --scope <NAME>,<NAME> --max-uses <number-of-scopes> --ttl 5m \
  --reason "scan for leftover copies" \
  --scan ~ --scan <other-path>
```

Approve it on Discord like any other request (`hush server-url` prints
the server URL from your config). Matching paths go to stdout. The
summary on stderr lists every path the scan could not read, and every
file over 256 MiB it did not read. The scan runs only in an interactive
terminal, does not follow symbolic links inside the given paths, and
skips values shorter than 8 bytes.

**Without `--scan`**, use an owner-only temp file and `grep`:

```bash
# 1. Owner-only temp file (mktemp creates it with mode 0600).
KNOWN="$(mktemp)"
# 2. Paste one value and press Enter. Input is not echoed, and printf is a
#    shell builtin, so the value never reaches argv or history. Repeat
#    these two lines for each further value. Empty input is skipped,
#    because an empty pattern would match every file.
stty -echo; IFS= read -r VALUE; stty echo
[ -n "$VALUE" ] && printf '%s\n' "$VALUE" >> "$KNOWN"; unset VALUE
# 3. Paths only: -F fixed strings, -f patterns from the file, -l names only.
grep -rlF -f "$KNOWN" ~ 2>/dev/null
# 4. Delete the temp file.
rm -f "$KNOWN"; unset KNOWN
```

Keep `-l`: without it, grep prints the matching lines. With either
method, add other roots (external volumes, synced folders, `/etc`) as
needed.

Limits of every search on this page:

- **Literal copies only.** A value stored encoded (base64 inside a
  Docker config, for example) or inside a compressed archive won't
  match.
- **Unreadable places are not clean.** On macOS, a terminal without Full
  Disk Access can't read the Trash or privacy-protected folders.
  `hush request --scan` lists every such path in its summary. With
  `grep`, `2>/dev/null` hides them, so run each search once without it:
  every error is a place it did not look.
- **Machine backups and snapshots** (Time Machine, filesystem
  snapshots, synced folders) keep their own copies. Only rotation
  reaches those.

---

## Re-runnability

This is not a one-time exercise. Tools install new credential stores
silently. Re-run sections 1, 2, 3, 4 and 12 monthly, section 11 after
upgrading any tool that holds credentials, and the relevant sections
whenever you install a new credential-handling tool.

A useful operator habit: **before any new dev tool installation, check
whether it stores credentials on disk by default**, and if so, configure
it to read from env vars before installing.

---

## Cross-references

- [`docs/SECURITY.md`](SECURITY.md) §1.3 — what hush eliminates on agent
  machines (the threat-eliminated list).
- [`docs/DAEMONS.md`](DAEMONS.md) — running long-running jobs under
  `hush supervise` instead of dotfile env vars.
- [`docs/STANDING-LEASE.md`](STANDING-LEASE.md) — the opt-in,
  machine-bound lease for supervised jobs that must run unattended.
- [`docs/TAILSCALE-ACLS.md`](TAILSCALE-ACLS.md) — companion network-layer
  hardening.
