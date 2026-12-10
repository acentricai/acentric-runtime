package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type scheduleSpec struct {
	Note string `json:"note,omitempty"`
	Code string `json:"code,omitempty"`
	Bash string `json:"bash,omitempty"`
	In   *int   `json:"in,omitempty"`
	At   string `json:"at,omitempty"`
	Cron *struct {
		Expression string `json:"expression"`
		TZ         string `json:"tz,omitempty"`
		MaxRuns    int    `json:"maxRuns,omitempty"`
	} `json:"cron,omitempty"`
	Label string `json:"label,omitempty"`
}

func (h *Harness) toolSchedule(ctx context.Context, actor *ActorRecord, dep *agents.DeploymentRecord, rawArgs json.RawMessage) toolExecResult {
	var spec scheduleSpec
	if err := json.Unmarshal(rawArgs, &spec); err != nil {
		return toolExecResult{text: "invalid schedule arguments: " + err.Error(), isError: true}
	}
	actions := 0
	if spec.Note != "" {
		actions++
	}
	if spec.Code != "" {
		actions++
	}
	if spec.Bash != "" {
		actions++
	}
	if actions != 1 {
		return toolExecResult{text: "schedule requires exactly one of note, code, or bash", isError: true}
	}
	if spec.Code != "" && !hasCodeMode(dep.Definition) {
		return toolExecResult{text: "scheduled code requires machine: false with code mode enabled", isError: true}
	}
	if spec.Bash != "" && !dep.Definition.Machine {
		return toolExecResult{text: "scheduled bash requires machine: true", isError: true}
	}

	now := h.now()
	var nextRun time.Time
	maxRuns := 1
	triggers := 0
	if spec.In != nil {
		triggers++
		if *spec.In < 0 {
			return toolExecResult{text: "schedule.in must be non-negative", isError: true}
		}
		nextRun = now.Add(time.Duration(*spec.In) * time.Second)
	}
	if spec.At != "" {
		triggers++
		parsed, err := time.Parse(time.RFC3339, spec.At)
		if err != nil {
			return toolExecResult{text: "invalid schedule.at ISO timestamp: " + err.Error(), isError: true}
		}
		nextRun = parsed.UTC()
	}
	if spec.Cron != nil {
		triggers++
		if spec.Cron.MaxRuns < 0 {
			return toolExecResult{text: "cron.maxRuns must be 0 or a positive integer", isError: true}
		}
		var err error
		nextRun, err = NextCronRun(spec.Cron.Expression, spec.Cron.TZ, now)
		if err != nil {
			return toolExecResult{text: "invalid cron: " + err.Error(), isError: true}
		}
		maxRuns = spec.Cron.MaxRuns // 0 means unlimited until stop()
	}
	if triggers != 1 {
		return toolExecResult{text: "schedule requires exactly one trigger: in, at, or cron", isError: true}
	}

	taskID, err := h.store.NextTaskID(ctx, actor.ID, "t")
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	label := strings.TrimSpace(spec.Label)
	if label == "" {
		src := spec.Note
		if src == "" {
			src = spec.Code
		}
		if src == "" {
			src = spec.Bash
		}
		if firstLine, _, _ := strings.Cut(strings.TrimSpace(src), "\n"); firstLine != "" {
			label = firstLine
		}
	}

	nextMs := nextRun.UnixMilli()
	nowMs := now.UnixMilli()
	specBytes, _ := json.Marshal(spec)
	if err := h.store.CreateTask(ctx, TaskRecord{
		ID:        taskID,
		ActorID:   actor.ID,
		Kind:      protocol.TaskSchedule,
		Label:     label,
		Status:    protocol.TaskRunning,
		SpecJSON:  specBytes,
		MaxRuns:   maxRuns,
		NextRunAt: &nextMs,
		CreatedAt: nowMs,
		UpdatedAt: nowMs,
	}); err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	return toolExecResult{text: fmt.Sprintf("Scheduled task %s (next run at %s).", taskID, nextRun.UTC().Format(time.RFC3339))}
}

func (h *Harness) toolCode(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code, callID string, rawArgs json.RawMessage) toolExecResult {
	if !hasCodeMode(dep.Definition) {
		return toolExecResult{text: "code mode is not enabled for this agent", isError: true}
	}
	if h.code == nil {
		return toolExecResult{text: "code runner unavailable", isError: true}
	}
	var args struct {
		Code    string `json:"code"`
		Wait    *int   `json:"wait,omitempty"`
		Timeout int    `json:"timeout,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Code) == "" {
		return toolExecResult{text: "code tool requires non-empty code string", isError: true}
	}

	taskID, err := h.store.NextTaskID(ctx, actor.ID, "s")
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	nowMs := h.now().UnixMilli()
	taskRec := TaskRecord{
		ID:        taskID,
		ActorID:   actor.ID,
		Kind:      protocol.TaskCode,
		Label:     firstLineLabel(args.Code, "code"),
		Status:    protocol.TaskRunning,
		SpecJSON:  rawArgs,
		CreatedAt: nowMs,
		UpdatedAt: nowMs,
	}
	if err := h.store.CreateTask(ctx, taskRec); err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}

	waitDur := h.opts.DefaultTaskWait
	if args.Wait != nil {
		waitDur = time.Duration(*args.Wait) * time.Second
	}
	return h.runCodeTask(ctx, taskRec, codeScriptJob{
		actor: actor, agent: agent, dep: dep, bundle: code,
		key: taskID, callID: callID, script: args.Code, timeout: codeTimeoutOf(args.Timeout),
	}, waitDur)
}

func codeTimeoutOf(seconds int) time.Duration {
	if seconds > 0 {
		const maxTimeoutSeconds = 24 * 3600 // cap at 24h to prevent int64 duration overflow
		if seconds > maxTimeoutSeconds {
			seconds = maxTimeoutSeconds
		}
		return time.Duration(seconds) * time.Second
	}
	return codeDefaultTimeout
}

// runCodeTask runs (or runs again, after a restart) the script of a `code` task as a waitable
// task ([HAR-020]). Once the task has its end, the script's journal is let go.
func (h *Harness) runCodeTask(turnCtx context.Context, taskRec TaskRecord, job codeScriptJob, waitDur time.Duration) toolExecResult {
	return h.runWaitableTask(turnCtx, job.actor.ID, taskRec, waitDur, func(bgCtx context.Context) bgTaskOutcome {
		e := h.runCodeScript(bgCtx, job)
		if e.lost {
			return bgTaskOutcome{status: protocol.TaskRunning}
		}
		out := h.codeTaskOutcome(job.actor.ID, taskRec.ID, e)
		out.onPersisted = func() { _ = h.store.EndCodeScript(context.Background(), job.actor.ID, job.key) }
		return out
	})
}

// resumeCodeTask runs again a `code` task whose script was running when the engine stopped: it is
// replayed from its journal and goes on from where it was ([HAR-026]).
func (h *Harness) resumeCodeTask(ctx context.Context, t TaskRecord, waitDur time.Duration) (toolExecResult, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, t.ActorID)
	if err != nil {
		return toolExecResult{}, err
	}
	dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return toolExecResult{}, err
	}
	bundle, err := h.actors.loadDeploymentCode(ctx, dep)
	if err != nil {
		return toolExecResult{}, err
	}
	var spec struct {
		Code    string `json:"code"`
		Timeout int    `json:"timeout,omitempty"`
	}
	_ = json.Unmarshal(t.SpecJSON, &spec)
	rec, err := h.store.GetCodeScript(ctx, t.ActorID, t.ID)
	if err != nil {
		return toolExecResult{}, err
	}
	return h.runCodeTask(ctx, t, codeScriptJob{
		actor: actor, agent: agent, dep: dep, bundle: bundle,
		key: t.ID, callID: rec.CallID, script: spec.Code, timeout: codeTimeoutOf(spec.Timeout),
	}, waitDur), nil
}

// recoverCodeCall answers a `code` call that was owed when the engine stopped: its script is
// continued where it was, or, when it had ended, its end is given; a script that never started is
// started now.
func (h *Harness) recoverCodeCall(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code string, pc PendingToolCallRecord) toolExecResult {
	rec, err := h.store.FindCodeScriptByCall(ctx, actor.ID, pc.CallID)
	if err != nil {
		// Nothing of it ran: the script is stored before it first runs.
		return h.toolCode(ctx, actor, agent, dep, code, pc.CallID, pc.ArgsJSON)
	}
	task, err := h.store.GetTask(ctx, actor.ID, rec.Key)
	if err != nil {
		return toolExecResult{text: fmt.Sprintf("The script of call %s is gone: %v", pc.CallID, err), isError: true}
	}
	if task.Status == protocol.TaskRunning {
		res, err := h.resumeCodeTask(ctx, *task, h.opts.DefaultTaskWait)
		if err == nil {
			return res
		}
		return toolExecResult{text: fmt.Sprintf("The script %s could not be continued after the engine restarted: %v", task.ID, err), isError: true}
	}
	text := task.Logs
	if len(task.ResultJSON) > 0 {
		text = strings.TrimSpace(string(task.ResultJSON) + "\n" + task.Logs)
	}
	if text == "" {
		text = "(nothing returned)"
	}
	return toolExecResult{text: fmt.Sprintf("[%s %s]\n%s", task.ID, task.Status, text), isError: task.Status == protocol.TaskFailed}
}

func (h *Harness) toolBash(ctx context.Context, actor *ActorRecord, dep *agents.DeploymentRecord, rawArgs json.RawMessage) toolExecResult {
	if !dep.Definition.Machine || actor.MachineID == nil || *actor.MachineID == "" {
		return toolExecResult{text: "bash tool requires a machine: true actor with an attached machine", isError: true}
	}
	if h.machines == nil {
		return toolExecResult{text: "machine runtime unavailable", isError: true}
	}
	var args struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd,omitempty"`
		Wait    *int   `json:"wait,omitempty"`
		Timeout int    `json:"timeout,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Command) == "" {
		return toolExecResult{text: "bash tool requires non-empty command", isError: true}
	}

	cwd := derefStr(actor.MachineCwd)
	if strings.TrimSpace(args.Cwd) != "" {
		c := strings.TrimSpace(args.Cwd)
		if strings.HasPrefix(c, "/") || strings.HasPrefix(c, "~") || cwd == "" {
			cwd = c
		} else {
			cwd = path.Join(cwd, c)
		}
	}
	timeoutSec := args.Timeout
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	waitDur := h.opts.DefaultTaskWait
	if args.Wait != nil {
		waitDur = time.Duration(*args.Wait) * time.Second
	}

	taskID, err := h.store.NextTaskID(ctx, actor.ID, "b")
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	nowMs := h.now().UnixMilli()
	taskRec := TaskRecord{
		ID:        taskID,
		ActorID:   actor.ID,
		Kind:      protocol.TaskBash,
		Label:     firstLineLabel(args.Command, "bash"),
		Status:    protocol.TaskRunning,
		SpecJSON:  rawArgs,
		CreatedAt: nowMs,
		UpdatedAt: nowMs,
	}
	if err := h.store.CreateTask(ctx, taskRec); err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}

	env := h.unsealActorEnv(ctx, actor.ID)
	machineID := *actor.MachineID
	hasTools := hasProgrammaticTools(dep.Definition)

	return h.runWaitableTask(ctx, actor.ID, taskRec, waitDur, func(bgCtx context.Context) bgTaskOutcome {
		execRes, execErr := h.machines.ExecOnMachine(bgCtx, machineID, machines.MachineExecRequest{
			CmdID:     taskID,
			Command:   args.Command,
			Cwd:       cwd,
			Env:       env,
			ActorID:   actor.ID,
			HasTools:  hasTools,
			TimeoutMs: int64(timeoutSec) * 1000,
		})
		return h.bashOutcome(actor.ID, taskID, execRes, execErr)
	})
}

// resumeBashTask waits again, in the background, for a bash task whose command had not ended
// when the engine stopped: the command went on on its machine (machines/daemon.md).
func (h *Harness) resumeBashTask(ctx context.Context, t TaskRecord) error {
	actor, err := h.store.GetActor(ctx, t.ActorID)
	if err != nil {
		return err
	}
	if h.machines == nil || actor.MachineID == nil || *actor.MachineID == "" {
		return fmt.Errorf("%w: the actor has no machine", kit.ErrUnavailable)
	}
	machineID := *actor.MachineID
	h.runWaitableTask(ctx, t.ActorID, t, 0, func(bgCtx context.Context) bgTaskOutcome {
		execRes, execErr := h.machines.AwaitOnMachine(bgCtx, machineID, t.ActorID, t.ID)
		return h.bashOutcome(t.ActorID, t.ID, execRes, execErr)
	})
	return nil
}

// bashOutcome is how a bash task ended, from how its command did.
func (h *Harness) bashOutcome(actorID, taskID string, execRes machines.MachineExecResult, execErr error) bgTaskOutcome {
	if execErr != nil {
		status := protocol.TaskFailed
		if errors.Is(execErr, kit.ErrCommandLost) {
			status = protocol.TaskLost
		}
		return bgTaskOutcome{
			status:  status,
			errText: execErr.Error(),
			text:    fmt.Sprintf("Command %s failed: %s", taskID, execErr.Error()),
			isError: true,
		}
	}

	type persistedImage struct {
		Path      string `json:"path"`
		Digest    string `json:"digest"`
		MediaType string `json:"mediaType"`
	}
	var shown []persistedImage
	var parts []protocol.ContentPart
	for _, img := range execRes.Images {
		if len(shown) >= codeMaxImages {
			break
		}
		if base64.StdEncoding.DecodedLen(len(img.Data)) > codeImageBytes {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil || len(raw) == 0 || len(raw) > codeImageBytes {
			continue
		}
		if img.MediaType != "" && !strings.HasPrefix(img.MediaType, "image/") {
			continue
		}
		digest, err := h.actors.PutActorBlob(context.Background(), actorID, img.MediaType, raw)
		if err != nil {
			continue
		}
		shown = append(shown, persistedImage{
			Path:      img.Path,
			Digest:    digest,
			MediaType: img.MediaType,
		})
		parts = append(parts, protocol.ContentPart{
			Type:      "image",
			Blob:      digest,
			MediaType: img.MediaType,
			Filename:  img.Path,
		})
	}

	result := map[string]any{
		"exit":   execRes.Exit,
		"ranMs":  execRes.RanMs,
		"bytes":  execRes.Bytes,
		"lines":  execRes.Lines,
		"log":    execRes.Log,
		"images": shown,
	}
	if execRes.StoppedBy != "" {
		result["stoppedBy"] = execRes.StoppedBy
	}
	resultPayload, _ := json.Marshal(result)

	var sb strings.Builder
	fmt.Fprintf(&sb, "[%s] exit=%d ranMs=%d", taskID, execRes.Exit, execRes.RanMs)
	if execRes.StoppedBy != "" {
		fmt.Fprintf(&sb, " stoppedBy=%s", execRes.StoppedBy)
	}
	if execRes.Log != "" {
		fmt.Fprintf(&sb, " log=%s", execRes.Log)
	}
	if execRes.Tail != "" {
		sb.WriteString("\n")
		sb.WriteString(execRes.Tail)
	}
	if len(shown) > 0 {
		sb.WriteString("\nImages:")
		for _, img := range shown {
			fmt.Fprintf(&sb, "\n- %s (%s, blob=%s)", img.Path, img.MediaType, img.Digest)
		}
	}
	summary := sb.String()
	if len(parts) > 0 {
		parts = append([]protocol.ContentPart{{Type: "text", Text: summary}}, parts...)
	}
	return bgTaskOutcome{
		status:     protocol.TaskDone,
		resultJSON: resultPayload,
		logs:       execRes.Tail,
		text:       summary,
		parts:      parts,
	}
}

func (h *Harness) unsealActorEnv(ctx context.Context, actorID string) map[string]string {
	recs, err := h.store.ListActorEnv(ctx, actorID)
	if err != nil || len(recs) == 0 {
		return nil
	}
	env := make(map[string]string, len(recs))
	for _, r := range recs {
		raw, err := h.sealer.Open(r.SealedValue)
		if err == nil {
			env[r.Name] = string(raw)
		}
	}
	return env
}

func (h *Harness) fireSchedule(ctx context.Context, task TaskRecord, now time.Time) {
	var spec scheduleSpec
	if err := json.Unmarshal(task.SpecJSON, &spec); err != nil {
		task.Status = protocol.TaskFailed
		task.Error = err.Error()
		task.NextRunAt = nil
		task.UpdatedAt = now.UnixMilli()
		_ = h.store.UpdateTask(ctx, task)
		return
	}

	task.Runs++
	isCron := spec.Cron != nil

	advanceNext := func() bool {
		if isCron && (task.MaxRuns == 0 || task.Runs < task.MaxRuns) {
			next, err := NextCronRun(spec.Cron.Expression, spec.Cron.TZ, now)
			if err == nil {
				ms := next.UnixMilli()
				task.NextRunAt = &ms
				task.Status = protocol.TaskRunning
				return true
			}
		}
		task.NextRunAt = nil
		task.Status = protocol.TaskDone
		return false
	}

	// Helper to persist schedule updates only if the schedule wasn't stopped concurrently while firing.
	updateIfRunning := func(updated TaskRecord) bool {
		if cur, err := h.store.GetTask(context.Background(), task.ActorID, task.ID); err == nil && cur.Status != protocol.TaskRunning {
			return false
		}
		_ = h.store.UpdateTask(ctx, updated)
		return true
	}

	// Case 1: note schedule -> always wakes actor (unless actor is archived/deleted).
	if spec.Note != "" {
		actor, err := h.store.GetActor(ctx, task.ActorID)
		if err != nil || actor.Status == protocol.ActorArchived {
			task.Status = protocol.TaskStopped
			task.NextRunAt = nil
			task.UpdatedAt = now.UnixMilli()
			_ = h.store.UpdateTask(ctx, task)
			return
		}
		stillActive := advanceNext()
		task.UpdatedAt = now.UnixMilli()
		if !updateIfRunning(task) {
			return
		}
		msg := fmt.Sprintf("Schedule %s: %s", task.ID, spec.Note)
		if stillActive {
			msg += fmt.Sprintf(" (%s · run %d · still active; call stop({ id: %q }) to cancel)", task.ID, task.Runs, task.ID)
		}
		_ = h.enqueueNotice(ctx, task.ActorID, "", msg)
		h.Wake(task.ActorID)
		return
	}

	// Register a cancellable handle in h.bgTasks while a code/bash schedule runs so stop/Abort
	// cancels the in-flight execution and prevents resurrecting a stopped schedule on completion.
	runCtx, runCancel := context.WithCancel(ctx)
	handle := &bgTaskHandle{cancel: runCancel, done: make(chan struct{})}
	schedKey := bgTaskKey(task.ActorID, task.ID)
	h.bgMu.Lock()
	h.bgTasks[schedKey] = handle
	h.bgMu.Unlock()
	defer func() {
		runCancel()
		h.bgMu.Lock()
		if h.bgTasks[schedKey] == handle {
			delete(h.bgTasks, schedKey)
		}
		h.bgMu.Unlock()
		close(handle.done)
	}()

	// Case 2: code schedule -> run code, apply wake/quiet/3-error ceiling rules ([HAR-010]).
	if spec.Code != "" {
		actor, agent, err := h.actors.loadActorAndAgent(runCtx, task.ActorID)
		if err != nil || actor.Status == protocol.ActorArchived {
			task.Status = protocol.TaskStopped
			task.NextRunAt = nil
			task.UpdatedAt = now.UnixMilli()
			_ = h.store.UpdateTask(ctx, task)
			return
		}
		dep, err := h.store.GetDeployment(runCtx, agent.ID, actor.DeploymentID)
		if err != nil {
			task.ConsecutiveErrors++
			task.Error = err.Error()
			task.UpdatedAt = now.UnixMilli()
			if !isCron || task.ConsecutiveErrors >= 3 {
				task.Status = protocol.TaskFailed
				task.NextRunAt = nil
			} else {
				advanceNext()
			}
			updateIfRunning(task)
			return
		}
		bundle, err := h.actors.loadDeploymentCode(runCtx, dep)
		if err != nil {
			task.ConsecutiveErrors++
			task.Error = err.Error()
			task.UpdatedAt = now.UnixMilli()
			if !isCron || task.ConsecutiveErrors >= 3 {
				task.Status = protocol.TaskFailed
				task.NextRunAt = nil
			} else {
				advanceNext()
			}
			updateIfRunning(task)
			return
		}
		// One run of a scheduled script is journaled as "<task>/r<run>": a run cut off by a restart
		// is still due, and is replayed when it fires again ([HAR-026]).
		key := fmt.Sprintf("%s/r%d", task.ID, task.Runs)
		e := h.runCodeScript(runCtx, codeScriptJob{
			actor: actor, agent: agent, dep: dep, bundle: bundle,
			key: key, script: spec.Code, timeout: codeDefaultTimeout,
		})
		if e.lost || handle.stopped.Load() {
			return
		}
		defer func() { _ = h.store.DeleteCodeScript(context.Background(), actor.ID, key) }()
		value, logs := e.kept()
		task.Logs = logs
		task.UpdatedAt = now.UnixMilli()

		if !e.end.OK || e.diverged != "" {
			msg := strings.Join(append(e.failure(), e.notes...), "\n")
			if e.diverged != "" {
				msg = "the script could not be continued after the engine restarted: " + e.diverged
			}
			task.ConsecutiveErrors++
			task.Error = msg
			if !isCron || task.ConsecutiveErrors >= 3 {
				task.Status = protocol.TaskFailed
				task.NextRunAt = nil
				if !updateIfRunning(task) {
					return
				}
				_ = h.enqueueNotice(ctx, task.ActorID, "", fmt.Sprintf("Schedule %s failed after %d error(s): %s", task.ID, task.ConsecutiveErrors, msg))
				h.Wake(task.ActorID)
				return
			}
			// Cron tolerates < 3 consecutive errors silently and retries next tick.
			advanceNext()
			updateIfRunning(task)
			return
		}
		res := struct {
			Value   json.RawMessage
			HasVal  bool
			IsFalsy bool
		}{Value: value, HasVal: value != nil, IsFalsy: value == nil || string(value) == "null" || string(value) == "false"}

		// Successful run resets consecutive error counter.
		task.ConsecutiveErrors = 0
		task.Error = ""
		task.ResultJSON = res.Value
		stillActive := advanceNext()
		if !updateIfRunning(task) {
			return
		}

		if !res.IsFalsy && res.HasVal {
			msg := fmt.Sprintf("Schedule %s triggered: %s", task.ID, string(res.Value))
			if stillActive {
				msg += fmt.Sprintf(" (run %d; still active — call stop({ id: %q }) to cancel)", task.Runs, task.ID)
			}
			_ = h.enqueueNotice(ctx, task.ActorID, "", msg)
			h.Wake(task.ActorID)
			return
		}

		// Stayed quiet — if cron hit maxRuns without triggering, notify once!
		if isCron && !stillActive && task.MaxRuns > 0 {
			_ = h.enqueueNotice(ctx, task.ActorID, "", fmt.Sprintf("Schedule %s finished (%d/%d runs) without triggering.", task.ID, task.Runs, task.MaxRuns))
			h.Wake(task.ActorID)
		}
		return
	}

	// Case 3: bash schedule -> run on actor's machine, apply wake/quiet/3-error ceiling rules ([HAR-016]).
	if spec.Bash != "" {
		actor, agent, err := h.actors.loadActorAndAgent(runCtx, task.ActorID)
		if err != nil || actor.Status == protocol.ActorArchived || actor.MachineID == nil || *actor.MachineID == "" || h.machines == nil {
			task.Status = protocol.TaskStopped
			task.NextRunAt = nil
			task.UpdatedAt = now.UnixMilli()
			_ = h.store.UpdateTask(ctx, task)
			return
		}
		var hasTools bool
		if agent != nil {
			if dep, err := h.store.GetDeployment(runCtx, agent.ID, actor.DeploymentID); err == nil {
				hasTools = hasProgrammaticTools(dep.Definition)
			}
		}
		env := h.unsealActorEnv(runCtx, actor.ID)
		cmdID := fmt.Sprintf("%s-r%d", task.ID, task.Runs)
		execRes, execErr := h.machines.ExecOnMachine(runCtx, *actor.MachineID, machines.MachineExecRequest{
			CmdID:     cmdID,
			Command:   spec.Bash,
			Cwd:       derefStr(actor.MachineCwd),
			Env:       env,
			ActorID:   actor.ID,
			HasTools:  hasTools,
			TimeoutMs: 60_000,
			// Whether it wakes the actor is whether it printed anything on its stdout.
			WantStdout: true,
		})
		if handle.stopped.Load() || (h.isClosing() && runCtx.Err() != nil) {
			return
		}
		task.Logs = execRes.Tail
		task.UpdatedAt = now.UnixMilli()

		if execErr != nil || execRes.Exit != 0 {
			errMsg := ""
			if execErr != nil {
				errMsg = execErr.Error()
			} else {
				errMsg = fmt.Sprintf("exit status %d", execRes.Exit)
				if execRes.Status == protocol.CommandStopped {
					errMsg = fmt.Sprintf("stopped by %s", execRes.StoppedBy)
				}
				if t := strings.TrimSpace(execRes.Tail); t != "" {
					errMsg += ": " + t
				}
			}
			task.ConsecutiveErrors++
			task.Error = errMsg
			if !isCron || task.ConsecutiveErrors >= 3 {
				task.Status = protocol.TaskFailed
				task.NextRunAt = nil
				if !updateIfRunning(task) {
					return
				}
				_ = h.enqueueNotice(ctx, task.ActorID, "", fmt.Sprintf("Schedule %s failed after %d error(s): %s", task.ID, task.ConsecutiveErrors, errMsg))
				h.Wake(task.ActorID)
				return
			}
			advanceNext()
			updateIfRunning(task)
			return
		}

		// Exit 0 resets consecutive error counter.
		task.ConsecutiveErrors = 0
		task.Error = ""
		stillActive := advanceNext()
		if !updateIfRunning(task) {
			return
		}

		stdout := strings.TrimSpace(execRes.Stdout)
		if stdout != "" {
			msg := fmt.Sprintf("Schedule %s triggered:\n%s", task.ID, stdout)
			if stillActive {
				msg += fmt.Sprintf("\n(run %d; still active — call stop({ id: %q }) to cancel)", task.Runs, task.ID)
			}
			_ = h.enqueueNotice(ctx, task.ActorID, "", msg)
			h.Wake(task.ActorID)
			return
		}

		// Exit 0 + empty stdout stays quiet; if cron reached maxRuns quietly, notify once.
		if isCron && !stillActive && task.MaxRuns > 0 {
			_ = h.enqueueNotice(ctx, task.ActorID, "", fmt.Sprintf("Schedule %s finished (%d/%d runs) without triggering.", task.ID, task.Runs, task.MaxRuns))
			h.Wake(task.ActorID)
		}
	}
}
