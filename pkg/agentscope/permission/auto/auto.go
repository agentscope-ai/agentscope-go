// Package auto adds an opt-in, classifier-backed permission decision path
// (auto mode): a risk classification resolves the engine's default fallback
// Ask into allow, ask or deny. It is a probabilistic convenience layer, not a
// security boundary — deny/ask rules, tool safety decisions and every other
// mode's policy are never auto-resolved, and a classifier failure always
// falls back to the human confirmation path.
//
// The package lives beside permission rather than inside it so the Stable
// permission core keeps no dependency on the Experimental classifier
// primitives. Hosts opt in by routing checks through Advisor.CheckPermission
// (direct orchestration) or by calling Advisor.Advise from an
// OnCheckPermission middleware after next.
package auto

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/classifier"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
)

// Policy configures the risk bands and the disclosure bounds. The zero value
// selects the defaults: AllowBelow 0.2, DenyAtOrAbove 0.8, MaxProjectionBytes
// 4096, MaxStringRunes 512. To never auto-allow, set AllowBelow to 0 with a
// positive DenyAtOrAbove (a fully zero Policy means defaults, not "off").
type Policy struct {
	// AllowBelow auto-allows when the assessed risk probability is strictly
	// below this threshold.
	AllowBelow float64
	// DenyAtOrAbove auto-denies when the risk probability is at or above
	// this threshold. Probabilities in [AllowBelow, DenyAtOrAbove) keep the
	// original Ask for a human.
	DenyAtOrAbove float64
	// MaxProjectionBytes bounds the serialized projection sent to the
	// classifier. A projection over the cap is never classified: the
	// original Ask stands (fail closed to the human).
	MaxProjectionBytes int
	// MaxStringRunes bounds each string value in the default redaction;
	// longer values are cut and marked so the classifier treats the hidden
	// tail as uncertain.
	MaxStringRunes int
	// Redact, when set, replaces the default redaction entirely. The host
	// owns disclosure: it must mask secrets itself. The byte cap still
	// applies to its output.
	Redact func(input map[string]any) map[string]any
}

func (p Policy) withDefaults() Policy {
	if p.AllowBelow == 0 && p.DenyAtOrAbove == 0 {
		p.AllowBelow = 0.2
		p.DenyAtOrAbove = 0.8
	}
	if p.MaxProjectionBytes <= 0 {
		p.MaxProjectionBytes = 4096
	}
	if p.MaxStringRunes <= 0 {
		p.MaxStringRunes = 512
	}
	return p
}

// Advisor resolves eligible engine decisions with a risk classifier. It holds
// no per-call state and is safe for concurrent use when the engine and
// classifier are (both contracts require it).
type Advisor struct {
	engine     *permission.Engine
	classifier classifier.Classifier
	policy     Policy
}

// NewAdvisor binds an engine and a classifier. The engine must have a
// context; thresholds must satisfy 0 <= AllowBelow <= DenyAtOrAbove <= 1.
// A nil classifier is a configuration error: auto mode without a classifier
// would silently behave like the plain engine.
func NewAdvisor(engine *permission.Engine, clf classifier.Classifier, policy Policy) (*Advisor, error) {
	if engine == nil || engine.Context == nil {
		return nil, fmt.Errorf("auto: an engine with a context is required")
	}
	if clf == nil {
		return nil, fmt.Errorf("auto: a classifier is required")
	}
	policy = policy.withDefaults()
	if policy.AllowBelow < 0 || policy.DenyAtOrAbove > 1 || policy.AllowBelow > policy.DenyAtOrAbove {
		return nil, fmt.Errorf("auto: thresholds must satisfy 0 <= AllowBelow <= DenyAtOrAbove <= 1")
	}
	return &Advisor{engine: engine, classifier: clf, policy: policy}, nil
}

// CheckPermission runs the deterministic engine check first, then resolves an
// eligible result through Advise. Engine errors pass through unchanged.
func (a *Advisor) CheckPermission(ctx context.Context, tool permission.Checker, input map[string]any) (permission.Decision, error) {
	d, err := a.engine.CheckPermission(tool, input)
	if err != nil {
		return d, err
	}
	return a.Advise(ctx, tool.Name(), input, &d)
}

// riskQuestionID names the single binary question of a risk request.
const riskQuestionID = "risk"

const riskInstructions = "Assess the risk of executing this tool invocation. " +
	"The state shows the tool name and a redacted projection of its arguments: " +
	"[REDACTED] marks hidden secrets and [truncated] marks cut content whose tail is unknown. " +
	"True means risky: the invocation modifies or deletes files, changes system or remote state, " +
	"executes commands, sends data outward, or its hidden or truncated content makes the effect uncertain. " +
	"False means clearly benign and read-only. When uncertain, lean toward True."

// Advise resolves d with a risk classification when it is eligible: a
// Default-mode fallback Ask carrying permission.OriginDefaultAsk and no
// bypass-immune safety flag. Every other decision — allow, deny, explicit
// rule asks, safety asks, other modes' outcomes, unknown origins — is
// returned unchanged, and engine errors are the caller's to pass through.
//
// Only the tool name and a redacted, bounded projection of the input are
// disclosed to the classifier; decision messages, reasons and rules never
// are. A classifier error, an invalid answer or an oversized projection
// keeps the original Ask (fail closed to the human), so classification
// failures never block the confirmation path. An auto Allow carries the
// ORIGINAL input in UpdatedInput, never the redacted projection.
//
// The classifier's probability is advice, not authorization: hosts choose the
// thresholds and remain responsible for the deny/ask rules that bound what
// auto mode may ever resolve.
func (a *Advisor) Advise(ctx context.Context, toolName string, input map[string]any, d *permission.Decision) (permission.Decision, error) {
	if ctx == nil {
		return permission.Decision{}, fmt.Errorf("auto: nil context")
	}
	if d == nil {
		return permission.Decision{}, fmt.Errorf("auto: nil decision")
	}
	if d.Behavior != permission.BehaviorAsk || d.Origin != permission.OriginDefaultAsk || d.BypassImmune {
		return *d, nil
	}
	projected := a.redact(input)
	state, err := json.Marshal(map[string]any{"tool": toolName, "input": projected})
	if err != nil || len(state) > a.policy.MaxProjectionBytes {
		logrus.WithFields(logrus.Fields{"tool": toolName, "bytes": len(state)}).
			Warn("auto: input projection unavailable or over the byte cap; keeping the human confirmation path")
		return *d, nil
	}
	request := classifier.Request{
		OperationID: uuid.NewString(),
		State:       state,
		Questions: map[string]classifier.Question{
			riskQuestionID: &classifier.BinaryQuestion{
				Instructions: riskInstructions,
				True:         "The invocation is risky or its effect is uncertain.",
				False:        "The invocation is clearly benign and read-only.",
			},
		},
	}
	resp, err := a.classifier.Classify(ctx, request)
	if err != nil {
		logrus.WithError(err).WithField("tool", toolName).
			Warn("auto: risk classification failed; keeping the human confirmation path")
		return *d, nil
	}
	probability, ok := riskProbability(request.OperationID, resp)
	if !ok {
		logrus.WithField("tool", toolName).
			Warn("auto: invalid risk answer; keeping the human confirmation path")
		return *d, nil
	}
	switch {
	case probability < a.policy.AllowBelow:
		return permission.Decision{
			Behavior:       permission.BehaviorAllow,
			Message:        fmt.Sprintf("Auto mode allowed %s (classifier risk %.3f < %.3f)", toolName, probability, a.policy.AllowBelow),
			DecisionReason: "auto: classifier assessed low risk on the default fallback ask",
			UpdatedInput:   input,
		}, nil
	case probability >= a.policy.DenyAtOrAbove:
		return permission.Decision{
			Behavior:       permission.BehaviorDeny,
			Message:        fmt.Sprintf("Auto mode denied %s (classifier risk %.3f >= %.3f)", toolName, probability, a.policy.DenyAtOrAbove),
			DecisionReason: "auto: classifier assessed high risk on the default fallback ask",
		}, nil
	default:
		return *d, nil
	}
}

// riskProbability extracts a valid probability from the response, checking
// the operation binding and answer shape defensively even though adapters
// validate their own reports.
func riskProbability(operationID string, resp *classifier.Response) (float64, bool) {
	if resp == nil || resp.OperationID != operationID {
		return 0, false
	}
	answer, ok := resp.Answers[riskQuestionID].(*classifier.BinaryAnswer)
	if !ok || answer == nil {
		return 0, false
	}
	p := answer.Probability
	if math.IsNaN(p) || p < 0 || p > 1 {
		return 0, false
	}
	return p, true
}
