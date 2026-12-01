# JSON output

Some commands print JSON for tools to read, such as a
dashboard or a CI script, with `--json`:

| Command | Prints |
| --- | --- |
| `qifa status --json` | [the status report](#status) |
| `qifa doctor --json` | [the doctor report](#doctor) |
| `qifa deploy --json` | [run events](#deploy-and-rollback), one per line |
| `qifa rollback [version] --json` | [run events](#deploy-and-rollback), one per line |
| `qifa init [path] [flags] --json` | [what init wrote](#init) |

With `--json`, stdout holds JSON and nothing else. For `status` and
`doctor` it is one document, and progress and config warnings go to
stderr. For `deploy` and `rollback` it is one event per line, progress
included. The exit status is the same as without `--json`: `qifa doctor
--json` prints its report and exits 1 when a check failed.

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
| `hosts[].installed` | `true` for a native app that runs a program installed on the server, which has no releases to roll back to by design; missing otherwise |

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

## deploy and rollback

`qifa deploy --json` and `qifa rollback [version] --json` print one JSON
object per line while they run, so a tool can show the run as it happens:

```text
{"type":"start","time":"…","schema":1,"command":"deploy","service":"myapp","mode":"docker"}
{"type":"log","time":"…","stream":"stdout","line":"2026-11-30T17:08:02Z acquiring lock on [10.0.0.11]"}
{"type":"deployment","time":"…","deployment":{"id":"1764504000-a1b2c3d","service":"myapp","version":"a1b2c3d","image":"…","status":"Pending","started_at":"…"}}
{"type":"event","time":"…","event":{"id":"…","deployment_id":"1764504000-a1b2c3d","host":"10.0.0.11","role":"web","event_type":"connecting","message":"connecting to host","created_at":"…"}}
{"type":"deployment","time":"…","deployment":{…,"status":"HealthChecking"}}
{"type":"event","time":"…","event":{…,"event_type":"deployed","message":"host deployed successfully"}}
{"type":"deployment","time":"…","deployment":{…,"status":"Succeeded","finished_at":"…"}}
{"type":"result","time":"…","ok":true,"deployment":{…,"status":"Succeeded"}}
```

| `type` | Fields | Meaning |
| --- | --- | --- |
| `start` | `schema`, `command`, `service`, `mode` | First line. `service` and `mode` are missing when the config did not load. |
| `deployment` | `deployment` | The deployment's status changed, as the audit log records it: same fields as `status --json`'s `deployments[]`. |
| `event` | `event` | One host's step, as the audit log records it: same fields as `status --json`'s `events[]`. |
| `log` | `stream`, `line` | A line of the progress qifa prints without `--json`, or of a command it runs (a local `docker build`, a hook). `stream` is `stdout` or `stderr`. |
| `result` | `ok`, `error`, `deployment` | Last line. `ok` is `false` with `error` when the run failed. `deployment` is the last one recorded, missing when the run failed before recording one. |

Only `result` says the run is over. A rollback's deployment carries the
status `RolledBack` from its first line, not only at the end. `log` lines
pass through a pipe and may arrive just after the `deployment` and `event`
lines recorded at the same moment. `--json` does not combine with
`--dry-run` yet.

## init

`qifa init --json` prints what it wrote, as one document. With
`--dry-run` it writes nothing and prints what it would write, so a setup
form can show the config before saving it. Either way qifa loads the
config first and fails, with the reason on stderr and exit status 1, when
the flags make one it would reject.

```json
{
  "schema": 1,
  "path": "ops/glance/qifa.yaml",
  "written": false,
  "service": "glance",
  "config": "# qifa.yaml: deploys as written once DNS for …\nservice: glance\n…",
  "notes": [
    "qifa connects to box over SSH as ubuntu, and needs Docker there, which qifa doesn't install; qifa doctor checks both",
    "next: qifa deploy (qifa config shows what qifa reads)"
  ]
}
```

| Field | Meaning |
| --- | --- |
| `path` | the config file, as given |
| `written` | `false` with `--dry-run` |
| `service` | the service name in the config |
| `config` | the config's text, exactly as written (or as it would be) |
| `notes` | what to know before the first deploy, for people; the last one is the next step |
