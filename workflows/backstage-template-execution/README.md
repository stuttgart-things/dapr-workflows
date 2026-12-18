# backstage-template-execution

Dapr workflow that triggers a Backstage scaffolder template, polls the task,
watches the resulting GitHub Actions run on the opened PR, and optionally
merges the PR.

## Run locally

You need **two shells**: one for the Dapr sidecar + worker, one to trigger runs.

### Prerequisites

- `dapr` CLI initialized (`dapr init`)
- Go toolchain
- A Backstage instance reachable from your machine
- GitHub PAT with `repo` scope (for the `watch` + merge step)
- Backstage service token (if your Backstage requires auth)

### Shell 1 — sidecar + worker

Export the required secrets, then start the worker under a Dapr sidecar.

> **Important:** these env vars must be exported in the *same shell* that runs
> `dapr run -- go run .`. The worker process reads its GitHub credentials
> (`GITHUB_TOKEN`, or the `GITHUB_APP_*` trio) once at start-up and
> `BACKSTAGE_AUTH_TOKEN` at activity-execution time via `os.Getenv`, so if they
> are only set in the trigger shell the workflow will fail with
> `no GitHub credentials in worker process`.

```bash
export BACKSTAGE_AUTH_TOKEN='<backstage-service-token>'
export GITHUB_TOKEN='<gh-pat-with-repo-scope>'

# Optional: skip TLS verification against self-signed Backstage
export BACKSTAGE_INSECURE_TLS=true

cd workflows/backstage-template-execution   # from repo root

dapr run \
  --app-id backstage-template-execution \
  --app-protocol grpc \
  --dapr-grpc-port 50011 \
  --dapr-http-port 3500 \
  -- go run .
```

Wait for the log line `worker ready — use run.sh to start a workflow`.

#### Verify the Backstage token before starting Dapr

`BACKSTAGE_AUTH_TOKEN` is a **Bearer token validated by Backstage**, sent in
the `Authorization` header against `/api/scaffolder/v2/...`. It is **not** a
`DAPR_API_TOKEN` (which would protect the Dapr sidecar's own API and isn't
used by this worker). The token must come from Backstage — typically a static
token from `backend.auth.externalAccess[].options.token` in `app-config.yaml`,
or a JWT issued by Backstage's auth backend.

Smoke-test the token against the catalog before spinning Dapr up — saves a
round of debugging if the wrong token type was supplied:

```bash
# $BACKSTAGE_URL is what the worker itself uses — run this from inside the
# cluster (kubectl run --rm ... curlimages/curl) if you want the answer that
# matters. A name that resolves from your laptop may not resolve from the pod.
curl -sS -o /dev/null -w '%{http_code}\n' \
  -H "Authorization: Bearer $BACKSTAGE_AUTH_TOKEN" \
  -k "$BACKSTAGE_URL/api/catalog/entities/by-name/template/default/ansible-provisioning"
```

- `200` → token valid, template registered, you're good
- `401` / `403` → wrong token (not a Backstage token, expired, or lacks catalog/scaffolder permission)
- `404` → token valid but template not registered under `template:default/ansible-provisioning` at that Backstage URL
- `000` → the name does not resolve or the host is unreachable **from where you ran it**. Seen on a LabDA cluster against a LabUL endpoint: the run dies with a DNS timeout deep inside `CallScaffolder` and nothing on the cluster looks unhealthy

Notes:

- Do **not** pass `--resources-path ./deploy` — that directory contains the
  KCL manifests used to render the k8s deployment, not Dapr component YAMLs.
  Without the flag, Dapr loads the default components from `~/.dapr/components/`
  (`statestore.yaml`, `pubsub.yaml`) which is what the workflow needs.
- If you see `Port 3500 is not available` / `Port 50001 is not available`,
  another Dapr app is already running. Either stop it (`dapr stop --app-id ...`)
  or pick different ports as shown above (`3510` / `50011`). Remember to export
  the same HTTP port for shell 2: `export DAPR_HTTP_PORT=3510`.

### Shell 2 — trigger a run

`run.sh` posts `input.json` to the sidecar's workflow API and then polls the
instance until it reaches a terminal state.

```bash
cd workflows/backstage-template-execution   # from repo root

# Must match --dapr-http-port used in shell 1
export DAPR_HTTP_PORT=3510

./run.sh                          # uses input.json (create VM)
./run.sh input-delete.json        # delete VM via delete-terraform-vm template
./run.sh input-ansible-kind.json  # dryRun ansible-provisioning (kind-cluster)
./run.sh status run-<ts>          # re-check a previous instance
```

Edit `input.json` / `input-delete.json` to change the target template,
`values`, and the `watch.branch` that the workflow tails on GitHub Actions.

Note: neither `GITHUB_TOKEN` nor `BACKSTAGE_AUTH_TOKEN` are needed in shell 2.
Both are read by the worker process in shell 1 — `BACKSTAGE_AUTH_TOKEN` is
used as the fallback when the input JSON's `authToken` field is empty (see
`CallScaffolder` in `main.go`), and `GITHUB_TOKEN` is read by the `FetchGitHubRun` /
`MergePullRequest` activities at run time, and by a dryRun that has to send
the template's directory (`dryrun_content.go`).

### dryRun semantics

When the input has `"dryRun": true`, the worker:

1. Fetches the template entity from `/api/catalog/entities/by-name/...`
2. If any step reads a path relative to the template (`fetch:template` with
   `url: ./content`, `./content-authn`, ...), reads the template's directory
   from GitHub and sends it as `directoryContents` (see below)
3. POSTs to `/api/scaffolder/v2/dry-run`
4. Returns immediately with `TaskID: "dry-run"` — **no polling, no GitHub
   Actions watch, no PR merge**

Backstage's dry-run endpoint does not read a template's files from its
catalog location: the caller has to send them, with paths relative to
`template.yaml`. The worker finds the directory from the entity's
`backstage.io/managed-by-location` annotation (or `backstage.io/source-location`),
lists it with the git trees API and sends every file under it — capped at
500 files / 20 MiB. Only `github.com` locations are supported. The worker's
`GITHUB_TOKEN` is used when set; a public template repo also reads without
one, within GitHub's anonymous rate limit.

Templates with no relative step URLs are sent an empty `directoryContents`
as before and do not touch GitHub, so their dryRun needs only
`BACKSTAGE_AUTH_TOKEN`. When the directory cannot be read, the run fails
before calling Backstage, with an error that starts
`dry-run: template renders local content (fetch:template url: ./...), which a dry-run must be sent: ...`
and names the reason.

**Successful dryRun output:**

```
Started: {"instanceID":"run-..."}
Watching status (ctrl+c to stop)...
  HH:MM:SS  RUNNING  dry-run complete: task dry-run
  HH:MM:SS  COMPLETED  dry-run complete: task dry-run

Status      : COMPLETED
Output:
{
  "taskId": "dry-run",
  "finalStatus": "completed",
  "dryRun": true
}
```

**Common dryRun failures:**

| Symptom | Likely cause |
|---|---|
| `HTTP 401` from Backstage | `BACKSTAGE_AUTH_TOKEN` wrong/expired or lacks scaffolder permission |
| `HTTP 404 fetch template` | Template not registered at that URL or wrong namespace in `templateRef` |
| `dry-run: template renders local content ...: list o/r@ref: ... HTTP 404` | Template repo is private and `GITHUB_TOKEN` is unset in the worker, or the token cannot read it |
| `dry-run: template renders local content ...: only github.com is supported` / `only url: locations can be read` | Template registered from somewhere other than github.com (or from a `file:` location); its directory cannot be fetched by the worker |
| `HTTP 500 ENOENT: ... lstat '/tmp/dry-run-content-.../content'` | Backstage did not get the content directory. Should no longer happen: a template with `./` step URLs is sent its directory, or the run fails earlier with the error above. If it does, check that the step URL matches a directory next to `template.yaml` in the repo |

### Schema defaults are filled in by the worker

Backstage's scaffolder only populates a template's schema `default:` values
when a user submits the template via the **UI form**. `/api/scaffolder/v2/tasks`
does not, so a parameter the caller omits arrives unset even when its schema
declares a default. On `create-terraform-vm` that rendered an empty S3 backend
and an empty vSphere template, datastore and network.

The worker repairs this before it calls the scaffolder, on the real path and
the dryRun path alike (`applySchemaDefaults` in `main.go`):

- every `default:` under `spec.parameters[].properties` that the input leaves
  out is filled in
- `dependencies` are followed, including the `oneOf` branch selected by a value
  already chosen (`lab: LabDA` picks the vSphere block and its defaults) and
  branches nested inside that one
- a value the input sets is never overwritten — an explicit `""` stays empty

The worker log line `filled schema defaults the caller did not supply` reports
how many were added.

So `values:` only needs what differs from the template's defaults, plus
required parameters that have none. Not covered: a parameter with **no** schema
`default:` that template content still references. It arrives unset, and
Nunjucks expressions like `{% if "foo" in collections %}` then throw:

```
Error: Cannot use "in" operator to search for "foo" in unexpected types.
```

Pass such parameters explicitly. The error surfaces in the task event log under
the failing step.

### Inspecting a failed task

`run.sh` only surfaces the worker's own error string, which can be terse
(e.g. `task <id> → failed (step: )`). The full event stream — including
each step's stdout and the rendering engine's stack trace — lives in
Backstage. Two ways to get it:

- **UI:** `<backstageURL>/create/tasks/<taskId>`
- **API** (handy for grepping):

```bash
curl -sS -k \
  -H "Authorization: Bearer $BACKSTAGE_AUTH_TOKEN" \
  "$BACKSTAGE_URL/api/scaffolder/v2/tasks/<taskId>/events" \
  | jq -r '.[] | "[\(.type)] step=\(.body.stepId // "-") \(.body.message // "")"'
```

### Promoting a dryRun to a real run

1. Edit the input file: `"dryRun": false`
2. If you want auto-merge of the resulting PR: `"watch": { ..., "merge": { "enabled": true, "method": "squash" } }`
3. Confirm `watch.workflowFile` matches the GitHub Actions workflow that fires on the PR branch (for `ansible-provisioning-*` branches in `stuttgart-things/stuttgart-things`, that's `pr-ansible-provisioning.yaml`)
4. Re-run `./run.sh <input-file>`

### Token hygiene

`BACKSTAGE_AUTH_TOKEN` and `GITHUB_TOKEN` end up in the shell history of the
worker shell. To keep them out:

```bash
export HISTCONTROL=ignorespace
 export BACKSTAGE_AUTH_TOKEN='...'   # leading space → not recorded
 export GITHUB_TOKEN='...'
```

Or source them from a file outside the repo (e.g. `source ~/.envrc.backstage`).
Rotate both tokens immediately if they're ever pasted into a chat, logs, or
a PR description.

## Required environment variables

| Var | Where | Purpose |
|---|---|---|
| `BACKSTAGE_URL` | worker shell | Backstage base URL. Fallback when the workflow input omits `backstageURL` — see [Lab-agnostic inputs](#lab-agnostic-inputs) |
| `BACKSTAGE_AUTH_TOKEN` | worker shell | Bearer token for Backstage scaffolder API |
| `GITHUB_TOKEN` | worker shell | Used by `FetchGitHubRun` and `MergePullRequest` activities — see [GitHub token permissions](#github-token-permissions). Ignored when the `GITHUB_APP_*` trio is set |
| `GITHUB_APP_ID` / `GITHUB_APP_INSTALLATION_ID` / `GITHUB_APP_PRIVATE_KEY_FILE` | worker shell (optional) | Authenticate as a GitHub App instead — see [GitHub App](#github-app). All three or none |
| `BACKSTAGE_INSECURE_TLS` | worker shell (optional) | `true` to skip TLS verify |
| `HOMERUN_PITCH_URL` | worker shell (optional) | omni-pitcher `/pitch`; empty = no homerun2/Teams checkpoints — see [homerun2](#homerun2) |
| `HOMERUN_AUTH_TOKEN_FILE` / `HOMERUN_AUTH_TOKEN` | worker shell (optional) | omni-pitcher's bearer token; the file wins |
| `DAPR_HTTP_PORT` | trigger shell | Must match `--dapr-http-port` from shell 1 (default `3500`) |

### GitHub App

Set `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID` and
`GITHUB_APP_PRIVATE_KEY_FILE` (the PEM GitHub hands out, PKCS#1 or PKCS#8) and
the worker authenticates as that App: it mints an installation token when it
needs one and keeps it until five minutes before it expires. An installation
token lives one hour, so it is never read once at start-up; a worker that runs
for days keeps working. Same code as machinery-order-service
(`internal/ghauth`, copied).

Setting only some of the three stops the worker at start-up. The start-up log
line `github auth` names the mode (`app`, `token` or `none`).

The App needs, on every repository the templates open PRs in:

| Permission | Access | Used by |
|---|---|---|
| Contents | Read and write | merging the PR, dry-run template content |
| Pull requests | Read and write | finding and merging the PR |
| Actions | Read | watching the workflow run |
| Checks | Read | the merge gate (check-runs; no fallback needed) |

Branch protection that restricts who may merge must list the App.

### GitHub token permissions

A classic PAT needs `repo` scope. A **fine-grained PAT** on the target
repository needs:

| Permission | Access | Used by |
|---|---|---|
| Contents | Read and write | merging the PR |
| Pull requests | Read and write | finding and merging the PR |
| Actions | Read | watching the workflow run, merge-gate fallback |

Before it merges, `MergePullRequest` requires every check on the PR head to be
green. It reads the commit's **check-runs** when the token can. A fine-grained
PAT cannot be granted the `Checks` permission (GitHub offers it to GitHub Apps
only), so check-runs answers HTTP 403. On that 403, and only then, the gate
judges the head by its **GitHub Actions workflow runs** instead. The log line
`pr head checks` shows which source was used (`source=check-runs` or
`source=actions-runs`).

The fallback sees only GitHub Actions. It does not see checks posted by other
apps or commit statuses. If no workflow run exists for the head SHA, it refuses
to merge.

A check that has not finished yet (`queued`, `in_progress`, ...) never counts
as green, but it is not a refusal either. When unfinished checks are all that
stand in the way, `BackstageTemplateWorkflow` asks the gate again every 30s,
until the watch deadline (`watch.timeoutMin` after the watch started). A red
check is a refusal at once, even while other checks are still running, and so
is anything still unfinished at the deadline. The watched workflow is rarely
the last check to finish: on stuttgart-things#4138, `validate-templates` waited
two minutes for a runner after `pr-claim-delete.yaml` was green.
`GateAndMergeWorkflow` judges once and refuses on unfinished checks, as before.

## Lab-agnostic inputs

The Backstage endpoint is **per-lab and cluster-side**, exactly like the token
beside it. The worker reads `BACKSTAGE_URL` from its own environment whenever
the workflow input omits `backstageURL`, so the same input file runs on any
cluster. In Kubernetes it comes from `deploy/main.k` (`-D backstageURL=...`),
which flux sets per cluster.

Why it works this way: it used to be required in every input, and every input
file in this repo named the LabUL endpoint. On a LabDA cluster that name does
not resolve, and the run dies with

```
scaffolder call failed: dial tcp: lookup backstage.platform.sthings-vsphere.labul.sva.de
  on 10.43.0.10:53: i/o timeout
```

— inside a workflow run, where nothing on the cluster reports a problem. Same
shape as the CA bundle that was seeded from a shared Vault path.

Pass `backstageURL` in the input only to override a single run.

### What is still lab-specific — and has to be

Only the plumbing is lab-agnostic. Values inside `values` name real
infrastructure and belong to the caller:

| Example | Lab / cloud | Note |
|---|---|---|
| `input-vsphere-labda.json` | **LabDA / vSphere** | Use this while LabUL is down. Values taken from a real deployed VM (`stuttgart-things/terraform/vsphere/labda/cicd-machinery-test5`) |
| `input.json` | **LabUL / Proxmox** | `pve_api_url` points at `ul-pve01`. There is no LabDA Proxmox host in this fleet — only `ul-pve*` exists — so this one cannot be flipped |
| `input-ansible-kind.json` | anywhere the targets exist | `ansible-provisioning` writes config files only |

The template itself enforces the split: `LabDA` offers vSphere only, `LabUL`
offers Proxmox only (`template.yaml`, `dependencies.lab.oneOf`). So the lab
choice picks the cloud, and the watch branch follows it —
`vsphere-vm-<name>-labda` vs `proxmox-vm-<name>-labul`.

### Validating an input without building a VM

A dryRun of `create-terraform-vm` renders its `./content` directories with
your values (see [dryRun semantics](#dryrun-semantics)). To check the values
against the template's own schema without Backstage at all:

```python
import yaml, json, jsonschema
tpl = yaml.safe_load(open("backstage/templates/create-terraform-vm/template.yaml"))
values = json.load(open("input-vsphere-labda.json"))["values"]
for g in tpl["spec"]["parameters"]:
    s = {k: v for k, v in g.items() if k in ("required", "properties", "dependencies")}
    if s:
        jsonschema.validate(values, {**s, "type": "object"})
```

This catches the failure mode these files actually have: a value that was
valid when written and has since dropped out of an enum. Both inputs here
were checked this way — `input.json` was **invalid** until this was run on it
(`s3_endpoint` still named the pre-rename `artifacts.demo-infra…` host,
`s3_bucket` was `state`, and the `sthings_collections` release had moved on).

## homerun2

With `HOMERUN_PITCH_URL` set, every checkpoint of a run is pitched to homerun2's
omni-pitcher (`POST /pitch`, `Authorization: Bearer <token>`), and
notification-catcher posts it to Teams on `system: backstage-template-execution`
(dapr-workflows#55). Same env contract and rules as cluster-build-watch's sink;
the code is a copy in `homerun.go` (separate Go modules), keep the two in step.

| Checkpoint | Severity | When |
|---|---|---|
| `started` | info | the instance started, before the scaffolder call |
| `scaffolder-failed` | error | the scaffolder call failed, the Backstage task failed/was cancelled, or it did not finish |
| `build-started` | info | the watched run (`watch.workflowFile`) appeared — PR number and run link |
| `build-failed` | error | the run completed with anything but success |
| `build-succeeded` | success | the run is green (says whether auto-merge follows) |
| `merged` | success | the PR was merged -- by the gate, or already by hand before the gate came to it ("was already merged by <login> (by hand)") |
| `merge-refused` | error | the merge gate refused (the error names the checks: a red one, or one still unfinished at the watch deadline) or the merge call failed; also a PR closed WITHOUT merge |
| `watch-failed` | error | reading the run from GitHub failed |
| `timeout` | error | `watch.timeoutMin` ran out |

| homerun.Message | from the checkpoint |
|---|---|
| `title` | `<subject>: <checkpoint>[ (#PR)]`; subject `VM <vm_name>` for create-terraform-vm, `VM <vmname> deletion` for delete-terraform-vm, else the template name. E.g. `VM cutover2: merged (#3897)` |
| `message` | one detail line, the template, `lab`/`cloud`/`vm_sizing`/`provisioning_profile`, PR, run and Backstage task links |
| `url` | the PR, else the run, else the Backstage task |
| `severity` | as above |
| `author`, `system` | `backstage-template-execution` |
| `tags` | `backstage-template-run,<checkpoint>,<template name>` |
| `timestamp` | the orchestration clock at the checkpoint, RFC 3339 |

- **Best effort.** Delivery is the `Pitch` activity, retried three times
  (10 s, 20 s), and its error is dropped: a homerun2 outage never fails or holds
  up a VM build. omni-pitcher does not deduplicate, so a retried checkpoint can
  reach Teams twice.
- **Always scheduled.** The workflow schedules `Pitch` whether the sink is on or
  not, and the activity checks `HOMERUN_PITCH_URL` itself. Reading the env in
  the workflow would make the history depend on it.
- **No pitches for `dryRun`.**
- **TLS.** The token is only sent over https (a plain-http URL with a token is
  refused); without a token plain http is allowed. The token is scrubbed from
  errors, the URL from transport errors. The pitcher's certificate verifies
  against `SSL_CERT_FILE` like every other call of the worker.
- **Deploy.** `deploy/main.k` takes `-D homerunPitchURL=<url>` and
  `-D homerunTokenSecret=<Secret with key token>`; the argocd chart
  `cicd/dapr-workflows` wires both from the cluster's
  `homerun-pitch-url` annotation.

## Troubleshooting

**`GITHUB_TOKEN env var not set in worker process`**
You exported the token in the trigger shell but not in the shell running
`dapr run -- go run .`. Stop the worker, `export GITHUB_TOKEN=...` in shell 1,
and restart it. Verify with `echo $GITHUB_TOKEN` in that same shell before
starting Dapr.

If you're *sure* you exported it in shell 1 and still see this error, you
probably have **stale worker processes** from previous `dapr run` invocations.
`kill`ing `daprd` does not kill its `go run` child — the old worker keeps
running, stays subscribed to the actor/workflow backend (Redis), and steals
activities from your new worker. Since the old worker was started before you
fixed the env, its `os.Getenv("GITHUB_TOKEN")` returns empty and the activity
fails.

Find and kill all leftover workers:

```bash
pgrep -af 'go-build.*backstage-template-execution'
# verify which ones lack the token:
for pid in $(pgrep -f 'go-build.*backstage-template-execution'); do
  echo -n "$pid: "; tr '\0' '\n' < /proc/$pid/environ | grep -c '^GITHUB_TOKEN='
done
# kill the ones that aren't your current worker:
kill -9 <stale-pids>
```

Only the worker you just started (the one whose env contains `GITHUB_TOKEN`)
should remain.

**`invalid configuration for HTTPPort. Port <N> is not available`**
Something is already bound to that port — usually a previous `dapr run` that
didn't shut down cleanly, or another app using the default `3500` / `50001`.
Find and stop the holder, then retry:

```bash
dapr list                                       # find the app holding the port
dapr stop --app-id backstage-template-execution
# or, if dapr doesn't know about it:
lsof -iTCP:3510 -sTCP:LISTEN                    # find the PID
kill <pid>
```

Or just pick different free ports and update shell 2's `DAPR_HTTP_PORT` to
match:

```bash
dapr run \
  --app-id backstage-template-execution \
  --app-protocol grpc \
  --dapr-grpc-port 50021 \
  --dapr-http-port 3520 \
  -- go run .
```

**`A non-YAML Component file kcl.mod was detected`**
You passed `--resources-path ./deploy`. Drop the flag — `deploy/` holds KCL
manifests, not Dapr components. The defaults in `~/.dapr/components/` are what
the workflow needs.
