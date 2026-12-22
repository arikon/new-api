package oairesponses

import (
	"fmt"
	"io"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	sharedclaude "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/claude"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

const responsesEventOutputTextDone = "response.output_text.done"

type ResponsesToClaudeStreamState struct {
	ID    string
	Model string
	Usage *dto.Usage

	sentMessageStart bool
	done             bool
	sawToolCall      bool
	holding          bool
	nextBlockIndex   int
	blocks           []*responsesClaudeStreamBlock
	byOutputIndex    map[int]*responsesClaudeStreamBlock
	byItemID         map[string]*responsesClaudeStreamBlock
	lastByKind       map[string]*responsesClaudeStreamBlock
	usageText        strings.Builder
}

type responsesClaudeStreamBlock struct {
	Index               int
	Kind                string
	ItemID              string
	CallID              string
	Name                string
	Held                bool
	Confirmed           bool
	Invalid             bool
	ToolType            string
	PendingAnnotations  []any
	Started             bool
	Stopped             bool
	Value               strings.Builder
	SentBytes           int
	AnnotationCount     int
	NeedsReasoningBreak bool
}

func NewResponsesToClaudeStreamState(id string, model string) *ResponsesToClaudeStreamState {
	return &ResponsesToClaudeStreamState{
		ID:            strings.TrimSpace(id),
		Model:         strings.TrimSpace(model),
		byOutputIndex: make(map[int]*responsesClaudeStreamBlock),
		byItemID:      make(map[string]*responsesClaudeStreamBlock),
		lastByKind:    make(map[string]*responsesClaudeStreamBlock),
	}
}

func (s *ResponsesToClaudeStreamState) UsageText() string {
	if s == nil {
		return ""
	}
	return s.usageText.String()
}

func (s *ResponsesToClaudeStreamState) Done() bool {
	return s != nil && s.done
}

func (s *ResponsesToClaudeStreamState) SetUsage(usage *dto.Usage) {
	if s != nil && usage != nil {
		s.Usage = usage
	}
}

func (s *ResponsesToClaudeStreamState) StreamUsage() *dto.Usage {
	if s == nil {
		return nil
	}
	return s.Usage
}

func (s *ResponsesToClaudeStreamState) SetStreamUsage(usage *dto.Usage) {
	s.SetUsage(usage)
}

func (s *ResponsesToClaudeStreamState) ConvertChunk(event *dto.ResponsesStreamResponse, estimatedInputTokens int) ([]*dto.ClaudeResponse, *dto.Usage, error) {
	if s == nil {
		return nil, nil, nil
	}
	if event == nil || s.done {
		return nil, s.Usage, nil
	}

	s.applyResponseMetadata(event.Response)
	if event.Type == responsesEventFailed || event.Type == responsesEventError || event.Type == "error" ||
		(event.Response != nil && (event.Response.Error != nil || responseStatusString(event.Response) == "failed")) {
		s.done = true
		return nil, s.Usage, claudeResponseFailure(event.Response, event.Code, event.Message)
	}
	switch event.Type {
	case responsesEventCreated:
		return s.ensureMessageStart(estimatedInputTokens), s.Usage, nil
	case responsesEventReasoningSummaryDelta, responsesEventReasoningTextDelta:
		block, err := s.ensureBlock(event, "thinking")
		if err != nil {
			return nil, s.Usage, err
		}
		delta := event.Delta
		if block.NeedsReasoningBreak && delta != "" {
			delta = separatedResponsesDelta(delta)
			block.NeedsReasoningBreak = false
		}
		return s.appendDelta(block, delta, estimatedInputTokens), s.Usage, nil
	case responsesEventReasoningSummaryDone, responsesEventReasoningTextDone:
		block, err := s.ensureBlock(event, "thinking")
		if err != nil {
			return nil, s.Usage, err
		}
		var responses []*dto.ClaudeResponse
		if event.Text != nil {
			responses = append(responses, s.mergeFinalValue(block, *event.Text, estimatedInputTokens)...)
		}
		if block.Value.Len() > 0 {
			block.NeedsReasoningBreak = true
		}
		return responses, s.Usage, nil
	case responsesEventOutputTextDelta, "response.refusal.delta":
		block, err := s.ensureBlock(event, "text")
		if err != nil {
			return nil, s.Usage, err
		}
		return s.appendDelta(block, event.Delta, estimatedInputTokens), s.Usage, nil
	case responsesEventOutputTextDone, "response.refusal.done":
		block, err := s.ensureBlock(event, "text")
		if err != nil {
			return nil, s.Usage, err
		}
		text := event.Text
		if event.Type == "response.refusal.done" {
			text = event.Refusal
		}
		if text == nil {
			return nil, s.Usage, nil
		}
		return s.mergeFinalValue(block, *text, estimatedInputTokens), s.Usage, nil
	case responsesEventOutputTextAnnotationAdded:
		block, err := s.ensureBlock(event, "text")
		if err != nil {
			return nil, s.Usage, err
		}
		var annotation any
		if err := kitutil.Unmarshal(event.Annotation, &annotation); err != nil {
			return nil, s.Usage, fmt.Errorf("invalid Responses stream annotation: %w", err)
		}
		return s.appendAnnotations(block, []any{annotation}, estimatedInputTokens, false), s.Usage, nil
	case responsesEventOutputItemAdded, responsesEventOutputItemDone:
		responses, err := s.applyOutputItem(event, estimatedInputTokens, event.Type == responsesEventOutputItemDone)
		return responses, s.Usage, err
	case responsesEventFunctionArgsDelta, responsesEventCustomToolInputDelta:
		block, err := s.ensureBlock(event, "tool_use")
		if err != nil {
			return nil, s.Usage, err
		}
		return s.appendDelta(block, event.Delta, estimatedInputTokens), s.Usage, nil
	case responsesEventFunctionArgsDone, responsesEventCustomToolInputDone:
		block, err := s.ensureBlock(event, "tool_use")
		if err != nil {
			return nil, s.Usage, err
		}
		value := event.Arguments
		if event.Type == responsesEventCustomToolInputDone {
			value = event.Input
		}
		if value == nil {
			return nil, s.Usage, nil
		}
		if !strings.HasPrefix(*value, block.Value.String()) {
			return nil, s.Usage, fmt.Errorf("conflicting Responses tool arguments")
		}
		return s.mergeFinalValue(block, *value, estimatedInputTokens), s.Usage, nil
	case responsesEventCompleted, responsesEventDone, responsesEventIncomplete:
		response := event.Response
		if event.Type == responsesEventIncomplete {
			response = &dto.OpenAIResponsesResponse{}
			if event.Response != nil {
				*response = *event.Response
			}
			response.Status = []byte(`"incomplete"`)
		}
		responses, err := s.finish(response, estimatedInputTokens)
		return responses, s.Usage, err
	default:
		return nil, s.Usage, nil
	}
}

func (s *ResponsesToClaudeStreamState) Finalize(_ int) ([]*dto.ClaudeResponse, error) {
	if s == nil || s.done {
		return nil, nil
	}
	return nil, io.ErrUnexpectedEOF
}

func (s *ResponsesToClaudeStreamState) applyResponseMetadata(response *dto.OpenAIResponsesResponse) {
	if s == nil || response == nil {
		return
	}
	if response.ID != "" {
		s.ID = response.ID
	}
	if response.Model != "" {
		s.Model = response.Model
	}
	if response.Usage != nil {
		s.Usage = dto.MergeUsageNonZero(s.Usage, UsageFromResponsesUsage(response.Usage))
	}
}

func (s *ResponsesToClaudeStreamState) ensureMessageStart(estimatedInputTokens int) []*dto.ClaudeResponse {
	if s.sentMessageStart {
		return nil
	}
	s.sentMessageStart = true
	inputTokens := estimatedInputTokens
	if s.Usage != nil {
		if usage := sharedclaude.UsageFromOpenAI(s.Usage); usage != nil {
			inputTokens = usage.InputTokens
		}
	}
	message := &dto.ClaudeMediaMessage{
		Id:    s.ID,
		Type:  "message",
		Role:  "assistant",
		Model: s.Model,
		Usage: &dto.ClaudeUsage{InputTokens: inputTokens},
	}
	message.SetContent(make([]any, 0))
	return []*dto.ClaudeResponse{{Type: "message_start", Message: message}}
}

func (s *ResponsesToClaudeStreamState) ensureBlock(event *dto.ResponsesStreamResponse, kind string) (*responsesClaudeStreamBlock, error) {
	block := s.findBlock(event)
	if block == nil {
		if last := s.lastByKind[kind]; last != nil && !last.Stopped && event.OutputIndex == nil && responseStreamEventItemID(event) == "" {
			block = last
		}
	}
	if block == nil {
		if kind == "tool_use" {
			// Keep the first tool and subsequent blocks in their existing
			// accumulators until the terminal snapshot confirms the calls.
			s.holding = true
		}
		block = &responsesClaudeStreamBlock{Kind: kind, Held: s.holding}
		s.blocks = append(s.blocks, block)
	}
	if block.Kind == "" {
		block.Kind = kind
	}
	if block.Kind != kind {
		return nil, fmt.Errorf("Responses output item changed from %s to %s", block.Kind, kind)
	}
	if kind == "tool_use" {
		if id := responseStreamEventItemID(event); id != "" && block.ItemID != "" && id != block.ItemID {
			return nil, fmt.Errorf("conflicting Responses tool item IDs")
		}
		if event.Name != "" && block.Name != "" && event.Name != block.Name {
			return nil, fmt.Errorf("conflicting Responses tool names")
		}
		if event.Name != "" {
			block.Name = event.Name
		}
		if item := event.Item; item != nil {
			if block.ToolType != "" && block.ToolType != item.Type ||
				block.Name != "" && item.Name != "" && block.Name != item.Name ||
				block.CallID != "" && item.CallId != "" && block.CallID != item.CallId {
				return nil, fmt.Errorf("conflicting Responses tool identity")
			}
			block.ToolType = item.Type
		}
	}
	s.applyBlockMetadata(block, event)
	s.lastByKind[kind] = block
	return block, nil
}

func (s *ResponsesToClaudeStreamState) findBlock(event *dto.ResponsesStreamResponse) *responsesClaudeStreamBlock {
	if event == nil {
		return nil
	}
	if event.OutputIndex != nil {
		if block := s.byOutputIndex[*event.OutputIndex]; block != nil {
			return block
		}
	}
	if itemID := responseStreamEventItemID(event); itemID != "" {
		return s.byItemID[itemID]
	}
	return nil
}

func (s *ResponsesToClaudeStreamState) applyBlockMetadata(block *responsesClaudeStreamBlock, event *dto.ResponsesStreamResponse) {
	if block == nil || event == nil {
		return
	}
	if event.OutputIndex != nil {
		s.byOutputIndex[*event.OutputIndex] = block
	}
	if itemID := responseStreamEventItemID(event); itemID != "" {
		block.ItemID = itemID
		s.byItemID[itemID] = block
	}
	if event.Item == nil {
		return
	}
	if callID := strings.TrimSpace(event.Item.CallId); callID != "" {
		block.CallID = callID
	}
	if name := strings.TrimSpace(event.Item.Name); name != "" {
		block.Name = name
	}
}

func (s *ResponsesToClaudeStreamState) startBlock(block *responsesClaudeStreamBlock, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block == nil || block.Held || block.Started || block.Stopped {
		return nil
	}
	var content dto.ClaudeMediaMessage
	switch block.Kind {
	case "text":
		content = dto.ClaudeMediaMessage{Type: "text", Text: kitutil.GetPointer("")}
	case "thinking":
		content = dto.ClaudeMediaMessage{Type: "thinking", Thinking: kitutil.GetPointer("")}
	case "tool_use":
		if block.Name == "" {
			return nil
		}
		callID := block.CallID
		if callID == "" {
			callID = block.ItemID
		}
		content = dto.ClaudeMediaMessage{Type: "tool_use", Id: callID, Name: block.Name, Input: map[string]any{}}
		s.sawToolCall = true
	default:
		return nil
	}
	block.Index = s.nextBlockIndex
	s.nextBlockIndex++
	block.Started = true
	responses := s.ensureMessageStart(estimatedInputTokens)
	index := block.Index
	responses = append(responses, &dto.ClaudeResponse{Type: "content_block_start", Index: &index, ContentBlock: &content})
	return responses
}

func (s *ResponsesToClaudeStreamState) appendDelta(block *responsesClaudeStreamBlock, delta string, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block == nil || block.Stopped || delta == "" {
		return nil
	}
	block.Value.WriteString(delta)
	return s.flushBlock(block, estimatedInputTokens)
}

func (s *ResponsesToClaudeStreamState) mergeFinalValue(block *responsesClaudeStreamBlock, finalValue string, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block == nil || block.Stopped {
		return nil
	}
	current := block.Value.String()
	if current == "" {
		block.Value.WriteString(finalValue)
	} else if strings.HasPrefix(finalValue, current) {
		block.Value.WriteString(finalValue[len(current):])
	}
	return s.flushBlock(block, estimatedInputTokens)
}

func (s *ResponsesToClaudeStreamState) flushBlock(block *responsesClaudeStreamBlock, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block == nil || block.Stopped {
		return nil
	}
	responses := s.startBlock(block, estimatedInputTokens)
	if !block.Started {
		return responses
	}
	value := block.Value.String()
	if block.SentBytes >= len(value) {
		return responses
	}
	delta := value[block.SentBytes:]
	block.SentBytes = len(value)
	s.usageText.WriteString(delta)
	index := block.Index
	media := &dto.ClaudeMediaMessage{}
	switch block.Kind {
	case "text":
		media.Type = "text_delta"
		media.Text = &delta
	case "thinking":
		media.Type = "thinking_delta"
		media.Thinking = &delta
	case "tool_use":
		media.Type = "input_json_delta"
		media.PartialJson = &delta
	}
	responses = append(responses, &dto.ClaudeResponse{Type: "content_block_delta", Index: &index, Delta: media})
	return responses
}

func (s *ResponsesToClaudeStreamState) stopBlock(block *responsesClaudeStreamBlock, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block == nil || block.Stopped {
		return nil
	}
	responses := s.flushBlock(block, estimatedInputTokens)
	responses = append(responses, s.startBlock(block, estimatedInputTokens)...)
	if !block.Started {
		return responses
	}
	block.Stopped = true
	index := block.Index
	return append(responses, &dto.ClaudeResponse{Type: "content_block_stop", Index: &index})
}

func (s *ResponsesToClaudeStreamState) applyOutputItem(event *dto.ResponsesStreamResponse, estimatedInputTokens int, stop bool) ([]*dto.ClaudeResponse, error) {
	if event == nil || event.Item == nil {
		return nil, nil
	}
	item := event.Item
	var kind string
	switch item.Type {
	case responsesOutputTypeReasoning:
		kind = "thinking"
	case responsesOutputTypeMessage:
		if item.Role != "" && item.Role != "assistant" {
			return nil, nil
		}
		kind = "text"
	case responsesOutputTypeFunctionCall, responsesOutputTypeCustomToolCall:
		kind = "tool_use"
	default:
		return nil, nil
	}
	block, err := s.ensureBlock(event, kind)
	if err != nil {
		return nil, err
	}
	var responses []*dto.ClaudeResponse
	switch kind {
	case "thinking":
		responses = append(responses, s.mergeFinalValue(block, reasoningOutputText(item), estimatedInputTokens)...)
	case "text":
		var text strings.Builder
		var annotations []any
		for _, content := range item.Content {
			if content.Type == "refusal" {
				text.WriteString(content.Refusal)
				continue
			}
			if content.Type != "output_text" {
				continue
			}
			text.WriteString(content.Text)
			annotations = append(annotations, content.Annotations...)
		}
		responses = append(responses, s.mergeFinalValue(block, text.String(), estimatedInputTokens)...)
		responses = append(responses, s.appendAnnotations(block, annotations, estimatedInputTokens, true)...)
	case "tool_use":
		value := item.ArgumentsString()
		if item.Type == responsesOutputTypeCustomToolCall {
			value = item.InputString()
		}
		if stop && item.Status != "" && item.Status != "completed" {
			block.Invalid = true
		}
		if value != "" && !strings.HasPrefix(value, block.Value.String()) {
			block.Invalid = true
		}
		responses = append(responses, s.mergeFinalValue(block, value, estimatedInputTokens)...)
	}
	if stop {
		responses = append(responses, s.stopBlock(block, estimatedInputTokens)...)
	}
	return responses, nil
}

func (s *ResponsesToClaudeStreamState) appendAnnotations(block *responsesClaudeStreamBlock, annotations []any, estimatedInputTokens int, snapshot bool) []*dto.ClaudeResponse {
	if block == nil || block.Kind != "text" || block.Stopped || len(annotations) == 0 {
		return nil
	}
	remaining := annotations
	if snapshot {
		if len(annotations) <= block.AnnotationCount {
			return nil
		}
		remaining = annotations[block.AnnotationCount:]
		block.AnnotationCount = len(annotations)
	} else {
		block.AnnotationCount += len(annotations)
	}
	if block.Held {
		block.PendingAnnotations = append(block.PendingAnnotations, remaining...)
		return nil
	}
	citations := responsesAnnotationsToClaude(remaining, block.Value.String())
	if len(citations) == 0 {
		return nil
	}
	responses := s.startBlock(block, estimatedInputTokens)
	index := block.Index
	for _, citation := range citations {
		responses = append(responses, &dto.ClaudeResponse{
			Type:  "content_block_delta",
			Index: &index,
			Delta: &dto.ClaudeMediaMessage{Type: "citations_delta", Citation: citation},
		})
	}
	return responses
}

func (s *ResponsesToClaudeStreamState) finish(response *dto.OpenAIResponsesResponse, estimatedInputTokens int) ([]*dto.ClaudeResponse, error) {
	if s.done {
		return nil, nil
	}
	if response == nil {
		return nil, io.ErrUnexpectedEOF
	}
	if err := validateClaudeCalls(response); err != nil {
		return nil, err
	}
	incomplete := responseStatusString(response) == "incomplete"
	s.applyResponseMetadata(response)
	responses := make([]*dto.ClaudeResponse, 0)
	for outputIndex := range response.Output {
		index := outputIndex
		item := response.Output[outputIndex]
		event := &dto.ResponsesStreamResponse{OutputIndex: &index, ItemID: item.ID, Item: &item}
		if isResponsesToolOutputType(item.Type) {
			if incomplete {
				continue
			}
			block, err := s.ensureBlock(event, "tool_use")
			if err != nil {
				return nil, err
			}
			value := item.ArgumentsString()
			if item.Type == responsesOutputTypeCustomToolCall {
				value = item.InputString()
			}
			if block.Invalid || block.Confirmed || !strings.HasPrefix(value, block.Value.String()) {
				return nil, fmt.Errorf("inconsistent Responses tool call at index %d", index)
			}
			// A final snapshot may only extend previously received deltas.
			block.Confirmed = true
			block.Value.Reset()
			block.Value.WriteString(claudeCallArguments(&item))
			continue
		}
		itemResponses, err := s.applyOutputItem(event, estimatedInputTokens, true)
		if err != nil {
			return nil, err
		}
		responses = append(responses, itemResponses...)
	}
	for _, block := range s.blocks {
		if block.Kind == "tool_use" && !block.Confirmed {
			if incomplete {
				continue
			}
			return nil, fmt.Errorf("Responses tool call missing from final output")
		}
		block.Held = false
		if len(block.PendingAnnotations) > 0 {
			responses = append(responses, s.flushBlock(block, estimatedInputTokens)...)
			responses = append(responses, s.appendAnnotations(block, block.PendingAnnotations, estimatedInputTokens, false)...)
			block.PendingAnnotations = nil
		}
		responses = append(responses, s.stopBlock(block, estimatedInputTokens)...)
	}
	responses = append(responses, s.ensureMessageStart(estimatedInputTokens)...)
	stopReason := responsesClaudeStopReason(response, s.sawToolCall)
	usage := sharedclaude.UsageFromOpenAI(s.Usage)
	responses = append(responses,
		&dto.ClaudeResponse{
			Type:  "message_delta",
			Usage: usage,
			Delta: &dto.ClaudeMediaMessage{StopReason: &stopReason},
		},
		&dto.ClaudeResponse{Type: "message_stop"},
	)
	s.done = true
	return responses, nil
}

func separatedResponsesDelta(delta string) string {
	if strings.HasPrefix(delta, "\n\n") {
		return delta
	}
	if strings.HasPrefix(delta, "\n") {
		return "\n" + delta
	}
	return "\n\n" + delta
}
