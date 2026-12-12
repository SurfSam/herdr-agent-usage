# `usagebar collect --format v1`

A versioned JSON snapshot of the Agent Usage panel, for hosts that draw the
panel themselves (the herdr-app mod under `app/`). The text pane and the
sidebar do not use it.

```sh
usagebar collect --format v1 [--all] [--quotas-only] [--panes JSON|-]
```

- Without `--all` only providers with an open agent pane are kept (the pane's
  default). `--panes` supplies those panes as a JSON array instead of asking
  herdr: `[{"paneId":"p1","agent":"claude","label":"api","cwd":"/repo","status":"working"}]`
  (`agent` is the herdr agent id; entries without one are ignored; `-` reads
  the array from stdin). Optional fields: `sessionId` with `sessionKind`
  (`"id"` or `"path"`, default `"id"`), and `status` (`working`, `blocked`,
  `idle`, `done`), which decides whether an unfinished request counts as
  active. An empty array means no agent panes are open.
- `[ui] providers` limits subscription quotas to the listed families, including
  all configured profiles in each allowed family. It does not filter
  pay-as-you-go usage. Omit the key to allow all quota families; an empty or
  invalid list yields no quota providers. `--all` skips only open-pane
  filtering; it does not override this allowlist.
- `--quotas-only` skips pane shares, pay-as-you-go blocks, throughput and
  cache warnings.
- Without `--format` the command prints the older, unversioned debug shape.
- `--format` and `--panes` require non-empty values. Missing values and
  `--panes null` (including stdin `null`) exit 2 with no JSON output; use `[]`
  for an empty pane list. Pane validation also runs when notifications are off.

Adding fields is compatible. Renaming or removing one bumps `version`.

```jsonc
{
  "version": 1,
  "generatedAtMs": 1793722431615,
  "filter": "open-panes",            // or "all"
  "limitPercent": "remaining",       // [ui] limit_percent: "remaining" | "used"
  "emptyMessage": "(no agent panes open)",
  "providers": [{
    "providerId": "claude-work",
    "family": "claude",              // the provider family, shared by all its accounts
    "label": "work",                 // the text pane's heading for a lone entry
    "groupLabel": "Claude",          // set when 2+ accounts of a family share a heading
    "accountLabel": "me@example.com",
    "profileId": "claude-work",      // the [[claude.profiles]] entry behind it
    "profileLabel": "work",
    "identity": "me@example.com",    // login email, else the account's config/home dir
    "account": "opaque-account-key", // proven account join key, else ""; not display text
    "home": "/home/me/.claude-work", // the account's config/home dir, where its agent writes readings
    "configured": true,              // from an explicit [[<family>.profiles]] entry
    "inUse": true,                   // false: nothing on this machine (no install, no profile,
                                     // no data); hosts hide these. True for explicitly allowed quota families.
    "sameAccountAs": "",             // providerId of an earlier entry with the same account:
                                     // show the account once; its windows are shared (freshest wins)
    "planType": "Max",
    "source": "claude statusLine cache",
    "fetchedAtMs": 1793722431615,
    "note": null,                    // the text pane's note line, unchanged
    "status": "ok",                  // ok | stale | needs-login | no-data | unavailable
                                     // no-data: nothing recorded yet; fills in once the agent runs
    "staleMinutes": null,            // set with status "stale"
    "action": "",                    // e.g. "grok login" with status "needs-login"
    "windows": [{
      "slot": "primary",             // primary | secondary | tertiary
      "tag": "5h",                   // 5h | 24h | 7d | 30d | <n>m
      "windowMinutes": 300,
      "usedPercentage": 38,
      "remainingPercent": 62,
      "displayPercent": 62,          // the number to print under limitPercent
      "barFill": 0.62,               // 0-1, moves with displayPercent
      "band": "high",                // high >=50% left, mid >=20%, low; follows remaining
      "resetsAt": 1793730000,        // unix seconds, or null
      "resetIn": "2h 14m",           // "" when unknown
      "runOut": { "minutesToEmpty": 38, "emptyBeforeReset": true, "text": "empty in ~38m" }
    }],
    "paneActivity": {                // null with --quotas-only or no activity
      "windowMinutes": 300, "tag": "5h", "totalTokens": 1234,
      "panes": [{ "paneId": "p1", "label": "api", "tokens": 876, "sharePercent": 71 }]
    }
  }],
  "apiUsage": [{
    "backendId": "deepseek", "label": "DeepSeek", "hasCost": true,
    "windows": [{ "windowMinutes": 1440, "tag": "24h", "tokens": 332000, "costUsd": 0.02 }],
    "models": [{ "modelId": "deepseek-chat", "tokens": 332000, "costUsd": 0.02 }],
    "paneActivity": null
  }],
  "lowCachePanes": [{ "label": "Task A", "hitPercent": 35 }],
  // Live token throughput of the open panes over the last hour; null when no
  // open pane's harness recorded a response in that hour or one in flight.
  "throughput": {
    "windowMinutes": 60, "tag": "1h", "bucketMinutes": 5,
    "requests": 14, "requestsText": "14 reqs",  // responses completed in the window, all providers
    "active": 2,                     // requests in flight now, all providers
    // One entry per API provider, busiest (output tokens) first.
    "providers": [{
      "provider": "anthropic",       // the id the harness records; lower-cased
      "requests": 12,
      "ttftMs": 1200,                // median time to first token, or null
      "outputTokensPerSec": 446.2,   // output tokens / generation seconds, or null
      "inputTokensPerSec": 12000,    // prompt tokens / TTFT seconds, or null
      "responseMs": 3200,            // median request-to-completion time, or null
      "outputTokens": 24500, "inputTokens": 1200000,
      "text": { "ttft": "1.2s", "outputRate": "446", "inputRate": "12k", "response": "3.2s",
                "outputTokens": "24.5k", "inputTokens": "1.2M", "requests": "12 reqs" },
                                     // what the text pane prints; "—" for a null figure
      "active": 1,                   // this provider's requests in flight now
      "buckets": [0, 120, 3400, 0, 0, 0, 0, 0, 0, 0, 980, 2100],  // output tokens, oldest first
      "sparkline": " ▁█      ▃▅",
      "models": [{ "model": "claude-opus-5-5", "requests": 7, "ttftMs": 1200, "…": "same figures as the provider" }]
    }]
  },
  // Exact input files; watch their parent folders and compare file contents.
  "watchFiles": ["/home/me/.claude/herdr-usagebar/claude-limits-latest.json"],
  // Input-only trees; folders may not exist yet.
  "watchDirs": ["/home/me/.codex/sessions"]
}
```

`account` is an opaque, provider-scoped identity, not an email to display.
For Antigravity, `identity` includes the login email from the selected
statusLine snapshot when present. It is included without extra configuration
and is never used as the account join key.

Claude sharing requires email and organization UUID recorded alongside the
statusLine observation and matching the current login. Untagged caches,
native utilization and borrowed readings without organization provenance stay
local; email alone never joins organizations. With an open-pane/profile
filter, collection first reads the selected profiles. It reads their siblings
only when a selected row has a non-empty account key, then shares in
configuration order before filtering the output. Without a proven account,
unselected siblings are not fetched. `sameAccountAs` always refers to a row
retained in the same report.

For Codex, `[codex] show_email = true` adds the optional `currentLoginEmail`
field when the local login has an email. This is the current profile login,
not the owner of its saved quota reading. The `identity` remains the profile's
`CODEX_HOME`, and `account` and `sameAccountAs` are not derived from the email.

`throughput` figures come from each harness's own records. TTFT (and with it
input tokens/s) exists only where the harness stamps the first output: OMP's
`ttft`, Claude Code's thinking duration on a thinking-first response, Codex's
turn-level `time_to_first_token_ms` for a turn's first response, and OpenCode's
first text or reasoning part. Output tokens/s runs from the first token when
it is known, otherwise from the request. TTFT and response time are medians;
token rates are token-weighted. Figures are per API provider: OMP/Pi and
OpenCode record it per response, Codex once per rollout
(`session_meta.model_provider`), and Claude Code is always `anthropic`; a
response without one is filed under its pane's agent id. OMP panes include
their task subagents' transcripts. A request counts as active while its harness
shows it sent and unanswered and, when the pane reports a status, the agent is
`working`; without a status, an unanswered request older than 10 minutes is
treated as abandoned. Harnesses that record no per-response timing (Cursor,
Antigravity, Hermes, Devin, Grok, Kilo) contribute nothing.

`watchFiles` excludes usage-history and notification-state files. A folder event
alone is not evidence that an input file changed: compare that exact file's
contents before collecting. `watchDirs` contains input-only rollout trees, not
the plugin's writable cache folders. Hidden panels defer watch-driven work to
their normal hidden cadence.

## `usagebar notify --json [--panes JSON|-]`

Prints the rate-limit toasts that are due now instead of sending them through
herdr, and records them as shown, so a host can post them itself. It covers
every provider's shortest window and both Claude windows (5h and 7d, per
profile, sharing the statusLine bridge's state, so a crossing fires once):

```json
{ "version": 1, "toasts": [{
  "providerId": "codex", "profileLabel": "personal", "window": "primary",
  "bucket": 20, "resetsAt": 1793730000, "level": "warning",
  "title": "Codex limit · personal",
  "body": "20% remaining · resets in 1h 12m" }] }
```

`level` is `warning` above the 10% bucket and `error` at 10% and below (with
the default thresholds: 50/20 warn, 10/5 error). It honours `[notify] enabled`
and `remaining_thresholds`. To keep herdr from also sending them, set:

```toml
[notify]
delivery = "external"   # default "herdr"
```

With `external`, `usagebar notify` (the herdr hook) and the statusLine bridge
send nothing and leave the crossing for `notify --json`.

## `usagebar pane-context --panes JSON|-`

Reads local context usage for the Desktop Agents list without fetching quotas
or updating sidebar metadata. The request is an array of local panes:

```json
[{ "paneId": "t1", "agent": "omp", "pid": 12345 }]
```

`pid` is the foreground program's process ID, not the shell that owns the
terminal. Pass `-` to read the array from stdin. The reply includes only
panes whose current session could be attributed to that process:

```json
{ "version": 1, "panes": [{ "paneId": "t1", "context": "⛁ 42% (84k)" }] }
```

`panes` is empty when no session can be matched. `context` shows the token
count alone if the window size is unknown. A pane's working directory is
not a session identifier.
