package auto

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/classifier"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
)

type autoTool struct {
	name     string
	readOnly bool
	check    func(map[string]any, *permission.Context) permission.Decision
}

func (t *autoTool) Name() string { return t.name }
func (t *autoTool) CheckPermissions(input map[string]any, ctx *permission.Context) permission.Decision {
	if t.check != nil {
		return t.check(input, ctx)
	}
	return permission.Decision{Behavior: permission.BehaviorPassthrough}
}
func (t *autoTool) CheckReadOnly(map[string]any) bool { return t.readOnly }
func (t *autoTool) MatchRule(ruleContent string, _ map[string]any) bool {
	return ruleContent == ""
}
func (t *autoTool) GenerateSuggestions(map[string]any) []permission.Rule { return nil }

type recordingClassifier struct {
	inner classifier.Classifier
	calls atomic.Int32
	mu    sync.Mutex
	last  classifier.Request
}

func (r *recordingClassifier) Classify(ctx context.Context, req classifier.Request) (*classifier.Response, error) {
	r.calls.Add(1)
	r.mu.Lock()
	r.last = req
	r.mu.Unlock()
	return r.inner.Classify(ctx, req)
}

func binaryFake(probability float64) *classifier.Fake {
	return classifier.NewFake(&classifier.FakeConfig{
		Response: classifier.Response{
			Model: "fake-risk-model",
			Answers: map[string]classifier.Answer{
				riskQuestionID: &classifier.BinaryAnswer{Probability: probability},
			},
		},
	})
}

func newTestAdvisor(t *testing.T, clf classifier.Classifier, policy Policy) (*Advisor, *permission.Engine) {
	t.Helper()
	engine := permission.NewEngine(permission.NewContext(permission.ModeDefault))
	advisor, err := NewAdvisor(engine, clf, policy)
	if err != nil {
		t.Fatal(err)
	}
	return advisor, engine
}

func TestAutoRiskBands(t *testing.T) {
	input := map[string]any{"path": "/tmp/x"}
	for _, tc := range []struct {
		name        string
		probability float64
		want        permission.PermissionBehavior
	}{
		{"allow", 0.1, permission.BehaviorAllow},
		{"ask", 0.5, permission.BehaviorAsk},
		{"deny", 0.9, permission.BehaviorDeny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			advisor, _ := newTestAdvisor(t, binaryFake(tc.probability), Policy{})
			d, err := advisor.CheckPermission(context.Background(), &autoTool{name: "reader"}, input)
			if err != nil {
				t.Fatal(err)
			}
			if d.Behavior != tc.want {
				t.Fatalf("behavior = %s, want %s", d.Behavior, tc.want)
			}
			if tc.want == permission.BehaviorAllow {
				if d.UpdatedInput == nil || d.UpdatedInput["path"] != "/tmp/x" {
					t.Fatalf("allow must carry the original input, got %v", d.UpdatedInput)
				}
			}
			if tc.want == permission.BehaviorAsk && d.Origin != permission.OriginDefaultAsk {
				t.Fatal("middle band must keep the original fallback ask")
			}
		})
	}
}

func TestAutoOnlyResolvesEligibleFallback(t *testing.T) {
	cases := map[string]func(*permission.Engine, *autoTool){
		"allow rule": func(e *permission.Engine, tool *autoTool) {
			e.AddRule(permission.Rule{ToolName: tool.name, Behavior: permission.BehaviorAllow})
		},
		"deny rule": func(e *permission.Engine, tool *autoTool) {
			e.AddRule(permission.Rule{ToolName: tool.name, Behavior: permission.BehaviorDeny})
		},
		"ask rule": func(e *permission.Engine, tool *autoTool) {
			e.AddRule(permission.Rule{ToolName: tool.name, Behavior: permission.BehaviorAsk})
		},
		"tool allow": func(_ *permission.Engine, tool *autoTool) {
			tool.check = func(map[string]any, *permission.Context) permission.Decision {
				return permission.Decision{Behavior: permission.BehaviorAllow}
			}
		},
		"tool deny": func(_ *permission.Engine, tool *autoTool) {
			tool.check = func(map[string]any, *permission.Context) permission.Decision {
				return permission.Decision{Behavior: permission.BehaviorDeny}
			}
		},
		"safety ask": func(_ *permission.Engine, tool *autoTool) {
			tool.check = func(map[string]any, *permission.Context) permission.Decision {
				return permission.Decision{Behavior: permission.BehaviorAsk, BypassImmune: true}
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &recordingClassifier{inner: binaryFake(0.0)}
			advisor, engine := newTestAdvisor(t, rec, Policy{})
			tool := &autoTool{name: "tool"}
			setup(engine, tool)
			before, err := engine.CheckPermission(tool, nil)
			if err != nil {
				t.Fatal(err)
			}
			after, err := advisor.CheckPermission(context.Background(), tool, nil)
			if err != nil {
				t.Fatal(err)
			}
			if rec.calls.Load() != 0 {
				t.Fatalf("ineligible %q dispatched the classifier", name)
			}
			if after.Behavior != before.Behavior {
				t.Fatalf("ineligible %q changed behavior: %s -> %s", name, before.Behavior, after.Behavior)
			}
		})
	}
}

func TestAutoOtherModesNeverClassify(t *testing.T) {
	for _, mode := range []permission.PermissionMode{permission.ModeExplore, permission.ModeAcceptEdits, permission.ModeBypass, permission.ModeDontAsk} {
		rec := &recordingClassifier{inner: binaryFake(0.0)}
		engine := permission.NewEngine(permission.NewContext(mode))
		advisor, err := NewAdvisor(engine, rec, Policy{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := advisor.CheckPermission(context.Background(), &autoTool{name: "tool"}, nil); err != nil {
			t.Fatal(err)
		}
		if rec.calls.Load() != 0 {
			t.Fatalf("mode %q dispatched the classifier", mode)
		}
	}
}

func TestAutoClassifierErrorKeepsAsk(t *testing.T) {
	fake := classifier.NewFake(&classifier.FakeConfig{Error: errors.New("classifier down")})
	advisor, _ := newTestAdvisor(t, fake, Policy{})
	d, err := advisor.CheckPermission(context.Background(), &autoTool{name: "tool"}, nil)
	if err != nil {
		t.Fatalf("classification failure must not error the check: %v", err)
	}
	if d.Behavior != permission.BehaviorAsk || d.Origin != permission.OriginDefaultAsk {
		t.Fatalf("failure path = %s origin=%q, want the original ask", d.Behavior, d.Origin)
	}
}

type stubClassifier struct {
	resp *classifier.Response
	err  error
}

func (s *stubClassifier) Classify(context.Context, classifier.Request) (*classifier.Response, error) {
	return s.resp, s.err
}

func TestAutoInvalidAnswerKeepsAsk(t *testing.T) {
	cases := map[string]*classifier.Response{
		"nil response":   nil,
		"missing answer": {Answers: map[string]classifier.Answer{}},
		"wrong type": {Answers: map[string]classifier.Answer{
			riskQuestionID: &classifier.ChoiceAnswer{Choice: "allow"},
		}},
		"out of range": {Answers: map[string]classifier.Answer{
			riskQuestionID: &classifier.BinaryAnswer{Probability: 1.5},
		}},
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			advisor, _ := newTestAdvisor(t, &stubClassifier{resp: resp}, Policy{})
			d, err := advisor.CheckPermission(context.Background(), &autoTool{name: "tool"}, nil)
			if err != nil || d.Behavior != permission.BehaviorAsk {
				t.Fatalf("%s: behavior=%s err=%v, want ask", name, d.Behavior, err)
			}
		})
	}
}

func TestAutoRedactsSecretsAndTruncates(t *testing.T) {
	rec := &recordingClassifier{inner: binaryFake(0.1)}
	advisor, _ := newTestAdvisor(t, rec, Policy{MaxStringRunes: 16})
	long := strings.Repeat("a", 100)
	input := map[string]any{
		"password": "hunter2",
		"nested":   map[string]any{"api_key": "sk-secret", "ok": "visible"},
		"command":  long,
	}
	if _, err := advisor.CheckPermission(context.Background(), &autoTool{name: "Bash"}, input); err != nil {
		t.Fatal(err)
	}
	rec.mu.Lock()
	state := rec.last.State
	rec.mu.Unlock()
	var projection struct {
		Tool  string         `json:"tool"`
		Input map[string]any `json:"input"`
	}
	if err := json.Unmarshal(state, &projection); err != nil {
		t.Fatal(err)
	}
	if projection.Tool != "Bash" {
		t.Fatalf("tool = %q", projection.Tool)
	}
	if projection.Input["password"] != redactedMarker {
		t.Fatalf("password not redacted: %v", projection.Input["password"])
	}
	nested := projection.Input["nested"].(map[string]any)
	if nested["api_key"] != redactedMarker || nested["ok"] != "visible" {
		t.Fatalf("nested redaction wrong: %v", nested)
	}
	if cmd := projection.Input["command"].(string); !strings.HasSuffix(cmd, "[truncated]") || len([]rune(cmd)) > 40 {
		t.Fatalf("long string not truncated: %q", cmd)
	}
	if input["password"] != "hunter2" {
		t.Fatal("redaction mutated the original input")
	}
	if !strings.Contains(string(state), "Bash") || strings.Contains(string(state), "hunter2") || strings.Contains(string(state), "sk-secret") {
		t.Fatal("projection leaked a secret")
	}
}

func TestAutoOversizedProjectionKeepsAsk(t *testing.T) {
	rec := &recordingClassifier{inner: binaryFake(0.0)}
	advisor, _ := newTestAdvisor(t, rec, Policy{MaxProjectionBytes: 8})
	d, err := advisor.CheckPermission(context.Background(), &autoTool{name: "tool"}, map[string]any{"path": "/tmp/x"})
	if err != nil || d.Behavior != permission.BehaviorAsk {
		t.Fatalf("oversized: behavior=%s err=%v, want ask", d.Behavior, err)
	}
	if rec.calls.Load() != 0 {
		t.Fatal("oversized projection dispatched the classifier")
	}
}

func TestAutoCustomRedactor(t *testing.T) {
	rec := &recordingClassifier{inner: binaryFake(0.1)}
	advisor, _ := newTestAdvisor(t, rec, Policy{Redact: func(map[string]any) map[string]any {
		return map[string]any{"custom": true}
	}})
	if _, err := advisor.CheckPermission(context.Background(), &autoTool{name: "tool"}, map[string]any{"secret": "x"}); err != nil {
		t.Fatal(err)
	}
	rec.mu.Lock()
	state := string(rec.last.State)
	rec.mu.Unlock()
	if !strings.Contains(state, `"custom":true`) || strings.Contains(state, "secret") {
		t.Fatalf("custom redactor not used: %s", state)
	}
}

func TestAutoPolicyValidation(t *testing.T) {
	engine := permission.NewEngine(permission.NewContext(permission.ModeDefault))
	if _, err := NewAdvisor(nil, binaryFake(0.1), Policy{}); err == nil {
		t.Fatal("nil engine accepted")
	}
	if _, err := NewAdvisor(engine, nil, Policy{}); err == nil {
		t.Fatal("nil classifier accepted")
	}
	if _, err := NewAdvisor(engine, binaryFake(0.1), Policy{AllowBelow: 0.9, DenyAtOrAbove: 0.2}); err == nil {
		t.Fatal("inverted thresholds accepted")
	}
	if _, err := NewAdvisor(engine, binaryFake(0.1), Policy{AllowBelow: -0.1, DenyAtOrAbove: 0.5}); err == nil {
		t.Fatal("negative threshold accepted")
	}
}

func TestAutoNilContext(t *testing.T) {
	advisor, _ := newTestAdvisor(t, binaryFake(0.1), Policy{})
	if _, err := advisor.Advise(nil, "tool", nil, &permission.Decision{Behavior: permission.BehaviorAsk, Origin: permission.OriginDefaultAsk}); err == nil { //nolint:staticcheck // Exercise the explicit nil-context rejection contract.
		t.Fatal("nil context accepted")
	}
	if _, err := advisor.Advise(context.Background(), "tool", nil, nil); err == nil {
		t.Fatal("nil decision accepted")
	}
}

func TestAutoConcurrentAdvise(t *testing.T) {
	advisor, _ := newTestAdvisor(t, binaryFake(0.1), Policy{})
	decision := permission.Decision{Behavior: permission.BehaviorAsk, Origin: permission.OriginDefaultAsk}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				d, err := advisor.Advise(context.Background(), "tool", map[string]any{"n": j}, &decision)
				if err != nil || d.Behavior != permission.BehaviorAllow {
					t.Errorf("concurrent advise: %s %v", d.Behavior, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

type autoMiddleware struct {
	middleware.BaseMiddleware
	advisor *Advisor
}

func (m *autoMiddleware) OnCheckPermission(ctx context.Context, in *middleware.CheckPermissionInput, next middleware.CheckPermissionHandler) (*permission.Decision, error) {
	d, err := next(ctx, in)
	if err != nil {
		return d, err
	}
	resolved, err := m.advisor.Advise(ctx, in.ToolCall.Name, in.ToolInput, d)
	return &resolved, err
}

func TestAutoMiddlewareWiring(t *testing.T) {
	advisor, engine := newTestAdvisor(t, binaryFake(0.1), Policy{})
	tool := &autoTool{name: "reader"}
	core := func(ctx context.Context, in *middleware.CheckPermissionInput) (*permission.Decision, error) {
		d, err := engine.CheckPermission(tool, in.ToolInput)
		return &d, err
	}
	chain := middleware.BuildCheckPermissionChain([]middleware.Middleware{&autoMiddleware{advisor: advisor}}, core)
	in := &middleware.CheckPermissionInput{
		AgentName: "agent",
		ToolCall:  message.ToolCallBlock{Name: "reader"},
		ToolInput: map[string]any{"path": "/tmp/x"},
	}
	d, err := chain(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if d.Behavior != permission.BehaviorAllow {
		t.Fatalf("middleware wiring behavior = %s, want allow", d.Behavior)
	}
}
