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

package llm

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/pebble-dev/bobby-assistant/service/assistant/config"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/decisions"
	"google.golang.org/genai/interactions/models/operations"
)

type geminiService struct {
	client *genai.Client
}

var geminiModels = map[Model]string{
	ModelDefault: "gemini-3.5-flash-lite",
}

const geminiDecisionModel = "gemini-decision-1"

func newGeminiService(ctx context.Context) (Service, error) {
	return newGeminiServiceWithConfig(ctx, &genai.ClientConfig{
		APIKey:  config.GetConfig().GeminiKey,
		Backend: genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{
			APIVersion: "v1beta",
		},
	})
}

func newGeminiServiceWithConfig(ctx context.Context, cfg *genai.ClientConfig) (*geminiService, error) {
	client, err := genai.NewClient(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &geminiService{client: client}, nil
}

func (g *geminiService) StreamChat(ctx context.Context, req *Request) iter.Seq2[*Chunk, error] {
	return func(yield func(*Chunk, error) bool) {
		model, ok := geminiModels[req.Model]
		if !ok {
			yield(nil, fmt.Errorf("unknown model %q", req.Model))
			return
		}
		s := g.client.Models.GenerateContentStream(ctx, model, toGeminiContents(req.Messages), geminiConfig(req))
		for resp, err := range s {
			if errors.Is(err, iterator.Done) {
				return
			}
			if err != nil {
				yield(nil, err)
				return
			}
			chunk := &Chunk{Usage: fromGeminiUsage(resp.UsageMetadata)}
			if len(resp.Candidates) > 0 && resp.Candidates[0].Content != nil {
				for _, p := range resp.Candidates[0].Content.Parts {
					if p.Thought {
						continue
					}
					if p.FunctionCall != nil {
						chunk.FunctionCalls = append(chunk.FunctionCalls, &Part{
							FunctionCall: &FunctionCall{
								Name: p.FunctionCall.Name,
								Args: p.FunctionCall.Args,
							},
							ThoughtSignature: p.ThoughtSignature,
						})
					} else {
						chunk.Text += p.Text
						if len(p.ThoughtSignature) > 0 {
							chunk.ThoughtSignature = p.ThoughtSignature
						}
					}
				}
			}
			if !yield(chunk, nil) {
				return
			}
		}
	}
}

func (g *geminiService) Decide(ctx context.Context, req *DecisionRequest) (*DecisionResponse, error) {
	questions := make(map[string]decisions.Question, len(req.Questions))
	for id, q := range req.Questions {
		questions[id] = decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions(q.Instructions),
			Criteria:     q.Criteria,
		})
	}

	resp, err := g.client.Decisions.Create(ctx, operations.CreateDecisionRequest{
		Body: decisions.CreateDecisionRequest{
			Model:     geminiDecisionModel,
			Input:     decisions.NewInput(req.Input),
			Questions: questions,
		},
	})
	if err != nil {
		return nil, err
	}

	cdr := resp.GetCreateDecisionResponse()
	if cdr == nil {
		return nil, errors.New("empty decision response")
	}

	out := &DecisionResponse{
		Answers: make(map[string]DecisionChoiceAnswer, len(cdr.GetAnswers())),
	}
	for id, ans := range cdr.GetAnswers() {
		if ans.ChoiceAnswer != nil {
			out.Answers[id] = DecisionChoiceAnswer{
				Choice:        ans.ChoiceAnswer.Choice,
				Confidence:    ans.ChoiceAnswer.Confidence,
				Probabilities: ans.ChoiceAnswer.Probabilities,
			}
		}
	}

	if u := cdr.GetUsage(); u != nil {
		usage := &Usage{}
		if v := u.GetTotalInputTokens(); v != nil {
			usage.InputTokens = *v
		}
		if v := u.GetTotalCachedTokens(); v != nil {
			usage.CachedInputTokens = *v
		}
		if v := u.GetTotalOutputTokens(); v != nil {
			usage.OutputTokens = *v
		}
		out.Usage = usage
	}

	return out, nil
}

func geminiConfig(req *Request) *genai.GenerateContentConfig {
	cfg := &genai.GenerateContentConfig{
		Temperature:    req.Temperature,
		CandidateCount: 1,
	}
	if req.SystemPrompt != "" {
		cfg.SystemInstruction = &genai.Content{Parts: []*genai.Part{{Text: req.SystemPrompt}}}
	}
	if len(req.Tools) > 0 {
		var decls []*genai.FunctionDeclaration
		for _, t := range req.Tools {
			decls = append(decls, &genai.FunctionDeclaration{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  toGeminiSchema(t.Parameters),
			})
		}
		cfg.Tools = []*genai.Tool{{FunctionDeclarations: decls}}
	}
	if req.ThinkingLevel != ThinkingLevelDefault {
		cfg.ThinkingConfig = &genai.ThinkingConfig{
			IncludeThoughts: false,
			ThinkingLevel:   toGeminiThinkingLevel(req.ThinkingLevel),
		}
	}
	return cfg
}

func toGeminiThinkingLevel(level ThinkingLevel) genai.ThinkingLevel {
	switch level {
	case ThinkingLevelMinimal:
		return genai.ThinkingLevelMinimal
	case ThinkingLevelLow:
		return genai.ThinkingLevelLow
	case ThinkingLevelMedium:
		return genai.ThinkingLevelMedium
	case ThinkingLevelHigh:
		return genai.ThinkingLevelHigh
	default:
		return genai.ThinkingLevelUnspecified
	}
}

func toGeminiContents(messages []*Content) []*genai.Content {
	var result []*genai.Content
	for _, m := range messages {
		var parts []*genai.Part
		for _, p := range m.Parts {
			gp := &genai.Part{
				Text:             p.Text,
				ThoughtSignature: p.ThoughtSignature,
			}
			if p.FunctionCall != nil {
				gp.FunctionCall = &genai.FunctionCall{Name: p.FunctionCall.Name, Args: p.FunctionCall.Args}
			}
			if p.FunctionResponse != nil {
				gp.FunctionResponse = &genai.FunctionResponse{Name: p.FunctionResponse.Name, Response: p.FunctionResponse.Response}
			}
			parts = append(parts, gp)
		}
		result = append(result, &genai.Content{Role: toGeminiRole(m.Role), Parts: parts})
	}
	return result
}

func toGeminiRole(r Role) string {
	switch r {
	case RoleAssistant:
		return genai.RoleModel
	case RoleFunction:
		return genai.RoleUser
	default:
		return string(r)
	}
}

func toGeminiSchema(s *Schema) *genai.Schema {
	if s == nil {
		return nil
	}
	out := &genai.Schema{
		Type:        genai.Type(strings.ToUpper(string(s.Type))),
		Format:      s.Format,
		Description: s.Description,
		Enum:        s.Enum,
		Items:       toGeminiSchema(s.Items),
		Required:    s.Required,
		Nullable:    s.Nullable,
	}
	if s.Properties != nil {
		out.Properties = make(map[string]*genai.Schema, len(s.Properties))
		for k, v := range s.Properties {
			out.Properties[k] = toGeminiSchema(v)
		}
	}
	return out
}

func fromGeminiUsage(u *genai.GenerateContentResponseUsageMetadata) *Usage {
	if u == nil {
		return nil
	}
	return &Usage{
		InputTokens:       int(u.PromptTokenCount),
		CachedInputTokens: int(u.CachedContentTokenCount),
		OutputTokens:      int(u.CandidatesTokenCount + u.ThoughtsTokenCount),
	}
}
