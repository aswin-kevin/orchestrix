package subagents

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aswin-kevin/orchestrix/agent"
	"github.com/aswin-kevin/orchestrix/internal/testutil"
	"github.com/aswin-kevin/orchestrix/llm/llmtest"
	"github.com/aswin-kevin/orchestrix/state"
	"github.com/aswin-kevin/orchestrix/tool"
)

// newTwoWritesFixture is newInterruptFixture with a child that asks for two
// writes, w1 and w2, in one turn.
func newTwoWritesFixture(t *testing.T) *interruptFixture {
	t.Helper()
	return newInterruptFixture(t, nil,
		llmtest.Call{ID: "w1", Name: "write_file", Input: obj{"text": "first"}},
		llmtest.Call{ID: "w2", Name: "write_file", Input: obj{"text": "second"}},
	)
}

func decide(t *testing.T, s *state.State, toolUseID string, decisions ...agent.Decision) agent.Decision {
	t.Helper()
	d, err := Decide(s, toolUseID, decisions)
	if err != nil {
		t.Fatalf("Decide(%q) = %v, want nil", toolUseID, err)
	}
	return d
}

func TestDecidePerAction(t *testing.T) {
	approve := agent.Decision{ToolUseID: "w1", Type: agent.Approve}
	tests := []struct {
		name       string
		first      agent.Decision
		wantResult string
		wantWrites int32
		wantFile   string
	}{
		{"approve", approve, "wrote it", 1, "first"},
		{"edit", agent.Decision{ToolUseID: "w1", Type: agent.Edit, Input: json.RawMessage(`{"text":"edited"}`)}, "wrote it", 1, "edited"},
		{"respond", agent.Decision{ToolUseID: "w1", Type: agent.Respond, Message: "skip it"}, "skip it", 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTwoWritesFixture(t)
			s := f.interrupt(t)
			f.resume(t, s, decide(t, s, "t1", tt.first,
				agent.Decision{ToolUseID: "w2", Type: agent.Reject, Message: "not this one"}))

			if n := f.writes.Load(); n != tt.wantWrites {
				t.Fatalf("write_file ran %d times, want %d", n, tt.wantWrites)
			}
			results := toolResults(f.child.Requests[1])
			if len(results) != 2 || results[0].IsError || blockText(results[0]) != tt.wantResult ||
				!results[1].IsError || blockText(results[1]) != "User rejected this action: not this one" {
				t.Fatalf("child results = %+v, want %q, then the rejection", results, tt.wantResult)
			}
			if tt.wantFile == "" {
				return
			}
			got, err := f.backends.get("thread").Read(t.Context(), "/approved.md", 0, 0)
			if err != nil || !slices.Equal(got.Lines, []string{tt.wantFile}) {
				t.Fatalf("/approved.md = %+v, %v; want %q", got, err, tt.wantFile)
			}
		})
	}
}

func TestPlainDecisionCoversEveryAction(t *testing.T) {
	for typ, want := range map[agent.DecisionType]int32{agent.Approve: 2, agent.Reject: 0} {
		f := newTwoWritesFixture(t)
		f.resume(t, f.interrupt(t), agent.Decision{ToolUseID: "t1", Type: typ})
		if n := f.writes.Load(); n != want {
			t.Errorf("%s: write_file ran %d times, want %d", typ, n, want)
		}
	}
}

func TestDecideErrors(t *testing.T) {
	s := newTwoWritesFixture(t).interrupt(t)
	w1 := agent.Decision{ToolUseID: "w1", Type: agent.Approve}
	if _, err := Decide(s, "t2", []agent.Decision{w1}); !errors.Is(err, ErrNotSuspended) {
		t.Errorf("Decide(unknown call) = %v, want ErrNotSuspended", err)
	}
	if _, err := Decide(s, "t1", []agent.Decision{w1}); !errors.Is(err, agent.ErrMissingDecision) {
		t.Errorf("Decide(one of two) = %v, want ErrMissingDecision", err)
	}
	if _, err := Decide(s, "t1", []agent.Decision{w1, {ToolUseID: "w2", Type: agent.PerAction}}); !errors.Is(err, agent.ErrInvalidDecision) {
		t.Errorf("Decide(unsupported type) = %v, want ErrInvalidDecision", err)
	}
}

// TestIncompletePerActionKeepsSuspendedChild resumes with a hand-built
// decision that skips Decide's checks: nothing may run on it.
func TestInvalidPerActionRunsNothing(t *testing.T) {
	for _, input := range []string{``, `[{"tool_use_id":"w1","type":"approve"}]`} {
		f := newTwoWritesFixture(t)
		f.resume(t, f.interrupt(t), agent.Decision{ToolUseID: "t1", Type: agent.PerAction, Input: json.RawMessage(input)})
		if res := onlyResult(t, f.parent); !res.IsError || !strings.Contains(blockText(res), "cannot resume subagent writer") {
			t.Errorf("input %q: task result = %q, want an error", input, blockText(res))
		}
		if n := f.writes.Load(); n != 0 {
			t.Errorf("input %q: write_file ran %d times, want 0", input, n)
		}
	}
}

// TestDecideNested decides on the actions of a subagent's own subagent, whose
// pending task call is one of the outer subagent's actions.
func TestDecideNested(t *testing.T) {
	var writes atomic.Int32
	inner := llmtest.New(
		llmtest.Turn{ToolCalls: []llmtest.Call{
			{ID: "w1", Name: "write_file", Input: obj{"text": "first"}},
			{ID: "w2", Name: "write_file", Input: obj{"text": "second"}},
		}},
		llmtest.Turn{Text: "inner done"},
	)
	outer := llmtest.New(
		llmtest.Turn{ToolCalls: []llmtest.Call{taskCall("t2", "inner", "write")}},
		llmtest.Turn{Text: "outer done"},
	)
	parent := llmtest.New(
		llmtest.Turn{ToolCalls: []llmtest.Call{taskCall("t1", "outer", "delegate")}},
		llmtest.Turn{Text: "parent done"},
	)
	mw := newMiddleware(t, Config{Subagents: []Subagent{
		{Name: "outer", Description: "Delegates.", SystemPrompt: "you delegate", Provider: outer},
		{Name: "inner", Description: "Writes.", SystemPrompt: "you write", Provider: inner, Tools: []tool.Tool{approvalWriter(&writes)}},
	}})
	a, err := agent.New(agent.Config{Provider: parent, Backend: testutil.Memory(t), Middleware: []agent.Middleware{mw}})
	if err != nil {
		t.Fatal(err)
	}
	_, final := collect(t, t.Context(), a, userInput("go"))

	sub, ok := SuspendedFor(final.State, "t1")
	if !ok {
		t.Fatalf("no subagent suspended under t1; reason = %s (%v)", final.Reason, final.Err)
	}
	outerState := state.New()
	if err := json.Unmarshal(sub.State, outerState); err != nil {
		t.Fatal(err)
	}
	nested := decide(t, outerState, "t2",
		agent.Decision{ToolUseID: "w1", Type: agent.Approve},
		agent.Decision{ToolUseID: "w2", Type: agent.Reject})
	for ev := range a.Resume(t.Context(), "thread", final.State, []agent.Decision{decide(t, final.State, "t1", nested)}) {
		if ev.Kind == agent.KindFinal {
			final = ev.Final
		}
	}
	if final.Reason != agent.ReasonCompleted || final.Text != "parent done" || writes.Load() != 1 {
		t.Fatalf("resumed = %s %q (%v) after %d writes, want completed after 1", final.Reason, final.Text, final.Err, writes.Load())
	}
}

// TestDecideFork rejects one of a fork's two writes.
func TestDecideFork(t *testing.T) {
	var writes atomic.Int32
	// Parent and fork share the provider; the order is deterministic.
	p := llmtest.New(
		llmtest.Turn{ToolCalls: []llmtest.Call{taskCall("t1", Fork, "write")}},
		llmtest.Turn{ToolCalls: []llmtest.Call{
			{ID: "w1", Name: "write_file", Input: obj{"text": "first"}},
			{ID: "w2", Name: "write_file", Input: obj{"text": "second"}},
		}},
		llmtest.Turn{Text: "fork done"},
		llmtest.Turn{Text: "parent done"},
	)
	be := testutil.Memory(t)
	a, err := agent.New(agent.Config{
		Provider: p, Backend: be, Tools: []tool.Tool{approvalWriter(&writes)},
		Middleware: []agent.Middleware{newMiddleware(t, Config{})},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, final := collect(t, t.Context(), a, userInput("go"))
	d := decide(t, final.State, "t1",
		agent.Decision{ToolUseID: "w1", Type: agent.Reject},
		agent.Decision{ToolUseID: "w2", Type: agent.Approve})
	for ev := range a.Resume(t.Context(), "thread", final.State, []agent.Decision{d}) {
		if ev.Kind == agent.KindFinal {
			final = ev.Final
		}
	}
	if final.Reason != agent.ReasonCompleted || writes.Load() != 1 {
		t.Fatalf("resumed = %s (%v) after %d writes, want completed after 1", final.Reason, final.Err, writes.Load())
	}
	got, err := be.Read(t.Context(), "/approved.md", 0, 0)
	if err != nil || !slices.Equal(got.Lines, []string{"second"}) {
		t.Fatalf("/approved.md = %+v, %v; want only the approved write", got, err)
	}
}
