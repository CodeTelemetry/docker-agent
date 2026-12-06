package runtime

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/team"
)

// Reproduction of https://github.com/docker/docker-agent/issues/5054, adapted
// from the TestPromptTwice reproducer in that issue: a run that starts without
// new input stores the user's prompt a second time.
func TestPromptTwice(t *testing.T) {
	t.Parallel()
	const prompt = "build it"

	countPrompt := func(msgs []session.Message) (n int) {
		for _, m := range msgs {
			if m.Message.Role == chat.MessageRoleUser && m.Message.Content == prompt {
				n++
			}
		}
		return n
	}
	newStore := func(t *testing.T) session.Store {
		t.Helper()
		store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	stored := func(t *testing.T, store session.Store, id string) int {
		t.Helper()
		s, err := store.GetSession(t.Context(), id)
		require.NoError(t, err)
		return countPrompt(s.GetAllMessages())
	}

	t.Run("session stored with its prompt then run", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)
		prov := &mockProvider{id: "test/mock-model", stream: newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()}
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(prov)))),
			WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)

		sess := session.New(session.WithUserMessage(prompt))
		require.NoError(t, store.AddSession(t.Context(), sess))
		require.Equal(t, 1, stored(t, store, sess.ID), "setup: AddSession stores the prompt once")

		var events []Event
		for ev := range rt.RunStream(t.Context(), sess) {
			events = append(events, ev)
		}
		require.False(t, hasEventType(t, events, &ErrorEvent{}), "setup: the fake model answers without error")

		live, persisted := countPrompt(sess.GetAllMessages()), stored(t, store, sess.ID)
		t.Logf("a) live prompt count = %d, persisted prompt count = %d", live, persisted)
		assert.Equal(t, 1, live, "live session holds the prompt once")
		assert.Equal(t, 1, persisted, "reloaded session holds the prompt once")
	})

	t.Run("failed run retried without new input", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)
		failing := &countingProvider{id: "test/failing", failCount: 100, err: errors.New("400 bad request")}
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(failing), agent.WithFallbackRetries(-1)))),
			WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)

		sess := session.New(session.WithUserMessage(prompt))
		run := func() []Event {
			var events []Event
			for ev := range rt.RunStream(t.Context(), sess) {
				events = append(events, ev)
			}
			return events
		}

		require.True(t, hasEventType(t, run(), &ErrorEvent{}), "setup: the first run fails before the model answers")
		require.Positive(t, failing.callCount, "setup: the model was called")
		require.Equal(t, 1, stored(t, store, sess.ID), "setup: the failed run stores the prompt once")
		calls := failing.callCount

		require.True(t, hasEventType(t, run(), &ErrorEvent{}), "setup: the retry also fails before the model answers")
		require.Greater(t, failing.callCount, calls, "setup: the retry called the model again")

		live, persisted := countPrompt(sess.GetAllMessages()), stored(t, store, sess.ID)
		t.Logf("b) live prompt count = %d, persisted prompt count = %d", live, persisted)
		assert.Equal(t, 1, live, "live session holds the prompt once")
		assert.Equal(t, 1, persisted, "reloaded session holds the prompt once after the retry")
	})
}
