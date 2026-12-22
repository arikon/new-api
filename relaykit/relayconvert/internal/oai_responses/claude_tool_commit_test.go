package oairesponses

import (
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/require"
)

func claudeCallFixture() dto.ResponsesOutput {
	return dto.ResponsesOutput{Type: "function_call", ID: "fc1", CallId: "c1", Name: "lookup", Arguments: []byte(`{"q":2}`), Status: "completed"}
}

func TestClaudeRejectsInvalidCalls(t *testing.T) {
	for name, change := range map[string]func(*dto.ResponsesOutput){
		"incomplete":      func(c *dto.ResponsesOutput) { c.Status = "incomplete" },
		"empty":           func(c *dto.ResponsesOutput) { c.Arguments = nil },
		"malformed":       func(c *dto.ResponsesOutput) { c.Arguments = []byte(`{"q":`) },
		"array":           func(c *dto.ResponsesOutput) { c.Arguments = []byte(`[]`) },
		"null":            func(c *dto.ResponsesOutput) { c.Arguments = []byte(`null`) },
		"missing call ID": func(c *dto.ResponsesOutput) { c.CallId = "" },
		"missing ID":      func(c *dto.ResponsesOutput) { c.CallId = ""; c.ID = "" },
		"missing name":    func(c *dto.ResponsesOutput) { c.Name = " " },
		"duplicate":       func(c *dto.ResponsesOutput) {},
	} {
		t.Run(name, func(t *testing.T) {
			call := claudeCallFixture()
			change(&call)
			response := &dto.OpenAIResponsesResponse{Status: []byte(`"completed"`), Output: []dto.ResponsesOutput{call}}
			if name == "duplicate" {
				response.Output = append(response.Output, call)
			}
			result, _, err := ResponsesResponseToClaudeMessagesResponse(response)
			require.Error(t, err)
			require.Nil(t, result)
			state := NewResponsesToClaudeStreamState("", "")
			events, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: "response.completed", Response: response}, 0)
			require.Error(t, err)
			require.Empty(t, events)
		})
	}
}

func TestClaudeWaitsForTerminalCall(t *testing.T) {
	for _, name := range []string{"complete", "incomplete", "changed", "removed", "renamed", "lost call ID", "EOF"} {
		t.Run(name, func(t *testing.T) {
			state := NewResponsesToClaudeStreamState("", "")
			call := claudeCallFixture()
			early, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: "response.output_item.done", OutputIndex: kitutil.GetPointer(0), Item: &call}, 0)
			require.NoError(t, err)
			require.Empty(t, responsesOfType(early, "content_block_start"))
			if name == "EOF" {
				tail, err := state.Finalize(0)
				require.Error(t, err)
				require.Empty(t, tail)
				return
			}
			response := &dto.OpenAIResponsesResponse{Status: []byte(`"completed"`), Output: []dto.ResponsesOutput{call}}
			final := &dto.ResponsesStreamResponse{Type: "response.completed", Response: response}
			switch name {
			case "changed":
				response.Output[0].Arguments = []byte(`{"q":3}`)
			case "removed":
				response.Output = nil
			case "lost call ID":
				response.Output[0].CallId = ""
			case "renamed":
				response.Output[0].Name = "other"
			case "incomplete":
				response.Status = []byte(`"incomplete"`)
				final.Type = "response.incomplete"
				result, _, err := ResponsesResponseToClaudeMessagesResponse(response)
				require.NoError(t, err)
				require.Equal(t, "max_tokens", result.StopReason)
				for _, block := range result.Content {
					require.NotEqual(t, "tool_use", block.Type)
				}
			}
			events, _, err := state.ConvertChunk(final, 0)
			switch name {
			case "complete":
				require.NoError(t, err)
				require.Equal(t, `{"q":2}`, joinedClaudeDeltas(events, "input_json_delta"))
			case "incomplete":
				require.NoError(t, err)
				require.Empty(t, responsesOfType(events, "content_block_start"))
				require.Equal(t, "max_tokens", *responsesOfType(events, "message_delta")[0].Delta.StopReason)
			default:
				require.Error(t, err)
				require.Empty(t, events)
			}
		})
	}
}

func TestClaudeInterleavedCallsCommitInOrder(t *testing.T) {
	state := NewResponsesToClaudeStreamState("", "")
	calls := []dto.ResponsesOutput{claudeCallFixture(), claudeCallFixture()}
	calls[1].ID = "fc2"
	calls[1].CallId = "c2"
	for _, delta := range []string{`{"q":`, `2}`} {
		for i := range calls {
			events, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDelta, OutputIndex: &i, ItemID: calls[i].ID, Delta: delta}, 0)
			require.NoError(t, err)
			require.Empty(t, events)
		}
	}
	text := dto.ResponsesOutput{Type: "message", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "after"}}}
	early, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: responsesEventOutputItemDone, OutputIndex: kitutil.GetPointer(2), Item: &text}, 0)
	require.NoError(t, err)
	require.Empty(t, early)
	events, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: &dto.OpenAIResponsesResponse{Status: []byte(`"completed"`), Output: append(calls, text)}}, 0)
	require.NoError(t, err)
	starts := responsesOfType(events, "content_block_start")
	require.Len(t, starts, 3)
	require.Equal(t, "c1", starts[0].ContentBlock.Id)
	require.Equal(t, "c2", starts[1].ContentBlock.Id)
	require.Equal(t, "text", starts[2].ContentBlock.Type)
	require.Equal(t, "after", joinedClaudeDeltas(events, "text_delta"))
}

func TestClaudeCustomToolUsesStringInput(t *testing.T) {
	call := claudeCallFixture()
	call.Type = responsesOutputTypeCustomToolCall
	call.Arguments = nil
	call.Input = []byte(`"hello"`)
	response := &dto.OpenAIResponsesResponse{Status: []byte(`"completed"`), Output: []dto.ResponsesOutput{call}}
	result, _, err := ResponsesResponseToClaudeMessagesResponse(response)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"input": "hello"}, result.Content[0].Input)
	state := NewResponsesToClaudeStreamState("", "")
	events, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: response}, 0)
	require.NoError(t, err)
	require.JSONEq(t, `{"input":"hello"}`, joinedClaudeDeltas(events, "input_json_delta"))
}

func TestClaudeFailedResponsesSuppressCalls(t *testing.T) {
	for _, status := range []string{`"failed"`, `"completed"`} {
		call := claudeCallFixture()
		response := &dto.OpenAIResponsesResponse{Status: []byte(status), Error: map[string]any{"code": "rate_limit_exceeded"}, Output: []dto.ResponsesOutput{call}}
		message, _, err := ResponsesResponseToClaudeMessagesResponse(response)
		if err != nil {
			require.ErrorContains(t, err, "rate_limit_exceeded")
		}
		if message != nil {
			for _, block := range message.Content {
				require.NotEqual(t, "tool_use", block.Type)
			}
		}
		state := NewResponsesToClaudeStreamState("", "")
		events, _, _ := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: responsesEventDone, Response: response}, 0)
		require.Empty(t, responsesOfType(events, "content_block_start"))
	}
}
