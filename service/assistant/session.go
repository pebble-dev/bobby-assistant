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

package assistant

import (
	"context"
	"encoding/json"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"github.com/pebble-dev/bobby-assistant/service/assistant/consent"
	"github.com/pebble-dev/bobby-assistant/service/assistant/persistence"
	"github.com/pebble-dev/bobby-assistant/service/assistant/quota"
	"github.com/pebble-dev/bobby-assistant/service/assistant/verifier"
	"github.com/pebble-dev/bobby-assistant/service/assistant/widgets"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pebble-dev/bobby-assistant/service/assistant/functions"
	"github.com/pebble-dev/bobby-assistant/service/assistant/llm"
	"github.com/pebble-dev/bobby-assistant/service/assistant/query"
	"github.com/redis/go-redis/v9"
	"nhooyr.io/websocket"
)

var tracer = otel.Tracer("github.com/pebble-dev/bobby-assistant/service/assistant")

type PromptSession struct {
	conn             *websocket.Conn
	prompt           string
	userToken        string
	query            url.Values
	redis            *redis.Client
	threadId         uuid.UUID
	originalThreadId string
}

type QueryContext struct {
	values url.Values
}

func NewPromptSession(redisClient *redis.Client, rw http.ResponseWriter, r *http.Request) (*PromptSession, error) {
	prompt := r.URL.Query().Get("prompt")
	userToken := r.URL.Query().Get("token")
	originalThreadId := r.URL.Query().Get("threadId")
	c, err := websocket.Accept(rw, r, &websocket.AcceptOptions{
		OriginPatterns:     []string{"null"},
		InsecureSkipVerify: true,
	})
	if err != nil {
		return nil, err
	}

	return &PromptSession{
		conn:             c,
		prompt:           prompt,
		userToken:        userToken,
		query:            r.URL.Query(),
		redis:            redisClient,
		threadId:         uuid.New(),
		originalThreadId: originalThreadId,
	}, nil
}

// StatusConsentRequired tells the app that the user must accept the current consent text before
// the query can be processed.
const StatusConsentRequired websocket.StatusCode = 4001

// checkConsent closes the connection and returns false if the client has not accepted the current consent version.
func (ps *PromptSession) checkConsent() bool {
	switch consent.Check(ps.query.Get("consentVersion")) {
	case consent.UpdateRequired:
		_ = ps.conn.Close(websocket.StatusPolicyViolation, "Please update Bobby to continue.")
		return false
	case consent.ConsentRequired:
		_ = ps.conn.Close(StatusConsentRequired, "consent_required")
		return false
	}
	return true
}

func (ps *PromptSession) Run(ctx context.Context) {
	if !ps.checkConsent() {
		return
	}
	ctx = query.ContextWith(ctx, ps.query)
	llmService, err := llm.New(ctx)
	if err != nil {
		log.Printf("error creating LLM client: %v\n", err)
		_ = ps.conn.Close(websocket.StatusInternalError, "Error creating client.")
		return
	}

	var messages []*llm.Content
	messages = append(messages, &llm.Content{
		Parts: []*llm.Part{{Text: ps.prompt}},
		Role:  llm.RoleUser,
	})

	if ps.originalThreadId != "" {
		var threadContext *persistence.ThreadContext
		ctx, threadContext, err = ps.restoreContext(ctx, ps.originalThreadId)
		if err != nil {
			log.Printf("error restoring thread: %v\n", err)
			_ = ps.conn.Close(websocket.StatusInternalError, "Error restoring thread.")
			return
		}
		oldMessages := ps.restoreThread(threadContext)
		messages = append(oldMessages, messages...)
	}
	query.ThreadContextFromContext(ctx).ThreadId = ps.threadId
	user, err := quota.GetUserInfo(ctx, ps.userToken)
	if err != nil {
		log.Printf("get user info failed: %v\n", err)
		_ = ps.conn.Close(websocket.StatusInternalError, "get user info failed")
		return
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.Int("user_id", user.UserId))
	if !user.HasSubscription {
		span.SetAttributes(attribute.String("error", "no subscription"))
		span.SetStatus(codes.Error, "no subscription")
		log.Printf("user %d has no subscription\n", user.UserId)
		_ = ps.conn.Close(websocket.StatusPolicyViolation, "You need an active Rebble subscription to use Bobby.")
		return
	}
	qt := quota.NewTracker(ps.redis, user.UserId)
	used, remaining, err := qt.GetQuota(ctx)
	if err != nil {
		log.Printf("get quota failed: %v\n", err)
		_ = ps.conn.Close(websocket.StatusInternalError, "Quota lookup failed.")
		return
	}
	if remaining < 1 {
		log.Printf("quota exceeded for user %d\n", user.UserId)
		_ = ps.conn.Close(websocket.StatusPolicyViolation, "You have exceeded your quota for this month.")
		return
	}
	log.Printf("user %d has used %d / %d credits\n", user.UserId, used, remaining)
	totalInputTokens := 0
	totalCachedInputTokens := 0
	totalOutputTokens := 0
	iterations := 0
	for {
		cont, err := func() (bool, error) {
			ctx, span := tracer.Start(ctx, "chat_iteration")
			defer span.End()
			iterations++
			var tools []*llm.FunctionDeclaration
			if iterations <= 10 {
				tools = functions.GetFunctionDefinitionsForCapabilities(query.SupportedActionsFromContext(ctx))
			}
			systemPrompt := ps.generateSystemPrompt(ctx)
			streamCtx, streamSpan := tracer.Start(ctx, "chat_stream")
			s := llmService.StreamChat(streamCtx, &llm.Request{
				Model:         llm.ModelDefault,
				SystemPrompt:  systemPrompt,
				Messages:      messages,
				Tools:         tools,
				ThinkingLevel: llm.ThinkingLevelMinimal,
			})
			var functionCallParts []*llm.Part
			var textThoughtSignature []byte
			content := ""
			var usageData *llm.Usage
			bufferedContent := ""
			leftTrimming := false
		read_loop:
			for chunk, err := range s {
				if err != nil {
					streamSpan.RecordError(err)
					streamSpan.SetStatus(codes.Error, err.Error())
					log.Printf("recv from LLM provider failed: %v\n", err)
					// This comes up when the provider is over capacity, which does happen sometimes.
					// There's nothing we can really do here, though we could blame them instead of ourselves.
					_ = ps.conn.Close(websocket.StatusInternalError, "Bobby is unavailable right now. Please try again in a few moments.")
					streamSpan.End()
					return false, err
				}
				if chunk.Usage != nil {
					usageData = chunk.Usage
				}
				ourContent := fixUnsupportedCharacters(chunk.Text)
				if len(chunk.ThoughtSignature) > 0 {
					textThoughtSignature = chunk.ThoughtSignature
				}
				if len(chunk.FunctionCalls) > 0 {
					functionCallParts = append(functionCallParts, chunk.FunctionCalls...)
				}
				if bufferedContent != "" {
					bufferedContent += ourContent
					closers := strings.Count(bufferedContent, "!>") + strings.Count(bufferedContent, "/>")
					if strings.Count(bufferedContent, "<!") != closers {
						continue
					} else {
						ourContent = bufferedContent
						bufferedContent = ""
					}
				} else {
					closers := strings.Count(ourContent, "!>") + strings.Count(ourContent, "/>")
					if strings.Count(ourContent, "<!") != closers {
						bufferedContent += ourContent
						continue
					}
				}
				if strings.TrimSpace(ourContent) != "" {
					streamContent := ourContent
					re := regexp.MustCompile(`(?s)\s*<!.+?[!/]>\s*`)
					widget := re.FindAllString(ourContent, -1)
					splitting := true
					if len(widget) > 0 {
						for _, w := range widget {
							processed, err := widgets.ProcessWidget(ctx, qt, w)
							replacement := ""
							if err != nil {
								log.Printf("process widget failed: %v\n", err)
								replacement = "(widget processing failed)"
							} else {
								jsoned, err := json.Marshal(processed)
								if err != nil {
									log.Printf("marshal widget failed: %v\n", err)
									replacement = "(widget processing failed)"
								} else {
									splitting = false
									replacement = "<<!!WIDGET:" + string(jsoned) + "!!>>"
								}
							}
							streamContent = strings.Replace(streamContent, w, replacement, 1)
							if strings.HasSuffix(streamContent, "!!>>") {
								leftTrimming = true
							}
						}
					}
					// If the last thing we generated was a widget, it's possible the model will try to put some
					// newlines or spaces in front of the next text. We don't want that, so strip it out.
					if leftTrimming {
						streamContent = strings.TrimLeft(streamContent, " \r\n\t")
					}
					if strings.TrimSpace(streamContent) != "" {
						var words []string
						if splitting {
							words = strings.Split(streamContent, " ")
							leftTrimming = false
						} else {
							words = []string{streamContent}
						}
						for i, w := range words {
							if i != len(words)-1 {
								w += " "
							}
							if err := ps.conn.Write(streamCtx, websocket.MessageText, []byte("c"+w)); err != nil {
								streamSpan.RecordError(err)
								streamSpan.SetStatus(codes.Error, err.Error())
								log.Printf("write to websocket failed: %v\n", err)
								break read_loop
							}
							time.Sleep(time.Millisecond * 40)
						}
					}
				}
				content += ourContent
			}
			streamSpan.End()
			if usageData != nil {
				if usageData.InputTokens != 0 {
					_, err = qt.ChargeInputQuota(ctx, usageData.InputTokens, usageData.CachedInputTokens)
					if err != nil {
						log.Printf("charge input quota failed: %v\n", err)
					}
					totalInputTokens += usageData.InputTokens
					totalCachedInputTokens += usageData.CachedInputTokens
				}
				if usageData.OutputTokens != 0 {
					_, err = qt.ChargeOutputQuota(ctx, usageData.OutputTokens)
					if err != nil {
						log.Printf("charge output quota failed: %v\n", err)
					}
					totalOutputTokens += usageData.OutputTokens
				}
			}
			var assistantParts []*llm.Part
			if len(strings.TrimSpace(content)) > 0 {
				assistantParts = append(assistantParts, &llm.Part{
					Text:             content,
					ThoughtSignature: textThoughtSignature,
				})
			}
			assistantParts = append(assistantParts, functionCallParts...)
			if len(assistantParts) > 0 {
				messages = append(messages, &llm.Content{
					Role:  llm.RoleAssistant,
					Parts: assistantParts,
				})
			}
			if len(functionCallParts) > 0 {
				var responseParts []*llm.Part
				for _, fcPart := range functionCallParts {
					fc := fcPart.FunctionCall
					log.Printf("calling function %s\n", fc.Name)
					fnBytes, _ := json.Marshal(fc.Args)
					fnArgs := string(fnBytes)
					if err := ps.conn.Write(ctx, websocket.MessageText, []byte("f"+functions.SummariseFunction(fc.Name, fnArgs))); err != nil {
						log.Printf("write to websocket failed: %v\n", err)
						return false, err
					}
					var result string
					var err error
					if functions.IsAction(fc.Name) {
						result, err = functions.CallAction(ctx, qt, fc.Name, fnArgs, ps.conn)
					} else {
						result, err = functions.CallFunction(ctx, qt, fc.Name, fnArgs)
					}
					if err != nil {
						log.Printf("call function failed: %v\n", err)
						result = "failed to call function: " + err.Error()
					}
					var mapResult map[string]any
					_ = json.Unmarshal([]byte(result), &mapResult)
					responseParts = append(responseParts, &llm.Part{
						FunctionResponse: &llm.FunctionResponse{
							Name:     fc.Name,
							Response: mapResult,
						},
					})
				}
				messages = append(messages, &llm.Content{
					Role:  llm.RoleFunction,
					Parts: responseParts,
				})
				return true, nil
			}
			return false, nil
		}()
		if err != nil {
			return
		}
		if !cont {
			log.Println("Stopping")
			break
		}
		log.Println("Going around again")
	}

	lies, err := verifier.FindLies(ctx, qt, messages)
	if err != nil {
		// Bobby doesn't usually lie, so this isn't worth killing the session over.
		log.Printf("find lies failed: %v\n", err)
	}
	if len(lies) > 0 {
		span.SetAttributes(attribute.StringSlice("lies", lies))
		log.Printf("lies detected: %v\n", lies)
		var formattedLies []string
		for _, l := range lies {
			switch l {
			case "alarm":
				formattedLies = append(formattedLies, "set an alarm")
			case "timer":
				formattedLies = append(formattedLies, "set a timer")
			case "reminder":
				formattedLies = append(formattedLies, "set a reminder")
			case "settings":
				formattedLies = append(formattedLies, "change any settings")
			}
		}
		prettyLies := strings.Join(formattedLies, ", ")
		if len(formattedLies) > 1 {
			prettyLies = strings.Join(formattedLies[:len(formattedLies)-1], ", ") + ", or " + formattedLies[len(formattedLies)-1]
		}
		message := "Bobby did not, in fact, " + prettyLies + "."
		if err := ps.conn.Write(ctx, websocket.MessageText, []byte("w"+message)); err != nil {
			log.Printf("write to websocket failed: %v\n", err)
		}
	}

	if err := ps.conn.Write(ctx, websocket.MessageText, []byte("d")); err != nil {
		log.Printf("write to websocket failed: %v\n", err)
	}

	span.SetAttributes(
		attribute.Int("total_input_tokens", totalInputTokens),
		attribute.Int("total_output_tokens", totalOutputTokens),
		attribute.Int("total_cached_output_tokens", totalCachedInputTokens),
		attribute.Int("total_cost", (totalInputTokens-totalCachedInputTokens)*quota.InputTokenCredits+totalCachedInputTokens*quota.CachedInputTokenCredits+totalOutputTokens*quota.OutputTokenCredits),
	)
	if err := ps.storeThread(ctx, messages); err != nil {
		log.Printf("store thread failed: %v\n", err)
		_ = ps.conn.Close(websocket.StatusInternalError, "store thread failed")
		return
	}
	if err := ps.conn.Write(ctx, websocket.MessageText, []byte("t"+ps.threadId.String())); err != nil {
		log.Printf("store thread ID failed: %s\n", err)
	}
	log.Println("Request handled successfully.")
	_ = ps.conn.Close(websocket.StatusNormalClosure, "")
}

func fixUnsupportedCharacters(s string) string {
	// Replace the narrow non-breaking space with a regular non-breaking space.
	return strings.ReplaceAll(s, "\u202f", "\u00a0")
}

func (ps *PromptSession) storeThread(ctx context.Context, messages []*llm.Content) error {
	ctx, span := tracer.Start(ctx, "store_thread")
	defer span.End()
	threadContext := query.ThreadContextFromContext(ctx)
	threadContext.Messages = persistence.SerializeMessages(messages, func(name string) bool {
		fnInfo := functions.GetFunctionRegistration(name)
		return fnInfo != nil && fnInfo.RedactOutputInChatHistory
	})
	return persistence.StoreThread(ctx, ps.redis, threadContext)
}

func (ps *PromptSession) restoreContext(ctx context.Context, oldThreadId string) (context.Context, *persistence.ThreadContext, error) {
	threadContext, err := persistence.LoadThread(ctx, ps.redis, oldThreadId)
	if err != nil {
		return ctx, nil, err
	}
	ctx = query.ContextWithThread(ctx, threadContext)

	return ctx, threadContext, nil
}

func (ps *PromptSession) restoreThread(threadContext *persistence.ThreadContext) []*llm.Content {
	return persistence.DeserializeMessages(threadContext.Messages)
}
