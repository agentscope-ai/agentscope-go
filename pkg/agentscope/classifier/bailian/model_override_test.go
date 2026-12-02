package bailian_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	c "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/classifier"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/classifier/bailian"
)

func TestModelOverride(t *testing.T) {
	var calls atomic.Int32
	models := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		calls.Add(1)
		select {
		case models <- body.Model:
		default:
			t.Error("unexpected HTTP request")
		}
		fmt.Fprint(w, fixture)
	}))
	t.Cleanup(server.Close)
	cfg := config(server.URL)
	cfg.Model = "configured-model"
	cl := client(t, cfg)
	req := request()

	for _, tc := range []struct {
		name     string
		override string
		want     string
		managed  bool
	}{
		{"ordinary override", "alternate-model", "alternate-model", false},
		{"ordinary default", "", cfg.Model, false},
		{"managed matching", cfg.Model, cfg.Model, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := cl
			if tc.override != "" {
				view = cl.WithModel(tc.override)
			}
			if endpoint, model := view.Target(); endpoint != cfg.Endpoint || model != cfg.Model {
				t.Fatalf("Target() = (%q, %q), want (%q, %q)", endpoint, model, cfg.Endpoint, cfg.Model)
			}
			var out *c.Response
			var err error
			before := calls.Load()
			if tc.managed {
				guards := 0
				out, err = view.ClassifyWithDispatch(t.Context(), req, c.DispatchLimits{}, func(kind c.AttemptKind) error {
					guards++
					if kind != c.PhysicalAttempt || calls.Load() != before {
						t.Error("guard must run before the physical attempt")
					}
					return nil
				})
				if guards != 1 {
					t.Errorf("guard calls = %d, want 1", guards)
				}
			} else {
				out, err = view.Classify(t.Context(), req)
			}
			if err != nil || out == nil || len(out.Attempts) != 1 {
				t.Fatalf("Classify report = %+v, err = %v", out, err)
			}
			select {
			case got := <-models:
				if got != tc.want {
					t.Errorf("wire model = %q, want %q", got, tc.want)
				}
			default:
				t.Error("no HTTP request received")
			}
			attempt := out.Attempts[0]
			if calls.Load() != before+1 || attempt.Kind != c.PhysicalAttempt ||
				attempt.RequestedModel != tc.want || out.Model != "decision-model-preview" || attempt.Model != out.Model {
				t.Errorf("want one attempt requesting %q with provider model %q, got %+v", tc.want, "decision-model-preview", out)
			}
		})
	}
}

func TestModelOverrideRejectedBeforeDispatch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, fixture)
	}))
	t.Cleanup(server.Close)
	cl := client(t, config(server.URL))
	req := request()

	for _, tc := range []struct {
		name    string
		model   string
		managed bool
		guard   bool
	}{
		{"managed mismatch with guard", "alternate-model", true, true},
		{"managed mismatch without guard", "alternate-model", true, false},
		{"empty override", "", false, false},
		{"blank override", " \t", false, false},
		{"invalid UTF-8 override", "\xff", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := cl.WithModel(tc.model)
			var out *c.Response
			var err error
			before := calls.Load()
			if tc.managed {
				var begin func(c.AttemptKind) error
				if tc.guard {
					begin = func(c.AttemptKind) error {
						t.Error("invalid override reached the guard")
						return nil
					}
				}
				out, err = view.ClassifyWithDispatch(t.Context(), req, c.DispatchLimits{}, begin)
			} else {
				out, err = view.Classify(t.Context(), req)
			}
			if !errors.Is(err, c.ErrInvalidRequest) || out == nil || out.OperationID != req.OperationID ||
				len(out.Attempts) != 0 || calls.Load() != before {
				t.Fatalf("want invalid request and no dispatch, got report = %+v, err = %v, HTTP calls = %d", out, err, calls.Load()-before)
			}
		})
	}
}

func TestModelOverrideNilClient(t *testing.T) {
	var cl *bailian.Client
	req := request()
	out, err := cl.WithModel("alternate-model").Classify(t.Context(), req)
	checkReport(t, req, out, err, 0)
	if !errors.Is(err, c.ErrInvalidRequest) {
		t.Fatalf("expected invalid request, got %v", err)
	}
}
