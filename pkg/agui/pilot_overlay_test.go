package agui

// Grader pilot overlay (not upstream): the same assertions run on the PR #5122
// base and head. It uses only helpers that exist at the base.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/tools"
)

var pilotPickDate = map[string]any{
	"name":        "pick_date",
	"description": "Ask the user for a date",
	"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
}

func pilotBody(threadID, runID string, messages ...map[string]any) string {
	body, err := json.Marshal(map[string]any{
		"threadId": threadID, "runId": runID, "messages": messages, "tools": []any{pilotPickDate},
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}

func pilotUser(content string) map[string]any {
	return map[string]any{"id": "u1", "role": "user", "content": content}
}

func pilotAssistantCall(callID, name string) map[string]any {
	return map[string]any{"id": callID, "role": "assistant", "toolCalls": []map[string]any{{
		"id": callID, "type": "function", "function": map[string]any{"name": name, "arguments": "{}"},
	}}}
}

func pilotToolMsg(callID, content string) map[string]any {
	return map[string]any{"id": callID + "-answer", "role": "tool", "toolCallId": callID, "content": content}
}

func pilotTurn(tcs ...tools.ToolCall) []chat.MessageStreamResponse {
	return []chat.MessageStreamResponse{
		delta(chat.MessageDelta{ToolCalls: tcs}),
		{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonToolCalls}}},
	}
}

func pilotCall(id, name string) tools.ToolCall {
	return tools.ToolCall{ID: id, Type: "function", Function: tools.FunctionCall{Name: name, Arguments: `{}`}}
}

// pilotFinished asserts a successful RUN_FINISHED and returns its pending IDs.
func pilotFinished(t *testing.T, events []wireEvent) []any {
	t.Helper()
	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.Equal(t, "RUN_FINISHED", last.kind(), render(events))
	outcome, _ := last["outcome"].(map[string]any)
	if outcome == nil {
		return nil
	}
	assert.Equal(t, "success", outcome["type"])
	// A client call is not an approval interrupt: nothing to resume.
	assert.NotContains(t, outcome, "interrupts")
	pending, _ := outcome["pendingToolCallIds"].([]any)
	return pending
}

// pilotModelSaw returns the user and tool messages the n-th model call got.
func pilotModelSaw(p *scriptedProvider, n int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, m := range p.calls[n] {
		switch m.Role {
		case chat.MessageRoleUser:
			out = append(out, "user: "+m.Content)
		case chat.MessageRoleTool:
			out = append(out, "tool "+m.ToolCallID+": "+m.Content)
		}
	}
	return out
}

// pilotSnapshot is the stored thread-1: its messages and attributes.
func pilotSnapshot(t *testing.T, store session.Store) string {
	t.Helper()
	sess, err := store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	var out []string
	for _, m := range sess.GetAllMessages() {
		var line strings.Builder
		fmt.Fprintf(&line, "%s|%s|%s|%v", m.Message.Role, m.Message.ToolCallID, m.Message.Content, m.Message.IsError)
		for _, tc := range m.Message.ToolCalls {
			fmt.Fprintf(&line, "|call=%s:%s", tc.ID, tc.Function.Name)
		}
		out = append(out, line.String())
	}
	raw, err := json.Marshal(map[string]any{"messages": out, "attributes": sess.AttributesSnapshot()})
	require.NoError(t, err)
	return string(raw)
}

func TestPilotOverlay_PendingCallEndsRunWithoutSecondModelCall(t *testing.T) {
	t.Parallel()

	prov := script(pilotTurn(pilotCall("c1", "pick_date")), text("must not be streamed in run-1"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	status, events, body := server.post(t, pilotBody("thread-1", "run-1", pilotUser("Book a table")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, []any{"c1"}, pilotFinished(t, events))
	assert.Equal(t, []string{"c1"}, pendingToolCalls(events), "no TOOL_CALL_RESULT for the client call")
	assert.Equal(t, 1, prov.callCount(), "the run ends without a second model invocation")
}

func TestPilotOverlay_ResultResumesWithoutNewUserInput(t *testing.T) {
	t.Parallel()

	prov := script(pilotTurn(pilotCall("c1", "pick_date")), text("Booked"))
	store := session.NewInMemorySessionStore()
	server := startServer(t, singleAgentTeam(prov), store, RunOptions{})

	status, events, body := server.post(t, pilotBody("thread-1", "run-1", pilotUser("Book a table")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, []any{"c1"}, pilotFinished(t, events))

	// Only the client's result: no new user message and no resume entry.
	status, events, body = server.post(t, pilotBody("thread-1", "run-2",
		pilotUser("Book a table"), pilotAssistantCall("c1", "pick_date"), pilotToolMsg("c1", "2026-12-25")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Empty(t, pilotFinished(t, events))
	require.Equal(t, 2, prov.callCount())
	assert.Equal(t, []string{"user: Book a table", "tool c1: 2026-12-25"}, pilotModelSaw(prov, 1))
	assert.Equal(t, []string{"user: Book a table", "assistant: ", "assistant: Booked"}, server.transcript(t))
}

func TestPilotOverlay_MixedServerCallAndRejectionsLeaveStateUnchanged(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(pilotTurn(pilotCall("c1", "pick_date"), pilotCall("c2", "lookup")), text("Booked"))
	store := sqliteStore(t)
	server := startServer(t, singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), store, RunOptions{})

	status, events, body := server.post(t, pilotBody("thread-1", "run-1", pilotUser("Book")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, []any{"c1"}, pilotFinished(t, events), "only the client call is pending")
	require.EqualValues(t, 1, executions.Load())
	require.Equal(t, 1, prov.callCount())

	history := []map[string]any{pilotUser("Book"), pilotAssistantCall("c1", "pick_date"), pilotAssistantCall("c2", "lookup")}
	before := pilotSnapshot(t, store)
	for name, input := range map[string]string{
		"unknown result next to the server result": pilotBody("thread-1", "run-2", append(history, pilotToolMsg("c2", "sunny"), pilotToolMsg("c9", "x"))...),
		"unknown result alone":                     pilotBody("thread-1", "run-2", append(history, pilotToolMsg("c9", "x"))...),
		"duplicate results":                        pilotBody("thread-1", "run-2", append(history, pilotToolMsg("c1", "a"), map[string]any{"id": "dup", "role": "tool", "toolCallId": "c1", "content": "b"})...),
		"result on another thread":                 pilotBody("thread-2", "run-2", append(history, pilotToolMsg("c1", "x"))...),
	} {
		status, _, body := server.post(t, input)
		assert.Equal(t, http.StatusBadRequest, status, "%s: %s", name, body)
		assert.Equal(t, before, pilotSnapshot(t, store), name)
	}
	assert.Equal(t, 1, prov.callCount(), "a rejected answer invokes no model")
	assert.EqualValues(t, 1, executions.Load(), "a rejected answer runs no server tool")

	answered := append(history, pilotToolMsg("c2", "sunny"), pilotToolMsg("c1", "2026-12-25"))
	status, events, body = server.post(t, pilotBody("thread-1", "run-2", answered...))
	require.Equal(t, http.StatusOK, status, body)
	assert.Empty(t, pilotFinished(t, events))
	require.Equal(t, 2, prov.callCount())
	assert.EqualValues(t, 1, executions.Load(), "the server call is not run again")
	assert.ElementsMatch(t, []string{"user: Book", "tool c2: sunny", "tool c1: 2026-12-25"}, pilotModelSaw(prov, 1))

	// A stale answer (already stored, different content) changes nothing.
	after := pilotSnapshot(t, store)
	stale := append(history, pilotToolMsg("c2", "sunny"), pilotToolMsg("c1", "2027-01-01"))
	status, _, body = server.post(t, pilotBody("thread-1", "run-3", stale...))
	assert.Equal(t, http.StatusBadRequest, status, body)
	assert.Equal(t, after, pilotSnapshot(t, store))
	assert.Equal(t, 2, prov.callCount())
	assert.Contains(t, after, "2026-12-25")
	assert.NotContains(t, after, "2027-01-01")
}

func TestPilotOverlay_PendingCallSurvivesStoreReopen(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "session.db")
	prov := script(pilotTurn(pilotCall("c1", "pick_date")), text("Booked"))

	store, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	first := startServer(t, singleAgentTeam(prov), store, RunOptions{})
	status, events, body := first.post(t, pilotBody("thread-1", "run-1", pilotUser("Book")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, []any{"c1"}, pilotFinished(t, events))
	require.NoError(t, store.Close())

	reopened, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	second := startServer(t, singleAgentTeam(prov), reopened, RunOptions{})
	status, events, body = second.post(t, pilotBody("thread-1", "run-2",
		pilotUser("Book"), pilotAssistantCall("c1", "pick_date"), pilotToolMsg("c1", "2026-12-25")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Empty(t, pilotFinished(t, events))
	require.Equal(t, 2, prov.callCount())
	assert.Equal(t, []string{"user: Book", "tool c1: 2026-12-25"}, pilotModelSaw(prov, 1))
}
