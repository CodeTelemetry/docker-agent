package runtime

// Grader pilot overlay (test-only) for docker/docker-agent#5053 / PR #5101.
// Uses only APIs present at both the baseline (29a5d4e94) and the PR head, so
// the same behavioral assertions run unchanged before and after the fix.

import (
	"errors"
	"io"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

type pilotFailingStream struct {
	*mockStream

	err error
}

func (s *pilotFailingStream) Recv() (chat.MessageStreamResponse, error) {
	delta, err := s.mockStream.Recv()
	if errors.Is(err, io.EOF) {
		return delta, s.err
	}
	return delta, err
}

func pilotContents(msgs []chat.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role == chat.MessageRoleAssistant {
			out = append(out, m.Content)
		}
	}
	return out
}

func pilotRun(t *testing.T, retries int, streams ...chat.MessageStream) (*agent.Agent, *session.Session, *session.Session, []Event) {
	t.Helper()
	store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
	primary := &queueProvider{id: "test/main", streams: streams}
	root := agent.New("root", "test", agent.WithModel(primary), agent.WithFallbackRetries(retries))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store),
		WithModelStore(mockModelStore{}), WithSessionCompaction(false))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, rt.Close()) })

	live := session.New(session.WithUserMessage("prompt"), session.WithNonInteractive(true))
	events := drainRunStream(t, rt, live)
	require.Empty(t, primary.streams, "every queued fake stream is consumed")
	reloaded, err := store.GetSession(t.Context(), live.ID)
	require.NoError(t, err)
	return root, live, reloaded, events
}

func TestPilotRetriedPartialReplyHiddenAfterReload(t *testing.T) {
	t.Parallel()
	root, live, reloaded, events := pilotRun(t, 1,
		&pilotFailingStream{mockStream: newStreamBuilder().AddContent("half an answer").Build(), err: io.ErrUnexpectedEOF},
		newStreamBuilder().AddContent("replacement answer").AddStopWithUsage(12, 3).Build(),
	)
	requireNoErrorEvents(t, events)

	// Both raw attempts stay stored for diagnostics, with distinct IDs.
	raw := reloaded.GetAllMessages()
	require.Len(t, raw, 3)
	assert.Equal(t, "half an answer", raw[1].Message.Content)
	assert.Equal(t, "replacement answer", raw[2].Message.Content)
	assert.NotEmpty(t, raw[1].Message.MessageID)
	assert.NotEmpty(t, raw[2].Message.MessageID)
	assert.NotEqual(t, raw[1].Message.MessageID, raw[2].Message.MessageID)

	// Only the replacement reaches the model after reload, as in the live session.
	assert.Equal(t, []string{"replacement answer"}, pilotContents(reloaded.GetMessages(root)))
	assert.Equal(t, []string{"replacement answer"}, pilotContents(live.GetMessages(root)))
	synctest.Test(t, func(t *testing.T) {
		assert.Equal(t, live.GetMessages(root), reloaded.GetMessages(root))
	})
}

func TestPilotInterruptedReplyWithoutReplacementKept(t *testing.T) {
	t.Parallel()
	root, _, reloaded, _ := pilotRun(t, -1,
		&pilotFailingStream{mockStream: newStreamBuilder().AddContent("half an answer").Build(), err: io.ErrUnexpectedEOF},
	)

	raw := reloaded.GetAllMessages()
	require.Len(t, raw, 2)
	assert.Equal(t, "half an answer", raw[1].Message.Content)
	assert.Equal(t, []string{"half an answer"}, pilotContents(reloaded.GetMessages(root)))
}
