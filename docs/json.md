# JSON output

Some commands print JSON for tools to read, such as a
dashboard or a CI script, with `--json`:

| Command | Prints |
| --- | --- |
| `qifa status --json` | [the status report](#status) |
| `qifa doctor --json` | [the doctor report](#doctor) |

With `--json`, stdout holds one JSON document and nothing else. Progress
and config warnings go to stderr. The exit status is the same as without
`--json`: `qifa doctor --json` prints its report and exits 1 when a check
failed.

## Compatibility

Every report has a `schema` number, now `1`. qifa raises it only when a
field is removed or changes meaning. Adding fields does not raise it, so
ignore fields you don't know. A tool should refuse a `schema` it doesn't
know rather than guess.

Field values that read like sentences, such as a check's `detail` or a
host's `route`, are meant for people: show them, don't parse them.

## status

```json
{
  "schema": 1,
  "service": "myapp",
  "mode": "docker",
  "deployments": [
    {
      "id": "1764504000-a1b2c3d",
      "service": "myapp",
      "version": "a1b2c3d",
      "image": "registry.example.com/myapp:a1b2c3d",
      "status": "Succeeded",
      "started_at": "2026-11-30T12:00:00Z",
      "finished_at": "2026-11-30T12:01:10Z"
    }
  ],
  "older": 0,
  "events": [
    {
      "id": "1764500050000000000",
      "deployment_id": "1764504000-a1b2c3d",
      "host": "10.0.0.11",
      "role": "web",
      "event_type": "deployed",
      "message": "host deployed successfully",
      "created_at": "2026-11-30T12:00:50Z"
    }
  ],
  "hosts": [
    {
      "host": "10.0.0.11",
      "roles": [
        { "role": "web", "version": "a1b2c3d", "state": "running", "name": "myapp-web-a1b2c3d" }
      ],
      "versions": [
        { "version": "a1b2c3d", "healthy": false },
        { "version": "9f8e7d6", "healthy": false }
      ],
      "rollback": "9f8e7d6",
      "route": "app.example.com -> myapp-web-a1b2c3d:80 (running)"
    }
  ]
}
```

| Field | Meaning |
| --- | --- |
| `mode` | `docker`, or `native` for a config with `native:` |
| `deployments` | The newest 20 deployments from this machine's audit log (`.qifa/state.jsonl`), newest first. `status` is one of `Pending`, `Building`, `Pushing`, `Pulling`, `Starting`, `HealthChecking`, `SwitchingTraffic`, `CleaningUp`, `Succeeded`, `Failed`, `RolledBack`. `finished_at` is missing until it ends. |
| `older` | How many older deployments were left out |
| `events` | The newest deployment's events, oldest first |
| `hosts` | Each host of the config, in the order `qifa status` prints them. What a host is running comes from the host itself, not the audit log. |
| `hosts[].error` | Present when qifa could not ask the host, such as an SSH failure; the other fields are then empty |
| `hosts[].roles[]` | Each role on the host. `version` is `""` when nothing runs. `name` is the container, or the unit in native mode. |
| `hosts[].health` | `up` or `down` from the health check, native mode only; missing when none ran |
| `hosts[].versions` | Versions on the host, newest first. `healthy` is `true` for one known to have passed a health check; only native mode records this. |
| `hosts[].rollback` | What `qifa rollback` would run; missing when there is none |
| `hosts[].route` | The kamal-proxy route, for a host the proxy serves |
| `hosts[].notes` | Things worth a look, such as a half-staged release |

The audit log is local: deployments made from another machine are not in
`deployments`, while `hosts` shows them.

## doctor

```json
{
  "schema": 1,
  "service": "myapp",
  "mode": "docker",
  "checks": [
    { "name": "registry credentials", "status": "ok", "detail": "REGISTRY_PASSWORD is set for user \"deploy\"" }
  ],
  "hosts": [
    {
      "host": "10.0.0.11",
      "roles": ["app/web", "proxy"],
      "checks": [
        { "name": "ssh", "status": "ok", "detail": "connected in 120ms" },
        { "name": "port 443", "status": "FAIL", "detail": "no answer within 3s: a firewall drops it" }
      ],
      "failed": 1
    }
  ],
  "failed": 1
}
```

| Field | Meaning |
| --- | --- |
| `checks` | Checks for the whole service, made on this machine (Docker mode only) |
| `hosts[].roles` | Why qifa uses the host: `app/<role>`, `proxy`, `builder`, `accessory/<name>`; in native mode, the role names |
| `hosts[].checks[].status` | `ok`, `FAIL`, `warn` or `info`. Only `FAIL` means a deploy would break. |
| `hosts[].failed`, `failed` | `FAIL` checks on the host, and on all hosts. When `failed` is above 0, the command exits 1. |

Check names in Docker mode include `ssh` (`transport` for `local`),
`registry pull`, `networks`, `kamal-proxy`, `dns <name>`, `port 80`,
`port 443` and `ports free`, plus the host diagnostics. Native mode reports
`preflight` checks, or one `checks` check when they could not run. New
names may appear in any release.
