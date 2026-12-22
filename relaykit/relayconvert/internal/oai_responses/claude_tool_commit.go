package oairesponses

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

// A provider error takes precedence over any partial calls in its payload.
func suppressClaudeCalls(resp *dto.OpenAIResponsesResponse) bool {
	status := responseStatusString(resp)
	return resp.Error != nil || status == "failed" || status == "incomplete"
}

// A client may execute a tool as soon as its block closes. Validate the entire
// final set before publishing any calls, including those received as deltas.
func validateClaudeCalls(resp *dto.OpenAIResponsesResponse) error {
	if suppressClaudeCalls(resp) {
		return nil
	}
	seen := make(map[string]bool)
	status := responseStatusString(resp)
	for i := range resp.Output {
		item := &resp.Output[i]
		if !isResponsesToolOutputType(item.Type) {
			continue
		}
		if status != "completed" || (item.Status != "" && item.Status != "completed") {
			return fmt.Errorf("unconfirmed Responses tool call at index %d", i)
		}
		id := strings.TrimSpace(item.CallId)
		if id == "" || seen[id] || strings.TrimSpace(item.Name) == "" {
			return fmt.Errorf("missing or duplicate Responses tool identity at index %d", i)
		}
		seen[id] = true
		if item.Type == responsesOutputTypeCustomToolCall {
			if kitutil.GetJsonType(item.Input) != "string" || !kitutil.Valid(item.Input) {
				return fmt.Errorf("invalid custom tool input at index %d", i)
			}
			continue
		}
		args := []byte(item.ArgumentsString())
		if kitutil.GetJsonType(args) != "object" || !kitutil.Valid(args) {
			return fmt.Errorf("invalid function arguments at index %d", i)
		}
	}
	return nil
}

func claudeCallArguments(item *dto.ResponsesOutput) string {
	if item.Type == responsesOutputTypeCustomToolCall {
		data, _ := kitutil.Marshal(map[string]string{"input": item.InputString()})
		return string(data)
	}
	return item.ArgumentsString()
}
