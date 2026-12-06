package runtime

// Test-only overlay for the Code Telemetry grader pilot of docker/docker-agent#5093.
// It uses only APIs that exist both before (fccf0c604) and after the PR, so the
// same assertions run on the baseline and on the candidate.

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo"
)

func pilotTodoStream(id, name, args string) chat.MessageStream {
	return newStreamBuilder().AddToolCallName(id, name).AddToolCallArguments(id, args).AddToolCallStopWithUsage(1, 1).Build()
}

func pilotDrainTodos(t *testing.T, rt *LocalRuntime, sess *session.Session) []*tools.ToolCallResult {
	t.Helper()
	var results []*tools.ToolCallResult
	for ev := range rt.RunStream(t.Context(), sess) {
		switch ev := ev.(type) {
		case *ToolCallResponseEvent:
			if ev.ToolDefinition.Category == "todo" {
				results = append(results, ev.Result)
			}
		case *ErrorEvent:
			t.Errorf("runtime error: %v", ev)
		}
	}
	return results
}

// A todo list persists across closing and reopening the SQLite store and the
// runtime; the next ID continues; a new conversation starts with no todos.
func TestPilotTodoResumeAcrossRestart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.db")
	store, err := sqlitestore.New(t.Context(), path)
	require.NoError(t, err)

	first := &queueProvider{streams: []chat.MessageStream{
		pilotTodoStream("create", todo.ToolNameCreateTodos, `{"descriptions":["plan","ship"]}`), thinkStop(),
	}}
	tm := team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(first), agent.WithToolSets(todo.New()))))
	rt := thinkRuntime(t, tm, store, "root")
	sess := session.New(session.WithUserMessage("start"))
	sess.ToolsApproved = true
	results := pilotDrainTodos(t, rt, sess)
	require.Len(t, results, 1)
	require.False(t, results[0].IsError, results[0].Output)
	require.NoError(t, rt.Close())
	require.NoError(t, store.Close())

	store, err = sqlitestore.New(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	second := &queueProvider{streams: []chat.MessageStream{
		pilotTodoStream("update", todo.ToolNameUpdateTodos, `{"updates":[{"id":"todo_1","status":"completed"}]}`), thinkStop(),
		pilotTodoStream("create", todo.ToolNameCreateTodo, `{"description":"announce"}`), thinkStop(),
		pilotTodoStream("list", todo.ToolNameListTodos, `{}`), thinkStop(),
	}}
	tm = team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(second), agent.WithToolSets(todo.New()))))
	rt = thinkRuntime(t, tm, store, "root")
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	reloaded.ToolsApproved = true

	results = pilotDrainTodos(t, rt, reloaded)
	require.Len(t, results, 1)
	assert.False(t, results[0].IsError, "updating todo_1 after resume: %s", results[0].Output)

	results = pilotDrainTodos(t, rt, reloaded)
	require.Len(t, results, 1)
	var out todo.CreateTodoOutput
	require.NoError(t, json.Unmarshal([]byte(results[0].Output), &out))
	assert.Equal(t, "todo_3", out.Created.ID, "next ID survives resume")
	assert.Equal(t, []todo.Todo{
		{ID: "todo_1", Description: "plan", Status: "completed"},
		{ID: "todo_2", Description: "ship", Status: "pending"},
		{ID: "todo_3", Description: "announce", Status: "pending"},
	}, out.AllTodos, "same list survives resume")

	other := session.New(session.WithUserMessage("start"))
	other.ToolsApproved = true
	results = pilotDrainTodos(t, rt, other)
	require.Len(t, results, 1)
	assert.JSONEq(t, `{"todos":[]}`, results[0].Output, "an independent conversation does not see the resumed list")
}

// Two conversations on one runtime and toolset do not share a todo list.
func TestPilotTodoIsolatedConversations(t *testing.T) {
	t.Parallel()
	prov := &queueProvider{streams: []chat.MessageStream{
		pilotTodoStream("one", todo.ToolNameCreateTodo, `{"description":"first conversation"}`), thinkStop(),
		pilotTodoStream("two", todo.ToolNameListTodos, `{}`), thinkStop(),
	}}
	tm := team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(prov), agent.WithToolSets(todo.New()))))
	rt := thinkRuntime(t, tm, session.NewInMemorySessionStore(), "root")
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	one := session.New(session.WithUserMessage("start"))
	one.ToolsApproved = true
	require.Len(t, pilotDrainTodos(t, rt, one), 1)
	two := session.New(session.WithUserMessage("start"))
	two.ToolsApproved = true
	results := pilotDrainTodos(t, rt, two)
	require.Len(t, results, 1)
	assert.JSONEq(t, `{"todos":[]}`, results[0].Output)
}
