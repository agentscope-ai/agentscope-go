package permission

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestPlanModeEnterExitRestoresMode(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	pm, err := NewPlanMode(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := pm.Enter(); err != nil {
		t.Fatal(err)
	}
	if !pm.Active() || e.Mode() != ModeExplore {
		t.Fatalf("after enter: active=%v mode=%q", pm.Active(), e.Mode())
	}
	if target, ok := pm.RestoreTarget(); !ok || target != ModeDefault {
		t.Fatalf("restore target = (%q, %v)", target, ok)
	}
	if len(e.SnapshotContext().AskRules[ExitPlanModeToolName]) != 1 {
		t.Fatal("exit ask rule not installed")
	}
	restored, err := pm.Exit()
	if err != nil || restored != ModeDefault {
		t.Fatalf("exit = (%q, %v)", restored, err)
	}
	if pm.Active() || e.Mode() != ModeDefault {
		t.Fatalf("after exit: active=%v mode=%q", pm.Active(), e.Mode())
	}
	if len(e.SnapshotContext().AskRules[ExitPlanModeToolName]) != 0 {
		t.Fatal("exit ask rule not removed")
	}
}

func TestPlanModeEnterFromAcceptEdits(t *testing.T) {
	e := NewEngine(NewContext(ModeAcceptEdits))
	pm, _ := NewPlanMode(e)
	if err := pm.Enter(); err != nil {
		t.Fatal(err)
	}
	restored, err := pm.Exit()
	if err != nil || restored != ModeAcceptEdits {
		t.Fatalf("exit = (%q, %v), want accept_edits", restored, err)
	}
}

func TestPlanModeRejectsUnattendedAndReadOnlyModes(t *testing.T) {
	for _, mode := range []PermissionMode{ModeBypass, ModeDontAsk, ModeExplore} {
		e := NewEngine(NewContext(mode))
		pm, _ := NewPlanMode(e)
		if err := pm.Enter(); err == nil {
			t.Fatalf("enter from %q should fail", mode)
		}
		if e.Mode() != mode || pm.Active() {
			t.Fatalf("failed enter changed state: mode=%q active=%v", e.Mode(), pm.Active())
		}
	}
}

func TestPlanModeDoubleEnterAndExitWithoutEnter(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	pm, _ := NewPlanMode(e)
	if _, err := pm.Exit(); !errors.Is(err, ErrPlanModeInactive) {
		t.Fatalf("exit without enter = %v, want ErrPlanModeInactive", err)
	}
	if err := pm.Enter(); err != nil {
		t.Fatal(err)
	}
	if err := pm.Enter(); !errors.Is(err, ErrPlanModeActive) {
		t.Fatalf("double enter = %v, want ErrPlanModeActive", err)
	}
}

func TestPlanModeReadOnlyEnforcement(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	pm, _ := NewPlanMode(e)
	if err := pm.Enter(); err != nil {
		t.Fatal(err)
	}
	writer := newTool("writer")
	d, err := e.CheckPermission(writer, map[string]any{"path": "/tmp/x"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Behavior != BehaviorDeny {
		t.Fatalf("write in plan mode = %s, want deny", d.Behavior)
	}
	reader := newReadOnlyTool("reader")
	d, err = e.CheckPermission(reader, nil)
	if err != nil || d.Behavior != BehaviorAllow {
		t.Fatalf("read in plan mode = (%s, %v), want allow", d.Behavior, err)
	}
}

func TestPlanModeExitAskGateAcrossModes(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	pm, _ := NewPlanMode(e)
	if err := pm.Enter(); err != nil {
		t.Fatal(err)
	}
	exitTool := newTool(ExitPlanModeToolName)
	// An allow rule must not shortcut the exit gate in explore.
	e.AddRule(Rule{ToolName: ExitPlanModeToolName, Behavior: BehaviorAllow, Source: "host"})
	d, _ := e.CheckPermission(exitTool, nil)
	if d.Behavior != BehaviorAsk {
		t.Fatalf("exit in explore = %s, want ask (allow rule must not bypass)", d.Behavior)
	}
	// Host forces dont_ask: the ask converts to deny (fail closed).
	if _, err := e.SetMode(ModeDontAsk); err != nil {
		t.Fatal(err)
	}
	d, _ = e.CheckPermission(exitTool, nil)
	if d.Behavior != BehaviorDeny {
		t.Fatalf("exit in dont_ask = %s, want deny", d.Behavior)
	}
	// Host forces bypass: explicit ask rules are still honored.
	if _, err := e.SetMode(ModeBypass); err != nil {
		t.Fatal(err)
	}
	d, _ = e.CheckPermission(exitTool, nil)
	if d.Behavior != BehaviorAsk {
		t.Fatalf("exit in bypass = %s, want ask", d.Behavior)
	}
}

func TestPlanModeHostOverrideAbortsExit(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	pm, _ := NewPlanMode(e)
	if err := pm.Enter(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetMode(ModeBypass); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.Exit(); err == nil {
		t.Fatal("exit after host override should abort")
	}
	if pm.Active() {
		t.Fatal("controller still active after aborted exit")
	}
	if e.Mode() != ModeBypass {
		t.Fatalf("aborted exit overwrote host mode: %q", e.Mode())
	}
	if len(e.SnapshotContext().AskRules[ExitPlanModeToolName]) != 0 {
		t.Fatal("aborted exit left the ask rule behind")
	}
}

func TestNewPlanModeNilEngine(t *testing.T) {
	if _, err := NewPlanMode(nil); err == nil {
		t.Fatal("expected error for nil engine")
	}
	if _, err := NewPlanMode(&Engine{}); err == nil {
		t.Fatal("expected error for engine without context")
	}
}

func TestPlanModeConcurrentTransitions(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	pm, _ := NewPlanMode(e)
	var enters, exits atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if err := pm.Enter(); err == nil {
					enters.Add(1)
				}
				if _, err := pm.Exit(); err == nil {
					exits.Add(1)
				}
				_ = pm.Active()
				_ = e.Mode()
			}
		}()
	}
	wg.Wait()
	if enters.Load() != exits.Load() {
		t.Fatalf("unbalanced transitions: %d enters, %d exits", enters.Load(), exits.Load())
	}
	if pm.Active() {
		t.Fatal("plan mode left active after balanced transitions")
	}
	if e.Mode() != ModeDefault {
		t.Fatalf("mode not restored: %q", e.Mode())
	}
	if len(e.SnapshotContext().AskRules[ExitPlanModeToolName]) != 0 {
		t.Fatal("ask rule leaked after transitions")
	}
}
