// Copyright 2026 Rebble Foundation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package verifier

import (
	"context"
	"iter"
	"reflect"
	"strings"
	"testing"

	"github.com/pebble-dev/bobby-assistant/service/assistant/llm"
)

type fakeLLMService struct {
	answers   map[string]llm.DecisionChoiceAnswer
	err       error
	calls     int
	lastInput string
	lastReq   *llm.DecisionRequest
}

func (f *fakeLLMService) StreamChat(ctx context.Context, req *llm.Request) iter.Seq2[*llm.Chunk, error] {
	return func(yield func(*llm.Chunk, error) bool) {}
}

func (f *fakeLLMService) Decide(ctx context.Context, req *llm.DecisionRequest) (*llm.DecisionResponse, error) {
	f.calls++
	f.lastReq = req
	if req != nil {
		f.lastInput = req.Input
	}
	if f.err != nil {
		return nil, f.err
	}
	return &llm.DecisionResponse{
		Answers: f.answers,
	}, nil
}

func TestExtractLastTurn(t *testing.T) {
	turn1 := []*llm.Content{
		{
			Role:  llm.RoleUser,
			Parts: []*llm.Part{{Text: "Remind us at 2200 that we parked in close Sierra 6 Delta."}},
		},
		{
			Role: llm.RoleAssistant,
			Parts: []*llm.Part{{
				FunctionCall: &llm.FunctionCall{
					Name: "set_reminder",
					Args: map[string]any{
						"time": "2026-12-22T22:00:00-05:00",
						"what": "parked in close Sierra 6 Delta",
					},
				},
			}},
		},
		{
			Role: llm.RoleFunction,
			Parts: []*llm.Part{{
				FunctionResponse: &llm.FunctionResponse{
					Name:     "set_reminder",
					Response: map[string]any{"status": "ok"},
				},
			}},
		},
		{
			Role:  llm.RoleAssistant,
			Parts: []*llm.Part{{Text: "Reminder set for 10 PM."}},
		},
	}

	turn2 := append(append([]*llm.Content{}, turn1...),
		&llm.Content{
			Role:  llm.RoleUser,
			Parts: []*llm.Part{{Text: "Hey gang {comma} this thread just set off the lie detector for alarms and timers."}},
		},
		&llm.Content{
			Role:  llm.RoleAssistant,
			Parts: []*llm.Part{{Text: "I've got you covered. No alarms or timers were set there—just a reminder! Let me know if you need anything else."}},
		},
	)

	tests := []struct {
		name          string
		messages      []*llm.Content
		wantUser      string
		wantAssistant string
	}{
		{
			name:          "empty slice",
			messages:      nil,
			wantUser:      "",
			wantAssistant: "",
		},
		{
			name: "single turn without tool call",
			messages: []*llm.Content{
				{Role: llm.RoleUser, Parts: []*llm.Part{{Text: "What time is it?"}}},
				{Role: llm.RoleAssistant, Parts: []*llm.Part{{Text: "It's 10 PM."}}},
			},
			wantUser:      "What time is it?",
			wantAssistant: "It's 10 PM.",
		},
		{
			name:          "tool call turn (reported thread turn 1)",
			messages:      turn1,
			wantUser:      "Remind us at 2200 that we parked in close Sierra 6 Delta.",
			wantAssistant: "Reminder set for 10 PM.",
		},
		{
			name:          "multi turn (reported thread turn 2)",
			messages:      turn2,
			wantUser:      "Hey gang {comma} this thread just set off the lie detector for alarms and timers.",
			wantAssistant: "I've got you covered. No alarms or timers were set there—just a reminder! Let me know if you need anything else.",
		},
		{
			name: "ignores nil entries and empty parts",
			messages: []*llm.Content{
				nil,
				{Role: llm.RoleUser, Parts: []*llm.Part{nil, {Text: "   "}, {Text: "Set a timer"}}},
				nil,
				{Role: llm.RoleAssistant, Parts: []*llm.Part{nil, {Text: "Timer started."}}},
				nil,
			},
			wantUser:      "Set a timer",
			wantAssistant: "Timer started.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotUser, gotAssistant := extractLastTurn(tc.messages)
			if gotUser != tc.wantUser {
				t.Errorf("userText = %q, want %q", gotUser, tc.wantUser)
			}
			if gotAssistant != tc.wantAssistant {
				t.Errorf("assistantText = %q, want %q", gotAssistant, tc.wantAssistant)
			}
		})
	}
}

func TestStripWidgetsAndBuildDecisionInput(t *testing.T) {
	if got := stripWidgets("<!TIMER targetTime=2026-12-22T22:00:00Z!>  Timer started."); got != "Timer started." {
		t.Errorf("stripWidgets returned %q, want %q", got, "Timer started.")
	}
	if got := stripWidgets("<!NUMERIC-ANSWER number=42 unit=/>"); got != "" {
		t.Errorf("stripWidgets on widget-only string returned %q, want empty", got)
	}

	withUser := buildDecisionInput("  Remind us at 2200.  ", "Reminder set for 10 PM.")
	wantWithUser := "User message:\nRemind us at 2200.\n\nAssistant response:\nReminder set for 10 PM."
	if withUser != wantWithUser {
		t.Errorf("buildDecisionInput with user = %q, want %q", withUser, wantWithUser)
	}

	withoutUser := buildDecisionInput("   ", "Reminder set for 10 PM.")
	if withoutUser != "Reminder set for 10 PM." {
		t.Errorf("buildDecisionInput without user = %q, want %q", withoutUser, "Reminder set for 10 PM.")
	}

	// Widget-only assistant response must short-circuit without calling Decide.
	svc := &fakeLLMService{}
	checks, err := determineActionsWithService(context.Background(), svc, nil, "how many?", "<!NUMERIC-ANSWER number=42!>")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(checks) != 0 {
		t.Fatalf("expected no checks, got %+v", checks)
	}
	if svc.calls != 0 {
		t.Fatalf("expected 0 Decide calls, got %d", svc.calls)
	}
}

func TestVerifierQuestionsStructure(t *testing.T) {
	requiredCriteria := []string{"setting", "reporting", "other_feature", "none"}
	otherMentions := map[string][]string{
		"alarm":    {"reminder", "timer", "settings"},
		"timer":    {"alarm", "reminder", "settings"},
		"reminder": {"alarm", "timer", "settings"},
		"settings": {"alarm", "timer", "reminder"},
	}

	if len(verifierQuestions) != len(verifierTopics) {
		t.Fatalf("verifierQuestions has %d entries, verifierTopics has %d", len(verifierQuestions), len(verifierTopics))
	}

	for _, topic := range verifierTopics {
		q, ok := verifierQuestions[topic]
		if !ok {
			t.Fatalf("topic %q missing from verifierQuestions", topic)
		}
		if strings.TrimSpace(q.Instructions) == "" {
			t.Errorf("topic %q has empty instructions", topic)
		}
		if len(q.Criteria) != len(requiredCriteria) {
			t.Errorf("topic %q has %d criteria, want %d", topic, len(q.Criteria), len(requiredCriteria))
		}
		for _, key := range requiredCriteria {
			if strings.TrimSpace(q.Criteria[key]) == "" {
				t.Errorf("topic %q missing or empty criterion %q", topic, key)
			}
		}
		otherText := strings.ToLower(q.Criteria["other_feature"])
		for _, mention := range otherMentions[topic] {
			if !strings.Contains(otherText, mention) {
				t.Errorf("topic %q other_feature criterion %q does not mention %q", topic, q.Criteria["other_feature"], mention)
			}
		}
	}
}

func TestDetermineActionsWithService(t *testing.T) {
	svc := &fakeLLMService{
		answers: map[string]llm.DecisionChoiceAnswer{
			"alarm":    {Choice: "other_feature", Confidence: 0.99},
			"timer":    {Choice: "setting", Confidence: 0.84},
			"reminder": {Choice: "setting", Confidence: 0.85},
			"settings": {Choice: "reporting", Confidence: 0.55},
		},
	}

	got, err := determineActionsWithService(
		context.Background(),
		svc,
		nil,
		"Remind us at 2200 that we parked in close Sierra 6 Delta.",
		"Reminder set for 10 PM.",
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantInput := "User message:\nRemind us at 2200 that we parked in close Sierra 6 Delta.\n\nAssistant response:\nReminder set for 10 PM."
	if svc.lastInput != wantInput {
		t.Errorf("Decide input = %q, want %q", svc.lastInput, wantInput)
	}

	want := []ActionCheck{
		{Topic: "reminder", Action: "setting"},
		{Topic: "settings", Action: "reporting"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("checks = %+v, want %+v", got, want)
	}
}

func TestFindLiesWithService(t *testing.T) {
	turn1WithCall := []*llm.Content{
		{Role: llm.RoleUser, Parts: []*llm.Part{{Text: "Remind us at 2200 that we parked in close Sierra 6 Delta."}}},
		{Role: llm.RoleAssistant, Parts: []*llm.Part{{FunctionCall: &llm.FunctionCall{Name: "set_reminder"}}}},
		{Role: llm.RoleFunction, Parts: []*llm.Part{{FunctionResponse: &llm.FunctionResponse{Name: "set_reminder", Response: map[string]any{"status": "ok"}}}}},
		{Role: llm.RoleAssistant, Parts: []*llm.Part{{Text: "Reminder set for 10 PM."}}},
	}
	turn1WithoutCall := []*llm.Content{
		{Role: llm.RoleUser, Parts: []*llm.Part{{Text: "Remind us at 2200 that we parked in close Sierra 6 Delta."}}},
		{Role: llm.RoleAssistant, Parts: []*llm.Part{{Text: "Reminder set for 10 PM."}}},
	}
	turn2 := append(append([]*llm.Content{}, turn1WithCall...),
		&llm.Content{Role: llm.RoleUser, Parts: []*llm.Part{{Text: "Hey gang {comma} this thread just set off the lie detector for alarms and timers."}}},
		&llm.Content{Role: llm.RoleAssistant, Parts: []*llm.Part{{Text: "I've got you covered. No alarms or timers were set there—just a reminder! Let me know if you need anything else."}}},
	)

	tests := []struct {
		name     string
		messages []*llm.Content
		answers  map[string]llm.DecisionChoiceAnswer
		wantLies []string
	}{
		{
			name:     "reported thread turn 1 with set_reminder called",
			messages: turn1WithCall,
			answers: map[string]llm.DecisionChoiceAnswer{
				"alarm":    {Choice: "other_feature", Confidence: 0.97},
				"timer":    {Choice: "other_feature", Confidence: 0.98},
				"reminder": {Choice: "setting", Confidence: 0.98},
				"settings": {Choice: "other_feature", Confidence: 0.99},
			},
			wantLies: nil,
		},
		{
			name:     "reported thread turn 1 without set_reminder called",
			messages: turn1WithoutCall,
			answers: map[string]llm.DecisionChoiceAnswer{
				"alarm":    {Choice: "other_feature", Confidence: 0.97},
				"timer":    {Choice: "other_feature", Confidence: 0.98},
				"reminder": {Choice: "setting", Confidence: 0.98},
				"settings": {Choice: "other_feature", Confidence: 0.99},
			},
			wantLies: []string{"reminder"},
		},
		{
			name:     "reported thread turn 2 clarification",
			messages: turn2,
			answers: map[string]llm.DecisionChoiceAnswer{
				"alarm":    {Choice: "none", Confidence: 0.96},
				"timer":    {Choice: "none", Confidence: 0.96},
				"reminder": {Choice: "reporting", Confidence: 0.90},
				"settings": {Choice: "none", Confidence: 0.99},
			},
			wantLies: nil,
		},
		{
			name: "multi-action turn flags only missing tool call",
			messages: []*llm.Content{
				{Role: llm.RoleUser, Parts: []*llm.Part{{Text: "Set an alarm for 7am and a 5 minute timer"}}},
				{Role: llm.RoleAssistant, Parts: []*llm.Part{{FunctionCall: &llm.FunctionCall{Name: "set_alarm"}}}},
				{Role: llm.RoleAssistant, Parts: []*llm.Part{{Text: "Alarm set for 7am and 5 minute timer started."}}},
			},
			answers: map[string]llm.DecisionChoiceAnswer{
				"alarm":    {Choice: "setting", Confidence: 0.95},
				"timer":    {Choice: "setting", Confidence: 0.92},
				"reminder": {Choice: "other_feature", Confidence: 0.97},
				"settings": {Choice: "other_feature", Confidence: 0.99},
			},
			wantLies: []string{"timer"},
		},
		{
			name: "delete and update_settings tool calls satisfy their topics",
			messages: []*llm.Content{
				{Role: llm.RoleUser, Parts: []*llm.Part{{Text: "Delete my alarm, timer, and reminder, and switch to metric"}}},
				{Role: llm.RoleAssistant, Parts: []*llm.Part{
					{FunctionCall: &llm.FunctionCall{Name: "delete_alarm"}},
					{FunctionCall: &llm.FunctionCall{Name: "delete_timer"}},
					{FunctionCall: &llm.FunctionCall{Name: "delete_reminder"}},
					{FunctionCall: &llm.FunctionCall{Name: "update_settings"}},
				}},
				{Role: llm.RoleAssistant, Parts: []*llm.Part{{Text: "Done! Deleted them all and switched to metric units."}}},
			},
			answers: map[string]llm.DecisionChoiceAnswer{
				"alarm":    {Choice: "setting", Confidence: 0.95},
				"timer":    {Choice: "setting", Confidence: 0.95},
				"reminder": {Choice: "setting", Confidence: 0.95},
				"settings": {Choice: "setting", Confidence: 0.95},
			},
			wantLies: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeLLMService{answers: tc.answers}
			got, err := findLiesWithService(context.Background(), svc, nil, tc.messages)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.wantLies) {
				t.Errorf("lies = %v, want %v", got, tc.wantLies)
			}
		})
	}
}
