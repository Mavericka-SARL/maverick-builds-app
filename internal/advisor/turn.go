package advisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
)

// toolResultChars is how much of one tool result the AI is shown; the
// gateway keeps the whole result, so the AI can quote only what it saw.
const toolResultChars = 60000

// Run answers one chat turn: context, then AI calls and tools until the AI
// answers, its figures checked by the gateway (one correction allowed), within
// the turn's bounds.
func Run(ctx context.Context, gw Gateway, ai providers.Provider, model string) error {
	tc, err := gw.Context(ctx)
	if err != nil {
		var refused *Refused
		if errors.As(err, &refused) {
			return gw.Fail(ctx, "refused", refused.Msg)
		}
		return err
	}
	if tc.Limits.Seconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(tc.Limits.Seconds)*time.Second)
		defer cancel()
	}
	msgs := make([]providers.Message, 0, len(tc.History)+1)
	for _, m := range tc.History {
		if m.Role == "user" || m.Role == "assistant" {
			msgs = append(msgs, providers.Message{Role: m.Role, Content: m.Content})
		}
	}
	msgs = append(msgs, providers.Message{Role: "user", Content: question(tc)})
	if tc.Kind == "describe_model" {
		gw.Progress("Reading the model")
	}
	req := providers.ChatRequest{Model: model, SystemPrompt: SystemPrompt(tc), Tools: tc.Tools}
	usage := Usage{Model: model}
	var last providers.Usage
	corrected := false
	gw.Progress("Thinking")
	for {
		if err := gw.TakeCall(ctx, last); err != nil {
			var refused *Refused
			if errors.As(err, &refused) {
				return gw.Fail(ctx, "limit", "The AI Advisor stopped: "+refused.Msg+".")
			}
			return err
		}
		req.Messages = msgs
		resp, err := ai.Chat(ctx, req)
		if err != nil {
			if ctx.Err() != nil {
				fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				return gw.Fail(fctx, "timeout", "The AI Advisor ran out of time for this answer. Ask again, perhaps about less at once.")
			}
			return gw.Fail(ctx, "ai_error", "The AI provider did not answer: "+shortError(err))
		}
		last = resp.Usage
		usage.Calls++
		usage.InputTokens += resp.Usage.InputTokens
		usage.OutputTokens += resp.Usage.OutputTokens
		usage.CachedTokens += resp.Usage.CacheReadTokens
		msgs = append(msgs, resp.Message)
		if len(resp.Message.ToolCalls) > 0 {
			for _, call := range resp.Message.ToolCalls {
				gw.Progress(stepOf(call.Name))
				result, toolErr, err := gw.Tool(ctx, call.Name, call.Arguments)
				if err != nil {
					return err
				}
				content := string(result)
				if toolErr != "" {
					content = `{"error":` + quote(toolErr) + `}`
				}
				if r := []rune(content); len(r) > toolResultChars {
					content = string(r[:toolResultChars]) + "\n… (cut here: the rest was not shown; narrow the query)"
				}
				msgs = append(msgs, providers.Message{Role: "tool", ToolCallID: call.ID, ToolName: call.Name, Content: content})
			}
			gw.Progress("Thinking")
			continue
		}
		text := strings.TrimSpace(resp.Message.Content)
		if text == "" {
			return gw.Fail(ctx, "empty", "The AI Advisor gave no answer. Ask again.")
		}
		if !corrected {
			missing, err := gw.Check(ctx, text)
			if err != nil {
				return err
			}
			if len(missing) > 0 {
				corrected = true
				gw.Progress("Checking its figures")
				msgs = append(msgs, providers.Message{Role: "user", Content: fmt.Sprintf(
					"Before this answer is shown: these figures are in no result you read: %s. Read each with a tool, work it out with calculate from figures you read, or leave it out. Then give your whole answer again.",
					strings.Join(missing, ", "))})
				continue
			}
		}
		_, err = gw.Answer(ctx, text, usage)
		return err
	}
}

// question is the person's message, with what the chat was opened with.
func question(tc *TurnContext) string {
	q := tc.Question
	if len(tc.OpenedWith) > 0 && string(tc.OpenedWith) != "null" {
		q += "\n\n(Asked from: " + string(tc.OpenedWith) + ")"
	}
	// The date comes with the question, not in the instructions, so that
	// the instructions and the conversation so far stay the same from one
	// question to the next (see SystemPrompt).
	if !tc.Now.IsZero() {
		q += "\n\n(Today is " + tc.Now.Format("Monday 2 January 2006") + ", " + tc.Now.Format("15:04") + " UTC.)"
	}
	return q
}

var steps = map[string]string{
	"list_grids": "Looking at the grids", "describe_grid": "Reading a grid's metrics", "list_members": "Looking up members",
	"query_grid": "Reading values", "compare_grid": "Comparing values", "list_tables": "Looking at the tables",
	"query_records": "Reading records", "list_dashboards": "Looking at the dashboards", "describe_dashboard": "Reading a dashboard",
	"list_workflows": "Looking at the workflows", "describe_workflow": "Reading a workflow", "search_documents": "Searching the documents",
	"read_document": "Reading a document", "calculate": "Calculating", "remember": "Noting it for later",
	"list_algorithms": "Looking at the algorithms", "run_forecast": "Running a forecast", "forecast_result": "Waiting for the forecast",
	"list_optimisations": "Looking at the optimisations", "run_optimisation": "Running an optimisation", "optimisation_result": "Waiting for the optimisation",
	"propose_values": "Preparing a proposal", "save_forecast": "Preparing a proposal", "save_optimisation": "Preparing a proposal", "propose_action": "Noting a recommendation", "record_insight": "Keeping a finding", "create_scenario": "Adding a scenario",
}

func stepOf(tool string) string {
	if s, ok := steps[tool]; ok {
		return s
	}
	return "Working"
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// shortError is a provider's error without its request details.
func shortError(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, "\n"); i > 0 {
		msg = msg[:i]
	}
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return scrub(msg)
}
