package machines

// A machine's commands and files: run from outside (specs/machines/api.md), and by actors.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func (s *MachineService) RunDirectCommand(ctx context.Context, p protocol.Principal, idOrName string, req protocol.RunMachineCommandRequest) (protocol.MachineCommand, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineCommand{}, fmt.Errorf("%w: requires machines:run permission", kit.ErrForbidden)
	}
	if strings.TrimSpace(req.Command) == "" {
		return protocol.MachineCommand{}, fmt.Errorf("%w: command is required", kit.ErrInvalidRequest)
	}
	cwd := req.Cwd
	if cwd == "" {
		cwd = "~"
	}
	if !strings.HasPrefix(cwd, "/") && cwd != "~" && !strings.HasPrefix(cwd, "~/") {
		return protocol.MachineCommand{}, fmt.Errorf("%w: cwd is a path that starts with / or ~", kit.ErrInvalidRequest)
	}
	if req.Timeout < 0 {
		return protocol.MachineCommand{}, fmt.Errorf("%w: timeout is a number of seconds", kit.ErrInvalidRequest)
	}
	wait := protocol.CommandWaitDefault
	if req.Wait != nil {
		wait = *req.Wait
	}
	if wait < 0 || wait > protocol.CommandWaitMax {
		return protocol.MachineCommand{}, fmt.Errorf("%w: wait is from 0 to %d seconds", kit.ErrInvalidRequest, protocol.CommandWaitMax)
	}
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommand{}, err
	}

	cmdID, err := s.store.NextMachineCommandID(ctx, rec.ID)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	cmdRec := MachineCommandRecord{
		ID:        cmdID,
		MachineID: rec.ID,
		Command:   req.Command,
		Cwd:       cwd,
		Timeout:   req.Timeout,
		// Until its machine has said that it has it.
		Status:    "starting",
		StartedAt: s.now().UnixMilli(),
	}
	if err := s.store.CreateMachineCommand(ctx, cmdRec); err != nil {
		return protocol.MachineCommand{}, err
	}
	// It goes on, and its ending is stored, whether or not this call is still waiting for it.
	s.waitDirect(rec.ID, cmdID, func(ctx context.Context) (MachineExecResult, error) {
		return s.ExecOnMachine(ctx, rec.ID, MachineExecRequest{
			CmdID:     cmdID,
			Command:   req.Command,
			Cwd:       cwd,
			TimeoutMs: int64(req.Timeout) * 1000,
			OnStarted: func(log string) { s.directStarted(rec.ID, cmdID, log) },
		})
	})
	return s.waitedDirect(ctx, rec.ID, cmdID, cmdRec, time.Duration(wait)*time.Second)
}

// directStarted marks a direct command its machine has said it has: running, with its log.
func (s *MachineService) directStarted(machineID, cmdID, log string) {
	s.changing.Lock()
	defer s.changing.Unlock()
	cmd, err := s.store.GetMachineCommand(context.Background(), machineID, cmdID)
	if err != nil || cmd.Status != "starting" {
		return
	}
	cmd.Status = "running"
	cmd.Log = log
	_ = s.store.UpdateMachineCommand(context.Background(), *cmd)
}

// waitedDirect is a direct command once it has ended, or as it stands after wait, or when the
// caller goes. One that has not ended is given with the end of what it has written so far.
func (s *MachineService) waitedDirect(ctx context.Context, machineID, cmdID string, given MachineCommandRecord, wait time.Duration) (protocol.MachineCommand, error) {
	s.directMu.Lock()
	done := s.direct[machineID+"/"+cmdID]
	s.directMu.Unlock()
	if done != nil && wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	cmd, err := s.directCommand(machineID, cmdID, given)
	if err != nil || (cmd.Status != "starting" && cmd.Status != "running") {
		return cmd, err
	}
	// The end of its output is kept once it ends: until then, it is read from its log.
	if cmd.Log != "" && s.transport != nil {
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, size, err := s.transport.ReadFile(readCtx, machineID, cmd.Log, 0, 1); err == nil {
			from := max(0, size-protocol.RunningOutputBytes)
			if data, _, err := s.transport.ReadFile(readCtx, machineID, cmd.Log, from, protocol.RunningOutputBytes); err == nil {
				output := strings.ToValidUTF8(string(data), "\uFFFD")
				cmd.Output = &output
			}
		}
	}
	return cmd, nil
}

// directCommand is a direct command as it is stored, or as it was given when it cannot be read.
func (s *MachineService) directCommand(machineID, cmdID string, given MachineCommandRecord) (protocol.MachineCommand, error) {
	if stored, err := s.store.GetMachineCommand(context.Background(), machineID, cmdID); err == nil {
		return toMachineCommandDTO(*stored), nil
	}
	return toMachineCommandDTO(given), nil
}

// waitDirect waits, in the background, for a direct command's ending, and stores it. What it
// gives is closed once it is stored.
func (s *MachineService) waitDirect(machineID, cmdID string, wait func(ctx context.Context) (MachineExecResult, error)) <-chan struct{} {
	key := machineID + "/" + cmdID
	s.directMu.Lock()
	if done, ok := s.direct[key]; ok {
		s.directMu.Unlock()
		return done
	}
	done := make(chan struct{})
	s.direct[key] = done
	s.directMu.Unlock()
	go func() {
		defer func() {
			s.directMu.Lock()
			delete(s.direct, key)
			s.directMu.Unlock()
			close(done)
		}()
		res, err := wait(context.Background())
		ctx := context.Background()
		s.changing.Lock()
		defer s.changing.Unlock()
		cmd, gErr := s.store.GetMachineCommand(ctx, machineID, cmdID)
		if gErr != nil {
			return
		}
		endMs := s.now().UnixMilli()
		cmd.EndedAt = &endMs
		switch {
		case errors.Is(err, kit.ErrCommandLost):
			cmd.Status = protocol.CommandLost
			cmd.Error = err.Error()
		case err != nil:
			cmd.Status = "failed"
			cmd.Error = err.Error()
		default:
			exit := res.Exit
			cmd.Status = res.Status
			if cmd.Status == "" {
				cmd.Status = protocol.CommandExited
			}
			cmd.StoppedBy = res.StoppedBy
			cmd.Exit = &exit
			cmd.RanMs = res.RanMs
			cmd.Bytes = res.Bytes
			cmd.Lines = res.Lines
			cmd.Tail = res.Tail
			cmd.Log = res.Log
			cmd.Images = res.Images
		}
		_ = s.store.UpdateMachineCommand(ctx, *cmd)
	}()
	return done
}

// ResumeCommands waits again for the direct commands that had not ended when the engine
// stopped: their machines say on their next connection how each ended, or that it is lost
// (machines/daemon.md). Called before daemons can connect.
func (s *MachineService) ResumeCommands(ctx context.Context) error {
	if s.transport == nil {
		return nil
	}
	machines, err := s.store.ListMachines(ctx, "", "", "")
	if err != nil {
		return err
	}
	for _, m := range machines {
		cmds, err := s.store.ListMachineCommands(ctx, m.ID, 1000)
		if err != nil {
			return err
		}
		for _, c := range cmds {
			if c.Status != "running" && c.Status != "starting" {
				continue
			}
			machineID, cmdID := m.ID, c.ID
			s.waitDirect(machineID, cmdID, func(ctx context.Context) (MachineExecResult, error) {
				return s.AwaitOnMachine(ctx, machineID, protocol.DaemonOwnActor, cmdID)
			})
		}
	}
	return nil
}

func (s *MachineService) ListDirectCommands(ctx context.Context, p protocol.Principal, idOrName string, limit int) (protocol.MachineCommandListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineCommandListResponse{}, fmt.Errorf("%w: requires machines:run permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommandListResponse{}, err
	}
	limit = kit.ClampLimit(limit)
	recs, err := s.store.ListMachineCommands(ctx, rec.ID, limit)
	if err != nil {
		return protocol.MachineCommandListResponse{}, err
	}
	items := make([]protocol.MachineCommand, 0, len(recs))
	for _, r := range recs {
		items = append(items, toMachineCommandDTO(r))
	}
	return protocol.MachineCommandListResponse{Items: items}, nil
}

// GetDirectCommand is a direct command, once it has ended or as it stands after wait.
func (s *MachineService) GetDirectCommand(ctx context.Context, p protocol.Principal, idOrName, cmdID string, wait int) (protocol.MachineCommand, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineCommand{}, fmt.Errorf("%w: requires machines:run permission", kit.ErrForbidden)
	}
	if wait < 0 || wait > protocol.CommandWaitMax {
		return protocol.MachineCommand{}, fmt.Errorf("%w: wait is from 0 to %d seconds", kit.ErrInvalidRequest, protocol.CommandWaitMax)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	cmd, err := s.store.GetMachineCommand(ctx, rec.ID, cmdID)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	return s.waitedDirect(ctx, rec.ID, cmdID, *cmd, time.Duration(wait)*time.Second)
}

// StopDirectCommand asks a direct command to stop, and gives it once it has ended, or as it
// stands after CommandStopWait. A machine that is not connected is asked when it connects.
func (s *MachineService) StopDirectCommand(ctx context.Context, p protocol.Principal, idOrName, cmdID string) (protocol.MachineCommand, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineCommand{}, fmt.Errorf("%w: requires machines:run permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	cmd, err := s.store.GetMachineCommand(ctx, rec.ID, cmdID)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	if cmd.Status != "running" && cmd.Status != "starting" {
		return toMachineCommandDTO(*cmd), nil
	}
	// The asking is kept, and sent again when the machine connects: its ending arrives as
	// every ending does.
	wait := time.Duration(protocol.CommandStopWait) * time.Second
	if s.transport == nil || s.transport.StopCommand(ctx, rec.ID, protocol.DaemonOwnActor, cmdID) != nil {
		// A machine that is not connected ends nothing until it is: the command still runs.
		wait = 0
	}
	return s.waitedDirect(ctx, rec.ID, cmdID, *cmd, wait)
}

func (s *MachineService) ReadMachineFile(ctx context.Context, p protocol.Principal, idOrName, path string, from, max int64) ([]byte, int64, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return nil, 0, fmt.Errorf("%w: requires machines:run permission", kit.ErrForbidden)
	}
	return s.ReadFileInternal(ctx, idOrName, path, from, max)
}

func (s *MachineService) WriteMachineFile(ctx context.Context, p protocol.Principal, idOrName, path string, from int64, data []byte) (protocol.MachineFileWriteResponse, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineFileWriteResponse{}, fmt.Errorf("%w: requires machines:run permission", kit.ErrForbidden)
	}
	size, err := s.WriteFileInternal(ctx, idOrName, path, from, data)
	if err != nil {
		return protocol.MachineFileWriteResponse{}, err
	}
	return protocol.MachineFileWriteResponse{Path: path, Size: size}, nil
}

// --- Engine-Internal Machine Ops (used by Harness bash + workerd ctx.machine.read/write) ---

func (s *MachineService) ExecOnMachine(ctx context.Context, idOrName string, req MachineExecRequest) (MachineExecResult, error) {
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return MachineExecResult{}, err
	}
	// Counted while it runs: a sandbox's idle time is put off until it ends (machines/engine.md).
	s.commandStarted(rec.ID)
	defer s.commandEnded(rec.ID)
	s.touchMachineActivity(ctx, rec.ID)
	res, err := s.transport.RunCommand(ctx, rec.ID, req)
	s.touchMachineActivity(ctx, rec.ID)
	return res, err
}

// AwaitOnMachine waits for the ending of a command asked for before, as by an engine that
// restarted since (machines/daemon.md).
func (s *MachineService) AwaitOnMachine(ctx context.Context, machineID, actorID, cmdID string) (MachineExecResult, error) {
	if s.transport == nil {
		return MachineExecResult{}, fmt.Errorf("%w: machine runtime unavailable", kit.ErrUnavailable)
	}
	s.commandStarted(machineID)
	defer s.commandEnded(machineID)
	return s.transport.AwaitCommand(ctx, machineID, actorID, cmdID)
}

// StopCommandInternal asks for an actor's command to be stopped: the asking is kept until its
// machine connects.
func (s *MachineService) StopCommandInternal(ctx context.Context, idOrName, actorID, cmdID string) {
	if s.transport == nil {
		return
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return
	}
	_ = s.transport.StopCommand(ctx, rec.ID, actorID, cmdID)
}

func (s *MachineService) ReadFileInternal(ctx context.Context, idOrName, path string, from, max int64) ([]byte, int64, error) {
	if strings.TrimSpace(path) == "" {
		return nil, 0, fmt.Errorf("%w: path is required", kit.ErrInvalidRequest)
	}
	if max <= 0 || max > maxFileChunkBytes {
		max = maxFileChunkBytes
	}
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return nil, 0, err
	}
	s.commandStarted(rec.ID)
	defer s.commandEnded(rec.ID)
	s.touchMachineActivity(ctx, rec.ID)
	return s.transport.ReadFile(ctx, rec.ID, path, from, max)
}

func (s *MachineService) WriteFileInternal(ctx context.Context, idOrName, path string, from int64, data []byte) (int64, error) {
	if strings.TrimSpace(path) == "" {
		return 0, fmt.Errorf("%w: path is required", kit.ErrInvalidRequest)
	}
	if len(data) > maxFileChunkBytes {
		return 0, fmt.Errorf("%w: file chunk exceeds 8 MiB limit", kit.ErrTooLarge)
	}
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return 0, err
	}
	s.commandStarted(rec.ID)
	defer s.commandEnded(rec.ID)
	s.touchMachineActivity(ctx, rec.ID)
	return s.transport.WriteFile(ctx, rec.ID, path, from, data)
}
