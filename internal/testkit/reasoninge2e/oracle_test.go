package reasoninge2e_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/reasoninge2e"
)

// singleTurnObs builds a one-turn backend observation for the first planned
// turn, using that turn's observed visible text (every single-turn oracle
// case observes the planned visible text unchanged).
func singleTurnObs(plan reasoninge2e.Plan, reasoning []reasoninge2e.ReasoningBlock, tool *reasoninge2e.ToolExchange) reasoninge2e.BackendRequestObservation {
	tr := plan.Turns()[0]
	return reasoninge2e.BackendRequestObservation{
		AssistantTurns: []reasoninge2e.BackendTurnObservation{{
			TurnID:      tr.ID,
			VisibleText: tr.Observed.VisibleText,
			Reasoning:   reasoning,
			Tool:        tool,
		}},
	}
}

type oracleCase struct {
	name string
	cfg  reasoninge2e.PlanConfig
	obs  func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation
}

func TestOracle_positive(t *testing.T) {
	t.Parallel()
	alt := sampleReasoning("alt")
	tool := &reasoninge2e.ToolExchange{
		ID: "call_a", Name: "lookup", Arguments: `{"q":1}`, Result: `{"v":2}`,
	}
	tests := []oracleCase{
		{
			name: "restoreDropPreserveNoneConflict",
			cfg: reasoninge2e.PlanConfig{
				Seed:   5,
				Policy: reasoninge2e.DropAllReasoning,
				Turns: []reasoninge2e.TurnSpec{
					{
						VisibleText: "drop-me",
						Reasoning:   sampleReasoning("hidden"),
						Tool:        tool,
					},
					{VisibleText: "plain"},
				},
			},
			obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
				turns := plan.Turns()
				return reasoninge2e.BackendRequestObservation{
					AssistantTurns: []reasoninge2e.BackendTurnObservation{
						{
							TurnID:      turns[0].ID,
							VisibleText: "drop-me",
							Reasoning:   sampleReasoning("hidden"),
							Tool: &reasoninge2e.ToolExchange{
								ID: "call_a", Name: "lookup", Arguments: `{"q":1}`, Result: `{"v":2}`,
							},
						},
						{TurnID: turns[1].ID, VisibleText: "plain"},
					},
				}
			},
		},
		{
			name: "preserveNoDuplication",
			cfg: reasoninge2e.PlanConfig{
				Seed:   6,
				Policy: reasoninge2e.PreserveAllReasoning,
				Turns:  []reasoninge2e.TurnSpec{{VisibleText: "p", Reasoning: sampleReasoning("keep")}},
			},
			obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
				return singleTurnObs(plan, sampleReasoning("keep"), nil)
			},
		},
		{
			name: "conflictUntouched",
			cfg: reasoninge2e.PlanConfig{
				Seed:   8,
				Policy: reasoninge2e.ConflictReasoning,
				Turns: []reasoninge2e.TurnSpec{{
					VisibleText: "c", Reasoning: sampleReasoning("obs"), ConflictReasoning: alt,
				}},
			},
			obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
				return singleTurnObs(plan, alt, nil)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := mustBuildPlan(t, tc.cfg)
			if err := reasoninge2e.Check(plan, tc.obs(plan)); err != nil {
				t.Fatalf("positive check: %v", err)
			}
		})
	}
}

func TestOracle_failures(t *testing.T) {
	t.Parallel()
	alt := sampleReasoning("alt")
	dupPreserved := append(sampleReasoning("once"), sampleReasoning("once")...)
	dupDropped := append(sampleReasoning("hidden"), sampleReasoning("extra")...)
	tests := []struct {
		oracleCase
		wantErr string
		want    string
		forbid  string
	}{
		{
			oracleCase: oracleCase{
				name: "missingRestoration",
				cfg: reasoninge2e.PlanConfig{
					Seed:   9,
					Policy: reasoninge2e.DropAllReasoning,
					Turns:  []reasoninge2e.TurnSpec{{VisibleText: "d", Reasoning: sampleReasoning("need-restore")}},
				},
				obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
					return singleTurnObs(plan, nil, nil)
				},
			},
			wantErr: "expected missing restoration error",
		},
		{
			oracleCase: oracleCase{
				name: "insertionOnNone",
				cfg: reasoninge2e.PlanConfig{
					Seed:   10,
					Policy: reasoninge2e.PreserveAllReasoning,
					Turns:  []reasoninge2e.TurnSpec{{VisibleText: "plain"}},
				},
				obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
					return singleTurnObs(plan, sampleReasoning("inserted"), nil)
				},
			},
			wantErr: "expected insertion error",
		},
		{
			oracleCase: oracleCase{
				name: "duplicationWhenPreserved",
				cfg: reasoninge2e.PlanConfig{
					Seed:   12,
					Policy: reasoninge2e.PreserveAllReasoning,
					Turns:  []reasoninge2e.TurnSpec{{VisibleText: "p", Reasoning: sampleReasoning("once")}},
				},
				obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
					return singleTurnObs(plan, dupPreserved, nil)
				},
			},
			wantErr: "expected duplication error",
		},
		{
			oracleCase: oracleCase{
				name: "conflictRewritten",
				cfg: reasoninge2e.PlanConfig{
					Seed:   13,
					Policy: reasoninge2e.ConflictReasoning,
					Turns: []reasoninge2e.TurnSpec{{
						VisibleText: "c", Reasoning: sampleReasoning("obs"), ConflictReasoning: alt,
					}},
				},
				obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
					return singleTurnObs(plan, sampleReasoning("obs"), nil)
				},
			},
			wantErr: "expected conflict rewrite error",
		},
		{
			oracleCase: oracleCase{
				name: "toolMismatch",
				cfg: reasoninge2e.PlanConfig{
					Seed:   14,
					Policy: reasoninge2e.PreserveAllReasoning,
					Turns: []reasoninge2e.TurnSpec{{
						VisibleText: "t",
						Tool:        &reasoninge2e.ToolExchange{ID: "call_1", Name: "fn", Arguments: `{}`, Result: `ok`},
					}},
				},
				obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
					return singleTurnObs(plan, nil, &reasoninge2e.ToolExchange{ID: "call_2", Name: "fn", Arguments: `{}`, Result: `ok`})
				},
			},
			wantErr: "expected tool mismatch",
		},
		{
			oracleCase: oracleCase{
				name: "wrongContent_dropped",
				cfg: reasoninge2e.PlanConfig{
					Seed:   21,
					Policy: reasoninge2e.DropAllReasoning,
					Turns:  []reasoninge2e.TurnSpec{{VisibleText: "d", Reasoning: sampleReasoning("need-restore")}},
				},
				obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
					return singleTurnObs(plan, sampleReasoning("wrong-restore"), nil)
				},
			},
			wantErr: "expected restoration_content error",
			want:    "restoration_content",
		},
		{
			oracleCase: oracleCase{
				name: "wrongContent_preserved",
				cfg: reasoninge2e.PlanConfig{
					Seed:   22,
					Policy: reasoninge2e.PreserveAllReasoning,
					Turns:  []reasoninge2e.TurnSpec{{VisibleText: "p", Reasoning: sampleReasoning("keep")}},
				},
				obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
					return singleTurnObs(plan, sampleReasoning("mutated-keep"), nil)
				},
			},
			wantErr: "expected preserved_content error",
			want:    "preserved_content",
		},
		{
			oracleCase: oracleCase{
				name: "droppedExcessIsDuplication",
				cfg: reasoninge2e.PlanConfig{
					Seed:   23,
					Policy: reasoninge2e.DropAllReasoning,
					Turns:  []reasoninge2e.TurnSpec{{VisibleText: "d", Reasoning: sampleReasoning("hidden")}},
				},
				obs: func(plan reasoninge2e.Plan) reasoninge2e.BackendRequestObservation {
					return singleTurnObs(plan, dupDropped, nil)
				},
			},
			wantErr: "expected duplication error",
			want:    "reasoning_duplication",
			forbid:  "restoration_incomplete",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := mustBuildPlan(t, tc.cfg)
			tr := plan.Turns()[0]
			err := reasoninge2e.Check(plan, tc.obs(plan))
			if err == nil {
				t.Fatal(tc.wantErr)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %s: %v", tc.want, err)
			}
			if tc.forbid != "" && strings.Contains(err.Error(), tc.forbid) {
				t.Fatalf("excess must not be labeled %s: %v", tc.forbid, err)
			}
			assertSafeOracleErr(t, err, plan.Seed, tr.ID, string(tr.Mode))
		})
	}
}

func TestOracle_fail_turnCountMismatch(t *testing.T) {
	t.Parallel()
	plan := mustBuildPlan(t, reasoninge2e.PlanConfig{
		Seed:   15,
		Policy: reasoninge2e.PreserveAllReasoning,
		Turns:  []reasoninge2e.TurnSpec{{VisibleText: "a"}, {VisibleText: "b"}},
	})
	err := reasoninge2e.Check(plan, reasoninge2e.BackendRequestObservation{
		AssistantTurns: []reasoninge2e.BackendTurnObservation{{TurnID: "x", VisibleText: "a"}},
	})
	if err == nil {
		t.Fatal("expected turn count mismatch")
	}
	msg := err.Error()
	if !strings.Contains(msg, "seed=15") {
		t.Fatalf("seed missing: %v", err)
	}
	if !strings.Contains(msg, "policy=preserve_all") {
		t.Fatalf("policy label missing: %v", err)
	}
	if strings.Contains(msg, "mode=") {
		t.Fatalf("turn_count must use policy= not mode=: %v", err)
	}
	assertNoPayloadLeak(t, msg)
}

func TestOracle_multiBlock_order(t *testing.T) {
	t.Parallel()
	blocks := []reasoninge2e.ReasoningBlock{
		{Dialect: "d1", Text: "first", Signature: "sig-first", Opaque: []byte(`{"o":"1"}`)},
		{Dialect: "d2", Text: "second", Signature: "sig-second", Opaque: []byte(`{"o":"2"}`)},
	}
	plan := mustBuildPlan(t, reasoninge2e.PlanConfig{
		Seed:   24,
		Policy: reasoninge2e.PreserveAllReasoning,
		Turns:  []reasoninge2e.TurnSpec{{VisibleText: "m", Reasoning: blocks}},
	})
	tr := plan.Turns()[0]
	t.Run("exact_order", func(t *testing.T) {
		t.Parallel()
		obs := reasoninge2e.BackendRequestObservation{
			AssistantTurns: []reasoninge2e.BackendTurnObservation{{
				TurnID: tr.ID, VisibleText: "m",
				Reasoning: []reasoninge2e.ReasoningBlock{
					{Dialect: "d1", Text: "first", Signature: "sig-first", Opaque: []byte(`{"o":"1"}`)},
					{Dialect: "d2", Text: "second", Signature: "sig-second", Opaque: []byte(`{"o":"2"}`)},
				},
			}},
		}
		if err := reasoninge2e.Check(plan, obs); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("swapped_order", func(t *testing.T) {
		t.Parallel()
		obs := reasoninge2e.BackendRequestObservation{
			AssistantTurns: []reasoninge2e.BackendTurnObservation{{
				TurnID: tr.ID, VisibleText: "m",
				Reasoning: []reasoninge2e.ReasoningBlock{
					{Dialect: "d2", Text: "second", Signature: "sig-second", Opaque: []byte(`{"o":"2"}`)},
					{Dialect: "d1", Text: "first", Signature: "sig-first", Opaque: []byte(`{"o":"1"}`)},
				},
			}},
		}
		err := reasoninge2e.Check(plan, obs)
		if err == nil {
			t.Fatal("expected order mismatch")
		}
		if !strings.Contains(err.Error(), "preserved_content") {
			t.Fatalf("reason code: %v", err)
		}
		assertSafeOracleErr(t, err, plan.Seed, tr.ID, string(tr.Mode))
	})
}

func assertSafeOracleErr(t *testing.T, err error, seed uint64, turnID, mode string) {
	t.Helper()
	msg := err.Error()
	if !strings.Contains(msg, "seed=") && !strings.Contains(msg, "seed "+itoa(seed)) {
		// accept either seed=N or formatted seed
		if !strings.Contains(msg, itoa(seed)) {
			t.Fatalf("seed missing in %q", msg)
		}
	}
	if turnID != "" && !strings.Contains(msg, turnID) {
		t.Fatalf("turn id missing in %q", msg)
	}
	if mode != "" && !strings.Contains(msg, mode) {
		t.Fatalf("mode missing in %q", msg)
	}
	assertNoPayloadLeak(t, msg)
}

func assertNoPayloadLeak(t *testing.T, msg string) {
	t.Helper()
	leaks := []string{
		"need-restore", "wrong-restore", "hidden", "inserted", "once", "alt", "obs", "keep",
		"mutated-keep", "extra", "first", "second", "sig-", `{"k":`, `{"q":`, `{"o":`, "secret",
	}
	for _, leak := range leaks {
		if strings.Contains(msg, leak) {
			t.Fatalf("payload leak %q in %q", leak, msg)
		}
	}
}

func itoa(u uint64) string {
	if u == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for u > 0 {
		i--
		b[i] = byte('0' + u%10)
		u /= 10
	}
	return string(b[i:])
}
