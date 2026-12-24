package schedule_test

import (
	"context"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/schedule"
)

func TestParseLoopDataAndTurnSchedule(t *testing.T) {
	validLoop := `{
		"name": "digest",
		"budget": {
			"max_turns": 6,
			"max_total_tokens": 20000,
			"max_wall_clock": "2m",
			"checker_reserve": {"tokens": 4000, "turns": 2}
		},
		"turn_schedule": {
			"default_role": "maker",
			"default_max_tokens": 1024,
			"rules": [
				{"min_revision": 1, "model_or_alias": "strong", "max_tokens": 2048}
			]
		}
	}`
	ld, err := schedule.ParseLoopData([]byte(validLoop))
	if err != nil {
		t.Fatalf("ParseLoopData: %v", err)
	}
	t0, err := ld.TurnSchedule.SelectTurn(context.Background(), agentloops.TurnContext{TurnIndex: 0, Revision: 0})
	if err != nil || t0.ModelOrAlias != "maker" || t0.MaxTokens != 1024 {
		t.Fatalf("unexpected turn 0 target: %+v err=%v", t0, err)
	}
	tRev, err := ld.TurnSchedule.SelectTurn(context.Background(), agentloops.TurnContext{TurnIndex: 0, Revision: 1})
	if err != nil || tRev.ModelOrAlias != "strong" || tRev.MaxTokens != 2048 {
		t.Fatalf("unexpected revision target: %+v err=%v", tRev, err)
	}

	// Unknown field on an otherwise valid document and trailing JSON token rejected.
	withUnknown := strings.Replace(validLoop, `"name": "digest",`, `"name": "digest", "unknown": 1,`, 1)
	if _, err := schedule.ParseLoopData([]byte(withUnknown)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
	if _, err := schedule.ParseLoopData([]byte(validLoop + ` {}`)); err == nil {
		t.Fatal("expected error on trailing JSON token")
	}

	// Invalid CheckerReserve >= MaxTotalTokens.
	badReserve := `{"name":"x","budget":{"max_turns":2,"max_total_tokens":100,"checker_reserve":{"tokens":100}},"turn_schedule":{"default_role":"maker"}}`
	if _, err := schedule.ParseLoopData([]byte(badReserve)); err == nil {
		t.Fatal("expected error when checker_reserve.tokens >= max_total_tokens")
	}
	// An unknown phase never matches a turn, so it is rejected.
	if _, err := schedule.ParseLoopData([]byte(`{"name":"x","budget":{"max_turns":2},"turn_schedule":{"default_role":"maker","rules":[{"phase":"revison"}]}}`)); err == nil || !strings.Contains(err.Error(), "unknown phase") {
		t.Fatalf("expected unknown phase error, got %v", err)
	}
	// Empty default_role and invalid reasoning_effort rejected at decode time.
	if _, err := schedule.ParseLoopData([]byte(`{"name":"x","budget":{"max_turns":2},"turn_schedule":{"default_role":""}}`)); err == nil {
		t.Fatal("expected error when turn_schedule.default_role is empty")
	}
	if _, err := schedule.ParseLoopData([]byte(`{"name":"x","budget":{"max_turns":2},"turn_schedule":{"default_role":"maker","rules":[{"reasoning_effort":"bogus"}]}}`)); err == nil {
		t.Fatal("expected error on invalid rule reasoning_effort at decode time")
	}
}
