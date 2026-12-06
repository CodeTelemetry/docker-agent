package acp

// Test-only overlay for the Code Telemetry grader pilot of docker/docker-agent#5093.
// Same assertions as the PR's TestLoadReplaysTodoPlan, using only APIs that
// exist both before (fccf0c604) and after the PR.

import (
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo"
)

func TestPilotACPReplayTodoPlanInOrder(t *testing.T) {
	t.Parallel()
	a, s := newResumeFixture(t, t.TempDir())
	out := &captureWriter{}
	captureReplay(t, a, out)
	call := tools.ToolCall{ID: "plan", Function: tools.FunctionCall{Name: todo.ToolNameCreateTodos, Arguments: `{"descriptions":["plan","ship"]}`}}
	s.sess.AddMessage(&session.Message{AgentName: "root", Message: chat.Message{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{call}, ToolDefinitions: []tools.Tool{{Name: todo.ToolNameCreateTodos, Category: "todo"}}}})
	s.sess.AddMessage(&session.Message{AgentName: "root", Message: chat.Message{Role: chat.MessageRoleTool, ToolCallID: "plan", Content: "created", ToolResultMeta: []todo.Todo{
		{ID: "todo_1", Description: "plan", Status: "completed"},
		{ID: "todo_2", Description: "ship", Status: "in-progress"},
	}}})
	_, err := a.LoadSession(t.Context(), loadRequest(s))
	require.NoError(t, err)
	updates := replayUpdates(t, out, s.id)
	require.Len(t, updates, 4)
	require.NotNil(t, updates[1].ToolCallUpdate)
	require.NotNil(t, updates[2].Plan, "the plan follows the todo result that set it")
	assert.Equal(t, []acpsdk.PlanEntry{
		{Content: "plan", Status: acpsdk.PlanEntryStatusCompleted, Priority: acpsdk.PlanEntryPriorityMedium},
		{Content: "ship", Status: acpsdk.PlanEntryStatusInProgress, Priority: acpsdk.PlanEntryPriorityMedium},
	}, updates[2].Plan.Entries)
}
