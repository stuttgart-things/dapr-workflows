package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"time"

	"github.com/dapr/durabletask-go/workflow"

	dapr "github.com/dapr/go-sdk/client"
	"github.com/stuttgart-things/dapr-workflows/backstage-template-execution/internal/ghauth"
)

var backstageClient = func() *http.Client {
	if os.Getenv("BACKSTAGE_INSECURE_TLS") == "true" {
		return &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}}
	}
	return http.DefaultClient
}()

// ─────────────────────────────────────────────────────────────────────────────
// INPUT
// ─────────────────────────────────────────────────────────────────────────────

type Input struct {
	BackstageURL string                 `json:"backstageURL"`
	TemplateRef  string                 `json:"templateRef"`
	Values       map[string]interface{} `json:"values"`
	AuthToken    string                 `json:"authToken"`
	DryRun       bool                   `json:"dryRun"`
	Watch        *GitHubWatch           `json:"watch,omitempty"`
}

type GitHubWatch struct {
	Owner        string `json:"owner"`
	Repo         string `json:"repo"`
	WorkflowFile string `json:"workflowFile"`
	Branch       string `json:"branch"`
	TimeoutMin   int    `json:"timeoutMin"`
	// NotBefore is stamped by the workflow, never by the caller. Runs created
	// before this instance started belong to an earlier attempt that reused the
	// branch name, and must not be judged as this attempt's result.
	NotBefore string       `json:"notBefore,omitempty"`
	Merge     *MergeConfig `json:"merge,omitempty"`
}

type MergeConfig struct {
	Enabled bool   `json:"enabled"`
	Method  string `json:"method"` // squash | merge | rebase
}

// ─────────────────────────────────────────────────────────────────────────────
// WORKFLOW
// ─────────────────────────────────────────────────────────────────────────────

func BackstageTemplateWorkflow(ctx *workflow.WorkflowContext) (any, error) {
	// The orchestration clock: replay-safe, and earlier than any GitHub run this
	// instance can cause, since those only exist after the scaffolder pushes.
	startedAt := ctx.CurrentTimeUTC().Format(time.RFC3339)
	var in Input
	if err := ctx.GetInput(&in); err != nil {
		return nil, err
	}

	ctx.SetCustomStatus("calling backstage scaffolder")
	pitch(ctx, in, checkpoint{Event: "started", Severity: "info", Detail: "Backstage template run started"})

	var result ScaffolderResult
	if err := ctx.CallActivity(CallScaffolder, workflow.WithActivityInput(in)).Await(&result); err != nil {
		pitch(ctx, in, checkpoint{Event: "scaffolder-failed", Severity: "error",
			Detail: truncate(fmt.Sprintf("scaffolder call failed: %v", err), 300)})
		return nil, fmt.Errorf("scaffolder call failed: %w", err)
	}

	if in.DryRun {
		ctx.SetCustomStatus(fmt.Sprintf("dry-run complete: task %s", result.TaskID))
		return &result, nil
	}

	ctx.SetCustomStatus(fmt.Sprintf("polling task %s", result.TaskID))

	for i := range 40 {
		if err := ctx.CreateTimer(5 * time.Second).Await(nil); err != nil {
			return nil, err
		}

		pollIn := PollInput{
			BackstageURL: in.BackstageURL,
			TaskID:       result.TaskID,
			AuthToken:    in.AuthToken,
		}

		var status TaskStatus
		if err := ctx.CallActivity(PollTask, workflow.WithActivityInput(pollIn)).Await(&status); err != nil {
			return nil, err
		}

		ctx.SetCustomStatus(fmt.Sprintf("[%d/40] task %s: %s", i+1, result.TaskID, status.Status))

		switch status.Status {
		case "completed":
			result.FinalStatus = "completed"
			goto scaffolderDone
		case "failed", "cancelled":
			pitch(ctx, in, checkpoint{Event: "scaffolder-failed", Severity: "error", TaskURL: result.LogURL,
				Detail: fmt.Sprintf("Backstage task %s, step %s", status.Status, orDash(status.FailedStep))})
			return nil, fmt.Errorf("task %s → %s (step: %s)", result.TaskID, status.Status, status.FailedStep)
		}
	}

	pitch(ctx, in, checkpoint{Event: "scaffolder-failed", Severity: "error", TaskURL: result.LogURL,
		Detail: "timed out waiting for the Backstage task"})
	return nil, fmt.Errorf("timed out waiting for task %s", result.TaskID)

scaffolderDone:
	if in.Watch == nil {
		return &result, nil
	}

	// ── watch GitHub Actions run ──────────────────────────────────────────
	timeoutMin := in.Watch.TimeoutMin
	if timeoutMin <= 0 {
		timeoutMin = 30
	}
	maxIters := (timeoutMin * 60) / 10
	// The merge gate waits for unfinished checks until the same deadline.
	deadline := ctx.CurrentTimeUTC().Add(time.Duration(timeoutMin) * time.Minute)
	ctx.SetCustomStatus(fmt.Sprintf("waiting for GH workflow %s on %s", in.Watch.WorkflowFile, in.Watch.Branch))

	var ghRun GitHubRunStatus
	runSeen := false
	for i := range maxIters {
		if err := ctx.CreateTimer(10 * time.Second).Await(nil); err != nil {
			return nil, err
		}

		watchIn := *in.Watch
		watchIn.NotBefore = startedAt
		if err := ctx.CallActivity(FetchGitHubRun, workflow.WithActivityInput(watchIn)).Await(&ghRun); err != nil {
			pitch(ctx, in, checkpoint{Event: "watch-failed", Severity: "error", TaskURL: result.LogURL,
				Detail: truncate(fmt.Sprintf("reading the GitHub run failed: %v", err), 300)})
			return nil, fmt.Errorf("fetch gh run: %w", err)
		}

		ctx.SetCustomStatus(fmt.Sprintf("[%d/%d] gh run %d: %s/%s", i+1, maxIters, ghRun.ID, ghRun.Status, ghRun.Conclusion))

		if !runSeen && ghRun.ID != 0 {
			runSeen = true
			pitch(ctx, in, checkpoint{Event: "build-started", Severity: "info",
				Detail:   fmt.Sprintf("%s runs on %s", in.Watch.WorkflowFile, in.Watch.Branch),
				PRNumber: ghRun.PRNumber, PRURL: prURL(in.Watch, ghRun.PRNumber),
				RunURL: ghRun.HTMLURL, TaskURL: result.LogURL})
		}

		if ghRun.Status == "completed" {
			result.GitHubRun = &ghRun
			if ghRun.Conclusion != "success" {
				pitch(ctx, in, checkpoint{Event: "build-failed", Severity: "error",
					Detail:   fmt.Sprintf("%s → %s", in.Watch.WorkflowFile, ghRun.Conclusion),
					PRNumber: ghRun.PRNumber, PRURL: prURL(in.Watch, ghRun.PRNumber), RunURL: ghRun.HTMLURL})
				return &result, fmt.Errorf("gh workflow %s → %s (%s)", in.Watch.WorkflowFile, ghRun.Conclusion, ghRun.HTMLURL)
			}
			mergeOn := in.Watch.Merge != nil && in.Watch.Merge.Enabled
			detail := fmt.Sprintf("%s green", in.Watch.WorkflowFile)
			if mergeOn {
				detail += ", merging"
			} else {
				detail += "; auto-merge is off, the PR waits for a human"
			}
			pitch(ctx, in, checkpoint{Event: "build-succeeded", Severity: "success", Detail: detail,
				PRNumber: ghRun.PRNumber, PRURL: prURL(in.Watch, ghRun.PRNumber), RunURL: ghRun.HTMLURL})

			// Auto-merge if configured.
			if in.Watch.Merge != nil && in.Watch.Merge.Enabled {
				ctx.SetCustomStatus(fmt.Sprintf("merging PR for branch %s", in.Watch.Branch))
				method := in.Watch.Merge.Method
				if method == "" {
					method = "squash"
				}
				mergeIn := MergeInput{
					Owner:    in.Watch.Owner,
					Repo:     in.Watch.Repo,
					Branch:   in.Watch.Branch,
					Method:   method,
					PRNumber: ghRun.PRNumber,
				}
				// WAIT FOR CHECKS STILL RUNNING; REFUSE ONLY ON A VERDICT.
				//
				// The gate judges every check on the head, and the watched
				// workflow is rarely the last to finish. Witnessed on
				// stuttgart-things#4138 (2026-10-26): pr-claim-delete.yaml went
				// green at 14:32:24Z, the gate came at 14:32:28Z, and
				// validate-templates was still queued for a runner -- it started
				// 14:34:10Z and went green. Refused on the spot, the run ended
				// FAILED and a human merged a PR with nothing wrong on it.
				//
				// So a head whose only not-green checks are unfinished is asked
				// again every 30s until the watch deadline. A red check still
				// refuses at once, and so does anything unfinished at the deadline.
				var merged MergeResult
				for attempt := 1; ; attempt++ {
					merged = MergeResult{}
					if err := ctx.CallActivity(MergePullRequest, workflow.WithActivityInput(mergeIn)).Await(&merged); err != nil {
						pitch(ctx, in, checkpoint{Event: "merge-refused", Severity: "error",
							Detail:   truncate(fmt.Sprintf("merge PR: %v", err), 400),
							PRNumber: ghRun.PRNumber, PRURL: prURL(in.Watch, ghRun.PRNumber), RunURL: ghRun.HTMLURL})
						return &result, fmt.Errorf("merge PR: %w", err)
					}
					if len(merged.Pending) == 0 {
						break
					}
					if !ctx.CurrentTimeUTC().Before(deadline) {
						err := fmt.Errorf("refusing to merge PR #%d (%s): still unfinished after %d min: %s",
							merged.PRNumber, merged.HTMLURL, timeoutMin, strings.Join(merged.Pending, ", "))
						pitch(ctx, in, checkpoint{Event: "merge-refused", Severity: "error",
							Detail:   truncate(fmt.Sprintf("merge PR: %v", err), 400),
							PRNumber: ghRun.PRNumber, PRURL: prURL(in.Watch, ghRun.PRNumber), RunURL: ghRun.HTMLURL})
						return &result, fmt.Errorf("merge PR: %w", err)
					}
					ctx.SetCustomStatus(fmt.Sprintf("[merge %d] PR #%d waits for: %s",
						attempt, merged.PRNumber, strings.Join(merged.Pending, ", ")))
					if err := ctx.CreateTimer(30 * time.Second).Await(nil); err != nil {
						return nil, err
					}
				}
				result.Merge = &merged
				ctx.SetCustomStatus(fmt.Sprintf("merged PR #%d (%s)", merged.PRNumber, merged.SHA))
				detail := fmt.Sprintf("PR #%d merged (%s, %s)", merged.PRNumber, method, shortSHA(merged.SHA))
				if merged.ByHand {
					detail = fmt.Sprintf("PR #%d was already merged by %s (by hand, %s)", merged.PRNumber, merged.MergedBy, shortSHA(merged.SHA))
				}
				pitch(ctx, in, checkpoint{Event: "merged", Severity: "success",
					Detail:   detail,
					PRNumber: merged.PRNumber, PRURL: merged.HTMLURL, RunURL: ghRun.HTMLURL})
			}
			return &result, nil
		}
	}

	pitch(ctx, in, checkpoint{Event: "timeout", Severity: "error",
		Detail:   fmt.Sprintf("no result from %s on %s within %d min", in.Watch.WorkflowFile, in.Watch.Branch, timeoutMin),
		PRNumber: ghRun.PRNumber, PRURL: prURL(in.Watch, ghRun.PRNumber), RunURL: ghRun.HTMLURL, TaskURL: result.LogURL})
	return &result, fmt.Errorf("timed out waiting for gh workflow %s on branch %s", in.Watch.WorkflowFile, in.Watch.Branch)
}

// GateAndMergeWorkflow judges an EXISTING pull request and merges it, without
// scaffolding anything or waiting for a build.
//
// BackstageTemplateWorkflow already does this, but only as the tail of one long
// instance: scaffold, wait for the GitHub run, gate, merge. When the wait runs
// out the instance FAILS and the gate never runs -- even though the PR is fine
// and the build finished a minute later. The build is unaffected (the workflow
// watches, it does not drive), so what is lost is only the judgement, and there
// is no way to ask for just that part again.
//
// Witnessed on labda-dev-a: timeoutMin 45 is calibrated for a plain VM, and a
// provisioning_profile=kubernetes build adds base-os, RKE2 and a flux
// bootstrap. The PR was healthy and had to be merged by hand.
//
// This is the same MergePullRequest activity, reachable on its own.
//
// NOT reachable from a BackstageTemplateRun yet, despite the CR carrying a
// `workflowName` field: the RGD hardcodes the payload as
// {backstageURL, templateRef, dryRun, values, watch}, which is the shape
// BackstageTemplateWorkflow reads and nothing like MergeInput. Pointing
// workflowName here today sends that payload, every MergeInput field lands
// empty, and the guard below refuses it. A second RGD -- or a payload the
// existing one can shape per workflow -- is the follow-up.
//
// Until then this is started by POSTing MergeInput to the sidecar directly,
// which is what the recovery case actually needs: a PR is already open and
// somebody wants it judged.
func GateAndMergeWorkflow(ctx *workflow.WorkflowContext) (any, error) {
	var in MergeInput
	if err := ctx.GetInput(&in); err != nil {
		return nil, err
	}
	if in.Owner == "" || in.Repo == "" || in.Branch == "" {
		return nil, fmt.Errorf("owner, repo and branch are required")
	}
	if in.Method == "" {
		in.Method = "squash"
	}

	ctx.SetCustomStatus(fmt.Sprintf("gating %s/%s on branch %s", in.Owner, in.Repo, in.Branch))

	// The activity finds the open PR for the branch, refuses on any check that
	// is not green, and merges otherwise. A refusal comes back as an error,
	// which is the intended outcome rather than a fault: this workflow says
	// whether the PR was merged, and if not, which checks stopped it.
	var merged MergeResult
	if err := ctx.CallActivity(MergePullRequest, workflow.WithActivityInput(in)).Await(&merged); err != nil {
		return nil, fmt.Errorf("gate and merge: %w", err)
	}
	if len(merged.Pending) > 0 {
		// One judgement, as before: somebody asked about this head now.
		return nil, fmt.Errorf("gate and merge: refusing to merge PR #%d (%s): %s",
			merged.PRNumber, merged.HTMLURL, strings.Join(merged.Pending, ", "))
	}
	ctx.SetCustomStatus(fmt.Sprintf("merged PR #%d (%s)", merged.PRNumber, merged.SHA))
	return &merged, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// ACTIVITIES
// ─────────────────────────────────────────────────────────────────────────────

type ScaffolderResult struct {
	TaskID      string           `json:"taskId"`
	FinalStatus string           `json:"finalStatus,omitempty"`
	LogURL      string           `json:"logUrl"`
	DryRun      bool             `json:"dryRun"`
	GitHubRun   *GitHubRunStatus `json:"githubRun,omitempty"`
	Merge       *MergeResult     `json:"merge,omitempty"`
}

type MergeInput struct {
	Owner  string `json:"owner"`
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Method string `json:"method"`
	// PRNumber is the PR the watched run belongs to, when known. With no OPEN
	// PR for the branch, it is the one checked for "already merged".
	PRNumber int `json:"prNumber,omitempty"`
}

type MergeResult struct {
	PRNumber int    `json:"prNumber"`
	SHA      string `json:"sha"`
	Merged   bool   `json:"merged"`
	HTMLURL  string `json:"htmlUrl"`
	// ByHand: the PR was already merged when the gate came to it -- somebody
	// was quicker (stuttgart-things#3911, 2026-10-21). Not a refusal: the
	// change is on main, which is all the run wanted.
	ByHand   bool   `json:"byHand,omitempty"`
	MergedBy string `json:"mergedBy,omitempty"`
	// Pending: NOT merged, because these checks on the head have not finished
	// -- and nothing on it is red. Not an error: the caller decides whether to
	// ask again (BackstageTemplateWorkflow does, within watch.timeoutMin).
	Pending []string `json:"pending,omitempty"`
}

type GitHubRunStatus struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`     // queued | in_progress | completed
	Conclusion string `json:"conclusion"` // success | failure | cancelled | ...
	HTMLURL    string `json:"htmlUrl"`
	HeadBranch string `json:"headBranch"`
	// PRNumber is the run's pull request (pull_requests[0]), 0 when GitHub
	// lists none -- it does not for runs from forks.
	PRNumber int `json:"prNumber,omitempty"`
}

func CallScaffolder(ctx workflow.ActivityContext) (any, error) {
	var in Input
	if err := ctx.GetInput(&in); err != nil {
		return nil, fmt.Errorf("get input: %w", err)
	}
	if in.AuthToken == "" {
		in.AuthToken = os.Getenv("BACKSTAGE_AUTH_TOKEN")
	}
	// The Backstage endpoint is per-lab, exactly like the token next to it,
	// so it belongs to the cluster and not to the caller's JSON. Without this
	// fallback every input file has to name a lab, and the ones in this repo
	// all named LabUL -- which resolves to nothing on a LabDA cluster and
	// fails as a DNS timeout inside a workflow run, where nobody is looking.
	if in.BackstageURL == "" {
		in.BackstageURL = os.Getenv("BACKSTAGE_URL")
	}
	if in.BackstageURL == "" {
		return nil, fmt.Errorf("no Backstage URL: set it in the workflow input or BACKSTAGE_URL in the worker environment")
	}

	// The entity is fetched on BOTH paths now. dry-run needs it inline anyway;
	// the real path needs it for the schema defaults, which the scaffolder API
	// does not apply and the browser form does. Without this, every field the
	// caller did not name arrives empty -- see applySchemaDefaults.
	tmpl, err := fetchTemplateEntity(in.BackstageURL, in.TemplateRef, in.AuthToken)
	if err != nil {
		return nil, fmt.Errorf("fetch template: %w", err)
	}
	values := applySchemaDefaults(tmpl, in.Values)
	if added := len(values) - len(in.Values); added > 0 {
		slog.Info("filled schema defaults the caller did not supply",
			"templateRef", in.TemplateRef, "count", added)
	}

	url := in.BackstageURL + "/api/scaffolder/v2/tasks"
	payload := map[string]interface{}{
		"templateRef": in.TemplateRef,
		"values":      values,
	}
	if in.DryRun {
		// The dry-run endpoint does not read the template's files itself;
		// see dryrun_content.go.
		contents, err := dryRunDirectoryContents(tmpl)
		if err != nil {
			return nil, fmt.Errorf("dry-run: %w", err)
		}
		if len(contents) > 0 {
			slog.Info("sending template directory with the dry-run",
				"templateRef", in.TemplateRef, "files", len(contents))
		}
		url = in.BackstageURL + "/api/scaffolder/v2/dry-run"
		payload = map[string]interface{}{
			"template":          tmpl,
			"values":            values,
			"secrets":           map[string]string{},
			"directoryContents": contents,
		}
	}
	body, _ := json.Marshal(payload)

	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if in.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+in.AuthToken)
	}

	resp, err := backstageClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", url, err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, raw)
	}

	if in.DryRun {
		// dry-run endpoint returns rendered output, no task ID
		slog.Info("scaffolder dry-run completed", "bytes", len(raw))
		return &ScaffolderResult{
			TaskID:      "dry-run",
			FinalStatus: "completed",
			DryRun:      true,
		}, nil
	}

	var parsed struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
		return nil, fmt.Errorf("unexpected response: %s", raw)
	}

	slog.Info("scaffolder task created",
		"taskId", parsed.ID,
		"logUrl", fmt.Sprintf("%s/create/tasks/%s", in.BackstageURL, parsed.ID),
	)

	return &ScaffolderResult{
		TaskID: parsed.ID,
		LogURL: fmt.Sprintf("%s/create/tasks/%s", in.BackstageURL, parsed.ID),
		DryRun: false,
	}, nil
}

// fetchTemplateEntity loads a template from the Backstage catalog by ref
// (e.g. "template:default/flux-bootstrap") and returns its parsed JSON object.
func fetchTemplateEntity(baseURL, ref, token string) (map[string]interface{}, error) {
	// templateRef format: "<kind>:<namespace>/<name>"
	kindRest := strings.SplitN(ref, ":", 2)
	if len(kindRest) != 2 {
		return nil, fmt.Errorf("invalid templateRef %q", ref)
	}
	kind := kindRest[0]
	nsName := strings.SplitN(kindRest[1], "/", 2)
	if len(nsName) != 2 {
		return nil, fmt.Errorf("invalid templateRef %q", ref)
	}
	url := fmt.Sprintf("%s/api/catalog/entities/by-name/%s/%s/%s", baseURL, kind, nsName[0], nsName[1])

	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := backstageClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("catalog HTTP %d: %s", resp.StatusCode, raw)
	}
	var entity map[string]interface{}
	if err := json.Unmarshal(raw, &entity); err != nil {
		return nil, err
	}
	return entity, nil
}

type PollInput struct {
	BackstageURL string `json:"backstageURL"`
	TaskID       string `json:"taskId"`
	AuthToken    string `json:"authToken"`
}

type TaskStatus struct {
	Status     string `json:"status"`
	FailedStep string `json:"failedStep"`
}

func PollTask(ctx workflow.ActivityContext) (any, error) {
	var in PollInput
	if err := ctx.GetInput(&in); err != nil {
		return nil, fmt.Errorf("get input: %w", err)
	}
	if in.AuthToken == "" {
		in.AuthToken = os.Getenv("BACKSTAGE_AUTH_TOKEN")
	}
	// The workflow forwards the input's BackstageURL, which may now be empty
	// because CallScaffolder resolved its own copy from the environment.
	if in.BackstageURL == "" {
		in.BackstageURL = os.Getenv("BACKSTAGE_URL")
	}

	req, _ := http.NewRequest(http.MethodGet,
		fmt.Sprintf("%s/api/scaffolder/v2/tasks/%s", in.BackstageURL, in.TaskID), nil)
	if in.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+in.AuthToken)
	}

	resp, err := backstageClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("poll HTTP %d: %s", resp.StatusCode, raw)
	}

	var parsed struct {
		Status string `json:"status"`
		Steps  []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}

	ts := &TaskStatus{Status: parsed.Status}
	for _, s := range parsed.Steps {
		if s.Status == "failed" {
			ts.FailedStep = s.Name
			break
		}
	}

	slog.Info("task status", "taskId", in.TaskID, "status", ts.Status)
	return ts, nil
}

// FetchGitHubRun queries the latest workflow run for the given branch and
// returns its current status. The workflow polls this until status="completed".
func FetchGitHubRun(ctx workflow.ActivityContext) (any, error) {
	var w GitHubWatch
	if err := ctx.GetInput(&w); err != nil {
		return nil, fmt.Errorf("get input: %w", err)
	}

	token, err := githubToken()
	if err != nil {
		return nil, err
	}

	apiURL := fmt.Sprintf(
		"https://api.github.com/repos/%s/%s/actions/workflows/%s/runs?branch=%s&per_page=5",
		w.Owner, w.Repo, w.WorkflowFile, url.QueryEscape(w.Branch),
	)
	req, _ := http.NewRequest(http.MethodGet, apiURL, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("github HTTP %d: %s", resp.StatusCode, raw)
	}

	var parsed struct {
		WorkflowRuns []ghWorkflowRun `json:"workflow_runs"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}

	picked := pickRun(parsed.WorkflowRuns, w.NotBefore)
	if picked == nil {
		// No real run yet — keep polling.
		return &GitHubRunStatus{Status: "pending", HeadBranch: w.Branch}, nil
	}
	r := *picked
	out := &GitHubRunStatus{
		ID:         r.ID,
		Status:     r.Status,
		Conclusion: r.Conclusion,
		HTMLURL:    r.HTMLURL,
		HeadBranch: r.HeadBranch,
	}
	if len(r.PullRequests) > 0 {
		out.PRNumber = r.PullRequests[0].Number
	}
	slog.Info("github run",
		"id", out.ID, "status", out.Status, "conclusion", out.Conclusion, "url", out.HTMLURL)
	return out, nil
}

// ghWorkflowRun is one entry of GET /repos/{o}/{r}/actions/workflows/{f}/runs.
type ghWorkflowRun struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	HeadBranch string `json:"head_branch"`
	CreatedAt  string `json:"created_at"`
	// Only same-repository PRs are listed here, which is the only kind the
	// scaffolder opens.
	PullRequests []struct {
		Number int `json:"number"`
	} `json:"pull_requests"`
}

// pickRun chooses the run this instance should judge, or nil to keep polling.
// The API lists most recent first, so the first eligible entry is the newest.
//
// Three kinds of run are NOT a verdict on this attempt:
//
//   - skipped: pr-vm-deploy.yaml fires on PR open before labels are applied,
//     so the first run is always skipped and the real one follows.
//   - cancelled: the pipeline commits its generated OpenBao secrets back to the
//     branch, which cancels its own in-flight run via cancel-in-progress. The
//     successor is the real run. A run a human cancelled also lands here and
//     simply polls until the watch times out, which is the safe direction.
//   - created before notBefore: it belongs to an EARLIER attempt. Every attempt
//     at the same cluster reuses the branch name, and filtering by branch alone
//     let a new instance judge the previous attempt's finished run -- on
//     labda-dev-a the fourth attempt read the third attempt's failure at poll
//     1/540, gave up, and never saw its own run go green.
//
// clockSkewTolerance widens the floor. notBefore comes from the cluster's clock
// and created_at from GitHub's; if the cluster runs ahead, this attempt's own
// run can carry a created_at slightly BEFORE the instance's start, and a hard
// floor would discard it -- the watch would then poll to its timeout with the
// right run sitting in the list.
//
// Thirty seconds does not reopen the stale-run hole: a previous attempt's run
// is at least one scaffolder task plus a build older than the next instance,
// i.e. minutes, and one that is younger was cancelled by the new push anyway.
const clockSkewTolerance = 30 * time.Second

func pickRun(runs []ghWorkflowRun, notBefore string) *ghWorkflowRun {
	var floor time.Time
	if notBefore != "" {
		if t, err := time.Parse(time.RFC3339, notBefore); err == nil {
			floor = t.Add(-clockSkewTolerance)
		}
	}
	for i := range runs {
		r := runs[i]
		if r.Status == "completed" && (r.Conclusion == "skipped" || r.Conclusion == "cancelled") {
			continue
		}
		if !floor.IsZero() {
			created, err := time.Parse(time.RFC3339, r.CreatedAt)
			if err != nil || created.Before(floor) {
				continue
			}
		}
		return &r
	}
	return nil
}

// unfinishedChecks names every check run on `sha` that is not a green light:
// still running, or completed with anything other than success/neutral/skipped.
// An empty result means the head is clear to merge.
//
// `neutral` and `skipped` are green on purpose. A skipped job is the normal
// state of a conditional workflow -- pr-vm-deploy.yaml alone contributes
// several -- and treating them as failures would block every merge.
//
// TWO SOURCES, ONE VERDICT FORMAT.
//
// The check-runs endpoint needs the `Checks` permission, and GitHub offers
// that to GitHub Apps only: a fine-grained personal access token cannot be
// granted it and gets HTTP 403, whatever else it may do. Verified on
// stuttgart-things/stuttgart-things with a fine-grained PAT (Actions: Read,
// Contents: Read): 200 on /actions/runs, 403 on /commits/main/check-runs.
// So on 403 -- and ONLY on 403 -- the SHA is judged by its GitHub Actions
// workflow runs instead (needs Actions: Read). Any other failure stays an
// error: a 404, a 5xx or a timeout says nothing about the token's scope, and
// silently switching sources there would hide a real outage behind a
// narrower view. A token that can read check-runs keeps exactly the old path.
//
// githubAPI is a var, not a const, so the merge gate can be tested against an
// httptest server. It is the one call site where that matters: unfinishedChecks
// decides whether a PR merges, and its pagination cannot be proven against the
// real API without a commit carrying 100+ check runs.
var githubAPI = "https://api.github.com"

// errChecksForbidden marks the one check-runs failure that switches sources.
var errChecksForbidden = errors.New("check-runs: HTTP 403")

// ghGet is the GET every page of the merge gate goes through.
func ghGet(url, token string) (int, []byte, error) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close() // called in loops: close per call, not via defer
	return resp.StatusCode, raw, nil
}

// gateMaxPages bounds both sources: 2000 entries, a bound, not an expectation.
const gateMaxPages = 20

func unfinishedChecks(owner, repo, sha, token string) ([]string, error) {
	bad, err := unfinishedCheckRuns(owner, repo, sha, token)
	if errors.Is(err, errChecksForbidden) {
		return unfinishedActionsRuns(owner, repo, sha, token)
	}
	return bad, err
}

func unfinishedCheckRuns(owner, repo, sha, token string) ([]string, error) {
	type checkRun struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		StartedAt  string `json:"started_at"`
	}

	// PAGINATE, AND REFUSE RATHER THAN GUESS.
	//
	// The endpoint caps per_page at 100. Reading one page and merging on it is
	// fail-OPEN: a red check on page 2 is invisible, and the merge happens
	// anyway. That is the one direction this gate must never fail in.
	//
	// 100 is not far off. Measured on stuttgart-things@83d6ea08f: 46 check
	// runs from two pushes. Superseded entries count, and every re-run adds a
	// whole suite -- so the number grows with exactly the activity that makes
	// a careful gate matter most.
	var all []checkRun
	total := -1
	for page := 1; ; page++ {
		if page > gateMaxPages {
			return nil, fmt.Errorf("check runs for %s: exceeded %d pages (%d of %d collected)",
				sha, gateMaxPages, len(all), total)
		}
		code, raw, err := ghGet(fmt.Sprintf(
			githubAPI+"/repos/%s/%s/commits/%s/check-runs?per_page=100&page=%d",
			owner, repo, sha, page,
		), token)
		if err != nil {
			return nil, err
		}
		if code == http.StatusForbidden {
			// Wrapped, not replaced: should the fallback ever be removed, the
			// body still says which permission GitHub wanted.
			return nil, fmt.Errorf("%w: %s", errChecksForbidden, raw)
		}
		if code != 200 {
			return nil, fmt.Errorf("HTTP %d: %s", code, raw)
		}

		var parsed struct {
			TotalCount int        `json:"total_count"`
			CheckRuns  []checkRun `json:"check_runs"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}
		all = append(all, parsed.CheckRuns...)
		total = parsed.TotalCount

		// A short page is the last one. Do NOT loop on len(all) < total: a
		// check created while we page raises total_count and would spin us to
		// gateMaxPages against an endpoint whose last page is already empty.
		if len(parsed.CheckRuns) < 100 {
			break
		}
	}

	// Backstop for the case the loop cannot explain: fewer runs collected than
	// the API says exist. Refusing is right on both readings -- either the
	// list is genuinely partial, or a check appeared mid-pagination, and a
	// brand-new check is queued, hence not green, hence a refusal anyway.
	if len(all) < total {
		return nil, fmt.Errorf("check runs for %s: collected %d of %d -- refusing to judge a partial list",
			sha, len(all), total)
	}

	// KEEP ONLY THE NEWEST RUN PER NAME.
	//
	// `filter=latest` (the API default) deduplicates within a check SUITE, not
	// across them -- and re-running a workflow creates a NEW suite. So a check
	// that failed, was re-run and went green comes back twice: once failed,
	// once succeeded. Judging every entry would refuse that merge forever,
	// which turns "re-run the flaky job" into "the automation is stuck".
	//
	// Measured on stuttgart-things@83d6ea08f: 46 check runs, 16 distinct
	// names, three of them carrying mixed conclusions.
	//
	// Keying on the NAME is what GitHub's own required-checks do, and it
	// inherits their caveat: two different workflows with a same-named job
	// share one entry, so the newer green one hides the older red one. Both
	// jobs called `Config` in that measurement -- harmless there (all
	// skipped/success), worth knowing before naming a job something generic.
	//
	// Zero check runs is left a pass here, as it always was: this path is
	// unchanged for tokens that can read it. The actions-runs fallback below
	// refuses on zero -- see there for why the two differ.
	newest := map[string]checkRun{}
	for _, c := range all {
		if prev, ok := newest[c.Name]; !ok || c.StartedAt > prev.StartedAt {
			newest[c.Name] = c
		}
	}

	var bad []string
	for _, c := range newest {
		if b := notGreen(c.Name, c.Status, c.Conclusion); b != "" {
			bad = append(bad, b)
		}
	}
	sort.Strings(bad) // map order is random; a stable message is greppable
	slog.Info("pr head checks", "source", "check-runs",
		"sha", sha, "total", total, "distinct", len(newest), "notGreen", len(bad))
	return bad, nil
}

// notGreen renders one entry of the verdict, or "" when it is green. Both
// sources share it, so the caller's "refusing to merge" message reads the
// same whichever source judged.
func notGreen(name, status, conclusion string) string {
	if status != "completed" {
		return fmt.Sprintf("%s (%s)", name, status)
	}
	switch conclusion {
	case "success", "neutral", "skipped":
		return ""
	}
	return fmt.Sprintf("%s (%s)", name, conclusion)
}

// unfinishedStatuses are the GitHub statuses notGreen renders for a check
// that has not finished (check runs and workflow runs share them).
var unfinishedStatuses = []string{"queued", "in_progress", "waiting", "requested", "pending"}

// onlyUnfinished reports whether every entry of a non-empty verdict is a
// check that has not finished, i.e. nothing in it is red. It reads what
// notGreen rendered: `name (status)` for unfinished, `name (conclusion)` for
// red, and the two vocabularies do not overlap.
func onlyUnfinished(bad []string) bool {
	for _, b := range bad {
		ok := false
		for _, st := range unfinishedStatuses {
			if strings.HasSuffix(b, " ("+st+")") {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return len(bad) > 0
}

// unfinishedActionsRuns is the fallback for tokens that may not read
// check-runs: it judges `sha` by the GitHub Actions workflow runs on it.
//
// CAVEAT: this sees GitHub Actions only. Checks posted by other apps
// (external CI, security scanners, ...) and plain commit statuses are
// invisible here, so a red check from one of those does NOT block the merge
// on this path. In stuttgart-things today every gate is an Actions workflow;
// the day that stops being true, this path needs a token that can read
// check-runs (i.e. a GitHub App), not a wider fallback.
//
// It also judges per WORKFLOW, not per job: a workflow run's conclusion is
// already the roll-up of its jobs, and a skipped job inside a green run does
// not surface at all.
func unfinishedActionsRuns(owner, repo, sha, token string) ([]string, error) {
	type actionsRun struct {
		ID           int64  `json:"id"`
		Name         string `json:"name"`
		Path         string `json:"path"`
		WorkflowID   int64  `json:"workflow_id"`
		Status       string `json:"status"`
		Conclusion   string `json:"conclusion"`
		RunAttempt   int    `json:"run_attempt"`
		CreatedAt    string `json:"created_at"`
		RunStartedAt string `json:"run_started_at"`
	}

	// Same pagination contract as the check-runs path above: bounded pages,
	// a short page ends the loop, and collecting fewer than total_count is a
	// refusal, never a verdict. (This endpoint additionally caps a head_sha
	// search at 1000 results; past that total_count stays the real number,
	// so the backstop refuses rather than judging the first 1000.)
	var all []actionsRun
	total := -1
	for page := 1; ; page++ {
		if page > gateMaxPages {
			return nil, fmt.Errorf("actions runs for %s: exceeded %d pages (%d of %d collected)",
				sha, gateMaxPages, len(all), total)
		}
		code, raw, err := ghGet(fmt.Sprintf(
			githubAPI+"/repos/%s/%s/actions/runs?head_sha=%s&per_page=100&page=%d",
			owner, repo, sha, page,
		), token)
		if err != nil {
			return nil, err
		}
		if code != 200 {
			// Say which source failed: the caller only asked for "checks", and
			// a 403 here after a 403 on check-runs means Actions: Read is missing.
			return nil, fmt.Errorf("check-runs forbidden (HTTP 403), actions runs fallback HTTP %d: %s",
				code, raw)
		}

		var parsed struct {
			TotalCount   int          `json:"total_count"`
			WorkflowRuns []actionsRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}
		all = append(all, parsed.WorkflowRuns...)
		total = parsed.TotalCount

		if len(parsed.WorkflowRuns) < 100 {
			break
		}
	}
	if len(all) < total {
		return nil, fmt.Errorf("actions runs for %s: collected %d of %d -- refusing to judge a partial list",
			sha, len(all), total)
	}

	// ZERO RUNS IS NOT GREEN.
	//
	// The check-runs path lets an empty list pass (unchanged legacy). Here the
	// same answer is far more likely to be wrong: the gate runs on a PR head
	// whose pr-vm-deploy run the workflow has just watched go green, so the
	// runs exist -- an empty list means GitHub has not created them for this
	// SHA yet (a push landed after the watch), or the token sees a different
	// repository than intended. Neither is evidence of green. Refusing costs a
	// human merge; passing would merge a head nobody has judged.
	if len(all) == 0 {
		return nil, fmt.Errorf("actions runs for %s: none found -- refusing to treat an unjudged head as green "+
			"(check-runs were forbidden for this token, so Actions runs are the only source)", sha)
	}

	// KEEP ONLY THE NEWEST RUN PER WORKFLOW.
	//
	// workflow_id is this endpoint's equivalent of the check name above, and
	// the same reasoning applies: a workflow that failed, was re-triggered and
	// went green must not block the merge forever.
	//
	// "Newest" has two shapes here. "Re-run" on an existing run keeps its id
	// and created_at but bumps run_attempt and moves run_started_at to the new
	// attempt -- the list carries only that latest attempt. A fresh trigger
	// (new push event, workflow_dispatch) is a new run with run_attempt 1 and
	// a later created_at. Ordering by run_attempt FIRST would get the second
	// shape wrong (an old run on attempt 2 would beat a newer run on attempt
	// 1), so the primary key is run_started_at, which advances in both cases;
	// created_at stands in when it is missing, and run_attempt only breaks
	// ties. RFC3339 UTC strings from one API compare correctly as strings.
	//
	// Same caveat as keying on names: one workflow fired by two events on the
	// same SHA (push and pull_request) shares one entry, and the newer hides
	// the older.
	//
	// A CANCELLED DUPLICATE IS NOT A VERDICT -- AND TIES MUST NOT BE ARBITRARY.
	//
	// Witnessed on stuttgart-things#3889 (2026-10-20, head 5cbeb476f): on PR
	// open GitHub started several workflows TWICE, every copy with the same
	// run_started_at (19:52:56Z) and run_attempt 1. Each workflow's
	// concurrency group then cancelled one copy; the other went success or
	// skipped. "PR Packer Build with Dagger" came back cancelled, cancelled,
	// skipped, skipped. With start time and attempt equal, the pick above was
	// whatever the API listed first -- it landed on a cancelled copy, and the
	// gate refused a head whose every workflow was in fact fine.
	//
	// Two rules close that:
	//
	//   - A cancelled run is dropped when the SAME workflow has at least one
	//     run on this SHA that is not cancelled: it was superseded, and the
	//     survivor carries the verdict. This also holds when the survivor is
	//     older -- it judged the same commit. Only when EVERY run of a workflow
	//     is cancelled does the cancellation stand, and that is reported as
	//     `name (cancelled)` and refused, as before: nobody judged that head.
	//   - Among what remains, run id is the final tiebreak. Ids are assigned
	//     monotonically, so equal timestamps and attempts resolve to the
	//     later-created run, the same way on every call.
	isCancelled := func(r actionsRun) bool {
		return r.Status == "completed" && r.Conclusion == "cancelled"
	}
	hasLive := map[int64]bool{}
	for _, r := range all {
		if !isCancelled(r) {
			hasLive[r.WorkflowID] = true
		}
	}
	started := func(r actionsRun) string {
		if r.RunStartedAt != "" {
			return r.RunStartedAt
		}
		return r.CreatedAt
	}
	newer := func(a, b actionsRun) bool {
		if started(a) != started(b) {
			return started(a) > started(b)
		}
		if a.RunAttempt != b.RunAttempt {
			return a.RunAttempt > b.RunAttempt
		}
		return a.ID > b.ID
	}
	newest := map[int64]actionsRun{}
	for _, r := range all {
		if isCancelled(r) && hasLive[r.WorkflowID] {
			continue // superseded by a live run of the same workflow
		}
		if prev, ok := newest[r.WorkflowID]; !ok || newer(r, prev) {
			newest[r.WorkflowID] = r
		}
	}

	var bad []string
	for _, r := range newest {
		name := r.Name
		if name == "" {
			name = r.Path
		}
		if b := notGreen(name, r.Status, r.Conclusion); b != "" {
			bad = append(bad, b)
		}
	}
	sort.Strings(bad)
	slog.Info("pr head checks", "source", "actions-runs",
		"sha", sha, "total", total, "distinct", len(newest), "notGreen", len(bad))
	return bad, nil
}

// MergePullRequest finds the open PR for the given branch and merges it.
func MergePullRequest(ctx workflow.ActivityContext) (any, error) {
	var in MergeInput
	if err := ctx.GetInput(&in); err != nil {
		return nil, fmt.Errorf("get input: %w", err)
	}

	token, err := githubToken()
	if err != nil {
		return nil, err
	}
	return mergePR(in, token)
}

// ghPR is the part of a GitHub pull request the gate reads.
type ghPR struct {
	Number         int     `json:"number"`
	HTMLURL        string  `json:"html_url"`
	MergedAt       *string `json:"merged_at"`
	MergeCommitSHA string  `json:"merge_commit_sha"`
	MergedBy       *struct {
		Login string `json:"login"`
	} `json:"merged_by"`
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// ghGetJSON decodes one GET through ghGet; anything but 200 is an error.
func ghGetJSON(u, token string, out any) error {
	code, raw, err := ghGet(u, token)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("GET %s HTTP %d: %s", strings.TrimPrefix(u, githubAPI), code, raw)
	}
	return json.Unmarshal(raw, out)
}

// alreadyMerged answers "no open PR" with the PR that was merged instead, or
// nil. With a PR number it asks for exactly that PR; without one it takes the
// newest closed PR of the branch -- a branch name can come back (a VM rebuilt
// under the same name), so the number is the better key when the run has it.
func alreadyMerged(in MergeInput, token string) (*MergeResult, error) {
	var pr ghPR
	if in.PRNumber > 0 {
		if err := ghGetJSON(fmt.Sprintf("%s/repos/%s/%s/pulls/%d", githubAPI, in.Owner, in.Repo, in.PRNumber), token, &pr); err != nil {
			return nil, err
		}
	} else {
		var prs []ghPR
		if err := ghGetJSON(fmt.Sprintf("%s/repos/%s/%s/pulls?head=%s:%s&state=closed&sort=created&direction=desc&per_page=1",
			githubAPI, in.Owner, in.Repo, in.Owner, in.Branch), token, &prs); err != nil {
			return nil, err
		}
		if len(prs) == 0 {
			return nil, nil
		}
		pr = prs[0]
	}
	if pr.MergedAt == nil {
		return nil, nil
	}
	by := "someone"
	if pr.MergedBy != nil && pr.MergedBy.Login != "" {
		by = pr.MergedBy.Login
	}
	return &MergeResult{PRNumber: pr.Number, SHA: pr.MergeCommitSHA, Merged: true, HTMLURL: pr.HTMLURL, ByHand: true, MergedBy: by}, nil
}

func mergePR(in MergeInput, token string) (*MergeResult, error) {
	// 1. Find the open PR for this head branch.
	listURL := fmt.Sprintf(
		"%s/repos/%s/%s/pulls?head=%s:%s&state=open&per_page=5",
		githubAPI, in.Owner, in.Repo, in.Owner, in.Branch,
	)
	listReq, _ := http.NewRequest(http.MethodGet, listURL, nil)
	listReq.Header.Set("Accept", "application/vnd.github+json")
	listReq.Header.Set("Authorization", "Bearer "+token)
	listReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil {
		return nil, err
	}
	defer listResp.Body.Close()
	listRaw, _ := io.ReadAll(listResp.Body)
	if listResp.StatusCode != 200 {
		return nil, fmt.Errorf("list PRs HTTP %d: %s", listResp.StatusCode, listRaw)
	}

	var prs []struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		Head    struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := json.Unmarshal(listRaw, &prs); err != nil {
		return nil, err
	}
	if len(prs) == 0 {
		// Merged by hand while the run was still going is not a refusal.
		m, err := alreadyMerged(in, token)
		if err != nil {
			return nil, fmt.Errorf("no open PR found for branch %s, and looking for a merged one failed: %w", in.Branch, err)
		}
		if m != nil {
			slog.Info("PR already merged", "number", m.PRNumber, "by", m.MergedBy, "sha", m.SHA, "url", m.HTMLURL)
			return m, nil
		}
		return nil, fmt.Errorf("no open PR found for branch %s (and none merged)", in.Branch)
	}
	pr := prs[0]

	// 2. EVERY check on the PR head has to be green, not just the one workflow
	//    this run watched.
	//
	//    Watching a single workflowFile is not a gate. A repository can easily
	//    have a second workflow that is the real guard, and the two are
	//    independent: one goes green while the other fails, and merging on the
	//    first alone lands exactly the change the second rejected.
	//
	//    Witnessed on stuttgart-things#2796 (2026-09-07): `pr-vm-deploy.yaml`
	//    built the VM and reported success while `validate-cluster-components`
	//    was RED, because the cluster's OpenBao secrets had never been seeded.
	//    Merging there would have produced a cluster whose External Secrets can
	//    read nothing -- every package Healthy, every Kustomization Ready, and
	//    no credentials -- with nobody having seen the failing gate.
	//
	//    A check that has not finished counts as not-green: never merged on.
	//    If that is ALL that stands in the way, say so (Pending) instead of
	//    refusing, so the caller can ask again once it finished. Anything red
	//    is a refusal, also when other checks are still running.
	if bad, err := unfinishedChecks(in.Owner, in.Repo, pr.Head.SHA, token); err != nil {
		return nil, fmt.Errorf("check runs for %s: %w", pr.Head.SHA, err)
	} else if len(bad) > 0 {
		if onlyUnfinished(bad) {
			slog.Info("PR head checks unfinished", "number", pr.Number, "pending", strings.Join(bad, ", "))
			return &MergeResult{PRNumber: pr.Number, HTMLURL: pr.HTMLURL, Pending: bad}, nil
		}
		return nil, fmt.Errorf("refusing to merge PR #%d (%s): %s",
			pr.Number, pr.HTMLURL, strings.Join(bad, ", "))
	}

	// 3. Merge it.
	mergeURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge", githubAPI, in.Owner, in.Repo, pr.Number)
	mergeBody, _ := json.Marshal(map[string]string{"merge_method": in.Method})
	mergeReq, _ := http.NewRequest(http.MethodPut, mergeURL, strings.NewReader(string(mergeBody)))
	mergeReq.Header.Set("Accept", "application/vnd.github+json")
	mergeReq.Header.Set("Authorization", "Bearer "+token)
	mergeReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	mergeReq.Header.Set("Content-Type", "application/json")

	mergeResp, err := http.DefaultClient.Do(mergeReq)
	if err != nil {
		return nil, err
	}
	defer mergeResp.Body.Close()
	mergeRaw, _ := io.ReadAll(mergeResp.Body)
	if mergeResp.StatusCode < 200 || mergeResp.StatusCode >= 300 {
		return nil, fmt.Errorf("merge PR #%d HTTP %d: %s", pr.Number, mergeResp.StatusCode, mergeRaw)
	}

	var parsed struct {
		SHA     string `json:"sha"`
		Merged  bool   `json:"merged"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(mergeRaw, &parsed); err != nil {
		return nil, err
	}

	slog.Info("merged PR", "number", pr.Number, "sha", parsed.SHA, "method", in.Method, "url", pr.HTMLURL)
	return &MergeResult{
		PRNumber: pr.Number,
		SHA:      parsed.SHA,
		Merged:   parsed.Merged,
		HTMLURL:  pr.HTMLURL,
	}, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// MAIN
// ─────────────────────────────────────────────────────────────────────────────

// ghTokens hands out the worker's GitHub token: installation tokens of a
// GitHub App when GITHUB_APP_ID, GITHUB_APP_INSTALLATION_ID and
// GITHUB_APP_PRIVATE_KEY_FILE are set, else the static GITHUB_TOKEN. Set once
// in main. An App token lives an hour, so it is minted per call (and cached),
// never read once at start-up.
var ghTokens ghauth.Source

// githubToken returns a token for the GitHub API or an error naming what is
// missing.
func githubToken() (string, error) {
	if ghTokens == nil {
		return "", fmt.Errorf("no GitHub credentials in worker process: set GITHUB_APP_ID, GITHUB_APP_INSTALLATION_ID and GITHUB_APP_PRIVATE_KEY_FILE, or GITHUB_TOKEN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tok, err := ghTokens.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("github token: %w", err)
	}
	return tok, nil
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	src, _, err := ghauth.FromEnv()
	if err != nil {
		log.Fatalf("github credentials: %v", err)
	}
	ghTokens = src
	switch src.(type) {
	case *ghauth.App:
		slog.Info("github auth", "mode", "app", "appID", os.Getenv(ghauth.EnvAppID))
	case ghauth.Static:
		slog.Info("github auth", "mode", "token")
	default:
		slog.Warn("github auth", "mode", "none", "effect", "watch and merge activities will fail")
	}

	r := workflow.NewRegistry()
	if err := r.AddWorkflowN("GateAndMergeWorkflow", GateAndMergeWorkflow); err != nil {
		log.Fatalf("register GateAndMergeWorkflow: %v", err)
	}
	if err := r.AddWorkflowN("BackstageTemplateWorkflow", BackstageTemplateWorkflow); err != nil {
		log.Fatalf("register workflow: %v", err)
	}
	if err := r.AddActivityN("CallScaffolder", CallScaffolder); err != nil {
		log.Fatalf("register CallScaffolder: %v", err)
	}
	if err := r.AddActivityN("PollTask", PollTask); err != nil {
		log.Fatalf("register PollTask: %v", err)
	}
	if err := r.AddActivityN("FetchGitHubRun", FetchGitHubRun); err != nil {
		log.Fatalf("register FetchGitHubRun: %v", err)
	}
	if err := r.AddActivityN("MergePullRequest", MergePullRequest); err != nil {
		log.Fatalf("register MergePullRequest: %v", err)
	}
	if err := r.AddActivityN("Pitch", Pitch); err != nil {
		log.Fatalf("register Pitch: %v", err)
	}

	wfClient, err := dapr.NewWorkflowClient()
	if err != nil {
		log.Fatalf("workflow client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		if err := wfClient.StartWorker(ctx, r); err != nil {
			log.Fatalf("worker: %v", err)
		}
	}()

	time.Sleep(2 * time.Second)
	slog.Info("worker ready — use run.sh to start a workflow")

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	<-sigCtx.Done()
	slog.Info("shutting down")
}

// ─────────────────────────────────────────────────────────────────────────────
// SCHEMA DEFAULTS
// ─────────────────────────────────────────────────────────────────────────────

// applySchemaDefaults fills in `default:` values the caller did not supply.
//
// JSON-Schema `default` is a UI hint: a validator does not apply it, and neither
// does Backstage's scaffolder API. The form fills those fields in the browser,
// so a template driven through the UI gets them and the same template driven
// through this worker does NOT -- every unset field arrives as an empty string.
//
// That is not a cosmetic difference. On create-terraform-vm it rendered
//
//	s3     = ""                       (backend.tf, terraform init fails)
//	vsphere_vm_template    = ""
//	vsphere_datastore      = ""
//	vsphere_network        = ""
//
// while bucket and region came out right, because THAT template happens to
// carry its own `| default(...)` on those two lines and on nothing else. 57 of
// its values have a schema default and no such fallback. Adding 57 fallbacks
// would duplicate every default in two places that then drift silently; filling
// them from the schema, which is where they are already written down, does not.
//
// Values the caller set are never overwritten -- an explicit empty string stays
// empty, because "I mean blank" and "I said nothing" are different and only the
// second one is being repaired here.
func applySchemaDefaults(entity map[string]interface{}, values map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range values {
		out[k] = v
	}

	spec, _ := entity["spec"].(map[string]interface{})
	pages, _ := spec["parameters"].([]interface{})

	for _, p := range pages {
		page, ok := p.(map[string]interface{})
		if !ok {
			continue
		}
		applyProps(page["properties"], out)

		// Conditional branches. rjsf picks the branch whose discriminator enum
		// contains the current value -- `lab: LabDA` selects the vSphere block
		// and its datastore/network/template defaults. Without this only the
		// unconditional fields would be filled, which is most of the shape but
		// none of the ones that name a machine.
		deps, _ := page["dependencies"].(map[string]interface{})
		for depKey, depVal := range deps {
			applyDependency(depKey, depVal, out)
		}
	}
	return out
}

// applyProps fills defaults from one `properties` object.
func applyProps(props interface{}, out map[string]interface{}) {
	m, ok := props.(map[string]interface{})
	if !ok {
		return
	}
	for name, raw := range m {
		prop, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		def, hasDef := prop["default"]
		if !hasDef {
			continue
		}
		if _, set := out[name]; !set {
			out[name] = def
		}
	}
}

// applyDependency walks one `dependencies.<key>` entry, taking the oneOf branch
// whose own constraint on <key> matches the value already chosen.
func applyDependency(key string, dep interface{}, out map[string]interface{}) {
	d, ok := dep.(map[string]interface{})
	if !ok {
		return
	}
	// A dependency can be a bare properties block rather than a oneOf.
	applyProps(d["properties"], out)

	branches, _ := d["oneOf"].([]interface{})
	for _, b := range branches {
		branch, ok := b.(map[string]interface{})
		if !ok {
			continue
		}
		props, _ := branch["properties"].(map[string]interface{})
		if !branchMatches(props, key, out) {
			continue
		}
		applyProps(props, out)
		// Branches nest: the LabUL arm carries its own `dependencies.cloud`.
		if nested, ok := branch["dependencies"].(map[string]interface{}); ok {
			for k, v := range nested {
				applyDependency(k, v, out)
			}
		}
	}
}

// branchMatches reports whether a oneOf arm applies, by testing the caller's
// value for the discriminator against the arm's enum for that same key.
func branchMatches(props map[string]interface{}, key string, out map[string]interface{}) bool {
	disc, ok := props[key].(map[string]interface{})
	if !ok {
		return false
	}
	have, set := out[key]
	if !set {
		return false
	}
	// Two spellings, both in use in the same template. `enum` lists the values
	// an arm covers; `const` pins a single one, which is how boolean
	// discriminators are written -- create-terraform-vm's export_and_encrypt
	// arms are `const: true` / `const: false`. Reading only `enum` silently
	// skips every boolean-gated block, which is most of the optional ones.
	if c, ok := disc["const"]; ok {
		return fmt.Sprintf("%v", c) == fmt.Sprintf("%v", have)
	}
	allowed, ok := disc["enum"].([]interface{})
	if !ok {
		return false
	}
	for _, a := range allowed {
		if fmt.Sprintf("%v", a) == fmt.Sprintf("%v", have) {
			return true
		}
	}
	return false
}
