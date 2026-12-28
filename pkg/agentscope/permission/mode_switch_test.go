package permission

import (
	"sync"
	"testing"
)

func TestSetModeSwapsAndReturnsPrevious(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	prev, err := e.SetMode(ModeExplore)
	if err != nil || prev != ModeDefault {
		t.Fatalf("SetMode = (%q, %v), want (default, nil)", prev, err)
	}
	if got := e.Mode(); got != ModeExplore {
		t.Fatalf("Mode = %q, want explore", got)
	}
	if snap := e.SnapshotContext(); snap.Mode != ModeExplore {
		t.Fatalf("snapshot mode = %q, want explore", snap.Mode)
	}
}

func TestSetModeRejectsUnknown(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	if _, err := e.SetMode(PermissionMode("bogus")); err == nil {
		t.Fatal("expected error for unknown mode")
	}
	if got := e.Mode(); got != ModeDefault {
		t.Fatalf("unknown mode changed engine: %q", got)
	}
}

func TestCompareAndSwapMode(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	ok, err := e.CompareAndSwapMode(ModeDefault, ModeExplore)
	if err != nil || !ok {
		t.Fatalf("matching CAS = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = e.CompareAndSwapMode(ModeDefault, ModeBypass)
	if err != nil || ok {
		t.Fatalf("mismatched CAS = (%v, %v), want (false, nil)", ok, err)
	}
	if got := e.Mode(); got != ModeExplore {
		t.Fatalf("mismatched CAS changed mode: %q", got)
	}
	if _, err := e.CompareAndSwapMode(ModeExplore, PermissionMode("bogus")); err == nil {
		t.Fatal("expected error for unknown next mode")
	}
}

func TestRemoveRulesBySource(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	e.AddRule(Rule{ToolName: "x", Behavior: BehaviorAllow, Source: "host"})
	e.AddRule(Rule{ToolName: "x", Behavior: BehaviorAsk, Source: "plan_mode"})
	e.AddRule(Rule{ToolName: "x", Behavior: BehaviorDeny, Source: "plan_mode"})
	e.AddRule(Rule{ToolName: "x", Behavior: BehaviorAsk, Source: "plan_mode"})
	e.AddRule(Rule{ToolName: "y", Behavior: BehaviorAsk, Source: "plan_mode"})

	if n := e.RemoveRulesBySource("x", "plan_mode"); n != 3 {
		t.Fatalf("removed %d, want 3", n)
	}
	snap := e.SnapshotContext()
	if len(snap.AllowRules["x"]) != 1 || snap.AllowRules["x"][0].Source != "host" {
		t.Fatal("host allow rule was disturbed")
	}
	if _, ok := snap.AskRules["x"]; ok {
		t.Fatal("plan ask rules remain")
	}
	if _, ok := snap.DenyRules["x"]; ok {
		t.Fatal("plan deny rules remain")
	}
	if len(snap.AskRules["y"]) != 1 {
		t.Fatal("other tool's rule was disturbed")
	}
	if n := e.RemoveRulesBySource("absent", "plan_mode"); n != 0 {
		t.Fatalf("absent removal = %d, want 0", n)
	}
}

func TestModeSwitchConcurrentChecks(t *testing.T) {
	e := NewEngine(NewContext(ModeDefault))
	tool := newReadOnlyTool("reader")
	modes := []PermissionMode{ModeDefault, ModeExplore, ModeAcceptEdits, ModeDontAsk}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if _, err := e.CheckPermission(tool, nil); err != nil {
					t.Errorf("concurrent check: %v", err)
					return
				}
				_ = e.Mode()
				_ = e.SnapshotContext()
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if _, err := e.SetMode(modes[(idx+j)%len(modes)]); err != nil {
					t.Errorf("concurrent set: %v", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}
