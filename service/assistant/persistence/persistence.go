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

package persistence

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"github.com/pebble-dev/bobby-assistant/service/assistant/llm"
	"github.com/pebble-dev/bobby-assistant/service/assistant/util"
	"github.com/redis/go-redis/v9"
	"strings"
	"time"
)

var tracer = otel.Tracer("github.com/pebble-dev/bobby-assistant/service/assistant/persistence")

type SerializedMessage struct {
	Role             llm.Role              `json:"role"`
	Content          string                `json:"content"`
	FunctionCall     *llm.FunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *llm.FunctionResponse `json:"functionResponse,omitempty"`
	ThoughtSignature []byte                `json:"thoughtSignature,omitempty"`
}

type StoredContext struct {
	PoiQuery  *util.POIQuery `json:"poiQuery"`
	POIs      []util.POI     `json:"pois"`
	LastRoute map[string]any `json:"lastRoute"`
}

type ThreadContext struct {
	ThreadId       uuid.UUID           `json:"threadId"`
	Messages       []SerializedMessage `json:"messages"`
	ContextStorage StoredContext       `json:"contextStorage"`
}

func NewContext() *ThreadContext {
	return &ThreadContext{}
}

func SerializeMessages(messages []*llm.Content, shouldRedact func(fnName string) bool) []SerializedMessage {
	var toStore []SerializedMessage
	for _, m := range messages {
		for _, p := range m.Parts {
			if m.Role == llm.RoleUser || m.Role == llm.RoleAssistant {
				sm := SerializedMessage{
					Role:             m.Role,
					Content:          p.Text,
					FunctionCall:     p.FunctionCall,
					ThoughtSignature: p.ThoughtSignature,
				}
				if sm.FunctionCall != nil || len(strings.TrimSpace(p.Text)) > 0 {
					toStore = append(toStore, sm)
				}
			} else if m.Role == llm.RoleFunction && p.FunctionResponse != nil {
				fr := *p.FunctionResponse
				if shouldRedact != nil && shouldRedact(fr.Name) {
					fr.Response = map[string]any{"redacted": "redacted to reduce context size, call again if necessary"}
				}
				toStore = append(toStore, SerializedMessage{
					Role:             m.Role,
					FunctionResponse: &fr,
					ThoughtSignature: p.ThoughtSignature,
				})
			}
		}
	}
	return toStore
}

func DeserializeMessages(serialized []SerializedMessage) []*llm.Content {
	var result []*llm.Content
	for _, m := range serialized {
		role := m.Role
		// Threads stored before the provider abstraction used Gemini's "model" role.
		if role == "model" {
			role = llm.RoleAssistant
		}
		part := &llm.Part{
			Text:             m.Content,
			FunctionCall:     m.FunctionCall,
			FunctionResponse: m.FunctionResponse,
			ThoughtSignature: m.ThoughtSignature,
		}
		if len(result) > 0 && result[len(result)-1].Role == role {
			result[len(result)-1].Parts = append(result[len(result)-1].Parts, part)
			continue
		}
		result = append(result, &llm.Content{
			Parts: []*llm.Part{part},
			Role:  role,
		})
	}
	return result
}

func LoadThread(ctx context.Context, r *redis.Client, id string) (*ThreadContext, error) {
	ctx, span := tracer.Start(ctx, "load_thread")
	defer span.End()
	j, err := r.Get(ctx, "thread:"+id).Result()
	if err != nil {
		return nil, err
	}
	var threadContext ThreadContext
	if err := json.Unmarshal([]byte(j), &threadContext); err != nil {
		return nil, err
	}
	return &threadContext, nil
}

func StoreThread(ctx context.Context, r *redis.Client, thread *ThreadContext) error {
	ctx, span := tracer.Start(ctx, "store_thread")
	defer span.End()
	j, err := json.Marshal(thread)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	r.Set(ctx, "thread:"+thread.ThreadId.String(), j, 10*time.Minute)
	return nil
}
