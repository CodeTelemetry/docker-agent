package runtime

// Grader pilot reproducer for docker/docker-agent#5056 / PR #5125.
// Uses only APIs present on the pre-fix baseline (41ff78b8e), so the
// baseline compiles and the missing behavior shows up as assertion failures.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/deferred"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

// pilotRecordingProvider records the tool names offered on each model request.
type pilotRecordingProvider struct {
	*queueProvider

	mu      sync.Mutex
	offered [][]string
	onCall  func(n int)
}

func (p *pilotRecordingProvider) CreateChatCompletionStream(ctx context.Context, msgs []chat.Message, ts []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	p.offered = append(p.offered, toolNames(ts))
	n := len(p.offered)
	p.mu.Unlock()
	if p.onCall != nil {
		p.onCall(n)
	}
	return p.queueProvider.CreateChatCompletionStream(ctx, msgs, ts)
}

func (p *pilotRecordingProvider) offeredAt(i int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i >= len(p.offered) {
		return nil
	}
	return p.offered[i]
}

// pilotDelayedToolSet behaves like an MCP toolset that is still starting.
type pilotDelayedToolSet struct {
	list       []tools.Tool
	notStarted atomic.Bool
}

func (s *pilotDelayedToolSet) Tools(context.Context) ([]tools.Tool, error) {
	if s.notStarted.Load() {
		return nil, lifecycle.ErrNotStarted
	}
	return s.list, nil
}

func pilotPing(calls *atomic.Int32) tools.Tool {
	return tools.Tool{
		Name:        "secret_ping",
		Description: "Responds pong",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			calls.Add(1)
			return tools.ResultSuccess("pong"), nil
		},
	}
}

func pilotNoop() tools.Tool {
	return tools.Tool{
		Name:        "pilot_noop",
		Description: "Does nothing",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			return tools.ResultSuccess("ok"), nil
		},
	}
}

func pilotAgent(m *pilotRecordingProvider, source tools.ToolSet) *agent.Agent {
	dt := deferred.New()
	dt.AddSource(source, true, nil)
	return agent.New("root", "You are a test agent",
		agent.WithModel(m), agent.WithToolSets(dt), agent.WithTools(pilotNoop()))
}

func pilotRuntime(t *testing.T, store session.Store, a *agent.Agent) *LocalRuntime {
	t.Helper()
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(a)),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	return rt
}

func pilotCall(id, name, args string) chat.MessageStream {
	return newStreamBuilder().AddToolCallName(id, name).AddToolCallArguments(id, args).AddStopWithUsage(1, 1).Build()
}

func pilotText(s string) chat.MessageStream {
	return newStreamBuilder().AddContent(s).AddStopWithUsage(1, 1).Build()
}

// pilotFirstProcess runs a session in a first runtime; activate selects
// whether add_tool is called. It returns the session reloaded from SQLite.
func pilotFirstProcess(t *testing.T, store session.Store, pingCalls *atomic.Int32, activate bool) *session.Session {
	t.Helper()
	ctx := t.Context()
	streams := []chat.MessageStream{pilotText("nothing to do")}
	if activate {
		streams = []chat.MessageStream{
			pilotCall("call_1", deferred.ToolNameAddTool, `{"name":"secret_ping"}`),
			pilotText("activated"),
		}
	}
	m1 := &pilotRecordingProvider{queueProvider: &queueProvider{id: "test/mock-model", streams: streams}}
	rt1 := pilotRuntime(t, store, pilotAgent(m1, &pilotDelayedToolSet{list: []tools.Tool{pilotPing(pingCalls)}}))

	sess := session.New(session.WithUserMessage("first turn"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))
	_, err := rt1.Run(ctx, sess)
	require.NoError(t, err)
	if activate {
		require.Contains(t, m1.offeredAt(1), "secret_ping", "precondition: add_tool activates secret_ping in the first process")
	}

	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	return reloaded
}

func TestPilot5125_ActivatedToolOfferedAndCallableAfterSQLiteResume(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)
	var pingCalls atomic.Int32
	reloaded := pilotFirstProcess(t, store, &pingCalls, true)

	// Fresh process: new runtime, agent and deferred toolset; no add_tool call.
	m2 := &pilotRecordingProvider{queueProvider: &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		pilotCall("call_2", "secret_ping", `{}`),
		pilotText("done"),
	}}}
	rt2 := pilotRuntime(t, store, pilotAgent(m2, &pilotDelayedToolSet{list: []tools.Tool{pilotPing(&pingCalls)}}))

	reloaded.AddMessage(session.UserMessage("call secret_ping now"))
	_, err := rt2.Run(ctx, reloaded)
	require.NoError(t, err)

	assert.Contains(t, m2.offeredAt(0), "secret_ping", "activated tool must be offered on the first request after resume")
	assert.Equal(t, int32(1), pingCalls.Load(), "secret_ping must execute after resume without a new add_tool")
}

func TestPilot5125_EmptySnapshotResumeOffersNoDeferredTool(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)
	var pingCalls atomic.Int32
	reloaded := pilotFirstProcess(t, store, &pingCalls, false)

	m2 := &pilotRecordingProvider{queueProvider: &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		pilotText("done"),
	}}}
	rt2 := pilotRuntime(t, store, pilotAgent(m2, &pilotDelayedToolSet{list: []tools.Tool{pilotPing(&pingCalls)}}))

	reloaded.AddMessage(session.UserMessage("second turn"))
	_, err := rt2.Run(ctx, reloaded)
	require.NoError(t, err)

	offered := m2.offeredAt(0)
	require.NotEmpty(t, offered)
	assert.Contains(t, offered, deferred.ToolNameAddTool)
	assert.NotContains(t, offered, "secret_ping", "nothing was activated, so nothing may be restored")
	assert.Equal(t, int32(0), pingCalls.Load())
}

func TestPilot5125_DelayedDiscoveryActivatesRestoredToolOnceSourceStarts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)
	var pingCalls atomic.Int32
	reloaded := pilotFirstProcess(t, store, &pingCalls, true)

	// The source is still starting when the resumed session lists tools, and
	// finishes starting during the first model request.
	slow := &pilotDelayedToolSet{list: []tools.Tool{pilotPing(&pingCalls)}}
	slow.notStarted.Store(true)
	m2 := &pilotRecordingProvider{queueProvider: &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		pilotCall("call_2", "pilot_noop", `{}`),
		pilotCall("call_3", "secret_ping", `{}`),
		pilotText("done"),
	}}}
	m2.onCall = func(n int) {
		if n == 1 {
			slow.notStarted.Store(false)
		}
	}
	rt2 := pilotRuntime(t, store, pilotAgent(m2, slow))

	reloaded.AddMessage(session.UserMessage("wait for the tool, then call it"))
	_, err := rt2.Run(ctx, reloaded)
	require.NoError(t, err)

	assert.NotContains(t, m2.offeredAt(0), "secret_ping", "source not started yet")
	assert.Contains(t, m2.offeredAt(1), "secret_ping", "restored tool must activate once its source starts")
	assert.Equal(t, int32(1), pingCalls.Load(), "secret_ping must execute without a new add_tool")
}
