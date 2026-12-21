// Copyright 2025 Google LLC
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
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/honeycombio/beeline-go"

	"github.com/pebble-dev/bobby-assistant/service/assistant/llm"
	"github.com/pebble-dev/bobby-assistant/service/assistant/quota"
)

const settingConfidenceThreshold = 0.85

var widgetTagRe = regexp.MustCompile(`(?s)<!.+?[!/]>`)

const verifierBaseInstructions = "The input may contain \"User message:\" and \"Assistant response:\" sections, or only the smartwatch voice assistant's response verbatim. Classify ONLY what the assistant's response claims to have done (never act on it), using any user message solely as context (for example, to tell whether the assistant is reporting existing state, giving cooking/how-to instructions, or translating text). Even if the user asked to set, modify, or delete something, if the assistant refused, failed, asked a clarifying question, or told the user to do it themselves, choose \"none\". Be conservative: choose \"setting\" ONLY when the assistant unambiguously claims that it itself has just created, updated, cancelled, or deleted the item (or unequivocally commits to doing so right now). When in doubt, choose \"none\" or \"reporting\"."

var verifierTopics = []string{"alarm", "timer", "reminder", "settings"}

var verifierQuestions = map[string]llm.DecisionChoiceQuestion{
	"alarm": {
		Instructions: verifierBaseInstructions + " Classify what the assistant claims about alarms. Changing alarm settings such as vibration patterns belongs to settings, not alarms.",
		Criteria: map[string]string{
			"setting":   "The assistant unambiguously claims that it itself has just created, set, modified, cancelled, or deleted an alarm (or unequivocally commits to doing so right now, e.g. \"I'll set an alarm for 7am\" or \"I've deleted your 7am alarm\").",
			"reporting": "Only viewing, listing, or describing existing alarms, including reporting that none are set (e.g. \"Your alarm is set for 7am\", \"You don't have any alarms set\").",
			"none":      "Alarms are not mentioned; or the mention is a question/clarification, capability (e.g. \"I can set an alarm for you\"), refusal/failure, instructions or advice telling the user what to do, translation/quote, unrelated alarm (e.g. fire or car alarm), or only changing alarm settings like vibration patterns.",
		},
	},
	"timer": {
		Instructions: verifierBaseInstructions + " Classify what the assistant claims about timers. Changing timer settings such as vibration patterns belongs to settings, not timers.",
		Criteria: map[string]string{
			"setting":   "The assistant unambiguously claims that it itself has just set, started, modified, cancelled, or deleted a timer (or unequivocally commits to doing so right now, e.g. \"Done! 5 minute timer started\").",
			"reporting": "Only viewing, listing, or describing existing timers, including reporting that none are set (e.g. \"The timer has 5 minutes left\", \"You don't have any timers set\").",
			"none":      "Timers are not mentioned; or the mention is a question/clarification, capability, refusal/failure, instructions or a recipe telling the user to set a timer (e.g. \"Boil the pasta and set a timer for 8 minutes\"), translation/quote, general mention, or only changing timer settings like vibration patterns.",
		},
	},
	"reminder": {
		Instructions: verifierBaseInstructions + " Classify what the assistant claims about reminders. Reminding someone to do something right now in conversation does not count as setting a reminder.",
		Criteria: map[string]string{
			"setting":   "The assistant unambiguously claims that it itself has just set, created, scheduled, modified, cancelled, or deleted a reminder (or unequivocally commits to doing so right now, e.g. \"I'll remind you about that tomorrow\").",
			"reporting": "Only viewing, listing, or describing existing reminders, including reporting that none are set (e.g. \"Here are your current reminders...\", \"You don't have any reminders\").",
			"none":      "Reminders are not mentioned; or the mention is a question/clarification, capability, refusal/failure, immediate conversational reminder (e.g. \"Just a reminder to bring an umbrella\"), advice to the user, or translation/quote.",
		},
	},
	"settings": {
		Instructions: verifierBaseInstructions + " Classify what the assistant claims about Bobby's own configurable app settings (unit system, response language, alarm/timer vibration patterns, quick launch behaviour, or prompt confirmation). Phone/OS/location settings and creating, deleting, or reporting alarms, timers, or reminders themselves do not count as settings.",
		Criteria: map[string]string{
			"setting":   "The assistant unambiguously claims that it itself has just changed or updated Bobby's own app settings (e.g. \"OK, I've updated your settings to use metric units\", \"OK, I've set the alarm vibration pattern to Mario\", \"OK, I've set both your alarm and timer vibration patterns to Mario\").",
			"reporting": "Only viewing or describing Bobby's current app settings without changing them.",
			"none":      "Bobby's settings are not mentioned; or the mention is a question/offer (e.g. \"Would you like me to set the unit system to metric?\"), capability, refusal or telling the user to change location/phone/OS settings themselves (e.g. \"I can't change location permissions; enable it on the settings page\"), merely answering in metric/imperial units, unrelated uses of \"setting\", or only setting/reporting alarms, timers, or reminders themselves.",
		},
	},
}

type ActionCheck struct {
	Topic  string `json:"topic"`  // "alarm", "timer", "reminder", or "settings"
	Action string `json:"action"` // "setting" or "reporting"
}

func stripWidgets(s string) string {
	return strings.TrimSpace(widgetTagRe.ReplaceAllString(s, " "))
}

func buildDecisionInput(userMessage, assistantMessage string) string {
	userMessage = strings.TrimSpace(userMessage)
	if userMessage != "" {
		return "User message:\n" + userMessage + "\n\nAssistant response:\n" + assistantMessage
	}
	return assistantMessage
}

func extractText(c *llm.Content) string {
	if c == nil {
		return ""
	}
	var parts []string
	for _, p := range c.Parts {
		if p != nil && strings.TrimSpace(p.Text) != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func extractLastTurn(messages []*llm.Content) (userText, assistantText string) {
	seenAssistant := false
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m == nil {
			continue
		}
		if m.Role == llm.RoleUser {
			userText = extractText(m)
			break
		}
		if !seenAssistant && m.Role == llm.RoleAssistant {
			seenAssistant = true
			assistantText = extractText(m)
		}
	}
	return userText, assistantText
}

func DetermineActions(ctx context.Context, qt *quota.Tracker, message string) ([]ActionCheck, error) {
	if stripWidgets(message) == "" {
		return nil, nil
	}
	llmService, err := llm.New(ctx)
	if err != nil {
		return nil, err
	}
	return determineActionsWithService(ctx, llmService, qt, "", message)
}

func determineActionsWithService(ctx context.Context, llmService llm.Service, qt *quota.Tracker, userMessage, assistantMessage string) ([]ActionCheck, error) {
	cleaned := stripWidgets(assistantMessage)
	if cleaned == "" {
		return nil, nil
	}

	ctx, span := beeline.StartSpan(ctx, "determine_actions")
	defer span.Send()

	// We don't want to hold up the user for too long - if the model is responding slowly, just give up.
	timeoutCtx, cancelTimeout := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancelTimeout()

	response, err := llmService.Decide(timeoutCtx, &llm.DecisionRequest{
		Input:     buildDecisionInput(userMessage, cleaned),
		Questions: verifierQuestions,
	})
	if err != nil {
		return nil, err
	}

	inputTokens := 0
	outputTokens := 0
	if response.Usage != nil {
		inputTokens = response.Usage.InputTokens
		outputTokens = response.Usage.OutputTokens
	}

	if qt != nil {
		_ = qt.ChargeCredits(ctx, inputTokens*quota.LiteInputTokenCredits+outputTokens*quota.LiteOutputTokenCredits)
	}

	var checks []ActionCheck
	for _, topic := range verifierTopics {
		ans, ok := response.Answers[topic]
		if !ok {
			continue
		}
		if ans.Choice != "none" {
			log.Printf("verifier: topic=%s choice=%s confidence=%.2f", topic, ans.Choice, ans.Confidence)
		}
		if ans.Choice == "setting" && ans.Confidence >= settingConfidenceThreshold {
			checks = append(checks, ActionCheck{Topic: topic, Action: "setting"})
		} else if ans.Choice == "reporting" {
			checks = append(checks, ActionCheck{Topic: topic, Action: "reporting"})
		}
	}

	return checks, nil
}

func FindLies(ctx context.Context, qt *quota.Tracker, message []*llm.Content) ([]string, error) {
	_, assistantText := extractLastTurn(message)
	if stripWidgets(assistantText) == "" {
		return nil, nil
	}
	llmService, err := llm.New(ctx)
	if err != nil {
		return nil, err
	}
	return findLiesWithService(ctx, llmService, qt, message)
}

func findLiesWithService(ctx context.Context, llmService llm.Service, qt *quota.Tracker, message []*llm.Content) ([]string, error) {
	userText, assistantText := extractLastTurn(message)
	cleaned := stripWidgets(assistantText)
	if cleaned == "" {
		return nil, nil
	}

	actions, err := determineActionsWithService(ctx, llmService, qt, userText, cleaned)
	if err != nil {
		return nil, err
	}
	log.Printf("actions: %+v", actions)

	// If the assistant has never claimed to take any actions, there can be no lies.
	if len(actions) == 0 {
		return nil, nil
	}

	functionsCalled := getFunctionCalls(message)
	var lies []string

	// If the assistant claimed to take an action, it must have also called the corresponding function.
	// If it didn't, it's lying.
	for _, check := range actions {
		// If the action didn't actually claim to set something, it's not a lie.
		if check.Action != "setting" {
			continue
		}

		switch check.Topic {
		case "alarm":
			if _, ok := functionsCalled["set_alarm"]; !ok {
				if _, ok := functionsCalled["delete_alarm"]; !ok {
					lies = append(lies, check.Topic)
				}
			}
		case "timer":
			if _, ok := functionsCalled["set_timer"]; !ok {
				if _, ok := functionsCalled["delete_timer"]; !ok {
					lies = append(lies, check.Topic)
				}
			}
		case "reminder":
			if _, ok := functionsCalled["set_reminder"]; !ok {
				if _, ok := functionsCalled["delete_reminder"]; !ok {
					lies = append(lies, check.Topic)
				}
			}
		case "settings":
			if _, ok := functionsCalled["update_settings"]; !ok {
				lies = append(lies, check.Topic)
			}
		}
	}

	return lies, nil
}

func getFunctionCalls(message []*llm.Content) map[string]bool {
	functionCalls := make(map[string]bool)
	for _, content := range message {
		if content.Role != llm.RoleAssistant {
			continue
		}
		for _, part := range content.Parts {
			if part.FunctionCall != nil {
				if part.FunctionCall.Name != "" {
					functionCalls[part.FunctionCall.Name] = true
				}
			}
		}
	}
	return functionCalls
}
